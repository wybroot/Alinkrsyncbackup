package backup

import (
	"fmt"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

func TestArchiveCheckExpand(t *testing.T) {
	dir := func(p string) Entry { return Entry{Path: []byte(p), Mode: unix.S_IFDIR} }
	file := func(p string) Entry { return Entry{Path: []byte(p), Mode: unix.S_IFREG} }
	entries := []Entry{dir("a"), file("a-old"), file("a/b"), dir("a/c"), file("a/c/d"), {Path: []byte("a/link"), Mode: unix.S_IFLNK}, file("aa"), dir("empty")}
	var plan ArchiveCheckPlan
	paths, err := expandCheckPaths(entries, []string{"a/c", "a", "a/b"}, &plan)
	must(t, err)
	slices.Sort(paths)
	if !slices.Equal(paths, []string{"a/b", "a/c/d"}) || plan.SkippedLinks != 1 || plan.Directories != 2 {
		t.Fatal(plan, paths)
	}
	for _, bad := range [][]string{{"a/link"}, {"a", "a"}, {"a", "missing"}, {"empty"}, {"../a"}} {
		if _, e := expandCheckPaths(entries, bad, &ArchiveCheckPlan{}); e == nil {
			t.Fatal(bad)
		}
	}
	if _, e := expandCheckPaths([]Entry{dir("a"), file("a/\xff")}, []string{"a"}, &ArchiveCheckPlan{}); e != ErrCheckPath {
		t.Fatal(e)
	}
	entries = []Entry{dir("a")}
	for i := 0; i <= 1000; i++ {
		entries = append(entries, file(fmt.Sprintf("a/%04d", i)))
	}
	if _, e := expandCheckPaths(entries, []string{"a"}, &ArchiveCheckPlan{}); e != ErrCheckTooLarge {
		t.Fatal(e)
	}
	paths, err = expandCheckPaths(entries[:1001], []string{"a"}, &ArchiveCheckPlan{})
	must(t, err)
	if len(paths) != 1000 {
		t.Fatal(len(paths))
	}
}

func TestArchiveCheckEstimate(t *testing.T) {
	plan := ArchiveCheckPlan{Items: []ArchiveCheckItem{
		{offset: 2, Bytes: 3}, {offset: partSize - 4, Bytes: 8}, {offset: 2 * partSize, Bytes: 0},
		{offset: 4*partSize + 1, Bytes: 2}, {offset: 4*partSize + 5, Bytes: 1},
	}}
	plan.estimate(4*partSize + 12)
	if plan.Parts != 3 || plan.ReadBytes != 2*partSize+12 || plan.Bytes != 14 {
		t.Fatal(plan)
	}
	empty := ArchiveCheckPlan{Items: []ArchiveCheckItem{{offset: 1, Bytes: 0}}}
	empty.estimate(123)
	if empty.ReadBytes != 0 || empty.Parts != 0 {
		t.Fatal(empty)
	}
}
