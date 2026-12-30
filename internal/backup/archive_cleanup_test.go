package backup

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestArchiveCleanupResume(t *testing.T) {
	s, src := setup(t)
	target := archiveTarget(t, s)
	v := save(t, s, src)
	_, e := s.Replicate(t.Context(), target, v.ID, nil)
	must(t, e)
	must(t, os.WriteFile(filepath.Join(src, "keep"), []byte("latest"), 0600))
	latest := save(t, s, src)
	_, e = s.Replicate(t.Context(), target, latest.ID, nil)
	must(t, e)
	other := archiveTarget(t, s)
	// Leave only the independent target and a public trust file available.
	trust := filepath.Join(t.TempDir(), "config.json")
	public := Config{Repo: s.Repo, Public: s.Public, Pool: s.Pool}
	cfg, e := json.Marshal(public)
	must(t, e)
	must(t, os.WriteFile(trust, cfg, 0600))
	s.Close()
	for _, dir := range []string{s.Pool, src, s.state} {
		must(t, os.Rename(dir, dir+".offline"))
	}
	old := v.copyPoint()
	keep := latest.copyPoint()
	for _, pair := range [][2]CopyPoint{{keep, old}, {keep, keep}, {old, {keep.ID, keep.Digest, old.DataTime, keep.Bytes}}} {
		if _, err := target.PrepareRemoval(t.Context(), public, v.Job, pair[0], pair[1]); !errors.Is(err, ErrRemovalTime) {
			t.Fatal("unsafe retention order", err)
		}
	}
	for i := range 2 {
		pair := [2]CopyPoint{old, keep}
		pair[i].Bytes++
		if manifest, err := target.PrepareRemoval(t.Context(), public, v.Job, pair[0], pair[1]); err == nil || manifest != "" {
			t.Fatal("cleanup approved with incorrect byte count", i)
		}
	}
	at, e := time.Parse(time.RFC3339Nano, keep.DataTime)
	must(t, e)
	keep.DataTime = at.In(time.FixedZone("UTC+8", 8*3600)).Format(time.RFC3339Nano)
	manifest, e := target.PrepareRemoval(t.Context(), public, v.Job, old, keep)
	must(t, e)
	var m archiveRemoval
	must(t, json.Unmarshal([]byte(manifest), &m))
	resolve := func() (CopyPoint, CopyPoint, error) { return old, keep, nil }
	if other.FinishRemoval(t.Context(), public, v.Job, v.ID, manifest, resolve) == nil {
		t.Fatal("wrong pool accepted")
	}
	for _, driver := range []string{"s3", "sftp", "nas"} {
		remote := target
		remote.Driver = driver
		if remote.FinishRemoval(t.Context(), public, v.Job, v.ID, manifest, resolve) == nil {
			t.Fatal(driver)
		}
	}
	r := receipt{Origin: v.ID, Attempt: m.Attempt}
	file := func(name string) string { return filepath.Join(target.Root, name) }
	sentinel := file(v.ID + "-other.bin")
	must(t, os.WriteFile(sentinel, []byte("keep"), 0600))
	denied := errors.New("keeper not available")
	if err := target.FinishRemoval(t.Context(), public, v.Job, v.ID, manifest, func() (CopyPoint, CopyPoint, error) { return old, keep, denied }); !errors.Is(err, denied) {
		t.Fatal("ignored failed pre-unlink recheck", err)
	}
	calls := 0
	e = target.FinishRemoval(t.Context(), public, v.Job, v.ID, manifest, func() (CopyPoint, CopyPoint, error) {
		calls++
		changed := keep
		if calls == 2 {
			changed.Bytes++
		}
		return old, changed, nil
	})
	if e == nil || calls != 2 {
		t.Fatal("retry did not enforce a stable pair across readback", calls, e)
	}
	// A keeper may disappear while waiting for the final ledger check.
	keeper := file(keep.ID + ".commit")
	calls = 0
	e = target.FinishRemoval(t.Context(), public, v.Job, v.ID, manifest, func() (CopyPoint, CopyPoint, error) {
		calls++
		if calls == 2 {
			must(t, os.Rename(keeper, keeper+".offline"))
		}
		return old, keep, nil
	})
	if e == nil {
		t.Fatal("retry removed the last published version")
	}
	must(t, os.Rename(keeper+".offline", keeper))
	_, e = target.ReadArchive(t.Context(), trust, old.ID, filepath.Join(t.TempDir(), "old"), false)
	must(t, e)
	// A successful but slow readback must not authorize a swapped receipt
	// or a different pool in the same directory.
	for _, name := range []string{r.key(), "alink-archive.id"} {
		original, err := os.ReadFile(file(name))
		must(t, err)
		calls = 0
		err = target.FinishRemoval(t.Context(), public, v.Job, v.ID, manifest, func() (CopyPoint, CopyPoint, error) {
			calls++
			if calls == 2 {
				must(t, os.WriteFile(file(name), []byte("changed"), 0600))
			}
			return old, keep, nil
		})
		if err == nil {
			t.Fatal("accepted replacement", name)
		}
		current, err := os.ReadFile(file(name))
		must(t, err)
		if string(current) != "changed" {
			t.Fatal("modified replacement", name)
		}
		must(t, os.WriteFile(file(name), original, 0600))
	}
	// Simulate a crash after unlinking only the commit, then a changed part.
	unexpected := func() (CopyPoint, CopyPoint, error) {
		t.Fatal("rechecked an unpublished archive")
		return old, keep, denied
	}
	must(t, os.Remove(file(r.key())))
	part := file(r.part(0, m.Parts[0].Tag))
	original, e := os.ReadFile(part)
	must(t, e)
	must(t, os.WriteFile(part, []byte("different"), 0600))
	if target.FinishRemoval(t.Context(), public, v.Job, v.ID, manifest, unexpected) == nil {
		t.Fatal("removed changed part")
	}
	must(t, os.WriteFile(part, original, 0600))
	must(t, target.FinishRemoval(t.Context(), public, v.Job, v.ID, manifest, unexpected))
	must(t, target.FinishRemoval(t.Context(), public, v.Job, v.ID, manifest, unexpected))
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
	dest := filepath.Join(t.TempDir(), "recovered")
	_, e = target.ReadArchive(t.Context(), trust, latest.ID, dest, false)
	must(t, e)
	got, e := os.ReadFile(filepath.Join(dest, "keep"))
	must(t, e)
	if string(got) != "latest" {
		t.Fatal("newest archive no longer recoverable")
	}
}

