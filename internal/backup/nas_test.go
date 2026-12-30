package backup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestNASMountNames(t *testing.T) {
	const info = `102 1 0:1 / /srv/backup\040device rw - cifs //store/team\040data rw`
	ok := func(s string) bool { return matchesMount(s, "/srv/backup device", "//store/team data", "102") }
	if !ok(info) || ok(info+"\n"+info) || ok(strings.Replace(info, "102", "103", 1)) || ok(strings.Replace(info, "cifs", "ext4", 1)) || ok(strings.Replace(info, `team\040`, `team\134040`, 1)) {
		t.Fatal("escaped mount identity or ambiguous mount")
	}
}

// Exercise the actual directory descriptor and statx calls. Substitute only
// the mount table, so the test never needs to mount a network filesystem.
func TestNASChangeDuringIO(t *testing.T) {
	dir := t.TempDir()
	o, e := (Target{Driver: "local", Root: dir}).open(t.Context())
	must(t, e)
	defer o.close()
	f := o.(*fileObjects)
	f.target.Driver = "nas"
	f.target.Mount = "/srv/nas"
	f.target.Share = "nas:/data"
	var st unix.Statx_t
	must(t, unix.Statx(int(f.dir.Fd()), "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID, &st))
	if st.Mask&unix.STATX_MNT_ID == 0 {
		t.Skip("mount IDs unavailable")
	}
	table := func(id uint64) []byte { return []byte(fmt.Sprintf("%d 1 0:1 / /srv/nas rw - nfs4 nas:/data rw", id)) }
	calls, flip := 0, 0
	f.mountInfo = func() ([]byte, error) {
		calls++
		if flip > 0 && calls >= flip {
			return table(st.Mnt_id + 1), nil
		}
		return table(st.Mnt_id), nil
	}
	must(t, f.put("probe-original", []byte("ok")))
	calls, flip = 0, 2
	if b, e := f.get("probe-original", 32); e == nil || len(b) > 0 {
		t.Fatal("stale read returned", b, e)
	}
	if e = f.dropProbe("probe-original"); e == nil {
		t.Fatal("removed probe after remount")
	}
	if _, e = os.Stat(filepath.Join(dir, "probe-original")); e != nil {
		t.Fatal(e)
	}
	calls, flip = 0, 2
	if e = f.put("unpublished", []byte("data")); e == nil {
		t.Fatal("published after remount")
	}
	files, e := os.ReadDir(dir)
	must(t, e)
	if len(files) != 1 || files[0].Name() != "probe-original" {
		t.Fatal("unexpected objects", files)
	}
	calls, flip = 0, 2
	if _, e = f.get("missing", 32); e == nil || os.IsNotExist(e) {
		t.Fatal("remount treated as missing object")
	}
	calls, flip = 0, 2
	if _, e = commitIDs(f); e == nil {
		t.Fatal("incomplete inventory")
	}
	calls, flip = 0, 3
	if e = f.put("pending-verification", []byte("data")); e == nil {
		t.Fatal("reported success after remount at sync")
	}
	calls, flip = 0, 0
	b, e := f.get("pending-verification", 32)
	must(t, e)
	if string(b) != "data" {
		t.Fatal("published object must remain available for verification")
	}
}

func TestNASLinkPublication(t *testing.T) {
	dir := t.TempDir()
	root, err := os.Open(dir)
	must(t, err)
	defer root.Close()
	fd := int(root.Fd())
	for _, data := range []string{"original", "replacement"} {
		tmp := filepath.Join(dir, ".tmp")
		must(t, os.WriteFile(tmp, []byte(data), 0600))
		e := linkObject(fd, ".tmp", "archive.bin")
		if data == "original" {
			must(t, e)
		} else if !errors.Is(e, os.ErrExist) {
			t.Fatal(e)
		}
		must(t, os.Remove(tmp))
		b, e := os.ReadFile(filepath.Join(dir, "archive.bin"))
		must(t, e)
		if string(b) != "original" {
			t.Fatal(string(b))
		}
	}
}

// Simulate an NFS lookup that returned an archive before the directory
// stopped listing one of its objects. A stale read alone cannot authorize removal.
func TestNASRemovalListing(t *testing.T) {
	s, src := setup(t)
	target := archiveTarget(t, s)
	v := save(t, s, src)
	_, err := s.Replicate(t.Context(), target, v.ID, nil)
	must(t, err)
	// Exercise more than one batch, including an unrelated probe-like name.
	for i := range 520 {
		must(t, os.WriteFile(filepath.Join(target.Root, fmt.Sprintf("probe-%d", i)), nil, 0600))
	}
	check := func(hide string) {
		t.Helper()
		f, err := target.cleanupFiles(t.Context())
		must(t, err)
		defer f.close()
		required := map[string]bool{marker: true}
		r, parts, err := verifyRemovalPoint(t.Context(), f, target, s.Config, v.Job, v.copyPoint(), required)
		must(t, err)
		if len(parts) != 1 || len(required) != 4 {
			t.Fatal(required)
		}
		name := map[string]string{"marker": marker, "commit": r.key(), "index": r.index(), "part": r.part(0, parts[0].Tag)}[hide]
		if name != "" {
			file := filepath.Join(target.Root, name)
			must(t, os.Rename(file, file+".hidden"))
			defer func() { must(t, os.Rename(file+".hidden", file)) }()
		}
		err = f.checkRemovalListing(required)
		if name == "" && err != nil || name != "" && (!errors.Is(err, ErrRemovalListing) || !required[name]) {
			t.Fatal(hide, err, required)
		}
	}
	for _, name := range []string{"marker", "commit", "index", "part", ""} {
		check(name)
	}
	probes, err := filepath.Glob(filepath.Join(target.Root, "probe-*"))
	must(t, err)
	if len(probes) != 520 {
		t.Fatal("unexpected change to unrelated objects or leftover probe", len(probes))
	}
}

func TestNASRemovalListingRequiresFreshProbe(t *testing.T) {
	target := Target{Driver: "local", Root: t.TempDir()}
	o, err := target.open(t.Context())
	must(t, err)
	defer o.close()
	f := o.(*fileObjects)
	// Consume the directory before the new probe is created, like a server
	// replaying a listing from before this request.
	must(t, f.walkNames(func(string) {}))
	if err = f.checkRemovalListing(map[string]bool{}); !errors.Is(err, ErrRemovalListing) {
		t.Fatal("accepted a stale directory stream", err)
	}
	files, err := os.ReadDir(target.Root)
	must(t, err)
	if len(files) != 0 {
		t.Fatal(files)
	}
}

// Keep both receipts readable while a retained part disappears during
// journaling. Only the second directory listing can detect this change.
func TestNASRemovalAfterJournal(t *testing.T) {
	s, src := setup(t)
	target := archiveTarget(t, s)
	saveCopy := func() Version {
		t.Helper()
		v := save(t, s, src)
		_, err := s.Replicate(t.Context(), target, v.ID, nil)
		must(t, err)
		return v
	}
	old := saveCopy()
	must(t, os.WriteFile(filepath.Join(src, "later"), []byte("later"), 0600))
	keep := saveCopy()
	parts, err := filepath.Glob(filepath.Join(target.Root, keep.ID+"*.bin"))
	must(t, err)
	if len(parts) != 1 {
		t.Fatal(parts)
	}
	remove := func(journal func(string) error) error {
		t.Helper()
		f, err := target.cleanupFiles(t.Context())
		must(t, err)
		defer f.close()
		var st unix.Statx_t
		must(t, unix.Statx(int(f.dir.Fd()), "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID, &st))
		if st.Mask&unix.STATX_MNT_ID == 0 {
			t.Skip("mount IDs unavailable")
		}
		f.target.Driver, f.target.Mount, f.target.Share = "nas", "/srv/nas", "//store/data"
		f.mountInfo = func() ([]byte, error) {
			return []byte(fmt.Sprintf("%d 1 0:1 / /srv/nas rw - cifs //store/data rw", st.Mnt_id)), nil
		}
		_, err = f.prepareRemoval(s.Config, old.Job, old.copyPoint(), keep.copyPoint(), journal)
		return err
	}
	hidden := filepath.Join(t.TempDir(), "hidden")
	if err = remove(func(string) error { return os.Rename(parts[0], hidden) }); !errors.Is(err, ErrRemovalListing) {
		t.Fatal("missed missing keeper part", err)
	}
	must(t, os.Rename(hidden, parts[0]))
	// A fresh attempt must verify both versions and remove only the older one.
	must(t, remove(func(string) error { return nil }))
	entries, err := os.ReadDir(target.Root)
	must(t, err)
	for _, entry := range entries {
		if entry.Name() != marker && !strings.HasPrefix(entry.Name(), keep.ID) {
			t.Fatal("unexpected leftover", entry.Name())
		}
	}
	if len(entries) != 4 {
		t.Fatal(entries)
	}
}
