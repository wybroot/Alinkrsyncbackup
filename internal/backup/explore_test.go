package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func sealBrowseVersion(t *testing.T, s *Store, dir string, v Version, entries []Entry) Version {
	t.Helper()
	v.Started = time.Now().UTC().Format(time.RFC3339Nano)
	must(t, s.begin(v, "synthetic"))
	v, err := s.seal(dir, v, entries)
	must(t, err)
	must(t, s.finish(v))
	return v
}

func TestExplorePagesAndSignedBase(t *testing.T) {
	s, _ := setup(t)
	version := func(prefix string) Delivery {
		v := Version{ID: newID(), Job: "docs", Repo: s.Repo}
		dir := s.version(v.ID)
		must(t, os.Mkdir(dir, 0700))
		entries := []Entry{{Path: []byte("folder"), Mode: 0040755}}
		for i := 0; i < 105; i++ {
			entries = append(entries, Entry{Path: []byte(fmt.Sprintf("folder/%s-%03d", prefix, i)), Mode: 0100644, SHA256: digest(nil)})
		}
		v = sealBrowseVersion(t, s, dir, v, entries)
		return Delivery{Version: v.ID, Job: v.Job, Digest: v.Digest}
	}
	base, current := version("a"), version("b")
	first, err := s.Explore(t.Context(), current, nil, "folder", 0)
	must(t, err)
	last, err := s.Explore(t.Context(), current, nil, "folder", first.Next)
	must(t, err)
	if len(first.Items) != 100 || len(last.Items) != 5 || last.Next != 0 || last.Items[0].Path != "folder/b-100" {
		t.Fatal(first.Next, last)
	}
	if first.Items[0].SHA256 != digest(nil) || last.Items[4].SHA256 != digest(nil) {
		t.Fatal("missing download checksum in directory listing")
	}
	lookup := current
	lookup.Path = "folder/b-104"
	exact, err := s.Lookup(t.Context(), lookup)
	must(t, err)
	if len(exact.Items) != 1 || exact.Items[0].Path != lookup.Path || exact.Items[0].SHA256 != digest(nil) {
		t.Fatal(exact)
	}
	for _, bad := range []string{"folder/b-10", "../folder", "folder/b-105", ""} {
		lookup.Path = bad
		if _, err = s.Lookup(t.Context(), lookup); err == nil {
			t.Fatal(bad)
		}
	}
	for n, offset := range []int{0, 100, 200} {
		page, err := s.Explore(t.Context(), current, &base, "", offset)
		must(t, err)
		if n == 0 && page.Items[0].Change != "deleted" || n == 1 && page.Items[5].Change != "added" || n == 2 && (len(page.Items) != 10 || page.Next != 0) {
			t.Fatal(page)
		}
		for _, item := range page.Items {
			if item.Change == "deleted" && item.SHA256 != "" || item.Change == "added" && item.SHA256 != digest(nil) {
				t.Fatal(item)
			}
		}
	}
	for _, offset := range []int{0, 100, 105} {
		page, err := s.ExploreFiltered(t.Context(), current, &base, "", "added", offset)
		must(t, err)
		if len(page.Items) != min(100, 105-offset) || page.Counts["deleted"] != 105 || page.Counts["added"] != 105 || (offset == 0) != (page.Next == 100) {
			t.Fatal(offset, page.Counts, len(page.Items), page.Next)
		}
		for i, item := range page.Items {
			if item.Change != "added" || item.Path != fmt.Sprintf("folder/b-%03d", offset+i) {
				t.Fatal(item)
			}
		}
	}
	must(t, os.WriteFile(filepath.Join(s.version(base.Version), "manifest.jsonl"), []byte("bad"), 0600))
	if _, err = s.Explore(t.Context(), current, &base, "", 0); err == nil {
		t.Fatal("stale cached comparison accepted")
	}
}

func TestSelectDirectoryUnion(t *testing.T) {
	var entries []Entry
	for _, p := range []string{"d", "d/a", "d/a/x", "d/a1", "d/b", "e", "e/y"} {
		entries = append(entries, Entry{Path: []byte(p)})
	}
	got, err := selectEntries(entries, "", []string{"e/y", "d/a", "d/a/x"})
	must(t, err)
	if len(got) != 5 || string(got[2].Path) != "d/a/x" || string(got[3].Path) != "e" {
		t.Fatal(got)
	}
	if (Delivery{Paths: make([]string, 101)}).ValidSelection() {
		t.Fatal("oversized selection")
	}
}

func comparisonPage(t *testing.T, current, old indexedManifest, query, dir, filter string, offset int) FilePage {
	t.Helper()
	page, err := filePage(t.Context(), current, old, true, query, dir, filter, offset, primaryFileItem)
	must(t, err)
	return page
}

func TestManifestMergeCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	current := indexedManifest{entries: make([]Entry, 10000)}
	visited := 0
	err := visitEntries(ctx, current, indexedManifest{}, func(Entry, Entry, string) {
		visited++
		cancel()
	})
	if !errors.Is(err, context.Canceled) || visited == 0 || visited > 1024 {
		t.Fatalf("canceled merge visited %d entries, err=%v", visited, err)
	}
}

func TestFileAttributesComparison(t *testing.T) {
	e := Entry{Path: []byte("file"), Mode: 0100644, UID: 1001, GID: 1002, MtimeNS: 1, SHA256: "a"}
	other := e
	other.Mode = 0104750
	other.UID = 1003
	other.GID = 1004
	other.MtimeNS = 2
	other.SHA256 = "b"
	old := indexedManifest{entries: []Entry{e}}
	now := indexedManifest{entries: []Entry{other}}
	item := comparisonPage(t, now, old, "", "", "", 0).Items[0]
	if item.SHA256 != other.SHA256 || fileItem(other, "").SHA256 != "" {
		t.Fatal("expected only the primary download to expose the current checksum")
	}
	if item.Change != "content" || item.Previous == nil || item.Previous.Permissions != "0644" || item.Previous.UID != 1001 || item.Attributes.Permissions != "4750" || item.Attributes.GID != 1004 || item.Previous.ModifiedUTC == item.Attributes.ModifiedUTC {
		t.Fatal(item)
	}
	other.SHA256 = e.SHA256
	now.entries[0] = other
	if got := comparisonPage(t, now, old, "", "", "", 0).Items[0]; got.Change != "metadata" || got.Previous == nil {
		t.Fatal(got)
	}
	if got := comparisonPage(t, old, now, "", "", "", 0).Items[0]; got.Previous.UID != 1003 || got.Attributes.UID != 1001 {
		t.Fatal(got)
	}
}

func TestCachedManifestRejectsNonRegularFiles(t *testing.T) {
	s, src := setup(t)
	v := save(t, s, src)
	q := Delivery{Job: v.Job, Version: v.ID, Digest: v.Digest, Path: "keep"}
	_, err := s.Lookup(t.Context(), q)
	must(t, err)
	path := filepath.Join(s.version(v.ID), "manifest.jsonl")
	saved := path + ".saved"
	must(t, os.Rename(path, saved))
	for _, replace := range []func() error{
		func() error { return os.Symlink(saved, path) },
		func() error { return unix.Mkfifo(path, 0600) },
		func() error { return os.Mkdir(path, 0700) },
		func() error { return os.WriteFile(path, nil, 0600) },
	} {
		must(t, replace())
		if _, err = s.Lookup(t.Context(), q); err == nil {
			t.Fatal("cache bypassed metadata checks")
		}
		must(t, os.Remove(path))
	}
	must(t, os.Rename(saved, path))
	_, err = s.Lookup(t.Context(), q)
	must(t, err)
}

func TestComparisonMoveHints(t *testing.T) {
	file := func(path string) Entry {
		return Entry{Path: []byte(path), Size: 1, Mode: 0100600, SHA256: digest([]byte("x"))}
	}
	old := indexedManifest{entries: []Entry{file("before")}}
	current := indexedManifest{entries: []Entry{file("after")}}
	check := func(want string) {
		t.Helper()
		page := comparisonPage(t, current, old, "before", "", "deleted", 0)
		if len(page.Items) != 1 || page.Items[0].MatchedPath != want || page.Counts["deleted"] != 1 || page.Counts["added"] != 0 {
			t.Fatal(page)
		}
	}
	check("after")
	if page := comparisonPage(t, current, old, "", "", "added", 0); page.Items[0].MatchedPath != "before" {
		t.Fatal(page)
	}
	current.hidden = 1
	check("")
	current.hidden = 0
	current.entries = append(current.entries, file("other"))
	check("")
	current.entries = current.entries[:1]
	old.entries = append(old.entries, file("other"))
	check("")
	old.entries = old.entries[:1]
	current.entries[0].Size = 0
	old.entries[0].Size = 0
	check("")
	current.entries[0] = file("after")
	old.entries[0] = file("before")
	changed := file("after")
	changed.SHA256 = digest([]byte("y"))
	old.entries = []Entry{changed, file("before")}
	check("")
}

func TestManifestCacheLimits(t *testing.T) {
	var cache manifestIndex
	for i := 0; i < 20; i++ {
		cache.remember(indexedManifest{digest: fmt.Sprint(i)})
	}
	if len(cache.recent) != maxCachedManifests || cache.recent[0].digest != "19" || cache.recent[7].digest != "12" {
		t.Fatal("cache count or order")
	}
	large := make([]Entry, 0, maxCachedEntries/2+1)
	cache.remember(indexedManifest{digest: "a", entries: large})
	cache.remember(indexedManifest{digest: "b", entries: large})
	if len(cache.recent) != 2 || cache.recent[1].digest != "a" {
		t.Fatal("eviction of active pair")
	}
	for _, unused := range cache.recent[2:cap(cache.recent)] {
		if unused.digest != "" || unused.entries != nil {
			t.Fatal("evicted entry still referenced")
		}
	}
}

