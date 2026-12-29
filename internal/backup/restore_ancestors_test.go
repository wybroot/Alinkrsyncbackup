package backup

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRestoreSelectedAncestors(t *testing.T) {
	s, src := setup(t)
	dir := filepath.Join(src, "文档", "合同")
	must(t, os.MkdirAll(dir, 0700))
	must(t, os.WriteFile(filepath.Join(dir, "正文"), []byte("original"), 0640))
	must(t, os.WriteFile(filepath.Join(dir, "同级"), []byte("omit"), 0600))
	must(t, os.WriteFile(filepath.Join(src, "文档", "不选"), []byte("omit"), 0600))
	must(t, os.Symlink("../不选", filepath.Join(dir, "跳过")))
	stamp := time.Unix(1700000000, 123456789)
	for path, mode := range map[string]os.FileMode{"文档": 0751, "文档/合同": 0710} {
		p := filepath.Join(src, path)
		must(t, os.Chmod(p, mode))
		must(t, os.Chtimes(p, stamp, stamp))
	}
	v := save(t, s, src)
	must(t, os.Rename(src, src+".offline"))
	for _, selection := range []string{"文档/合同/正文", "文档/合同", "文档/合同/跳过", "文档/合同/未知"} {
		t.Run(filepath.Base(selection), func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "out")
			r, err := s.Restore(t.Context(), v.ID, selection, dest, false)
			if selection == "文档/合同/跳过" || selection == "文档/合同/未知" {
				if err == nil || r.Restored != 0 {
					t.Fatal("published an empty selection")
				}
				if _, err = os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
					t.Error("unexpected output", err)
				}
				return
			}
			must(t, err)
			excluded := []string{"keep", "文档/不选", "文档/合同/跳过"}
			if selection == "文档/合同/正文" {
				excluded = append(excluded, "文档/合同/同级")
				if r.Restored != 1 || r.State != "succeeded" {
					t.Fatal(r)
				}
			} else if r.Restored != 3 || r.State != "partial" || len(r.Warnings) != 1 {
				t.Fatal(r)
			}
			for _, name := range excluded {
				if _, err = os.Lstat(filepath.Join(dest, name)); !errors.Is(err, os.ErrNotExist) {
					t.Error("restored unselected path", name)
				}
			}
			for _, name := range []string{"文档", "文档/合同", "文档/合同/正文"} {
				orig, err := os.Stat(filepath.Join(src+".offline", name))
				must(t, err)
				got, err := os.Stat(filepath.Join(dest, name))
				must(t, err)
				if orig.Mode() != got.Mode() || !orig.ModTime().Equal(got.ModTime()) {
					t.Errorf("%s: mode %o, mtime %d; want %o, %d", name, got.Mode().Perm(), got.ModTime().UnixNano(), orig.Mode().Perm(), orig.ModTime().UnixNano())
				}
			}
			data, err := os.ReadFile(filepath.Join(dest, "文档/合同/正文"))
			must(t, err)
			if digest(data) != digest([]byte("original")) {
				t.Error("restored content differs")
			}
		})
	}
}
