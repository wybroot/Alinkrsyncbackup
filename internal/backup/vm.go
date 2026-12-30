package backup

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const vmFormat = "alink-libvirt-offline-v1"

var ErrVM = errors.New("虚拟机身份、关机导出格式或磁盘依赖检查失败")
var vmUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var diskName = regexp.MustCompile(`^vd[a-z]{1,2}$`)

func (src Source) ValidateVM() error {
	if src.VM == "" {
		return nil
	}
	if !vmUUID.MatchString(src.VM) || src.Database != nil || src.Export || src.Windows != "" || src.SMB != "" || src.Host != "" || src.User != "" || src.Identity != "" || src.KnownHosts != "" || !filepath.IsAbs(src.Local) || src.Local != filepath.Clean(src.Local) {
		return ErrVM
	}
	return nil
}

type vmBatch struct {
	Format, VM, ID, Exported, State string
	Files                           []exportFile
}

type vmFirmware struct {
	Path     string `xml:",chardata"`
	Type     string `xml:"type,attr,omitempty"`
	Format   string `xml:"format,attr,omitempty"`
	Readonly string `xml:"readonly,attr,omitempty"`
	Secure   string `xml:"secure,attr,omitempty"`
}
type vmDisk struct {
	Type   string `xml:"type,attr"`
	Device string `xml:"device,attr"`
	Driver struct {
		Format string `xml:"type,attr"`
	} `xml:"driver"`
	Source struct {
		File string `xml:"file,attr"`
	} `xml:"source"`
	Target struct {
		Dev string `xml:"dev,attr"`
		Bus string `xml:"bus,attr"`
	} `xml:"target"`
	Readonly *struct{} `xml:"readonly"`
	Boot     *struct {
		Order int `xml:"order,attr"`
	} `xml:"boot"`
}
type vmConfig struct {
	XMLName xml.Name `xml:"domain"`
	Type    string   `xml:"type,attr"`
	Name    string   `xml:"name"`
	UUID    string   `xml:"uuid"`
	Memory  struct {
		Unit  string `xml:"unit,attr"`
		Value uint64 `xml:",chardata"`
	} `xml:"memory"`
	VCPU int `xml:"vcpu"`
	OS   struct {
		System struct {
			Arch    string `xml:"arch,attr"`
			Machine string `xml:"machine,attr"`
			Kind    string `xml:",chardata"`
		} `xml:"type"`
		Firmware string      `xml:"firmware,attr,omitempty"`
		Loader   *vmFirmware `xml:"loader"`
		NVRAM    *vmFirmware `xml:"nvram"`
	} `xml:"os"`
	// Without guest ACPI, libvirt can disable PCI discovery on Q35.
	// Keep only the feature flag, never the source's custom ACPI tables.
	Features *struct {
		ACPI *struct{} `xml:"acpi"`
	} `xml:"features"`
	Disks []vmDisk `xml:"devices>disk"`
}

// Derive the required set independently from the inactive domain XML.
// The original domain XML is evidence only. Never define it on the recovery host.
func domain(raw []byte, uuid string) (vmConfig, map[string]string, error) {
	var d vmConfig
	reject := func() (vmConfig, map[string]string, error) { return vmConfig{}, nil, ErrVM }
	dec := xml.NewDecoder(bytes.NewReader(raw))
	depth, roots := 0, 0
	emptyBacking := false
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return reject()
		}
		switch el := tok.(type) {
		case xml.Directive:
			return reject()
		case xml.CharData:
			if (depth == 0 || emptyBacking) && len(bytes.TrimSpace(el)) != 0 {
				return reject()
			}
		case xml.EndElement:
			depth--
			emptyBacking = false
		case xml.StartElement:
			if emptyBacking {
				return reject()
			}
			if depth == 0 {
				roots++
				if roots > 1 {
					return reject()
				}
			}
			depth++
			switch el.Name.Local {
			case "filesystem", "hostdev", "tpm", "launchSecurity", "kernel", "initrd", "dtb", "varstore", "encryption", "auth", "shareable", "commandline", "dataStore", "mirror", "shmem", "vhostuser", "acpiTable", "slic", "blockio", "reservation", "reservations":
				return reject()
			case "backingStore":
				emptyBacking = true
				if len(el.Attr) > 0 {
					return reject()
				}
			}
		}
	}
	if xml.Unmarshal(raw, &d) != nil || d.Type != "kvm" || !vmUUID.MatchString(uuid) || d.UUID != uuid || d.Name == "" || len(d.Disks) == 0 || d.OS.System.Kind != "hvm" || d.OS.System.Arch != "x86_64" || !jobPattern.MatchString(d.OS.System.Machine) || d.Memory.Unit != "KiB" || d.Memory.Value == 0 || d.VCPU <= 0 {
		return reject()
	}
	if d.Features != nil && d.Features.ACPI == nil {
		d.Features = nil
	}
	files := map[string]string{}
	add := func(key, p string) bool {
		if files[key] != "" || !filepath.IsAbs(p) || filepath.Clean(p) != p || strings.ContainsAny(p, "\x00\n\r") {
			return false
		}
		for _, existing := range files {
			if p == existing {
				return false
			}
		}
		files[key] = p
		return true
	}
	seen := map[string]bool{}
	for _, disk := range d.Disks {
		target, format := disk.Target.Dev, disk.Driver.Format
		if disk.Type != "file" || disk.Device != "disk" || disk.Target.Bus != "virtio" || !diskName.MatchString(target) || seen[target] || format != "raw" && format != "qcow2" || !add(target+"."+format, disk.Source.File) {
			return reject()
		}
		seen[target] = true
	}
	l, n := d.OS.Loader, d.OS.NVRAM
	if l != nil || n != nil || d.OS.Firmware != "" {
		if l == nil || n == nil || l.Type != "pflash" || l.Readonly != "yes" || l.Secure == "yes" || l.Format != "" && l.Format != "raw" || n.Format != "" && n.Format != "raw" || !add("loader.fd", l.Path) || !add("nvram.fd", n.Path) {
			return reject()
		}
	}
	return d, files, nil
}