func TestArchiveCleanupTargetChangedAfterReadback(t *testing.T) {
	s, src := setup(t)
	target := archiveTarget(t, s)
	old := save(t, s, src)
	_, err := s.Replicate(t.Context(), target, old.ID, nil)
	must(t, err)
	previous := filepath.Join(t.TempDir(), "previous")
	must(t, os.CopyFS(previous, os.DirFS(target.Root)))
	must(t, os.WriteFile(filepath.Join(src, "later"), []byte("later"), 0600))
	keep := save(t, s, src)
	_, err = s.Replicate(t.Context(), target, keep.ID, nil)
	must(t, err)
	trust := filepath.Join(t.TempDir(), "trust.json")
	raw, err := json.Marshal(Config{Repo: s.Repo, Public: s.Public, Pool: s.Pool})
	must(t, err)
	must(t, os.WriteFile(trust, raw, 0600))
	remove := func(journal func(string) error) error {
		return target.RemoveVerified(t.Context(), s.Config, old.Job, old.copyPoint(), keep.copyPoint(), journal)
	}
	denied := errors.New("journal failed")
	if err = remove(func(string) error { return denied }); !errors.Is(err, denied) {
		t.Fatal("ignored failed journal write", err)
	}
	keeper := filepath.Join(target.Root, keep.ID+".commit")
	if err = remove(func(string) error {
		return os.Rename(keeper, keeper+".offline")
	}); err == nil {
		t.Fatal("removed last published version")
	}
	must(t, os.Rename(keeper+".offline", keeper))
	// The same pool ID and candidate receipt appear in an older volume image.
	verified := filepath.Join(t.TempDir(), "verified")
	var manifest string
	err = remove(func(intent string) error {
		manifest = intent
		must(t, os.Rename(target.Root, verified))
		return os.Rename(previous, target.Root)
	})
	if manifest == "" || err == nil {
		t.Fatal("accepted a different directory without the retained version", err)
	}
	if err = target.FinishRemoval(t.Context(), s.Config, old.Job, old.ID, manifest, nil); err == nil {
		t.Fatal("accepted a retry without rechecking both versions")
	}
	_, err = target.ReadArchive(t.Context(), trust, old.ID, filepath.Join(t.TempDir(), "restored"), false)
	must(t, err)
	must(t, os.Rename(target.Root, previous))
	must(t, os.Rename(verified, target.Root))
	for _, id := range []string{old.ID, keep.ID} {
		_, err = target.ReadArchive(t.Context(), trust, id, filepath.Join(t.TempDir(), "restored"), false)
		must(t, err)
	}
}
