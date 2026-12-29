package backup

import (
	"context"
	"errors"
	"io"
	"path/filepath"

	"golang.org/x/sys/unix"
)

var ErrArchiveSpace = errors.New("隔离恢复目录空间或 inode 不足")
var ErrArchiveDestination = errors.New("隔离恢复目标已变化，请核对目录后重试")

// A configured path can refer to a different directory after a long read.
// Other restores may add siblings, so compare identity rather than timestamps.
func archiveRootCurrent(root int, path string) bool {
	var held, live unix.Stat_t
	return unix.Fstat(root, &held) == nil && unix.Lstat(path, &live) == nil &&
		held.Dev == live.Dev && held.Ino == live.Ino
}

type ArchiveResult struct {
	RestoreResult
	VerifiedBytes int64
	VerifiedFiles int
}

// RestoreReplica authenticates the selected copy without opening a primary
// snapshot. Only publish from the private work directory after readback.
func (s *Store) RestoreReplica(ctx context.Context, point ReplicaPoint, d Destination, run string, paths []string, progress ProgressFunc, authorize func() error) (ArchiveResult, error) {
	var empty ArchiveResult
	t := point.Target
	if !idPattern.MatchString(run) || !d.Isolated || d.Host != "" || d.Original != "" || s.ValidateDestination(d) != nil || s.CheckTarget(t) != nil || t.CheckPaths(d.Root, d.Work) != nil {
		return empty, errors.New("隔离恢复目标无效")
	}
	root, err := openArchiveDir(unix.AT_FDCWD, d.Root)
	if err != nil {
		return empty, ErrArchiveDestination
	}
	defer unix.Close(root)
	raw, err := t.open(ctx)
	if err != nil {
		return empty, err
	}
	defer raw.close()
	o := pacedObjects(ctx, raw)
	receipt, idx, err := s.replicaIndex(o, point)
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
	if _, err = s.CheckArchiveDestination(d, scope); err != nil {
		return empty, err
	}
	reader := archiveReader{ctx: ctx, o: o, r: receipt, idx: idx}
	var out ArchiveResult
	emit := func(done int64) {
		if progress != nil {
			progress(CopyProgress{Phase: "恢复并读回文件", Done: done, Total: v.Bytes, Entries: out.VerifiedFiles, Count: v.Entries, VerifiedBytes: out.VerifiedBytes})
		}
	}
	emit(0)
	dest := filepath.Join(d.Root, "archive-"+run)
	out.RestoreResult, err = restoreTreeFrom(ctx, v.ID, entries, "", dest, d.Work, d.Owners, func(path string, e Entry) error {
		reader.progress = nil
		if offsets != nil {
			if err := reader.advanceTo(offsets[string(e.Path)]); err != nil {
				return err
			}
		}
		start := reader.done
		reader.progress = func(p CopyProgress) {
			emit(out.VerifiedBytes + p.Done - start)
		}
		if err := writeFileContext(ctx, io.LimitReader(&reader, e.Size), path, e); err != nil {
			return err
		}
		out.VerifiedFiles++
		out.VerifiedBytes += e.Size
		emit(out.VerifiedBytes)
		return nil
	}, func(stage, dest string) error {
		if out.VerifiedBytes != scope.Bytes || out.VerifiedFiles != scope.Files || checkID(o, t.ID) != nil {
			return ErrReplicaVerify
		}
		if err := authorize(); err != nil {
			return err
		}
		if s.ValidateDestination(d) != nil || !archiveRootCurrent(root, d.Root) {
			return ErrArchiveDestination
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// Resolve the final name relative to the original directory even
		// if the configured path changes again after the identity check.
		if err := unix.Renameat2(unix.AT_FDCWD, stage, root, filepath.Base(dest), unix.RENAME_NOREPLACE); err != nil {
			return err
		}
		return errors.Join(unix.Fsync(root), syncDir(d.Work))
	})
	return out, err
}
