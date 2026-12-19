package backup

import (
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
