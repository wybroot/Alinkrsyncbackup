package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func setup(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	src := filepath.Join(dir, "source")
	must(t, os.Mkdir(src, 0700))
	must(t, os.WriteFile(filepath.Join(src, "keep"), []byte("keep"), 0600))
	must(t, Init(state, filepath.Join(dir, "pool")))
	s, err := Open(state)
	must(t, err)
	t.Cleanup(s.Close)
	return s, src
}

func save(t *testing.T, s *Store, src string) Version {
	t.Helper()
	v, err := s.Backup(t.Context(), "documents", Source{Local: src})
	must(t, err)
	return v
}

func TestVersionsAndRestore(t *testing.T) {
	s, src := setup(t)
	docs := filepath.Join(src, "文档")
	must(t, os.Mkdir(docs, 0700))
	file := filepath.Join(docs, "合同")
	must(t, os.WriteFile(file, []byte("AAAA"), 0640))
	old, err := os.Stat(file)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(src, "gone"), nil, 0444))
	must(t, os.Symlink("../state", filepath.Join(src, "external")))
	must(t, os.Symlink("文档/合同", filepath.Join(src, "internal")))
	a := save(t, s, src)
	must(t, os.WriteFile(file, []byte("BBBB"), 0640))
	must(t, os.Chtimes(file, old.ModTime(), old.ModTime()))
	must(t, os.Remove(filepath.Join(src, "gone")))
	b := save(t, s, src)
	for name, want := range map[string]bool{"keep": true, "文档/合同": false} {
		left, err := os.Stat(filepath.Join(s.version(a.ID), "tree", name))
		must(t, err)
		right, err := os.Stat(filepath.Join(s.version(b.ID), "tree", name))
		must(t, err)
		if os.SameFile(left, right) != want {
			t.Errorf("unexpected link for %s", name)
		}
	}
	dest := filepath.Join(t.TempDir(), "export")
	report, err := s.Restore(t.Context(), a.ID, "", dest, false)
	must(t, err)
	if report.State != "partial" || len(report.Warnings) != 1 || !strings.Contains(report.Warnings[0], "external") {
		t.Fatal(report)
	}
	if _, err = os.Lstat(filepath.Join(dest, "external")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unsafe link was restored")
	}
	restored, err := os.ReadFile(filepath.Join(dest, "internal"))
	must(t, err)
	if string(restored) != "AAAA" {
		t.Fatal("wrong historical data")
	}
	gone, err := os.Stat(filepath.Join(dest, "gone"))
	must(t, err)
	if gone.Mode().Perm() != 0444 {
		t.Fatal("read-only mode lost")
	}
	if _, err = s.Restore(t.Context(), b.ID, "", dest, false); err == nil {
		t.Fatal("reused output")
	}
	if _, err = s.Restore(t.Context(), b.ID, "../keep", dest+"2", false); err == nil {
		t.Fatal("accepted traversal")
	}
	report, err = s.Restore(t.Context(), b.ID, "文档/合同", dest+"2", false)
	must(t, err)
	if report.Restored != 1 || report.State != "succeeded" {
		t.Fatal(report)
	}
	content, err := os.ReadFile(filepath.Join(dest+"2", "文档/合同"))
	must(t, err)
	if string(content) != "BBBB" {
		t.Fatal("equal-length change lost")
	}
}

func TestDamagedVersionCannotRestore(t *testing.T) {
	for _, path := range []string{"tree/keep", "commit.json", "manifest.jsonl"} {
		t.Run(path, func(t *testing.T) {
			s, src := setup(t)
			v := save(t, s, src)
			must(t, os.WriteFile(filepath.Join(s.version(v.ID), path), []byte("oops"), 0600))
			dest := filepath.Join(t.TempDir(), "out")
			if _, err := s.Restore(t.Context(), v.ID, "", dest, false); err == nil {
				t.Fatal("accepted damage")
			}
			if _, err := os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("published corrupted output")
			}
			items, err := s.List("")
			must(t, err)
			if items[0].State != "suspect" {
				t.Fatal(items)
			}
		})
	}
}

