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
