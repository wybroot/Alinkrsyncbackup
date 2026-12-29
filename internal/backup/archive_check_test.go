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
	point := ReplicaPoint{Target: target, Job: v.Job, CopyPoint: v.copyPoint()}
	_, err = s.Replicate(t.Context(), target, v.ID, nil)
	must(t, err)
	paths := []string{"ac", "ab"}
	check := func(first string) {
		plan, e := s.PreviewReplicaCheck(t.Context(), point, paths, false)
		must(t, e)
		items := plan.Items
		if plan.Parts != 2 || plan.ReadBytes != v.Bytes || plan.Bytes != 10 {
			t.Fatal(plan)
		}
		var read int64
		completed := 0
		must(t, s.CheckReplicaFiles(t.Context(), point, items, func() error { completed++; return nil }, func(size int64) error {
			if completed == 0 && read == 0 && size != partSize {
				t.Fatal(size)
			}
			read += size
			return nil
		}))
		want := plan.ReadBytes
		if first == "failed" {
			want -= partSize
		}
		if read != want {
			t.Fatal(read, want)
		}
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
