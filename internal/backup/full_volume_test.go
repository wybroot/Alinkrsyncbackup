package backup

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Only use a private, bounded test mount. Never fill a developer's TMPDIR.
func emptyVolume(t *testing.T) string {
	t.Helper()
	mount := os.Getenv("ALINK_TEST_TMPFS")
	if mount == "" {
		t.Skip("requires a dedicated 8 MiB tmpfs")
	}
	var st unix.Statfs_t
	must(t, unix.Statfs(mount, &st))
	if st.Type != unix.TMPFS_MAGIC || st.Blocks*uint64(st.Bsize) != 8<<20 || st.Bavail != st.Blocks {
		t.Fatal("expected empty 8 MiB tmpfs")
	}
	dir, e := os.MkdirTemp(mount, "volume-")
	must(t, e)
	t.Cleanup(func() { must(t, os.RemoveAll(dir)) })
	return dir
}

func TestDeliverySpaceAfterSkippingConflicts(t *testing.T) {
	dir := emptyVolume(t)
	s, src := setup(t)
	must(t, os.WriteFile(filepath.Join(src, "large"), make([]byte, 9<<20), 0600))
	v := save(t, s, src)
	must(t, os.Rename(src, src+"-offline"))
	d := Destination{Root: filepath.Join(dir, "out"), Work: filepath.Join(dir, "work"), Replace: []string{"boss"}}
	must(t, os.Mkdir(d.Root, 0700))
	must(t, os.Mkdir(d.Work, 0700))
	large := filepath.Join(d.Root, "large")
	must(t, os.WriteFile(large, []byte("original"), 0600))
	q := Delivery{Target: "local", Version: v.ID, Job: v.Job, Digest: v.Digest, Actor: "boss", Expires: time.Now().Unix() + 600, Operation: "preview"}
	for _, policy := range []string{"replace", "rename", "skip"} {
		q.ID, q.Policy = newID(), policy
		report, err := s.Deliver(t.Context(), d, q, nil)
		if policy != "skip" {
			if err == nil || err.Error() != "目标空间或 inode 不足" {
				t.Fatalf("%s needs space for the large file: %v", policy, err)
			}
			continue
		}
		must(t, err)
		if report.Skipped != 1 || report.Conflicts != 1 || report.Bytes != v.Bytes || uint64(report.Bytes) <= report.Free {
			t.Fatal(report)
		}
		q.Operation, q.Before = "apply", report.Before
		report, err = s.Deliver(t.Context(), d, q, nil)
		must(t, err)
		if report.State != "partial" || report.Written != 1 || report.Skipped != 1 {
			t.Fatal(report)
		}
	}
	for name, want := range map[string]string{"large": "original", "keep": "keep"} {
		got, err := os.ReadFile(filepath.Join(d.Root, name))
		must(t, err)
		if string(got) != want {
			t.Errorf("%s: unexpected restored content", name)
		}
	}
}

