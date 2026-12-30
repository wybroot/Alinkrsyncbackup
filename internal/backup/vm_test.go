package backup

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testVMFeatures = `<features><acpi/><hyperv mode="passthrough"/></features>`
const testVM = "bbc030a2-99e9-4332-bc37-c0579ada2156"

func vmFixture(t *testing.T, change func(int) string) (string, vmRunner) {
	t.Helper()
	root := t.TempDir()
	for _, name := range []string{"one", "two", "code", "vars"} {
		must(t, os.WriteFile(filepath.Join(root, name), bytes.Repeat([]byte(name[:1]), 1024), 0600))
	}
	config := strings.ReplaceAll(`<domain type="kvm"><name>office</name><uuid>`+testVM+`</uuid>
 <memory unit="KiB">2097152</memory><vcpu>2</vcpu>
 <os><type arch="x86_64" machine="pc-q35-8.2">hvm</type>
 <loader type="pflash" readonly="yes">ROOT/code</loader><nvram>ROOT/vars</nvram></os>
 `+testVMFeatures+`
 <devices><interface type="bridge"><source bridge="prod"/></interface>
 <disk type="file" device="disk"><driver name="qemu" type="raw"/><source file="ROOT/one"/><target dev="vda" bus="virtio"/></disk>
 <disk type="file" device="disk"><driver name="qemu" type="raw"/><source file="ROOT/two"/><target dev="vdb" bus="virtio"/></disk>
 </devices></domain>`, "ROOT", root)
	n := 0
	run := func(ctx context.Context, bin string, args ...string) ([]byte, error) {
		if bin != "virsh" || args[0] != "--readonly" || args[len(args)-1] != testVM {
			t.Fatal(bin, args)
		}
		switch args[3] {
		case "domstate":
			n++
			if change != nil {
				return []byte(change(n)), nil
			}
			return []byte("shut off\n"), nil
		case "dominfo":
			return []byte("Managed save:   no\n"), nil
		case "dumpxml":
			return []byte(config), nil
		}
		t.Fatal(args)
		return nil, ErrVM
	}
	return root, run
}

func TestVMExportTimestamp(t *testing.T) {
	s, _ := setup(t)
	root, run := vmFixture(t, nil)
	batch := filepath.Join(t.TempDir(), "batch")
	_, err := run.export(t.Context(), testVM, root, batch)
	must(t, err)
	path := filepath.Join(batch, "ready.json")
	data, err := os.ReadFile(path)
	must(t, err)
	var m vmBatch
	must(t, json.Unmarshal(data, &m))
	at := time.Now().UTC().Add(-time.Minute)
	src := Source{Local: batch, VM: testVM}
	for _, tc := range []struct {
		stamp string
		want  error
	}{
		{at.Add(time.Hour).Format("2006-01-02T15:04:05") + "+00:60", ErrIncomplete},
		{at.Add(-27 * time.Hour).Format(time.RFC3339Nano), ErrExpired},
		{at.Add(time.Hour).Format(time.RFC3339Nano), ErrExpired},
	} {
		m.Exported = tc.stamp
		raw, err := json.Marshal(m)
		must(t, err)
		must(t, os.WriteFile(path, raw, 0600))
		if _, err := s.Backup(t.Context(), "office", src); !errors.Is(err, tc.want) {
			t.Errorf("exported %q: got %v, want %v", tc.stamp, err, tc.want)
		}
	}
	// Invalid attempts must not consume the original batch ID.
	must(t, os.WriteFile(path, data, 0600))
	_, err = s.Backup(t.Context(), "office", src)
	must(t, err)
}

