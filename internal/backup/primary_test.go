package backup

import (
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestPrimarySwitch(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	state, src, other := path("state"), path("source"), path("other")
	must(t, Init(state, path("pool")))
	must(t, os.MkdirAll(path("source/cache"), 0700))
	for _, name := range []string{"合同", "a.tmp", "cache/log"} {
		must(t, os.WriteFile(filepath.Join(src, name), []byte("A"), 0600))
	}
	s, e := Open(state)
	must(t, e)
	first := save(t, s, src)
	s.Close()
	if AddPrimary(state, "nested", path("source/nested")) == nil {
		t.Fatal("source overlap")
	}
	must(t, AddPrimary(state, "cold", other))
	health, e := HealthCheck(state)
	must(t, e)
	if health.Primaries["cold"].Total == 0 {
		t.Fatal("missing primary capacity")
	}
	if AddPrimary(state, "cold", path("duplicate")) == nil || AddPrimary(state, "other", path("other/nested")) == nil {
		t.Fatal("invalid registration")
	}
	s, e = Open(state)
	must(t, e)
	if s.CheckTarget(Target{Driver: "local", Root: other}) == nil || s.ValidateSource(Source{Local: other}) == nil {
		t.Fatal("overlap")
	}
	opts := PlanOptions{Primary: "cold", Exclude: []string{"/cache/", "*.tmp"}}
	for _, bad := range []Source{{Windows: "win"}, {Export: true}, {VM: "vm"}, {Database: &Database{}}} {
		if s.ValidatePlan(bad, opts) == nil {
			t.Fatal("batch exclusions allowed")
		}
	}
	v, e := s.BackupOptions(ctx, "documents", Source{Local: src}, opts)
	must(t, e)
	if v.Primary != "cold" || v.Entries != 1 {
		t.Fatal(v)
	}
	next, e := s.BackupOptions(ctx, "documents", Source{Local: src}, opts)
	must(t, e)
	file := func(id string) os.FileInfo {
		x, e := os.Stat(filepath.Join(s.version(id), "tree", "合同"))
		must(t, e)
		return x
	}
	if os.SameFile(file(first.ID), file(v.ID)) || !os.SameFile(file(v.ID), file(next.ID)) {
		t.Fatal("link basis crossed pools or reuse broken")
	}
	s.Close()
	s, e = Open(state)
	must(t, e)
	for _, v := range []Version{first, v, next} {
		dest := path("out-" + v.ID)
		_, e = s.Restore(ctx, v.ID, "", dest, false)
		must(t, e)
		raw, e := os.ReadFile(filepath.Join(dest, "合同"))
		must(t, e)
		if string(raw) != "A" {
			t.Fatal("restore")
		}
		if _, e = os.Stat(filepath.Join(dest, "a.tmp")); (e == nil) != (v.ID == first.ID) {
			t.Fatal("exclude")
		}
	}
	must(t, s.db.Exec("INSERT INTO removals VALUES(?,0)", v.ID))
	must(t, s.remove(v.ID))
	if _, e = os.Stat(s.version(v.ID)); !os.IsNotExist(e) {
		t.Fatal("not removed")
	}
	marker := filepath.Join(other, "repository.id")
	raw, e := os.ReadFile(marker)
	must(t, e)
	must(t, os.WriteFile(marker, []byte("wrong"), 0600))
	if _, e = s.BackupOptions(ctx, "documents", Source{Local: src}, opts); e == nil {
		t.Fatal("switched volume accepted")
	}
	must(t, os.WriteFile(marker, raw, 0600))
	s.Close()
	report, e := Recover(ctx, path("recovered"), "", filepath.Join(state, "config.json"), "")
	must(t, e)
	if report.Verified != 2 || report.Excluded != 1 || report.Pools["cold"].Excluded != 1 || report.Pools["default"].Verified != 1 || report.Pools["cold"].Verified != 1 {
		t.Fatal(report)
	}
	s, e = Open(path("recovered"))
	must(t, e)
	defer s.Close()
	if s.location(next.ID) != "cold" {
		t.Fatal("location missing")
	}
	_, e = s.Restore(ctx, next.ID, "", path("offline"), false)
	must(t, e)
}

func TestPrimaryReadIsolation(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	path := func(name string) string { return filepath.Join(root, name) }
	must(t, Init(path("state"), path("main")))
	must(t, AddPrimary(path("state"), "cold", path("cold")))
	s, e := Open(path("state"))
	must(t, e)
	defer s.Close()
	must(t, os.Mkdir(path("src"), 0700))
	must(t, os.WriteFile(path("src/a"), []byte("ok"), 0600))
	src := Source{Local: path("src")}
	a := save(t, s, src.Local)
	b, e := s.BackupOptions(ctx, "documents", src, PlanOptions{Primary: "cold"})
	must(t, e)
	req := func(v Version) Delivery { return Delivery{Job: v.Job, Version: v.ID, Digest: v.Digest, Path: "a"} }
	must(t, s.db.Exec("UPDATE primary_locations SET pool='other' WHERE id=?", b.ID))
	if _, err := s.Lookup(t.Context(), req(b)); err == nil {
		t.Fatal("changed pool identity accepted")
	}
	_, e = s.Lookup(t.Context(), req(a))
	must(t, e)
	must(t, s.db.Exec("UPDATE primary_locations SET pool=? WHERE id=?", s.Primaries["cold"].ID, b.ID))
	must(t, s.db.Exec("INSERT INTO primary_locations VALUES(?,'cold',?)", a.ID, s.Primaries["cold"].ID))
	if _, err := s.Lookup(t.Context(), req(a)); err == nil {
		t.Fatal("unexpected location accepted for default pool")
	}
	must(t, s.db.Exec("DELETE FROM primary_locations WHERE id=?", a.ID))
	target := archiveTarget(t, s)
	for _, pair := range [][2]Version{{a, b}, {b, a}} {
		good, bad := pair[0], pair[1]
		_, e = s.Browse(t.Context(), req(bad), 0)
		must(t, e)
		off := s.root(bad.Primary)
		must(t, os.Rename(off, off+".offline"))
		_, e = s.Browse(t.Context(), req(good), 0)
		must(t, e)
		f, err := s.Download(ctx, req(good))
		must(t, err)
		data, err := io.ReadAll(f)
		must(t, err)
		must(t, f.Close())
		if string(data) != "ok" {
			t.Fatal("unexpected content")
		}
		_, e = s.Restore(ctx, good.ID, "", path("restored-"+good.ID), false)
		must(t, e)
		_, e = s.CopyPinned(ctx, target, good.Job, good.copyPoint(), nil)
		must(t, e)
		if _, err = s.Browse(t.Context(), req(bad), 0); err == nil {
			t.Fatal("offline cache hit")
		}
		if _, _, err = s.Verify(ctx, bad.ID); err == nil {
			t.Fatal("offline accepted")
		}
		if _, err = s.BackupOptions(ctx, "blocked", src, PlanOptions{Primary: bad.Primary}); PrimaryFailure(err) != errWritePrimary {
			t.Fatal("offline target accepted writes")
		}
		if bad.ID == b.ID {
			if _, err = s.BackupOptions(ctx, "documents", src, PlanOptions{Primary: good.Primary}); PrimaryFailure(err) != errBaselinePrimary {
				t.Fatal("skipped offline baseline")
			}
		}
		rows, err := s.db.Query("SELECT status FROM snapshots WHERE id=?", bad.ID)
		must(t, err)
		if rows[0][0] != "ready" {
			t.Fatal("offline marked corrupt")
		}
		must(t, os.Rename(off+".offline", off))
		_, _, e = s.Verify(ctx, bad.ID)
		must(t, e)
	}
}

func TestPrimaryBatchSourceOverlap(t *testing.T) {
	for _, prefix := range []string{"", "export:", "vm:088b62dd-cf4d-4270-8ff0-770021e3d63d:", "windows:desk::", "windows:desk://desk/data:", "windows:desk://desk/data:stamp:"} {
		dir := t.TempDir()
		state, src := filepath.Join(dir, "state"), filepath.Join(dir, "input:one")
		must(t, Init(state, filepath.Join(dir, "pool")))
		must(t, os.Mkdir(src, 0700))
		s, err := Open(state)
		must(t, err)
		must(t, s.db.Exec("INSERT INTO jobs VALUES('batch',?)", prefix+src+"/"))
		s.Close()
		nested := filepath.Join(src, "pool")
		if err = AddPrimary(state, "cold", nested); err == nil {
			t.Fatal("accepted", prefix)
		}
		if _, err = os.Stat(nested); !os.IsNotExist(err) {
			t.Fatal("created path", prefix)
		}
		must(t, AddPrimary(state, "cold", src+"-other"))
	}
	for _, remote := range []string{"database:postgresql:db:5432/db", "export:user@host:22//key", "user@host:22//key"} {
		if localJobRoot(remote) != "" {
			t.Fatal(remote)
		}
	}
}

func TestPrimaryWriteIsolation(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	path := func(name string) string { return filepath.Join(root, name) }
	must(t, Init(path("state"), path("main")))
	must(t, AddPrimary(path("state"), "cold", path("cold")))
	s, e := Open(path("state"))
	must(t, e)
	defer s.Close()
	must(t, os.Mkdir(path("src"), 0700))
	must(t, os.WriteFile(path("src/file"), []byte("ok"), 0600))
	src := Source{Local: path("src")}
	for _, name := range []string{"", "cold"} {
		opts := PlanOptions{Primary: name}
		job := "write" + name
		off := path("cold")
		if name == "cold" {
			off = path("main")
		}
		prior, e := s.BackupOptions(ctx, job, src, opts)
		must(t, e)
		must(t, os.Rename(off, off+".offline"))
		if s.Reconcile(ctx) == nil {
			t.Fatal("full reconcile accepted missing pool")
		}
		pending := newID()
		must(t, s.db.Exec("INSERT INTO runs(id,job,started,state) VALUES(?,?,?,'running')", pending, job, prior.Started))
		if _, err := s.BackupOptions(ctx, job, src, opts); PrimaryFailure(err) != errReconcilePools {
			t.Fatal("skipped pending publication")
		}
		runs, err := s.db.Query("SELECT state FROM runs WHERE id=?", pending)
		must(t, err)
		if runs[0][0] != "running" {
			t.Fatal("changed pending publication with pool offline")
		}
		must(t, s.db.Exec("UPDATE runs SET state='failed' WHERE id=?", pending))
		must(t, s.db.Exec("INSERT INTO removals VALUES(?,0)", prior.ID))
		if _, err := s.BackupOptions(ctx, job, src, opts); PrimaryFailure(err) != errReconcilePools {
			t.Fatal("skipped unresolved removal")
		}
		must(t, os.Rename(off+".offline", off))
		must(t, s.Reconcile(ctx))
		must(t, os.Rename(off, off+".offline"))
		_, e = s.SampleRules(ctx, src, opts)
		must(t, e)
		next, e := s.BackupOptions(ctx, job, src, opts)
		must(t, e)
		if next.Primary != name {
			t.Fatal("wrong primary")
		}
		_, _, e = s.Verify(ctx, next.ID)
		must(t, e)
		if _, e = os.Stat(off); !os.IsNotExist(e) {
			t.Fatal("recreated missing pool")
		}
		must(t, os.Rename(off+".offline", off))
	}
}
