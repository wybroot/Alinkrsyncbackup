package backup

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

type vmRunner func(context.Context, string, ...string) ([]byte, error)

func vmCommand(ctx context.Context, bin string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "/usr/bin/"+bin, args...)
	cmd.Env = []string{"LC_ALL=C", "PATH=/usr/bin:/bin"}
	var result bytes.Buffer
	if bin == "virsh" {
		cmd.Stdout = &result
	}
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s 执行失败: %w", bin, err)
	}
	return result.Bytes(), nil
}

var noSavedState = regexp.MustCompile("(?m)^Managed save:[ \t]+no[ \t]*$")

func (run vmRunner) inactive(ctx context.Context, id string) ([]byte, error) {
	virsh := func(args ...string) ([]byte, error) {
		return run(ctx, "virsh", append([]string{"--readonly", "--connect", "qemu:///system"}, args...)...)
	}
	state, err := virsh("domstate", id)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(string(state)) != "shut off" {
		return nil, errors.New("仅允许导出已关机的虚拟机")
	}
	info, err := virsh("dominfo", id)
	if err != nil {
		return nil, err
	}
	if !noSavedState.Match(info) {
		return nil, errors.New("存在保存的运行状态或无法确认其状态")
	}
	data, err := virsh("dumpxml", "--inactive", id)
	if err != nil {
		return nil, err
	}
	if len(data) > 4<<20 {
		return nil, ErrVM
	}
	return data, nil
}

func vmStage(to string, write func(string) error) error {
	if !filepath.IsAbs(to) || filepath.Clean(to) != to {
		return ErrVM
	}
	parent := filepath.Dir(to)
	if real, err := filepath.EvalSymlinks(parent); err != nil || real != parent {
		return ErrVM
	}
	if _, err := os.Lstat(to); !errors.Is(err, os.ErrNotExist) {
		return errors.New("虚拟机输出目录必须为新目录")
	}
	tmp, err := os.MkdirTemp(parent, ".vm-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err = write(tmp); err != nil {
		return err
	}
	if err = syncDir(tmp); err != nil {
		return err
	}
	return renameNew(tmp, to)
}