func TestVMOfflineArchive(t *testing.T) {
	ctx := t.Context()
	s, _ := setup(t)
	root, run := vmFixture(t, nil)
	batch := filepath.Join(t.TempDir(), "current")
	result, err := run.export(ctx, testVM, root, batch)
	must(t, err)
	must(t, os.RemoveAll(root))
	src := Source{Local: batch, VM: testVM}
	must(t, s.Probe(ctx, src))
	damage := filepath.Join(batch, "vdb.raw")
	must(t, os.WriteFile(damage, bytes.Repeat([]byte("X"), 1024), 0600))
	if _, err = s.Backup(ctx, "office", src); !errors.Is(err, ErrMismatch) {
		t.Fatal(err)
	}
	must(t, os.WriteFile(damage, bytes.Repeat([]byte("t"), 1024), 0600))
	v, err := s.Backup(ctx, "office", src)
	must(t, err)
	if v.Export == nil || v.Export.ManifestSHA256 != result["ManifestSHA256"] || v.Export.VM != testVM {
		t.Fatal(v)
	}
	if _, err = s.Backup(ctx, "office", src); !errors.Is(err, ErrDuplicate) {
		t.Fatal(err)
	}
	must(t, os.RemoveAll(batch))
	dest := archiveTarget(t, s)
	_, err = s.Replicate(ctx, dest, v.ID, nil)
	must(t, err)
	trust := filepath.Join(t.TempDir(), "trust.json")
	data, err := os.ReadFile(filepath.Join(s.state, "config.json"))
	must(t, err)
	must(t, os.WriteFile(trust, data, 0600))
	s.Close()
	must(t, os.Rename(s.state, s.state+".offline"))
	must(t, os.Rename(s.Pool, s.Pool+".offline"))
	report, err := dest.ReadArchive(ctx, trust, v.ID, "", false)
	must(t, err)
	hash := report.(Version).Export.ManifestSHA256
	_, err = dest.ReadArchive(ctx, trust, v.ID, batch, false)
	must(t, err)
	out := filepath.Join(t.TempDir(), "isolated")
	if _, err = PrepareVM(ctx, batch, out, strings.Repeat("0", 64)); !errors.Is(err, ErrMismatch) {
		t.Fatal(err)
	}
	ready, err := PrepareVM(ctx, batch, out, hash)
	must(t, err)
	raw, err := os.ReadFile(ready["Config"])
	must(t, err)
	if bytes.Contains(raw, []byte("interface")) || bytes.Contains(raw, []byte(root)) || ready["VM"] == testVM || ready["Network"] != "disconnected" {
		t.Fatal(string(raw))
	}
	d, files, err := domain(raw, ready["VM"])
	must(t, err)
	if len(files) != 4 || len(d.Disks) != 2 {
		t.Fatal(string(raw))
	}
	if d.Features == nil || d.Features.ACPI == nil || bytes.Contains(raw, []byte("hyperv")) {
		t.Fatal(string(raw))
	}
	for k, path := range files {
		if path != filepath.Join(out, k) {
			t.Fatal(path)
		}
		a, err := os.Stat(path)
		must(t, err)
		b, err := os.Stat(filepath.Join(batch, k))
		must(t, err)
		if os.SameFile(a, b) {
			t.Fatal("shared writable disk")
		}
	}
	if _, err = PrepareVM(ctx, batch, out, hash); err == nil {
		t.Fatal("overwritten VM")
	}
}

func TestVMGuestACPI(t *testing.T) {
	_, run := vmFixture(t, nil)
	raw, err := run(t.Context(), "virsh", "--readonly", "--connect", "qemu:///system", "dumpxml", "--inactive", testVM)
	must(t, err)
	for _, tc := range []struct {
		name, features string
		enabled        bool
	}{
		{"enabled", "<features><acpi/></features>", true},
		{"absent", "", false},
		{"other", "<features><apic/></features>", false},
		{"device", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := strings.Replace(string(raw), testVMFeatures, tc.features, 1)
			if tc.name == "device" {
				input = strings.Replace(input, "</disk>", `<acpi index="5"/></disk>`, 1)
			}
			d, _, err := domain([]byte(input), testVM)
			must(t, err)
			output, err := xml.Marshal(d)
			must(t, err)
			if bytes.Contains(output, []byte("<features><acpi>")) != tc.enabled || bytes.Contains(output, []byte("index=")) {
				t.Fatal(string(output))
			}
		})
	}
}

func TestVMRefuseChanges(t *testing.T) {
	for _, kind := range []string{"active", "restart", "modified", "missing", "outside"} {
		t.Run(kind, func(t *testing.T) {
			var root string
			var run vmRunner
			root, run = vmFixture(t, func(n int) string {
				if kind == "active" || n == 2 && kind == "restart" {
					return "running"
				}
				if n == 2 && kind == "modified" {
					must(t, os.WriteFile(filepath.Join(root, "one"), bytes.Repeat([]byte("x"), 1024), 0600))
				}
				return "shut off"
			})
			if kind == "missing" {
				must(t, os.Remove(filepath.Join(root, "vars")))
			}
			if kind == "outside" {
				root = t.TempDir()
			}
			out := filepath.Join(t.TempDir(), "out")
			if _, err := run.export(t.Context(), testVM, root, out); err == nil {
				t.Fatal("accepted invalid export")
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Fatal("failed batch published")
			}
		})
	}
}
func TestVMImageDependency(t *testing.T) {
	path := filepath.Join(t.TempDir(), "image")
	raw := make([]byte, 1536)
	copy(raw, []byte("QFI\xfb"))
	binary.BigEndian.PutUint32(raw[4:], 3)
	binary.BigEndian.PutUint64(raw[24:], 4096)
	binary.BigEndian.PutUint32(raw[20:], 9)
	binary.BigEndian.PutUint32(raw[36:], 1)
	binary.BigEndian.PutUint64(raw[40:], 512)
	binary.BigEndian.PutUint64(raw[48:], 1024)
	binary.BigEndian.PutUint32(raw[56:], 1)
	binary.BigEndian.PutUint32(raw[100:], 104)
	must(t, os.WriteFile(path, raw, 0600))
	must(t, vmHeader("vda.qcow2", path))
	for _, offset := range []int{8, 16, 32, 60, 79} {
		bad := bytes.Clone(raw)
		bad[offset] = 4
		must(t, os.WriteFile(path, bad, 0600))
		if vmHeader("vda.qcow2", path) == nil || vmHeader("vda.raw", path) == nil {
			t.Fatal(offset)
		}
	}
}
