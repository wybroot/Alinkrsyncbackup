package backup

import (
	"context"
	"errors"
	"io"
	"path/filepath"

	"golang.org/x/sys/unix"
)

var ErrArchiveSpace = errors.New("隔离恢复目录空间或 inode 不足")

type ArchiveResult struct {
	RestoreResult
	VerifiedBytes int64
	VerifiedFiles int
}

// RestoreReplica authenticates the selected copy without opening a primary
// snapshot. Only publish from the private work directory after readback.
func (s *Store) RestoreReplica(ctx context.Context, t Target, d Destination, run string, want Version, paths []string, progress ProgressFunc, authorize func() error) (ArchiveResult, error) {
	var empty ArchiveResult
	if !idPattern.MatchString(run) || !d.Isolated || d.Host != "" || d.Original != "" || s.ValidateDestination(d) != nil || s.CheckTarget(t) != nil || t.CheckPaths(d.Root, d.Work) != nil {
		return empty, errors.New("隔离恢复目标无效")
	}
	raw, err := t.open(ctx)
	if err != nil {
		return empty, err
	}
	defer raw.close()
	o := pacedObjects(ctx, raw)
	receipt, idx, err := s.replicaIndex(o, t, want)
	if err != nil {
		return empty, err
	}
	scope, entries, offsets, err := archiveSelection(idx.Files, paths)
	if err != nil {
		return empty, err
	}
	v := idx.Source.Version
	if paths == nil && scope.Bytes != v.Bytes {
		return empty, ErrReplicaVerify
	}
	v.Bytes, v.Entries = scope.Bytes, scope.Files
	var st unix.Statfs_t
	if unix.Statfs(d.Work, &st) != nil {
		return empty, ErrMeasure
	}
	vol := volume(st)
	count := uint64(scope.Entries) + 1
	if (Capacity{Pool: vol, Control: vol}).Check(uint64(v.Bytes)+count*4096, count) != nil {
		return empty, ErrArchiveSpace
	}
	reader := archiveReader{ctx: ctx, o: o, r: receipt, idx: idx}
	progress.emit("恢复并读回文件", 0, 0, v)
	dest := filepath.Join(d.Root, "archive-"+run)
	var out ArchiveResult
	out.RestoreResult, err = restoreTreeFrom(ctx, v.ID, entries, "", dest, d.Work, d.Owners, func(path string, e Entry) error {
		reader.progress = nil
		if offsets != nil {
			if err := reader.advanceTo(offsets[string(e.Path)]); err != nil {
				return err
			}
		}
		start := reader.done
		reader.progress = func(p CopyProgress) {
			progress.emit("恢复并读回文件", out.VerifiedBytes+p.Done-start, out.VerifiedFiles, v)
		}
		if err := writeFile(io.LimitReader(&reader, e.Size), path, e); err != nil {
			return err
		}
		out.VerifiedFiles++
		out.VerifiedBytes += e.Size
		progress.emit("恢复并读回文件", out.VerifiedBytes, out.VerifiedFiles, v)
		return nil
	}, func() error {
		if out.VerifiedBytes != scope.Bytes || out.VerifiedFiles != scope.Files || checkID(o, t.ID) != nil {
			return ErrReplicaVerify
		}
		if err := authorize(); err != nil {
			return err
		}
		return ctx.Err()
	})
	return out, err
}
