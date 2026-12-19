package backup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestArchiveCleanupResume(t *testing.T) {
	s, src := setup(t)
	target := archiveTarget(t, s)
	v := save(t, s, src)
	_, e := s.Replicate(t.Context(), target, v.ID, nil)
	must(t, e)
	manifest, e := target.PrepareRemoval(t.Context(), s.Config, v.ID, v.Job, v.Digest)
	must(t, e)
	var m archiveRemoval
	must(t, json.Unmarshal([]byte(manifest), &m))
	other := archiveTarget(t, s)
	if other.FinishRemoval(t.Context(), v.ID, manifest) == nil {
		t.Fatal("wrong pool accepted")
	}
	for _, driver := range []string{"s3", "sftp", "nas"} {
		remote := target
		remote.Driver = driver
		if remote.FinishRemoval(t.Context(), v.ID, manifest) == nil {
			t.Fatal(driver)
		}
	}
	r := receipt{Origin: v.ID, Attempt: m.Attempt}
	file := func(name string) string { return filepath.Join(target.Root, name) }
	sentinel := file(v.ID + "-other.bin")
	must(t, os.WriteFile(sentinel, []byte("keep"), 0600))
	// Simulate a crash after unlinking only the commit, then a changed part.
	must(t, os.Remove(file(r.key())))
	part := file(r.part(0, m.Parts[0].Tag))
	original, e := os.ReadFile(part)
	must(t, e)
	must(t, os.WriteFile(part, []byte("different"), 0600))
	if target.FinishRemoval(t.Context(), v.ID, manifest) == nil {
		t.Fatal("removed changed part")
	}
	must(t, os.WriteFile(part, original, 0600))
	must(t, target.FinishRemoval(t.Context(), v.ID, manifest))
	must(t, target.FinishRemoval(t.Context(), v.ID, manifest))
	for _, path := range []string{part, file(r.key()), file(r.index())} {
		if _, e = os.Stat(path); !os.IsNotExist(e) {
			t.Fatal(path, e)
		}
	}
	data, e := os.ReadFile(sentinel)
	must(t, e)
	if string(data) != "keep" {
		t.Fatal("unrelated file changed")
	}
}
