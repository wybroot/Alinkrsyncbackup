package backup

import (
	"context"
	"errors"
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
	"testing"
)

func TestArchiveReviewTree(t *testing.T) {
	root := t.TempDir()
	path := func(name string) string { return filepath.Join(root, name) }
	must(t, os.Mkdir(path("目录"), 0700))
	for _, name := range []string{"目录/文件", "缺失", "长度", "权限"} {
		must(t, os.WriteFile(path(name), []byte("ok"), 0600))
	}
	must(t, os.Symlink("权限", path("链接")))
	entries, err := scan(t.Context(), root, false)
	must(t, err)
	dir, err := os.Open(root)
	must(t, err)
	defer dir.Close()
	fd := int(dir.Fd())
	result, err := reviewTree(t.Context(), fd, entries, nil, nil)
	must(t, err)
	if result.Matched != len(entries) || result.Differences != 0 {
		t.Fatal(result)
	}
	must(t, os.Remove(path("缺失")))
	must(t, os.Chmod(path("权限"), 0644))
	must(t, os.Truncate(path("长度"), 1))
	must(t, os.Rename(path("目录"), path("原目录")))
	must(t, os.Symlink("原目录", path("目录")))
	must(t, os.Remove(path("链接")))
	must(t, os.Symlink("../other", path("链接")))
	must(t, unix.Mkfifo(path("管道"), 0600))
	result, err = reviewTree(t.Context(), fd, entries, nil, nil)
	must(t, err)
	for _, kind := range []string{"missing", "mode", "size", "type", "extra", "link"} {
		if result.Counts[kind] == 0 {
			t.Fatal(result)
		}
	}
	if result.Counts["missing"] != 2 || result.Extra != 2 {
		t.Fatal(result)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = reviewTree(ctx, fd, entries, nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestArchiveDestinationReplaced(t *testing.T) {
	s, src := setup(t)
	v := save(t, s, src)
	target := Target{Driver: "local", Root: t.TempDir()}
	probe, err := target.Probe(t.Context(), true, s.Pool)
	must(t, err)
	target.ID = probe.ID
	point := ReplicaPoint{Target: target, Job: v.Job, CopyPoint: v.copyPoint()}
	_, err = s.Replicate(t.Context(), target, v.ID, nil)
	must(t, err)
	must(t, os.Rename(src, src+"-offline"))
	base := t.TempDir()
	d := Destination{Root: filepath.Join(base, "out"), Work: filepath.Join(base, "work"), Isolated: true}
	must(t, os.Mkdir(d.Root, 0700))
	must(t, os.Mkdir(d.Work, 0700))
	moved := filepath.Join(base, "moved")
	replace := func() {
		must(t, os.Rename(d.Root, moved))
		must(t, os.Mkdir(d.Root, 0700))
	}
	reset := func() {
		must(t, os.Rename(d.Root, filepath.Join(base, newID())))
		must(t, os.Rename(moved, d.Root))
	}
	rejected := newID()
	_, err = s.RestoreReplica(t.Context(), point, d, rejected, nil, nil, func() error {
		replace()
		return nil
	})
	if !errors.Is(err, ErrArchiveDestination) {
		t.Errorf("destination change during restore: %v", err)
	}
	for _, dir := range []string{d.Root, moved, d.Work} {
		items, e := os.ReadDir(dir)
		must(t, e)
		if len(items) != 0 {
			t.Errorf("unexpected entries in %s", filepath.Base(dir))
		}
	}
	reset()
	run := newID()
	_, err = s.RestoreReplica(t.Context(), point, d, run, nil, nil, func() error { return nil })
	must(t, err)
	_, err = s.ReviewRestore(t.Context(), point, d, run, nil, func(n, total int) {
		if n == 0 {
			replace()
		}
	}, nil)
	if !errors.Is(err, ErrArchiveDestination) {
		t.Errorf("destination change during review: %v", err)
	}
	reset()
	report, err := s.ReviewRestore(t.Context(), point, d, run, nil, func(n, total int) {
		if n == 0 {
			must(t, os.Mkdir(filepath.Join(d.Root, "sibling"), 0700))
		}
	}, nil)
	must(t, err)
	if report.VerifiedFiles != 1 || report.Differences != 0 {
		t.Fatal(report)
	}
}
