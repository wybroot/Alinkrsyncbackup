package backup

import (
	"errors"
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
	"strconv"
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

func TestCapacityFragmentSize(t *testing.T) {
	s, src := setup(t)
	previous := save(t, s, src)
	must(t, os.WriteFile(filepath.Join(src, "new"), make([]byte, 256<<10), 0600))
	st := unix.Statfs_t{Blocks: 1000, Bavail: 300, Bsize: 4096, Frsize: 1024}
	s.statfs = func(path string, out *unix.Statfs_t) error {
		*out = st
		return nil
	}
	// An optimal I/O size of 4 KiB does not give us 4 KiB per free block.
	if v := s.Capacity().Pool; v.Total != 1000<<10 || v.Free != 300<<10 {
		t.Errorf("incorrect block accounting: %+v", v)
	}
	transferred := false
	s.Progress = func(msg string) {
		if msg == "传输" {
			transferred = true
		}
	}
	got, err := s.Backup(t.Context(), "documents", Source{Local: src})
	if !errors.Is(err, ErrBudget) || transferred {
		t.Errorf("expected the estimate to block transfer, transferred=%t err=%v", transferred, err)
	}
	if _, err := os.Stat(s.version(got.ID)); !os.IsNotExist(err) {
		t.Error("unexpected publication")
	}
	_, _, err = s.Verify(t.Context(), previous.ID)
	must(t, err)
	st.Bavail = 800
	save(t, s, src)
	st.Frsize = -1
	if err := s.Capacity().Check(0, 0); err != ErrMeasure {
		t.Errorf("invalid fragment size: %v", err)
	}
	st.Frsize = 8192
	st.Blocks = 1 << 51
	if err := s.Capacity().Check(0, 0); err != ErrMeasure {
		t.Errorf("fragment size overflow: %v", err)
	}
}

func TestRsyncEstimateStream(t *testing.T) {
	s, _ := setup(t)
	const summary = "Number of files: 505 (reg: 502, dir: 2, link: 1)\nTotal transferred file size: 11 bytes\n"
	output := strings.Repeat("item:cf...p.....:1024\n", 500) +
		"item:>f+++++++++:11\nitem:cd..t......:4096\nitem:cL+++++++++:5\nitem:hf         :99\n" + summary
	var stats rsyncEstimate
	for len(output) > 0 {
		n := min(17, len(output))
		_, err := stats.Write([]byte(output[:n]))
		must(t, err)
		output = output[n:]
	}
	payload, err := s.checkEstimate(&stats)
	must(t, err)
	if payload != 11 || stats.copied != 500*1024 || stats.summary.String() != summary {
		t.Fatal("local copies must affect the disk estimate only")
	}
	for _, bad := range []string{
		"item:cf...p.....:invalid\n",
		"item:cf:100\n",
		"item:cf...p.....:18446744073709551615\n",
		"item:cf...p.....:18446744073709551615\nitem:cf..t......:1\n",
		strings.Repeat("x", 4097) + "\n",
	} {
		var broken rsyncEstimate
		_, err := broken.Write([]byte(bad + summary))
		must(t, err)
		if _, err := s.checkEstimate(&broken); !errors.Is(err, ErrMeasure) {
			t.Fatal("invalid estimate accepted", err)
		}
	}
}

func TestCapacityLinkDestMetadata(t *testing.T) {
	s, src := setup(t)
	path := filepath.Join(src, "large")
	must(t, os.WriteFile(path, make([]byte, 512<<10), 0600))
	original := save(t, s, src)
	s.statfs = func(_ string, out *unix.Statfs_t) error {
		*out = unix.Statfs_t{Blocks: 1000, Bavail: 300, Bsize: 1024}
		return nil
	}
	// An unchanged file fits by hard link. A mode-only change needs a
	// separate file even though rsync transfers no content from the source.
	linked := save(t, s, src)
	info := func(v Version) os.FileInfo {
		t.Helper()
		fi, err := os.Stat(filepath.Join(s.version(v.ID), "tree", "large"))
		must(t, err)
		return fi
	}
	if !os.SameFile(info(original), info(linked)) {
		t.Fatal("unchanged file not linked")
	}
	must(t, os.Chmod(path, 0640))
	transferred := false
	s.Progress = func(stage string) {
		if stage == "传输" {
			transferred = true
		}
	}
	_, err := s.Backup(t.Context(), "documents", Source{Local: src})
	if !errors.Is(err, ErrBudget) || transferred {
		t.Errorf("expected local copy to exceed budget, transferred=%t err=%v", transferred, err)
	}
	s.statfs = nil
	newer := save(t, s, src)
	if os.SameFile(info(original), info(newer)) {
		t.Fatal("mode change reused old inode")
	}
	for _, v := range []Version{original, linked, newer} {
		_, _, err = s.Verify(t.Context(), v.ID)
		must(t, err)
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

func TestQuotaDiagnostics(t *testing.T) {
	rsyncFailure := func(err error, line string) error {
		var b limitedError
		_, _ = b.Write([]byte(line))
		return b.rsyncFailure(err)
	}
	exit := errors.New("exit status 23")
	suffix := ": Disk quota exceeded (" + strconv.Itoa(int(unix.EDQUOT)) + ")"
	for _, line := range []string{
		"rsync: [receiver] write failed on private-path" + suffix,
		"rsync: [receiver] mkstemp private-path failed" + suffix,
		"rsync: [generator] recv_generator: mkdir private-path failed" + suffix,
	} {
		err := rsyncFailure(exit, "start\n"+line+"\nother diagnostic")
		if !errors.Is(err, exit) || !errors.Is(err, ErrQuota) || Failure(err) != ErrQuota.Error() || strings.Contains(err.Error(), "private-path") {
			t.Fatal(err)
		}
	}
	for _, line := range []string{
		"rsync: [sender] read failed" + suffix,
		"SSH banner" + suffix,
		"rsync: [receiver] mkstemp \"path" + suffix + "\" failed: Permission denied (13)",
		"rsync: [receiver] write failed: Disk quota exceeded",
		"rsync: [receiver] write failed: No space left on device (28)",
	} {
		if err := rsyncFailure(exit, line); CapacityError(err) != nil || !errors.Is(err, exit) {
			t.Fatal(err)
		}
	}
	err := &os.PathError{Op: "mkdir", Path: "private-path", Err: unix.EDQUOT}
	if Failure(err) != ErrQuota.Error() || CapacityError(err) != ErrQuota {
		t.Fatal(Failure(err))
	}
}
