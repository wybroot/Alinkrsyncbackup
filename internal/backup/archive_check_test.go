package backup

import (
	"os"
	"path/filepath"
	"testing"
)

func TestArchiveCheckAcrossParts(t *testing.T) {
	s, src := setup(t)
	target := archiveTarget(t, s)
	f, err := os.Create(filepath.Join(src, "aa"))
	must(t, err)
	must(t, f.Truncate(partSize-3))
	must(t, f.Close())
	must(t, os.WriteFile(filepath.Join(src, "ab"), []byte("across"), 0600))
	must(t, os.WriteFile(filepath.Join(src, "ac"), []byte("next"), 0600))
	v := save(t, s, src)
	_, err = s.Replicate(t.Context(), target, v.ID, nil)
	must(t, err)
	paths := []string{"ac", "ab"}
	check := func(first string) {
		items, e := s.PreviewReplicaCheck(t.Context(), target, v, paths)
		must(t, e)
		completed := 0
		must(t, s.CheckReplicaFiles(t.Context(), target, v, items, func() error { completed++; return nil }))
		if completed != 2 || items[0].Path != "ab" || items[0].State != first || items[1].State != "passed" {
			t.Fatal(items)
		}
	}
	check("passed")
	part, err := filepath.Glob(filepath.Join(target.Root, v.ID+"-*-00000000.bin"))
	must(t, err)
	if len(part) != 1 {
		t.Fatal(part)
	}
	must(t, os.Remove(part[0]))
	check("failed")
}
