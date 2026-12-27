package backup

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// Only use a private, bounded test mount. Never fill a developer's TMPDIR.
func TestFullVolume(t *testing.T) {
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
	defer os.RemoveAll(dir)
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