// Support only clean, self-contained qcow2 v2/v3 images. Never follow an
// image-provided backing path. Structural validation also runs at export.
func vmHeader(name, path string) error {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
		return ErrVM
	}
	var h [104]byte
	if _, err = io.ReadFull(f, h[:]); err != nil {
		return ErrVM
	}
	magic := string(h[:4]) == "QFI\xfb"
	if !strings.HasSuffix(name, ".qcow2") {
		if magic || strings.HasSuffix(name, ".raw") && st.Size()%512 != 0 {
			return ErrVM
		}
		return nil
	}
	be := binary.BigEndian
	v := be.Uint32(h[4:])
	if !magic || v != 2 && v != 3 || be.Uint64(h[8:]) != 0 || be.Uint32(h[16:]) != 0 || be.Uint64(h[24:]) == 0 || be.Uint32(h[32:]) != 0 || be.Uint32(h[60:]) != 0 || v == 3 && be.Uint64(h[72:]) != 0 {
		return ErrVM
	}
	bits := be.Uint32(h[20:])
	if bits < 9 || bits > 21 || be.Uint32(h[36:]) == 0 || be.Uint32(h[56:]) == 0 {
		return ErrVM
	}
	cluster := uint64(1) << bits
	if v == 3 && (be.Uint32(h[100:]) < 104 || uint64(be.Uint32(h[100:])) > cluster) {
		return ErrVM
	}
	for _, offset := range []uint64{be.Uint64(h[40:]), be.Uint64(h[48:])} {
		if offset == 0 || offset%cluster != 0 || offset >= uint64(st.Size()) {
			return ErrVM
		}
	}
	return nil
}

func vmMetadata(tree string, entries []Entry, uuid, expected string) (vmBatch, vmConfig, string, error) {
	var m vmBatch
	var d vmConfig
	index := map[string]Entry{}
	for _, e := range entries {
		if e.Mode&unix.S_IFMT != unix.S_IFREG || e.Size <= 0 {
			return m, d, "", ErrIncomplete
		}
		index[string(e.Path)] = e
	}
	read := func(name string) ([]byte, error) {
		e, ok := index[name]
		if !ok || e.Size > 4<<20 {
			return nil, ErrIncomplete
		}
		data, err := readRegular(filepath.Join(tree, name))
		if err != nil || digest(data) != e.SHA256 {
			return nil, ErrMismatch
		}
		return data, nil
	}
	raw, err := read("ready.json")
	if err != nil {
		return m, d, "", err
	}
	hash := digest(raw)
	if expected != "" && expected != hash {
		return m, d, "", ErrMismatch
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&m) != nil || dec.Decode(new(any)) != io.EOF || m.Format != vmFormat || m.State != "shut off" || !idPattern.MatchString(m.ID) || uuid != "" && m.VM != uuid {
		return m, d, "", ErrVM
	}
	config, err := read("domain.xml")
	if err != nil {
		return m, d, "", err
	}
	d, required, err := domain(config, m.VM)
	if err != nil {
		return m, d, "", err
	}
	required["domain.xml"] = ""
	if len(entries) != len(required)+1 || len(m.Files) != len(required) {
		return m, d, "", ErrMismatch
	}
	for _, file := range m.Files {
		e := index[file.Name]
		if _, ok := required[file.Name]; !ok || e.Size <= 0 || e.Size != file.Bytes || e.SHA256 != file.SHA256 {
			return m, d, "", ErrMismatch
		}
		if file.Name != "domain.xml" && vmHeader(file.Name, filepath.Join(tree, file.Name)) != nil {
			return m, d, "", ErrVM
		}
		delete(required, file.Name)
	}
	return m, d, hash, nil
}

func (s *Store) checkVM(tree, job, uuid string, entries []Entry, now time.Time) (*Batch, error) {
	m, _, hash, err := vmMetadata(tree, entries, uuid, "")
	if err != nil {
		return nil, err
	}
	t, err := ParseTimestamp(m.Exported)
	if err != nil {
		return nil, ErrIncomplete
	}
	if t.After(now) || now.Sub(t) > 26*time.Hour {
		return nil, ErrExpired
	}
	return s.freshBatch(job, Batch{ID: m.ID, VM: m.VM, Tool: m.Format, ManifestSHA256: hash}, t)
}
