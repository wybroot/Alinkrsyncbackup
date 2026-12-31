package backup

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestDelivery(t *testing.T) {
	s, src := setup(t)
	must(t, os.Mkdir(filepath.Join(src, "目录"), 0750))
	must(t, os.WriteFile(filepath.Join(src, "目录", "report"), []byte("A"), 0640))
	v := save(t, s, src)
	for _, policy := range []string{"skip", "rename", "replace"} {
		t.Run(policy, func(t *testing.T) {
			d := Destination{Root: t.TempDir(), Work: privateWork(t), Replace: []string{"boss"}}
			file := filepath.Join(d.Root, "keep")
			must(t, os.WriteFile(file, []byte("business"), 0600))
			must(t, os.WriteFile(filepath.Join(d.Root, "extra"), []byte("extra"), 0600))
			q := Delivery{ID: newID(), Target: "docs", Version: v.ID, Job: v.Job, Digest: v.Digest, Actor: "boss", Policy: policy, Expires: time.Now().Unix() + 600, Operation: "preview"}
			r, err := s.Deliver(t.Context(), d, q, nil)
			must(t, err)
			if r.Conflicts != 1 || r.Before == "" {
				t.Fatal(r)
			}
			if policy == "replace" && (r.Replacements == nil || *r.Replacements != 1 || r.Rollback == "") {
				t.Fatal("missing planned replacement")
			}
			q.Operation = "apply"
			q.Before = r.Before
			r, err = s.Deliver(t.Context(), d, q, nil)
			must(t, err)
			check := func(name, want string) {
				b, e := os.ReadFile(name)
				must(t, e)
				if string(b) != want {
					t.Fatal(name, string(b), want)
				}
			}
			check(filepath.Join(d.Root, "extra"), "extra")
			check(filepath.Join(d.Root, "目录", "report"), "A")
			if policy == "skip" && r.State != "partial" || policy != "skip" && r.State != "succeeded" {
				t.Fatal(r)
			}
			if policy == "rename" {
				check(file+".restored-"+q.ID, "keep")
			}
			if policy == "replace" {
				check(file, "keep")
				q.Operation = "rollback"
				_, err = s.Deliver(t.Context(), d, q, nil)
				must(t, err)
			}
			check(file, "business")
		})
	}
}
func TestDeliveryRenameDetails(t *testing.T) {
	s, src := setup(t)
	d := Destination{Root: t.TempDir(), Work: privateWork(t)}
	names := []string{"甲 乙", "甲  乙", "甲\r\n乙", "甲\\n乙", "甲\t乙"}
	for _, name := range names {
		must(t, os.WriteFile(filepath.Join(src, name), []byte("saved"), 0600))
		must(t, os.WriteFile(filepath.Join(d.Root, name), []byte("existing"), 0600))
	}
	v := save(t, s, src)
	q := Delivery{ID: newID(), Target: "docs", Version: v.ID, Job: v.Job, Digest: v.Digest,
		Policy: "rename", Paths: names, Expires: time.Now().Unix() + 600}
	for _, op := range []string{"preview", "apply"} {
		q.Operation = op
		r, err := s.Deliver(t.Context(), d, q, nil)
		must(t, err)
		q.Before = r.Before
		if len(r.Details) != len(names) {
			t.Fatalf("%s: got %d details", op, len(r.Details))
		}
		for _, name := range names {
			expected := fmt.Sprintf("%q 重名 · 另存为 %q", name, name+".restored-"+q.ID)
			if !slices.Contains(r.Details, expected) {
				t.Errorf("%s: missing quoted paths for %q", op, name)
			}
		}
	}
}

