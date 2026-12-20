package backup

import (
	"context"
	"errors"
	"strings"

	"golang.org/x/sys/unix"
)

type ReplicaPoint struct {
	Target  Target
	Version Version
}
type ReplicaChange struct {
	Path, Change  string
	Before, After *FileItem
}
type ReplicaChanges struct {
	Items        []ReplicaChange
	Counts       map[string]int
	Next, Hidden int
}

func (s *Store) replicaPair(ctx context.Context, base, current ReplicaPoint) ([]Entry, []Entry, error) {
	if base.Version.Job != current.Version.Job || base.Version.ID == current.Version.ID {
		return nil, nil, ErrReplicaVerify
	}
	old, err := s.replicaEntries(ctx, base.Target, base.Version)
	if err != nil {
		return nil, nil, err
	}
	entries, err := s.replicaEntries(ctx, current.Target, current.Version)
	return old, entries, err
}

func (s *Store) CompareReplicas(ctx context.Context, base, current ReplicaPoint, query, filter string, offset int) (ReplicaChanges, error) {
	out := ReplicaChanges{Items: []ReplicaChange{}, Counts: map[string]int{"added": 0, "deleted": 0, "type": 0, "content": 0, "metadata": 0}}
	if _, ok := out.Counts[filter]; offset < 0 || filter != "" && !ok {
		return out, errors.New("筛选或页码无效")
	}
	old, entries, err := s.replicaPair(ctx, base, current)
	if err != nil {
		return out, err
	}
	a, b := visibleEntries(entries), visibleEntries(old)
	out.Hidden = a.hidden + b.hidden
	seen := 0
	visitEntries(a, b, true, func(e, previous Entry, change string) bool {
		path := string(e.Path)
		if !strings.Contains(path, query) {
			return true
		}
		out.Counts[change]++
		if filter != "" && change != filter {
			return true
		}
		seen++
		if seen <= offset {
			return true
		}
		if len(out.Items) == 100 {
			out.Next = offset + 100
			return true
		}
		x := ReplicaChange{Path: path, Change: change}
		if change == "deleted" {
			previous = e
		}
		if change != "added" {
			v := fileItem(previous, change)
			x.Before = &v
		}
		if change != "deleted" {
			v := fileItem(e, change)
			x.After = &v
		}
		out.Items = append(out.Items, x)
		return true
	})
	return out, nil
}

// Preserve the strict deleted-only API, including when a path has reappeared.
func (s *Store) PreviewDeleted(ctx context.Context, base, current ReplicaPoint, paths []string) (ArchiveScope, error) {
	return s.PreviewPrevious(ctx, base, current, paths, true)
}

func (s *Store) PreviewPrevious(ctx context.Context, base, current ReplicaPoint, paths []string, deletedOnly bool) (ArchiveScope, error) {
	var empty ArchiveScope
	if len(paths) == 0 || !(Delivery{Paths: paths}).ValidSelection() {
		return empty, ErrReplicaVerify
	}
	old, entries, err := s.replicaPair(ctx, base, current)
	if err != nil {
		return empty, err
	}
	wanted := map[string]string{}
	for _, p := range paths {
		if _, ok := wanted[p]; ok {
			return empty, errors.New("路径重复")
		}
		wanted[p] = ""
	}
	visitEntries(indexedManifest{entries: entries}, indexedManifest{entries: old}, true, func(e, previous Entry, change string) bool {
		p := string(e.Path)
		if _, ok := wanted[p]; !ok {
			return true
		}
		if change == "deleted" && e.Mode&unix.S_IFMT != unix.S_IFLNK ||
			!deletedOnly && change != "added" && change != "deleted" && previous.Mode&unix.S_IFMT == unix.S_IFREG {
			wanted[p] = change
		}
		return true
	})
	changes := make([]string, len(paths))
	for i, p := range paths {
		if wanted[p] == "" {
			return empty, errors.New("选择中存在无法从基准版本找回的路径")
		}
		changes[i] = wanted[p]
	}
	scope, _, _, err := archiveSelection(old, paths)
	if err != nil {
		return empty, err
	}
	if deletedOnly {
		scope.MissingFrom = current.Version.ID
	} else {
		scope.ComparedWith = current.Version.ID
		scope.Changes = changes
	}
	return scope, nil
}

type ArchiveBudget struct {
	Entries, Files                            int
	Bytes, Estimate, Free, Inodes, FreeInodes uint64
	Warning                                   bool
}

// Use the same allowance and 95 percent threshold in preview and dispatch.
func archiveBudget(vol Volume, scope ArchiveScope) (ArchiveBudget, error) {
	count := uint64(scope.Entries) + 1
	b := ArchiveBudget{Entries: scope.Entries, Files: scope.Files, Bytes: uint64(scope.Bytes), Estimate: uint64(scope.Bytes) + count*4096, Inodes: count, Free: vol.Free, FreeInodes: vol.FreeInodes, Warning: vol.Status == "warning"}
	if scope.Bytes < 0 || scope.Entries < 0 || b.Estimate < b.Bytes || (Capacity{Pool: vol, Control: vol}).Check(b.Estimate, count) != nil {
		return b, ErrArchiveSpace
	}
	return b, nil
}

func (s *Store) CheckArchiveDestination(d Destination, scope ArchiveScope) (ArchiveBudget, error) {
	if !d.Isolated || d.Host != "" || d.Original != "" || s.ValidateDestination(d) != nil {
		return ArchiveBudget{}, errors.New("隔离目录配置无效")
	}
	var st unix.Statfs_t
	if unix.Statfs(d.Work, &st) != nil {
		return ArchiveBudget{}, ErrMeasure
	}
	return archiveBudget(volume(st), scope)
}

func (s *Store) ReplicaTotals(ctx context.Context, t Target, v Version) (ArchiveScope, error) {
	entries, err := s.replicaEntries(ctx, t, v)
	if err != nil {
		return ArchiveScope{}, err
	}
	scope, _, _, err := archiveSelection(entries, nil)
	if scope.Bytes != v.Bytes {
		return ArchiveScope{}, ErrReplicaVerify
	}
	return scope, err
}