func TestFullVolume(t *testing.T) {
	dir := emptyVolume(t)
	home := t.TempDir()
	state, src := filepath.Join(home, "state"), filepath.Join(home, "source")
	must(t, os.Mkdir(src, 0700))
	must(t, os.WriteFile(filepath.Join(src, "keep"), []byte("original"), 0600))
	must(t, Init(state, filepath.Join(dir, "pool")))
	s, e := Open(state)
	must(t, e)
	defer s.Close()
	old := save(t, s, src)
	must(t, os.WriteFile(filepath.Join(src, "more"), make([]byte, 1<<20), 0600))
	filler := filepath.Join(dir, "space")
	fill := func() {
		t.Helper()
		if e := os.WriteFile(filler, make([]byte, 9<<20), 0600); !errors.Is(e, unix.ENOSPC) {
			t.Fatalf("expected ENOSPC, got %v", e)
		}
		if v := s.Capacity().Pool; v.Free != 0 || v.Status != "blocked" {
			t.Fatal(v)
		}
	}
	for _, stage := range []string{"preflight", "传输", "发布"} {
		t.Run(stage, func(t *testing.T) {
			if stage == "preflight" {
				fill()
			}
			s.Progress = func(line string) {
				if line == stage {
					fill()
				}
			}
			code := -1
			ctx := ObserveRsync(t.Context(), func(phase string, n int) {
				if phase == "transfer" {
					code = n
				}
			})
			v, err := s.Backup(ctx, "documents", Source{Local: src})
			s.Progress = func(string) {}
			if !errors.Is(err, ErrCapacity) {
				t.Fatal(err)
			}
			wantCode := map[string]int{"preflight": -1, "传输": 11, "发布": 0}[stage]
			if code != wantCode {
				t.Fatalf("exit=%d expected=%d", code, wantCode)
			}
			alarms, e := s.db.Query("SELECT message FROM alarms WHERE job='documents' AND kind='backup'")
			must(t, e)
			if len(alarms) != 1 || alarms[0][0] != ErrCapacity.Error() {
				t.Fatal(alarms)
			}
			t.Logf("stage=%s transfer=%d alarm=%s", stage, code, alarms[0][0])
			if _, e := os.Lstat(s.version(v.ID)); !os.IsNotExist(e) {
				t.Fatal("published a partial backup")
			}
			_, _, e = s.Verify(t.Context(), old.ID)
			must(t, e)
			must(t, os.Remove(filler))
		})
	}
	save(t, s, src)
	rows, e := s.db.Query("SELECT message FROM alarms WHERE job='documents' AND kind='backup'")
	must(t, e)
	if len(rows) != 0 {
		t.Fatal(rows)
	}
	key := filepath.Join(home, "key")
	secret := make([]byte, 32)
	rand.Read(secret)
	must(t, os.WriteFile(key, secret, 0600))
	dest := filepath.Join(dir, "checkpoint")
	fill()
	if e := s.SaveControl(dest, key, ""); !errors.Is(e, unix.ENOSPC) {
		t.Fatalf("expected control ENOSPC, got %v", e)
	}
	if _, e := os.Stat(dest); !os.IsNotExist(e) {
		t.Fatal("incomplete checkpoint published")
	}
	leftovers, e := filepath.Glob(filepath.Join(dir, ".pending-*"))
	must(t, e)
	if len(leftovers) != 0 {
		t.Fatal(leftovers)
	}
	must(t, os.Remove(filler))
	sum, e := s.PublishControl(dest, key, "")
	must(t, e)
	must(t, s.VerifyControl(dest, key, sum))
}

func TestFullVolumeCatalog(t *testing.T) {
	dir := emptyVolume(t)
	home := t.TempDir()
	state, src := filepath.Join(dir, "state"), filepath.Join(home, "source")
	must(t, os.Mkdir(src, 0700))
	must(t, os.WriteFile(filepath.Join(src, "keep"), []byte("original"), 0600))
	must(t, Init(state, filepath.Join(home, "pool")))
	s, e := Open(state)
	must(t, e)
	defer s.Close()
	old := save(t, s, src)
	filler := filepath.Join(dir, "space")
	s.Progress = func(line string) {
		if line != "发布" {
			return
		}
		must(t, s.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"))
		if e := os.WriteFile(filler, make([]byte, 9<<20), 0600); !errors.Is(e, unix.ENOSPC) {
			t.Fatal(e)
		}
	}
	v, err := s.Backup(t.Context(), "documents", Source{Local: src})
	if !errors.Is(err, ErrCapacity) {
		t.Fatal(err)
	}
	t.Logf("catalog full: %v", err)
	before, e := s.List("documents")
	must(t, e)
	if len(before) != 2 || before[0].State != "running" {
		t.Fatal(before)
	}
	if _, e := os.Stat(s.version(v.ID)); !os.IsNotExist(e) {
		t.Fatal("unexpected publication")
	}
	must(t, os.Remove(filler))
	s.Close()
	s, e = Open(state)
	must(t, e)
	defer s.Close()
	for range 2 {
		must(t, s.Reconcile(t.Context()))
	}
	items, e := s.List("documents")
	must(t, e)
	if len(items) != 2 || items[0].State != "failed" || items[1].State != "ready" {
		t.Fatal(items)
	}
	checkAlarm := func(count int) {
		t.Helper()
		rows, e := s.db.Query("SELECT message FROM alarms WHERE job='documents' AND kind='backup'")
		must(t, e)
		if len(rows) != count {
			t.Fatal(rows)
		}
	}
	checkAlarm(1)
	_, _, e = s.Verify(t.Context(), old.ID)
	must(t, e)
	save(t, s, src)
	checkAlarm(0)
	rows, e := s.db.Query("PRAGMA integrity_check")
	must(t, e)
	if len(rows) != 1 || rows[0][0] != "ok" {
		t.Fatal(rows)
	}
}
