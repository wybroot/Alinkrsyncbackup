package backup

import (
	"context"
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSampleWriterBounded(t *testing.T) {
	var out RuleSample
	w := sampleWriter{sample: &out}
	for _, text := range []string{"ENTRY:./\nENTRY:" + strings.Repeat("z", 17000), "\nENT", "RY:合同\n[sender] hiding file skip.tmp because of pattern *.tmp\n"} {
		n, e := w.Write([]byte(text))
		must(t, e)
		if n != len(text) || len(w.pending) > 16384 {
			t.Fatal("buffer bound")
		}
	}
	if !out.Truncated || len(out.Included) != 1 || out.Included[0] != "合同" || len(out.Excluded) != 1 || out.Excluded[0] != "skip.tmp" {
		t.Fatal(out)
	}
}

func TestLargeExclusionSample(t *testing.T) {
	s, src := setup(t)
	count := 160
	if os.Getenv("ALINK_MEASURE_BROWSE") == "1" {
		count = 10000
	}
	for i := 0; i < count; i++ {
		must(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("a-%06d.tmp", i)), []byte("temp"), 0600))
	}
	opts := PlanOptions{Exclude: []string{"*.tmp"}}
	start := time.Now()
	sample, err := s.SampleRules(t.Context(), Source{Local: src}, opts)
	must(t, err)
	if len(sample.Excluded) != 10 || len(sample.Included) != 1 || sample.Included[0] != "keep" || !sample.Truncated {
		t.Fatal(sample)
	}
	preview := time.Since(start)
	start = time.Now()
	v, err := s.BackupOptions(t.Context(), "docs", Source{Local: src}, opts)
	must(t, err)
	if v.Entries != 1 || v.Bytes != 4 {
		t.Fatal(v)
	}
	t.Logf("excluded=%d preview=%s backup=%s", count, preview, time.Since(start))
}

func TestPlanDeadline(t *testing.T) {
	s, dir := setup(t)
	src := Source{Local: dir}
	v := save(t, s, dir)
	must(t, os.WriteFile(filepath.Join(dir, "new"), make([]byte, 1<<20), 0600))
	ctx, cancel := context.WithTimeout(t.Context(), 1200*time.Millisecond)
	defer cancel()
	started := false
	s.Progress = func(msg string) {
		if msg == "传输" {
			started = true
		}
	}
	start := time.Now()
	failed, err := s.BackupOptions(ctx, "documents", src, PlanOptions{RsyncKiB: 64, BackupHours: 1})
	if !started || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(started, err)
	}
	t.Logf("1 MiB at 64 KiB/s canceled after %s", time.Since(start))
	if _, err = os.Stat(s.version(failed.ID)); !os.IsNotExist(err) {
		t.Fatal("timed-out version published")
	}
	_, _, err = s.Verify(t.Context(), v.ID)
	must(t, err)
	start = time.Now()
	next, err := s.BackupOptions(t.Context(), "documents", src, PlanOptions{RsyncKiB: 512})
	must(t, err)
	elapsed := time.Since(start)
	if next.Entries != 2 || elapsed < 1500*time.Millisecond {
		t.Fatal("rate limit missing", elapsed)
	}
	t.Logf("1 MiB at 512 KiB/s backup and verify %s", elapsed)
}

func TestRsyncExitObservation(t *testing.T) {
	var stages []string
	ctx := ObserveRsync(t.Context(), func(stage string, code int) {
		stages = append(stages, fmt.Sprintf("%s/%d", stage, code))
	})
	dest := t.TempDir()
	src := t.TempDir()
	must(t, runRsync(ctx, []string{"--dry-run", "-r", "--", src + "/", dest}, nil))
	err := runRsync(ctx, []string{"-r", "--", filepath.Join(src, "missing"), dest}, nil)
	if err == nil || strings.Join(stages, ",") != "estimate/0,transfer/23" {
		t.Fatal(stages, err)
	}
	canceled, stop := context.WithCancel(ctx)
	stop()
	if runRsync(canceled, []string{"--version"}, nil) == nil || len(stages) != 2 {
		t.Fatal("invented exit code")
	}
}

func TestLocalSenderMetadata(t *testing.T) {
	s, dir := setup(t)
	name := "文档 ' $HOME ; &"
	folder := filepath.Join(dir, name)
	must(t, os.Mkdir(folder, 0700))
	file := filepath.Join(folder, "合同")
	must(t, os.WriteFile(file, []byte("original"), 0640))
	// A user-supplied rsync xattr must not replace native ownership or mode.
	must(t, unix.Setxattr(file, "user.rsync.%stat", []byte("100777 0,0 54123:54321"), 0))
	src := Source{Local: folder}
	must(t, s.Probe(t.Context(), src))
	v, err := s.Backup(t.Context(), "local", src)
	must(t, err)
	_, entries, err := s.Verify(t.Context(), v.ID)
	must(t, err)
	if len(entries) != 1 || entries[0].Mode&0777 != 0640 || entries[0].UID != uint32(os.Getuid()) || entries[0].GID != uint32(os.Getgid()) {
		t.Fatal(entries)
	}
}