func TestDeliveryRenameLength(t *testing.T) {
	s, src := setup(t)
	// The 42-byte suffix fits after 71 three-byte characters on ext4.
	fit := strings.Repeat("档", 71)
	long := fit + "a"
	d := Destination{Root: t.TempDir(), Work: privateWork(t)}
	for _, name := range []string{fit, long} {
		must(t, os.WriteFile(filepath.Join(src, name), []byte("backup"), 0600))
		must(t, os.WriteFile(filepath.Join(d.Root, name), []byte("live"), 0600))
	}
	v := save(t, s, src)
	q := Delivery{ID: newID(), Target: "docs", Version: v.ID, Job: v.Job, Digest: v.Digest,
		Policy: "rename", Path: long, Expires: time.Now().Unix() + 600, Operation: "preview"}
	if _, err := s.Deliver(t.Context(), d, q, nil); err == nil || !strings.Contains(err.Error(), "过长") || !strings.Contains(err.Error(), long) {
		t.Errorf("expected a length diagnostic with the relative path, got %v", err)
	}
	q.Path = fit
	view, err := s.Deliver(t.Context(), d, q, nil)
	must(t, err)
	q.Operation, q.Before = "apply", view.Before
	_, err = s.Deliver(t.Context(), d, q, nil)
	must(t, err)
	q.Operation, q.Before = "preview", ""
	if _, err := s.Deliver(t.Context(), d, q, nil); err == nil || !strings.Contains(err.Error(), "另存文件名冲突") {
		t.Errorf("missing actual collision: %v", err)
	}
	for name, want := range map[string]string{fit: "live", long: "live", fit + ".restored-" + q.ID: "backup"} {
		got, err := os.ReadFile(filepath.Join(d.Root, name))
		must(t, err)
		if string(got) != want {
			t.Error("wrong contents for", name)
		}
	}
}

func TestDeliveryRefusesChanges(t *testing.T) {
	s, src := setup(t)
	v := save(t, s, src)
	d := Destination{Root: t.TempDir(), Work: privateWork(t), Replace: []string{"boss"}}
	path := filepath.Join(d.Root, "keep")
	must(t, os.WriteFile(path, []byte("old"), 0600))
	q := Delivery{ID: newID(), Target: "docs", Version: v.ID, Job: v.Job, Digest: v.Digest, Policy: "replace", Expires: time.Now().Unix() + 600, Operation: "preview"}
	run := func(wantOK bool) DeliveryReport {
		r, err := s.Deliver(t.Context(), d, q, nil)
		if (err == nil) != wantOK {
			t.Fatal(q.Operation, r, err)
		}
		return r
	}
	q.Before = run(true).Before
	must(t, os.WriteFile(path, []byte("changed"), 0600))
	q.Operation = "apply"
	run(false)
	q.Operation = "preview"
	q.Before = run(true).Before
	q.Operation = "apply"
	run(true)
	must(t, os.WriteFile(path, []byte("new"), 0600))
	q.Operation = "rollback"
	run(false)
	b, err := os.ReadFile(path)
	must(t, err)
	if string(b) != "new" {
		t.Fatal("overwrote newer data")
	}
	must(t, os.Remove(path))
	must(t, os.Symlink(filepath.Join(src, "keep"), path))
	q.Operation = "preview"
	run(false)
	q.Path = "../keep"
	run(false)
}
func TestForcedAgent(t *testing.T) {
	s, src := setup(t)
	v := save(t, s, src)
	p := AgentPolicy{Name: "remote", Root: t.TempDir(), Work: privateWork(t), Trust: filepath.Join(s.state, "config.json")}
	policy := filepath.Join(t.TempDir(), "restore.json")
	b, _ := json.Marshal(p)
	must(t, os.WriteFile(policy, b, 0600))
	q := Delivery{ID: newID(), Target: p.Name, Version: v.ID, Job: v.Job, Digest: v.Digest, Policy: "skip", Expires: time.Now().Unix() + 600, Operation: "preview"}
	entries, err := s.selected(t.Context(), q)
	must(t, err)
	priv, err := s.signer()
	must(t, err)
	run := func(payload string, tamper bool) DeliveryReport {
		e := envelope{Request: q, Entries: entries}
		e.Signature = ed25519.Sign(priv, e.message())
		if tamper {
			e.Request.Actor = "forged"
		}
		raw, _ := json.Marshal(e)
		var in, out bytes.Buffer
		must(t, binary.Write(&in, binary.BigEndian, uint32(len(raw))))
		in.Write(raw)
		in.WriteString(payload)
		must(t, RunAgent(context.Background(), policy, &in, &out))
		var report DeliveryReport
		must(t, json.Unmarshal(out.Bytes(), &report))
		return report
	}
	if run("", true).State != "failed" {
		t.Fatal("forged signature")
	}
	q.Expires = time.Now().Unix() - 1
	if run("", false).State != "failed" {
		t.Fatal("expired")
	}
	q.Expires = time.Now().Unix() + 600
	q.Before = run("", false).Before
	q.Operation = "apply"
	if run("ke", false).State != "failed" {
		t.Fatal("truncated")
	}
	if _, err = os.Stat(filepath.Join(p.Root, "keep")); !os.IsNotExist(err) {
		t.Fatal("partial write")
	}
	q.ID = newID()
	q.Operation = "preview"
	q.Before = run("", false).Before
	q.Operation = "apply"
	if r := run("keep", false); r.State != "succeeded" {
		t.Fatal(r)
	}
	if run("keep", false).State != "failed" {
		t.Fatal("replay")
	}
}