func vmCopy(ctx context.Context, path, to string) (string, error) {
	in, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer in.Close()
	initial, err := in.Stat()
	if err != nil || !initial.Mode().IsRegular() {
		return "", ErrVM
	}
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	defer out.Close()
	h := sha256.New()
	buf := make([]byte, 1<<20)
	zeros := make([]byte, len(buf))
	for {
		if err = ctx.Err(); err != nil {
			return "", err
		}
		n, err := in.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
			if bytes.Equal(buf[:n], zeros[:n]) {
				if _, e := out.Seek(int64(n), io.SeekCurrent); e != nil {
					return "", e
				}
			} else if _, e := out.Write(buf[:n]); e != nil {
				return "", e
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
	}
	if err = out.Truncate(initial.Size()); err != nil {
		return "", err
	}
	if err = out.Sync(); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func ExportVM(ctx context.Context, uuid, roots, to string) (map[string]string, error) {
	return vmRunner(vmCommand).export(ctx, uuid, roots, to)
}

func (run vmRunner) export(ctx context.Context, uuid, roots, to string) (map[string]string, error) {
	if !vmUUID.MatchString(uuid) {
		return nil, ErrVM
	}
	allowed := filepath.SplitList(roots)
	for _, dir := range allowed {
		if real, err := filepath.EvalSymlinks(dir); err != nil || real != dir || !filepath.IsAbs(dir) || dir == "/" || overlap(to, dir) {
			return nil, ErrVM
		}
	}
	started := time.Now().UTC()
	raw, err := run.inactive(ctx, uuid)
	if err != nil {
		return nil, err
	}
	_, paths, err := domain(raw, uuid)
	if err != nil {
		return nil, err
	}
	type original struct {
		info   os.FileInfo
		change unix.Timespec
	}
	stat := func(path string) (original, error) {
		real, err := filepath.EvalSymlinks(path)
		if err != nil || path != real {
			return original{}, ErrVM
		}
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return original{}, ErrVM
		}
		var st unix.Stat_t
		if err = unix.Lstat(path, &st); err != nil {
			return original{}, err
		}
		return original{info, st.Ctim}, nil
	}
	before := map[string]original{}
	for name, path := range paths {
		ok := false
		for _, dir := range allowed {
			if strings.HasPrefix(path, dir+"/") {
				ok = true
				break
			}
		}
		if !ok {
			return nil, errors.New("虚拟机文件超出允许的读取目录")
		}
		orig, err := stat(path)
		if err != nil {
			return nil, err
		}
		for _, o := range before {
			if os.SameFile(o.info, orig.info) {
				return nil, ErrVM
			}
		}
		before[name] = orig
		if err = vmHeader(name, path); err != nil {
			return nil, err
		}
	}
	m := vmBatch{Format: vmFormat, VM: uuid, ID: newID(), Exported: started.Format(time.RFC3339Nano), State: "shut off"}
	var sum string
	err = vmStage(to, func(tmp string) error {
		if err := writeNew(filepath.Join(tmp, "domain.xml"), raw); err != nil {
			return err
		}
		hashes := map[string]string{"domain.xml": digest(raw)}
		for name, path := range paths {
			dst := filepath.Join(tmp, name)
			h, err := vmCopy(ctx, path, dst)
			if err != nil {
				return err
			}
			hashes[name] = h
			if strings.HasSuffix(name, ".qcow2") {
				if err = vmHeader(name, dst); err != nil {
					return err
				}
				if _, err = run(ctx, "qemu-img", "check", "-f", "qcow2", dst); err != nil {
					return err
				}
			}
		}
		entries, err := scan(ctx, tmp, true)
		if err != nil {
			return err
		}
		if len(entries) != len(hashes) {
			return ErrMismatch
		}
		for _, e := range entries {
			name := string(e.Path)
			if e.SHA256 != hashes[name] || e.Size == 0 {
				return ErrMismatch
			}
			m.Files = append(m.Files, exportFile{name, e.Size, e.SHA256})
		}
		after, err := run.inactive(ctx, uuid)
		if err != nil {
			return err
		}
		if !bytes.Equal(raw, after) {
			return ErrVM
		}
		for name, path := range paths {
			a := before[name]
			b, err := stat(path)
			if err != nil || !os.SameFile(a.info, b.info) || a.change != b.change || a.info.Size() != b.info.Size() || !a.info.ModTime().Equal(b.info.ModTime()) {
				return errors.New("导出期间虚拟机文件发生变化")
			}
		}
		data, err := json.Marshal(m)
		if err != nil {
			return err
		}
		sum = digest(data)
		return writeNew(filepath.Join(tmp, "ready.json"), data)
	})
	if err != nil {
		return nil, err
	}
	return map[string]string{"State": "exported", "VM": uuid, "ID": m.ID, "ManifestSHA256": sum}, nil
}

func PrepareVM(ctx context.Context, from, to, expected string) (map[string]string, error) {
	real, err := filepath.EvalSymlinks(from)
	if err != nil || real != from || !filepath.IsAbs(from) || overlap(from, to) || len(expected) != 64 {
		return nil, ErrVM
	}
	entries, err := scan(ctx, from, false)
	if err != nil {
		return nil, err
	}
	m, d, _, err := vmMetadata(from, entries, "", expected)
	if err != nil {
		return nil, err
	}
	var id [16]byte
	rand.Read(id[:])
	id[6] = (id[6] & 15) | 64
	id[8] = (id[8] & 63) | 128
	d.UUID = fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
	d.Name = "restore-" + d.UUID
	d.OS.Firmware = ""
	if d.OS.Loader != nil {
		d.OS.Loader.Path = filepath.Join(to, "loader.fd")
		d.OS.NVRAM.Path = filepath.Join(to, "nvram.fd")
	}
	for i, disk := range d.Disks {
		d.Disks[i].Source.File = filepath.Join(to, disk.Target.Dev+"."+disk.Driver.Format)
	}
	// Only decoded, explicitly supported hardware is emitted. No interfaces,
	// host devices, hooks, original paths, secrets or privileged extensions.
	xmlData, err := xml.MarshalIndent(d, "", "  ")
	if err != nil {
		return nil, err
	}
	err = vmStage(to, func(tmp string) error {
		sums := map[string]string{"isolated.xml": digest(xmlData)}
		for _, f := range m.Files {
			if f.Name == "domain.xml" {
				continue
			}
			h, err := vmCopy(ctx, filepath.Join(from, f.Name), filepath.Join(tmp, f.Name))
			if err != nil {
				return err
			}
			if h != f.SHA256 {
				return ErrMismatch
			}
			sums[f.Name] = h
		}
		if err := writeNew(filepath.Join(tmp, "isolated.xml"), xmlData); err != nil {
			return err
		}
		actual, err := scan(ctx, tmp, true)
		if err != nil {
			return err
		}
		if len(actual) != len(sums) {
			return ErrMismatch
		}
		for _, e := range actual {
			if sums[string(e.Path)] != e.SHA256 {
				return ErrMismatch
			}
		}
		return ctx.Err()
	})
	if err != nil {
		return nil, err
	}
	return map[string]string{"State": "prepared", "Network": "disconnected", "SourceVM": m.VM, "VM": d.UUID, "Name": d.Name, "Config": filepath.Join(to, "isolated.xml")}, nil
}
