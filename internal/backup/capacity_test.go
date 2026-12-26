package backup

import (
	"errors"
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCapacityThresholds(t *testing.T) {
	for _, test := range []struct {
		blocks, inodes uint64
		status         string
	}{
		{201, 201, "ok"}, {200, 201, "warning"}, {201, 200, "warning"},
		{50, 200, "blocked"}, {51, 51, "warning"}, {1000, 50, "blocked"},
	} {
		v := volume(unix.Statfs_t{Blocks: 1000, Bavail: test.blocks, Bsize: 4096, Files: 1000, Ffree: test.inodes})
		if v.Status != test.status {
			t.Fatal(test, v)
		}
	}
	v := volume(unix.Statfs_t{Blocks: 1000, Bavail: 100, Bsize: 4096})
	c := Capacity{Pool: v, Control: v}
	must(t, c.Check(49*4096, 500))
	if c.Check(50*4096, 0) != ErrBudget {
		t.Fatal(c)
	}
	c.Pool.Inodes = 1000
	c.Pool.FreeInodes = 100
	if c.Check(0, 50) != ErrBudget {
		t.Fatal(c)
	}
	c.Control = volume(unix.Statfs_t{})
	if c.Check(0, 0) != ErrMeasure {
		t.Fatal(c)
	}
	stats := "Number of files: 12 (reg: 11, dir: 1)\nTotal transferred file size: 1536 bytes\n"
	b, n, payload, err := estimate(stats)
	must(t, err)
	if b != 1536+12*4096 || n != 20 || payload != 1536 {
		t.Fatal(b, n)
	}
	for _, bad := range []string{"", stats + stats, strings.Replace(stats, "1536", "18446744073709551615", 1)} {
		if _, _, _, err = estimate(bad); err != ErrMeasure {
			t.Fatal("bad estimate", bad)
		}
	}
}

func TestCapacityGuardsAndRecovery(t *testing.T) {
	s, src := setup(t)
	v := save(t, s, src)
	h, err := HealthCheck(s.state)
	must(t, err)
	if h.Repo != s.Repo || h.WorkDirectories != 0 || !h.Rsync {
		t.Fatal(h)
	}
	free := uint64(200)
	control := uint64(800)
	s.statfs = func(p string, st *unix.Statfs_t) error {
		*st = unix.Statfs_t{Blocks: 1000, Bavail: free, Bsize: 4096, Files: 1000, Ffree: 800}
		if p == s.state {
			st.Ffree = control
		}
		return nil
	}
	must(t, os.WriteFile(filepath.Join(src, "new"), make([]byte, 1<<20), 0600))
	reject := func(want error) {
		t.Helper()
		got, err := s.Backup(t.Context(), "documents", Source{Local: src})
		if !errors.Is(err, want) {
			t.Fatal(want, err)
		}
		if _, err = os.Stat(s.version(got.ID)); !os.IsNotExist(err) {
			t.Fatal("unexpected publication", err)
		}
		_, _, err = s.Verify(t.Context(), v.ID)
		must(t, err)
	}
	control = 50
	reject(ErrCapacity)
	control = 800
	reject(ErrBudget)
	free = 800
	s.Progress = func(msg string) {
		if msg == "发布" {
			free = 50
		}
	}
	reject(ErrCapacity)
	s.Progress = func(string) {}
	s.statfs = nil
	save(t, s, src)
	rows, err := s.db.Query("SELECT count(*) FROM alarms WHERE job='documents' AND kind='backup'")
	must(t, err)
	if rows[0][0] != "0" {
		t.Fatal(rows)
	}
	h, err = HealthCheck(s.state)
	must(t, err)
	if h.WorkDirectories < 1 {
		t.Fatal("failed work not reported")
	}
}