func privateWork(t *testing.T) string {
	path := t.TempDir()
	must(t, os.Chmod(path, 0700))
	return path
}

func TestDirectoryAttributeReport(t *testing.T) {
	s, src := setup(t)
	stamp := time.Unix(1700000000, 123456789)
	for _, name := range []string{"保留", "新建"} {
		path := filepath.Join(src, name)
		must(t, os.Mkdir(path, 0700))
		must(t, os.Chmod(path, 0750|os.ModeSticky))
		must(t, os.Chtimes(path, stamp, stamp))
	}
	v := save(t, s, src)
	d := Destination{Root: t.TempDir(), Work: privateWork(t)}
	retained := filepath.Join(d.Root, "保留")
	must(t, os.Mkdir(retained, 0700))
	must(t, os.Chtimes(retained, stamp.Add(time.Second), stamp.Add(time.Second)))
	q := Delivery{ID: newID(), Target: "docs", Version: v.ID, Job: v.Job, Digest: v.Digest, Policy: "skip", Expires: time.Now().Unix() + 600, Operation: "preview"}
	preview, err := s.Deliver(t.Context(), d, q, nil)
	must(t, err)
	q.Before, q.Operation = preview.Before, "apply"
	r, err := s.Deliver(t.Context(), d, q, nil)
	must(t, err)
	if r.State != "partial" || r.Skipped != 2 || len(r.Details) != 2 {
		t.Fatal(r)
	}
	for _, tc := range []struct {
		name  string
		mode  os.FileMode
		mtime time.Time
	}{
		{"保留", 0700, stamp.Add(time.Second)},
		{"新建", 0750, stamp},
	} {
		path := filepath.Join(d.Root, tc.name)
		st, err := os.Stat(path)
		must(t, err)
		if st.Mode().Perm() != tc.mode || !st.ModTime().Equal(tc.mtime) {
			t.Fatal(st)
		}
		sys := st.Sys().(*syscall.Stat_t)
		attrs := fmt.Sprintf("预期 1750 %d:%d mtime=%d，实际 %04o %d:%d mtime=%d", sys.Uid, sys.Gid, stamp.UnixNano(), tc.mode, sys.Uid, sys.Gid, tc.mtime.UnixNano())
		found := false
		for _, detail := range r.Details {
			reason := "合并已有目录"
			if tc.name == "新建" {
				reason = "仅设置普通权限位"
			}
			if strings.Contains(detail, tc.name) && strings.Contains(detail, attrs) && strings.Contains(detail, reason) {
				found = true
			}
		}
		if !found {
			t.Errorf("%s missing %s in %v", tc.name, attrs, r.Details)
		}
	}
}

