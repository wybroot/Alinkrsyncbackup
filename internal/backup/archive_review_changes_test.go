package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReviewLateChanges(t *testing.T) {
	for _, change := range []string{"content", "mode", "nested-extra"} {
		t.Run(change, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "子目录")
			must(t, os.Mkdir(dir, 0700))
			path := filepath.Join(dir, "报告")
			must(t, os.WriteFile(path, []byte("original"), 0600))
			// Adding a child must change the recorded directory time even
			// if creation and review fall within one filesystem clock tick.
			past := time.Unix(1700000000, 0)
			must(t, os.Chtimes(dir, past, past))
			entries, err := scan(t.Context(), root, false)
			must(t, err)
			fd := syncTestDir(t, root, 0)
			modified := false
			_, err = reviewTree(t.Context(), fd, entries, func(done, total int) {
				if done != total || modified {
					return
				}
				modified = true
				switch change {
				case "content":
					info, e := os.Stat(path)
					must(t, e)
					// Preserve size and mtime, but use a different filesystem clock tick.
					time.Sleep(10 * time.Millisecond)
					must(t, os.WriteFile(path, []byte("modified"), 0600))
					must(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
				case "mode":
					must(t, os.Chmod(path, 0640))
				case "nested-extra":
					must(t, os.WriteFile(filepath.Join(dir, "新文件"), nil, 0600))
				}
			}, nil)
			if !modified || !errors.Is(err, ErrReviewChanged) {
				t.Error("accepted stale review after", change)
			}
			r, err := reviewTree(t.Context(), fd, entries, nil, nil)
			must(t, err)
			want := change
			if change == "nested-extra" {
				want = "extra"
			}
			if r.Counts[want] != 1 {
				t.Fatal(r)
			}
		})
	}
}

func TestReviewCanceledAtFlush(t *testing.T) {
	root := t.TempDir()
	must(t, os.WriteFile(filepath.Join(root, "extra"), nil, 0600))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err := reviewTree(ctx, syncTestDir(t, root, 0), []Entry{{Path: []byte("missing")}}, nil, func([]ReviewIssue) error { cancel(); return nil })
	if !errors.Is(err, context.Canceled) {
		t.Errorf("cancellation during final report: %v", err)
	}
}
