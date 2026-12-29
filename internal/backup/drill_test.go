package backup

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDrillSampleAndDamage(t *testing.T) {
	s, dir := setup(t)
	must(t, os.Mkdir(filepath.Join(dir, "目录"), 0700))
	must(t, os.WriteFile(filepath.Join(dir, "目录", "大文件"), []byte("larger"), 0600))
	must(t, os.WriteFile(filepath.Join(dir, "empty"), nil, 0600))
	v := save(t, s, dir)
	must(t, os.RemoveAll(dir))
	_, err := s.Drill(t.Context(), newID(), v.ID, 5, 1, nil)
	if !errors.Is(err, ErrDrillSample) {
		t.Fatal(err)
	}
	id := newID()
	got, err := s.Drill(t.Context(), id, v.ID, 5, 4, nil)
	must(t, err)
	if got.Files != 3 || got.Eligible != 1 || got.Restored != 1 || got.Bytes != 4 || got.Digest != v.Digest || got.Warnings != 0 {
		t.Fatal(got)
	}
	rows, err := s.db.Query("SELECT drill FROM protection WHERE id=?", v.ID)
	must(t, err)
	if rows[0][0] != "0" {
		t.Fatal("partial sample marked as full restore")
	}
	if _, err = os.Stat(filepath.Join(s.Pool, "work", "drill-"+id)); !os.IsNotExist(err) {
		t.Fatal("sample left on disk")
	}
	// A corrupt unsampled file still fails the full manifest verification.
	file := filepath.Join(s.version(v.ID), "tree", "目录", "大文件")
	must(t, os.WriteFile(file, []byte("broken"), 0600))
	_, err = s.Drill(t.Context(), newID(), v.ID, 1, 4, nil)
	if !errors.Is(err, ErrDrillVerify) || strings.Contains(err.Error(), file) {
		t.Fatal(err)
	}
	rows, err = s.db.Query("SELECT status FROM snapshots WHERE id=?", v.ID)
	must(t, err)
	if rows[0][0] != "suspect" {
		t.Fatal(rows)
	}
}

func TestDrillPoolIsolation(t *testing.T) {
	root := t.TempDir()
	path := func(v string) string { return filepath.Join(root, v) }
	must(t, Init(path("state"), path("main")))
	must(t, AddPrimary(path("state"), "cold", path("cold")))
	s, e := Open(path("state"))
	must(t, e)
	defer s.Close()
	must(t, os.Mkdir(path("src"), 0700))
	must(t, os.WriteFile(path("src/a"), []byte("data"), 0600))
	v := save(t, s, path("src"))
	b, e := s.BackupOptions(t.Context(), "documents", Source{Local: path("src")}, PlanOptions{Primary: "cold"})
	must(t, e)
	run := newID()
	sample := path("main/work/drill-" + run)
	must(t, os.Rename(path("cold"), path("offline")))
	result, e := s.Drill(t.Context(), run, v.ID, 1, 4096, nil)
	must(t, e)
	if result.Restored != 1 {
		t.Fatal(result)
	}
	if _, e = os.Stat(sample); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("sample left behind", e)
	}
	if _, e = s.Drill(t.Context(), run, b.ID, 1, 4096, nil); !errors.Is(e, ErrDrillVerify) {
		t.Fatal(e)
	}
	must(t, os.Rename(path("offline"), path("cold")))
	_, e = s.Drill(t.Context(), run, b.ID, 1, 4096, func(string) {
		must(t, os.Rename(path("cold"), path("offline")))
	})
	if !errors.Is(e, ErrDrillVerify) {
		t.Fatal("source disappeared after verification", e)
	}
	if _, e = os.Stat(sample); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("sample left behind", e)
	}
	must(t, os.Rename(path("offline"), path("cold")))
	// A replacement directory must be rejected even with a matching marker.
	_, e = s.Drill(t.Context(), run, v.ID, 1, 4096, func(string) {
		must(t, os.Rename(path("main"), path("saved")))
		must(t, os.MkdirAll(path("main/work"), 0700))
		must(t, os.Mkdir(path("main/snapshots"), 0700))
		must(t, os.WriteFile(path("main/repository.id"), []byte(s.Repo), 0600))
	})
	if e == nil {
		t.Fatal("replaced pool accepted")
	}
	if _, e = os.Stat(sample); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("wrote to replaced pool", e)
	}
	must(t, os.Mkdir(sample, 0700))
	if !errors.Is(s.CleanupDrill(run), ErrDrillCleanup) {
		t.Fatal("cleaned replacement pool")
	}
	if _, e = os.Stat(sample); e != nil {
		t.Fatal("removed unrelated sample", e)
	}
}

func TestDrillIndexChangeBeforeSample(t *testing.T) {
	s, src := setup(t)
	v := save(t, s, src)
	run := newID()
	result, err := s.Drill(t.Context(), run, v.ID, 1, 4096, func(string) {
		must(t, s.db.Exec("UPDATE snapshots SET entries=entries+1 WHERE id=?", v.ID))
	})
	if !errors.Is(err, ErrDrillVerify) || result.Selected != 1 || result.Restored != 0 {
		t.Fatal("sample proceeded after the version changed", result.Restored, err)
	}
	if _, err := os.Stat(filepath.Join(s.Pool, "work", "drill-"+run)); !os.IsNotExist(err) {
		t.Fatal("unexpected drill directory", err)
	}
}

func TestPrimaryDrillCommitAfterSample(t *testing.T) {
	s, src := setup(t)
	v := save(t, s, src)
	result, err := s.Drill(t.Context(), newID(), v.ID, 1, 4096, nil)
	must(t, err)
	check := func(report DrillResult, want bool) {
		t.Helper()
		current, err := s.PrimaryDrillCurrent(s.db, v.Job, v.ID, report)
		must(t, err)
		if current != want {
			t.Fatalf("current=%v, want %v", current, want)
		}
	}
	check(result, true)
	raw, err := json.Marshal(result)
	must(t, err)
	var decoded DrillResult
	must(t, json.Unmarshal(raw, &decoded))
	check(decoded, false)
	must(t, s.db.Transaction(func() error {
		must(t, s.db.Exec("UPDATE protection SET data_time='2001-01-01T00:00:00Z' WHERE id=?", v.ID))
		check(result, false)
		must(t, s.db.Exec("UPDATE protection SET data_time=? WHERE id=?", v.Started, v.ID))
		check(result, true)
		must(t, s.db.Exec("UPDATE snapshots SET status='suspect' WHERE id=?", v.ID))
		check(result, false)
		return nil
	}))
}