func TestBrowseCancellation(t *testing.T) {
	s, _ := setup(t)
	v := Version{ID: newID(), Job: "docs", Repo: s.Repo}
	dir := s.version(v.ID)
	must(t, os.Mkdir(dir, 0700))
	entries := make([]Entry, 500)
	for i := range entries {
		entries[i] = Entry{Path: []byte(fmt.Sprintf("file-%03d", i)), Mode: unix.S_IFREG | 0600, SHA256: digest(nil)}
	}
	v = sealBrowseVersion(t, s, dir, v, entries)
	path := filepath.Join(dir, "manifest.jsonl")
	st, err := os.Stat(path)
	must(t, err)
	duringRead := func() context.Context {
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		return onFileProgress{ctx, cancel, path, st.Size()}
	}
	q := Delivery{Version: v.ID, Job: v.Job, Digest: v.Digest, Path: "file-499"}
	if _, err := s.browse.load(duringRead(), path, v.Digest); !errors.Is(err, context.Canceled) {
		t.Fatalf("cold decode not canceled: %v", err)
	}
	if _, err := s.browse.load(t.Context(), path, digest(nil)); err == nil {
		t.Fatal("decoded data accepted under a different digest")
	}
	if s.browse.loading != nil || len(s.browse.recent) != 0 {
		t.Fatal("interrupted or invalid decode retained")
	}
	page, err := s.Lookup(t.Context(), q)
	must(t, err)
	if len(page.Items) != 1 || page.Items[0].Path != q.Path {
		t.Fatal(page)
	}
	if got, err := s.Lookup(duringRead(), q); !errors.Is(err, context.Canceled) || len(got.Items) != 0 {
		t.Fatal("warm lookup ignored cancellation during manifest verification", err)
	}
	got, err := s.Browse(t.Context(), q, 0)
	must(t, err)
	if len(got.Names) != 1 || got.Names[0] != q.Path {
		t.Fatal(got)
	}
}

func TestManifestCacheBusy(t *testing.T) {
	cache := manifestIndex{loading: make(chan struct{})}
	cache.remember(indexedManifest{digest: "ready"})
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if got, err := cache.load(ctx, "", "ready"); err != nil || got.digest != "ready" {
		t.Fatal("cache hit blocked by unrelated decode", err)
	}
	if _, err := cache.load(ctx, "", "waiting"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("wait for cold decode ignored request deadline", err)
	}
}

func TestCompareRechecksCurrentVersion(t *testing.T) {
	s, src := setup(t)
	for i := range 250 {
		must(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("doc-%03d", i)), nil, 0600))
	}
	base := save(t, s, src)
	must(t, os.WriteFile(filepath.Join(src, "keep"), []byte("next"), 0600))
	current := save(t, s, src)
	must(t, os.Rename(src, src+".offline"))
	old := Delivery{Version: base.ID, Job: base.Job, Digest: base.Digest}
	q := Delivery{Version: current.ID, Job: current.Job, Digest: current.Digest, Path: "keep"}
	path := filepath.Join(s.version(base.ID), "manifest.jsonl")
	st, err := os.Stat(path)
	must(t, err)
	for _, warm := range []bool{false, true} {
		changed := false
		ctx := onFileProgress{t.Context(), func() {
			if !changed {
				must(t, s.db.Exec("UPDATE snapshots SET status='suspect' WHERE id=?", current.ID))
				changed = true
			}
		}, path, st.Size()}
		got, err := s.Explore(ctx, q, &old, "", 0)
		if !changed {
			t.Fatal("base read was not observed")
		}
		if err == nil || len(got.Items) != 0 || got.Counts != nil {
			t.Errorf("warm=%t: returned comparison after current became suspect: %v %v", warm, got, err)
		}
		_, _, err = s.Verify(t.Context(), current.ID)
		must(t, err)
		got, err = s.Explore(t.Context(), q, &old, "", 0)
		must(t, err)
		if len(got.Items) != 1 || got.Items[0].Change != "content" || got.Items[0].Path != "keep" {
			t.Fatal(got)
		}
	}
	dest := filepath.Join(t.TempDir(), "recovered")
	_, err = s.Restore(t.Context(), base.ID, "keep", dest, false)
	must(t, err)
	data, err := os.ReadFile(filepath.Join(dest, "keep"))
	must(t, err)
	if digest(data) != digest([]byte("keep")) {
		t.Fatal("wrong bytes from base version")
	}
}