func TestDirectoryOwnerDenied(t *testing.T) {
	// Exercise a real ownership failure under both root and non-root test runners.
	if os.Geteuid() == 0 {
		if os.Getenv("ALINK_TEST_UNPRIVILEGED") != "" {
			t.Fatal("unexpected root")
		}
		helper, err := os.Executable()
		must(t, err)
		f, err := os.Open(helper)
		must(t, err)
		defer f.Close()
		cmd := exec.CommandContext(t.Context(), "/proc/self/fd/3", "-test.run=^TestDirectoryOwnerDenied$")
		cmd.ExtraFiles = []*os.File{f}
		cmd.Dir = "/tmp"
		cmd.Env = []string{"ALINK_TEST_UNPRIVILEGED=1", "TMPDIR=/tmp"}
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		return
	}
	root := t.TempDir()
	dir, err := os.Open(root)
	must(t, err)
	defer dir.Close()
	path := filepath.Join(root, "nested")
	must(t, os.Mkdir(path, 0700))
	m := move{Name: "nested", Entry: Entry{Mode: syscall.S_IFDIR | 0750, UID: 0, GID: 0, MtimeNS: 1700000000123456789}}
	err = dirMeta(int(dir.Fd()), m, true, nil)
	if err == nil || !strings.Contains(err.Error(), "设置属主和属组失败") || !strings.Contains(err.Error(), "预期 0750 0:0") || !strings.Contains(err.Error(), "实际 0750") {
		t.Fatalf("missing ownership difference: %v", err)
	}
	st, err := os.Stat(path)
	must(t, err)
	if st.Mode().Perm() != 0750 || st.ModTime().UnixNano() != m.Entry.MtimeNS {
		t.Fatal(st)
	}

	file := filepath.Join(root, "private-stage")
	must(t, os.WriteFile(file, []byte("example"), 0600))
	e := m.Entry
	e.Mode = syscall.S_IFREG | 0640
	for _, owners := range []bool{true, false} {
		err = metadata(file, e, owners)
		want := "未启用属主和属组还原"
		if owners {
			want = "设置属主和属组失败"
		}
		if err == nil || strings.Contains(err.Error(), root) || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "实际 0640") {
			t.Fatalf("unexpected file attribute warning: %v", err)
		}
	}
}

func TestDeliverySkippedLinkConflict(t *testing.T) {
	s, src := setup(t)
	must(t, os.Symlink("keep", filepath.Join(src, "link")))
	v := save(t, s, src)
	for _, policy := range []string{"rename", "replace", "skip"} {
		t.Run(policy, func(t *testing.T) {
			d := Destination{Root: t.TempDir(), Work: privateWork(t), Replace: []string{"boss"}}
			q := Delivery{ID: newID(), Target: "docs", Version: v.ID, Job: v.Job, Digest: v.Digest, Actor: "boss", Policy: policy, Expires: time.Now().Unix() + 600, Operation: "preview"}
			path := filepath.Join(d.Root, "link")
			must(t, os.WriteFile(path, []byte("existing"), 0600))
			// A skipped link never needs a free destination for a rename.
			alternate := path + ".restored-" + q.ID
			must(t, os.WriteFile(alternate, []byte("other"), 0600))
			check := func(r DeliveryReport) {
				t.Helper()
				if r.Skipped != 1 || r.Conflicts != 1 || len(r.Details) != 1 || !strings.Contains(r.Details[0], "跳过链接") {
					t.Errorf("misleading link conflict: %+v", r.Details)
				}
				if policy == "replace" && (r.Replacements == nil || *r.Replacements != 0 || r.Rollback != "") {
					t.Fatal("skipped link was counted as a replacement")
				}
			}
			r, err := s.Deliver(t.Context(), d, q, nil)
			must(t, err)
			check(r)
			q.Operation, q.Before = "apply", r.Before
			r, err = s.Deliver(t.Context(), d, q, nil)
			must(t, err)
			check(r)
			if r.State != "partial" || r.Written != 1 {
				t.Fatal(r.State, r.Written)
			}
			got, err := os.ReadFile(path)
			must(t, err)
			if string(got) != "existing" {
				t.Fatal("overwrote skipped link conflict")
			}
			got, err = os.ReadFile(alternate)
			must(t, err)
			if string(got) != "other" {
				t.Fatal("changed an unrelated file")
			}
			must(t, os.Rename(path, path+".saved"))
			must(t, os.Mkdir(path, 0700))
			q.Operation, q.ID, q.Before = "preview", newID(), ""
			if _, err = s.Deliver(t.Context(), d, q, nil); err == nil {
				t.Fatal("accepted directory conflict")
			}
		})
	}
}
