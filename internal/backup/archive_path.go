package backup

import (
	"context"
	"fmt"
	"sort"

	"golang.org/x/sys/unix"
)

// ErrReplicaFileRead is only returned for a regular file located in an
// authenticated manifest, with the target identity checked again after I/O.
var ErrReplicaFileRead = fmt.Errorf("文件数据读回失败: %w", ErrReplicaVerify)

type ArchivePath struct {
	Item     *FileItem
	Digest   string
	Verified bool
	entry    Entry
}

// ChangeFrom compares only adjacent readable manifests. A missing path
// and a manifest that could not be read have different meanings.
func (p ArchivePath) ChangeFrom(old ArchivePath) string {
	switch {
	case p.Item == nil && old.Item == nil:
		return "absent"
	case p.Item == nil:
		return "deleted"
	case old.Item == nil:
		return "added"
	}
	if change := entryDifference(p.entry, old.entry); change != "" {
		return change
	}
	return "unchanged"
}

// InspectReplicaPath reads the signed index. Verification additionally
// streams just the requested regular file without materializing a copy.
func (s *Store) InspectReplicaPath(ctx context.Context, point ReplicaPoint, path string, verify bool) (ArchivePath, error) {
	var empty ArchivePath
	t := point.Target
	if !validRelative(path) || s.CheckTarget(t) != nil {
		return empty, ErrReplicaVerify
	}
	raw, err := t.open(ctx)
	if err != nil {
		return empty, ErrReplicaVerify
	}
	defer raw.close()
	o := pacedObjects(ctx, raw)
	r, idx, err := s.replicaIndex(o, point)
	if err != nil {
		return empty, err
	}
	i := sort.Search(len(idx.Files), func(i int) bool { return string(idx.Files[i].Path) >= path })
	if i == len(idx.Files) || string(idx.Files[i].Path) != path {
		if verify || checkID(o, t.ID) != nil {
			return empty, ErrReplicaVerify
		}
		return empty, nil
	}
	e := idx.Files[i]
	item := fileItem(e, "")
	p := ArchivePath{Item: &item, Digest: e.SHA256, entry: e}
	if verify {
		if e.Mode&unix.S_IFMT != unix.S_IFREG || e.Size < 0 {
			return empty, ErrReplicaVerify
		}
		var pos int64
		for _, prev := range idx.Files[:i] {
			if prev.Mode&unix.S_IFMT == unix.S_IFREG {
				pos += prev.Size
			}
		}
		a := archiveReader{ctx: ctx, o: o, r: r, idx: idx}
		if a.checkFile(pos, e.Size, e.SHA256) != "" {
			if ctx.Err() != nil || checkID(o, t.ID) != nil {
				return empty, ErrReplicaVerify
			}
			return empty, ErrReplicaFileRead
		}
		p.Verified = true
	}
	if ctx.Err() != nil || checkID(o, t.ID) != nil {
		return empty, ErrReplicaVerify
	}
	return p, nil
}
