package backup

import (
	"context"
	"errors"
	"io"
	"path/filepath"

	"golang.org/x/sys/unix"
)

var ErrArchiveSpace = errors.New("隔离恢复目录空间或 inode 不足")

// RestoreReplica authenticates the selected copy without opening a primary
// snapshot. Only publish from the private work directory after readback.
func (s *Store) RestoreReplica(ctx context.Context, t Target, d Destination, run string, want Version, progress ProgressFunc, authorize func() error) (RestoreResult, error) {
	var empty RestoreResult
	if !idPattern.MatchString(run) || !d.Isolated || d.Host != "" || d.Original != "" || s.ValidateDestination(d) != nil || s.CheckTarget(t) != nil || t.CheckPaths(d.Root, d.Work) != nil {
		return empty, errors.New("隔离恢复目标无效")
	}
	raw, err := t.open(ctx)
	if err != nil {
		return empty, err
	}
	defer raw.close()
	o := pacedObjects(ctx, raw)
	if checkID(o, t.ID) != nil {
		return empty, ErrReplicaVerify
	}
	receipt, err := readReceipt(o, t, s.Config, want.ID)
	if err != nil {
		return empty, ErrReplicaVerify
	}
	idx, err := readIndex(o, receipt, s.Config, nil)
	if err != nil {
		return empty, ErrReplicaVerify
	}
	v := idx.Source.Version
	if v.Job != want.Job || v.Digest != want.Digest || v.Bytes != want.Bytes {
		return empty, ErrReplicaVerify
	}
	var st unix.Statfs_t
	if unix.Statfs(d.Work, &st) != nil {
		return empty, ErrMeasure
	}
	vol := volume(st)
	count := uint64(v.Entries) + 1
	if (Capacity{Pool: vol, Control: vol}).Check(uint64(v.Bytes)+count*4096, count) != nil {
		return empty, ErrArchiveSpace
	}
	reader := archiveReader{ctx: ctx, o: o, r: receipt, idx: idx, progress: progress}
	progress.emit("恢复并读回文件", 0, 0, v)
	dest := filepath.Join(d.Root, "archive-"+run)
	return restoreTreeFrom(ctx, v.ID, idx.Files, "", dest, d.Work, d.Owners, func(path string, e Entry) error {
		if err := writeFile(io.LimitReader(&reader, e.Size), path, e); err != nil {
			return err
		}
		reader.files++
		progress.emit("恢复并读回文件", reader.done, reader.files, v)
		return nil
	}, func() error {
		if reader.done != v.Bytes || checkID(o, t.ID) != nil {
			return ErrReplicaVerify
		}
		if err := authorize(); err != nil {
			return err
		}
		return ctx.Err()
	})
}
