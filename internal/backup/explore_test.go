package backup

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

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
		v, e := s.seal(dir, v, entries)
		must(t, e)
		return Delivery{Version: v.ID, Job: v.Job, Digest: v.Digest}
	}
	base, current := version("a"), version("b")
	first, err := s.Explore(current, nil, "folder", 0)
	must(t, err)
	last, err := s.Explore(current, nil, "folder", first.Next)
	must(t, err)
	if len(first.Items) != 100 || len(last.Items) != 5 || last.Next != 0 || last.Items[0].Path != "folder/b-100" {
		t.Fatal(first.Next, last)
	}
	for n, offset := range []int{0, 100, 200} {
		page, err := s.Explore(current, &base, "", offset)
		must(t, err)
		if n == 0 && page.Items[0].Change != "deleted" || n == 1 && page.Items[5].Change != "added" || n == 2 && (len(page.Items) != 10 || page.Next != 0) {
			t.Fatal(page)
		}
	}
	must(t, os.WriteFile(filepath.Join(s.version(base.Version), "manifest.jsonl"), []byte("bad"), 0600))
	if _, err = s.Explore(current, &base, "", 0); err == nil {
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
