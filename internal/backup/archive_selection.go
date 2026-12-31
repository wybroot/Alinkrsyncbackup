package backup

import (
	"context"
	"errors"
	"io"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const MaxRepairFiles = 1000

// Only the server-resolved review selection and its retries can exceed the
// normal delivery limit. The manifest check below rules out directory expansion.
func ValidArchivePaths(paths []string) bool {
	if len(paths) == 0 || len(paths) > MaxRepairFiles {
		return false
	}
	for _, path := range paths {
		if !validRelative(path) {
			return false
		}
	}
	return true
}

type ArchiveScope struct {
	ComparedWith   string   `json:",omitempty"`
	Changes        []string `json:",omitempty"`
	MissingFrom    string   `json:",omitempty"`
	Paths          []string
	Entries, Files int
	Bytes          int64
}

// ReplicaPoint pins a catalog selection even after the primary expires.
type ReplicaPoint struct {
	Target Target
	Job    string
	CopyPoint
}

func (s *Store) replicaIndex(o objects, want ReplicaPoint) (receipt, *archiveIndex, error) {
	t := want.Target
	if checkID(o, t.ID) != nil {
		return receipt{}, nil, ErrReplicaVerify
	}
	r, err := readReceipt(o, t, s.Config, want.ID)
	if err != nil {
		return r, nil, ErrReplicaVerify
	}
	idx, err := readIndex(o, r, s.Config, nil)
	if err != nil {
		return r, nil, ErrReplicaVerify
	}
	if want.CopyPoint.check(want.Job, idx.Source.Version) != nil {
		return r, nil, ErrReplicaVerify
	}
	return r, idx, nil
}

func (s *Store) replicaEntries(ctx context.Context, want ReplicaPoint) ([]Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	t := want.Target
	if s.CheckTarget(t) != nil {
		return nil, ErrReplicaVerify
	}
	raw, err := t.open(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrReplicaVerify
	}
	defer raw.close()
	o := pacedObjects(ctx, raw)
	_, idx, err := s.replicaIndex(o, want)
	if err == nil {
		err = checkID(o, t.ID)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, ErrReplicaVerify
	}
	return idx.Files, nil
}

func (s *Store) ExploreReplica(ctx context.Context, want ReplicaPoint, dir, query string, offset int) (FilePage, error) {
	if offset < 0 || dir != "" && (!validRelative(dir) || query != "") {
		return FilePage{}, errors.New("目录或页码无效")
	}
	entries, err := s.replicaEntries(ctx, want)
	if err != nil {
		return FilePage{}, err
	}
	return filePage(ctx, visibleEntries(ctx, entries), indexedManifest{}, false, query, dir, "", offset, fileItem)
}
func visibleEntries(ctx context.Context, entries []Entry) indexedManifest {
	var current indexedManifest
	// Compact the privately decoded index in place, keeping manifest order.
	current.entries = entries[:0]
	for i, e := range entries {
		if i%1024 == 0 && ctx.Err() != nil {
			return indexedManifest{}
		}
		if !utf8.Valid(e.Path) {
			current.hidden++
			continue
		}
		current.entries = append(current.entries, e)
	}
	return current
}

func (s *Store) PreviewReplica(ctx context.Context, want ReplicaPoint, paths []string) (ArchiveScope, error) {
	if !ValidArchivePaths(paths) {
		return ArchiveScope{}, errors.New("恢复路径无效或超过上限")
	}
	entries, err := s.replicaEntries(ctx, want)
	if err != nil {
		return ArchiveScope{}, err
	}
	scope, _, _, err := archiveSelection(entries, paths)
	return scope, err
}

func archiveSelection(all []Entry, paths []string) (ArchiveScope, []Entry, map[string]int64, error) {
	var scope ArchiveScope
	if paths != nil && !ValidArchivePaths(paths) {
		return scope, nil, nil, errors.New("恢复范围无效")
	}
	selected, err := selectEntries(all, "", paths)
	if err != nil {
		return scope, nil, nil, err
	}
	if len(paths) > 100 && !exactRegularFiles(selected, paths) {
		return scope, nil, nil, ErrReplicaVerify
	}
	scope.Paths = paths
	scope.Entries = len(selected)
	var offsets map[string]int64
	if paths != nil {
		offsets = map[string]int64{}
	}
	for _, e := range selected {
		if e.Mode&unix.S_IFMT != unix.S_IFREG {
			continue
		}
		scope.Files++
		scope.Bytes += e.Size
		if offsets != nil {
			offsets[string(e.Path)] = 0
		}
	}
	if offsets != nil {
		var pos int64
		for _, e := range all {
			if e.Mode&unix.S_IFMT != unix.S_IFREG {
				continue
			}
			if _, ok := offsets[string(e.Path)]; ok {
				offsets[string(e.Path)] = pos
			}
			pos += e.Size
		}
	}
	return scope, selected, offsets, nil
}

// Skip whole unrelated parts. For a shared part, consume only the gap
// before the next selected file while retaining part integrity checks.
func (a *archiveReader) advanceTo(pos int64) error {
	if pos < a.done || pos > a.idx.Source.Version.Bytes {
		return ErrReplicaVerify
	}
	if pos >= a.done+int64(len(a.buf)) {
		a.next = int(pos / partSize)
		a.done = int64(a.next) * partSize
		a.buf = nil
	}
	_, err := io.CopyN(io.Discard, a, pos-a.done)
	return err
}

// Every requested path must itself be a regular file. Parent directories
// may be included in the selected tree solely to restore their metadata.
func exactRegularFiles(entries []Entry, paths []string) bool {
	wanted := make(map[string]bool, len(paths))
	for _, p := range paths {
		wanted[p] = true
	}
	if len(wanted) != len(paths) {
		return false
	}
	for _, e := range entries {
		if e.Mode&unix.S_IFMT == unix.S_IFREG {
			if !wanted[string(e.Path)] {
				return false
			}
			delete(wanted, string(e.Path))
		}
	}
	return len(wanted) == 0
}
