package backup

import (
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"golang.org/x/sys/unix"
)

const ArchiveCheckBatchSize = 100
const maxCheckFiles = 1000

var (
	ErrCheckTooLarge = errors.New("展开后超过 1000 个文件或路径总长度过大，请分批选择")
	ErrCheckPath     = errors.New("所选目录包含无法表示的文件路径，请缩小范围")
	ErrCheckEmpty    = errors.New("所选范围内没有普通文件")
)

type ArchiveCheckPlan struct {
	Items                     []ArchiveCheckItem
	Directories, SkippedLinks int
	Bytes, Parts, ReadBytes   int64
}

// Index entries are ordered by path. Search for "dir/" separately from
// "dir" because names such as "dir-old" may occur between the two.
func expandCheckPaths(files []Entry, paths []string, plan *ArchiveCheckPlan) ([]string, error) {
	if len(paths) == 0 || !(Delivery{Paths: paths}).ValidSelection() {
		return nil, ErrReplicaVerify
	}
	find := func(p string) int {
		return sort.Search(len(files), func(i int) bool { return string(files[i].Path) >= p })
	}
	seen := map[string]bool{}
	selected := map[string]bool{}
	var dirs []string
	for _, p := range paths {
		i := find(p)
		if seen[p] || i == len(files) || string(files[i].Path) != p {
			return nil, ErrReplicaVerify
		}
		seen[p] = true
		switch files[i].Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			dirs = append(dirs, p+"/")
		case unix.S_IFREG:
			selected[p] = true
		default:
			return nil, ErrReplicaVerify
		}
	}
	plan.Directories = len(dirs)
	sort.Strings(dirs)
	previous := ""
	for _, dir := range dirs {
		if previous != "" && strings.HasPrefix(dir, previous) {
			continue
		}
		previous = dir
		for _, e := range files[find(dir):] {
			p := string(e.Path)
			if !strings.HasPrefix(p, dir) {
				break
			}
			switch e.Mode & unix.S_IFMT {
			case unix.S_IFLNK:
				plan.SkippedLinks++
			case unix.S_IFREG:
				if !validRelative(p) {
					return nil, ErrCheckPath
				}
				selected[p] = true
				if len(selected) > maxCheckFiles {
					return nil, ErrCheckTooLarge
				}
			case unix.S_IFDIR:
			default:
				return nil, ErrCheckPath
			}
		}
	}
	if len(selected) == 0 {
		return nil, ErrCheckEmpty
	}
	expanded := make([]string, 0, len(selected))
	for p := range selected {
		expanded = append(expanded, p)
	}
	// Bound the preview and stored report independently of the HTTP input limit.
	if raw, _ := json.Marshal(expanded); len(raw) > 1<<20 {
		return nil, ErrCheckTooLarge
	}
	return expanded, nil
}

// Count disjoint runs of parts in manifest order, charging the actual
// length of a short final part. Empty files require no payload objects.
func (p *ArchiveCheckPlan) estimate(total int64) {
	var next int64
	for _, item := range p.Items {
		p.Bytes += item.Bytes
		if item.Bytes == 0 {
			continue
		}
		start := max(next, item.offset/partSize)
		end := (item.offset+item.Bytes-1)/partSize + 1
		if end <= start {
			continue
		}
		p.Parts += end - start
		p.ReadBytes += min(total, end*partSize) - start*partSize
		next = end
	}
}