func TestScrubIsolatesCorruptionAndKeepsOldVersion(t *testing.T) {
	s, src := setup(t)
	first := save(t, s, src)
	must(t, os.WriteFile(filepath.Join(src, "keep"), []byte("new file"), 0600))
	second := save(t, s, src)
	must(t, os.Remove(filepath.Join(s.version(second.ID), "tree", "keep")))
	if err := s.Scrub(t.Context()); err == nil {
		t.Fatal("missed missing file")
	}
	items, err := s.List("documents")
	must(t, err)
	if items[0].State != "suspect" || items[1].State != "ready" {
		t.Fatal(items)
	}
	dest := filepath.Join(t.TempDir(), "export")
	_, err = s.Restore(t.Context(), first.ID, "", dest, false)
	must(t, err)
	data, err := os.ReadFile(filepath.Join(dest, "keep"))
	must(t, err)
	if string(data) != "keep" {
		t.Fatal("old version not recoverable")
	}
}

func TestReconcileBothSidesOfRename(t *testing.T) {
	s, src := setup(t)
	prior := save(t, s, src)
	// Stop the database transaction after the directory has been committed.
	must(t, s.db.Exec("CREATE TRIGGER interrupt BEFORE INSERT ON snapshots BEGIN SELECT RAISE(ABORT,'interrupted'); END"))
	next, err := s.Backup(t.Context(), "documents", Source{Local: src})
	if err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatal(err)
	}
	must(t, s.db.Exec("DROP TRIGGER interrupt"))
	state := s.state
	s.Close()
	reopened, err := Open(state)
	must(t, err)
	defer reopened.Close()
	for range 2 {
		must(t, reopened.Reconcile(t.Context()))
	}
	items, err := reopened.List("")
	must(t, err)
	if len(items) != 2 || items[0].ID != next.ID || items[0].State != "ready" {
		t.Fatal(items)
	}
	// A pre-rename staging directory alone must not be promoted.
	pending := Version{ID: newID(), Job: "documents", Started: time.Now().UTC().Format(time.RFC3339Nano)}
	must(t, reopened.begin(pending, src+"/"))
	must(t, os.Mkdir(filepath.Join(reopened.Pool, "work", pending.ID), 0700))
	must(t, reopened.Reconcile(t.Context()))
	items, err = reopened.List("")
	must(t, err)
	if len(items) != 3 || items[0].State != "failed" {
		t.Fatal(items)
	}
	_, _, err = reopened.Verify(t.Context(), prior.ID)
	must(t, err)
}

func TestRejectWrongPoolConcurrentWriterAndRecursion(t *testing.T) {
	s, src := setup(t)
	if other, err := Open(s.state); err == nil {
		other.Close()
		t.Fatal("concurrent open")
	}
	if _, err := s.Backup(t.Context(), "bad", Source{Local: filepath.Dir(src)}); err == nil {
		t.Fatal("recursive source")
	}
	must(t, os.WriteFile(filepath.Join(s.Pool, "repository.id"), []byte(newID()), 0600))
	if _, err := s.Backup(t.Context(), "bad", Source{Local: src}); err == nil {
		t.Fatal("wrong pool")
	}
}

func TestCancelAndEmptySourceKeepLastVersion(t *testing.T) {
	s, src := setup(t)
	old := save(t, s, src)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.Progress = func(stage string) {
		if stage == "读回校验" {
			cancel()
		}
	}
	if _, err := s.Backup(ctx, "documents", Source{Local: src}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	must(t, os.Remove(filepath.Join(src, "keep")))
	if _, err := s.Backup(t.Context(), "documents", Source{Local: src}); err == nil {
		t.Fatal("empty source")
	}
	dirs, err := os.ReadDir(filepath.Join(s.Pool, "snapshots"))
	must(t, err)
	if len(dirs) != 1 || dirs[0].Name() != old.ID {
		t.Fatal(dirs)
	}
	_, _, err = s.Verify(t.Context(), old.ID)
	must(t, err)
}
