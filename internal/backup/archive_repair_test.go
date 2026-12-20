package backup

import (
	"fmt"
	"golang.org/x/sys/unix"
	"testing"
)

func TestArchiveRepairLimits(t *testing.T) {
	var entries []Entry
	var paths []string
	for i := 0; i < MaxRepairFiles; i++ {
		path := fmt.Sprintf("目录/%04d", i)
		entries = append(entries, Entry{Path: []byte(path), Mode: unix.S_IFREG, Size: 1})
		paths = append(paths, path)
	}
	scope, _, _, err := archiveSelection(entries, paths)
	must(t, err)
	if scope.Files != 1000 || (Delivery{Paths: paths}).ValidSelection() {
		t.Fatal("selection limits")
	}
	if ValidArchivePaths(append(paths, "too many")) {
		t.Fatal("oversized")
	}
	paths[0] = paths[1]
	if _, _, _, err := archiveSelection(entries, paths); err == nil {
		t.Fatal("duplicate")
	}
	paths[0] = "目录"
	if _, _, _, err := archiveSelection(append([]Entry{{Path: []byte("目录"), Mode: unix.S_IFDIR}}, entries...), paths); err == nil {
		t.Fatal("directory expansion")
	}
	paths[0] = "../outside"
	if ValidArchivePaths(paths) {
		t.Fatal("outside")
	}
}
