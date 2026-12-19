package backup

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"golang.org/x/sys/unix"
)

var ErrReplicaVerify = errors.New("副本标识、签名或数据校验失败，请检查目标配置和副本完整性")

func (s *Store) CleanupReplicaDrill(run string) error {
	if !idPattern.MatchString(run) || os.RemoveAll(filepath.Join(s.state, "replica-drill-"+run)) != nil {
		return ErrDrillCleanup
	}
	return nil
}

// DrillReplica uses the public trust material and control volume only. The
// first pass verifies every object. The second reads only sampled parts.
func (s *Store) DrillReplica(ctx context.Context, t Target, run, id, job, sum string, count int, limit int64, phase func(string)) (r DrillResult, err error) {
	if !idPattern.MatchString(run) || s.CheckTarget(t) != nil {
		return r, ErrReplicaVerify
	}
	start := time.Now()
	raw, err := t.open(ctx)
	if err != nil {
		return r, ErrReplicaVerify
	}
	defer raw.close()
	o := pacedObjects(ctx, raw)
	if checkID(o, t.ID) != nil {
		return r, ErrReplicaVerify
	}
	receipt, err := readReceipt(o, t, s.Config, id)
	if err != nil {
		return r, ErrReplicaVerify
	}
	idx, err := readIndex(o, receipt, s.Config, nil)
	if err != nil {
		return r, ErrReplicaVerify
	}
	v := idx.Source.Version
	if v.Job != job || v.Digest != sum {
		return r, ErrReplicaVerify
	}
	a := archiveReader{ctx: ctx, o: o, r: receipt, idx: idx}
	err = a.verify()
	r.VerifyMS = time.Since(start).Milliseconds()
	if err != nil || checkID(o, t.ID) != nil {
		return r, ErrReplicaVerify
	}
	selected, inodes, err := r.sample(v, idx.Files, count, limit)
	if err != nil {
		return r, err
	}
	var st unix.Statfs_t
	if unix.Statfs(s.state, &st) != nil {
		return r, ErrMeasure
	}
	vol := volume(st)
	if err = (Capacity{Pool: vol, Control: vol}).Check(uint64(r.Bytes)+4096*inodes, inodes); err != nil {
		return r, errors.New("控制目录的空间或 inode 不足，无法隔离恢复")
	}
	if phase != nil {
		phase("从副本抽样恢复并读回校验")
	}
	start = time.Now()
	dir := filepath.Join(s.state, "replica-drill-"+run)
	if os.Mkdir(dir, 0700) != nil {
		return r, ErrDrillRestore
	}
	defer func() {
		r.RestoreMS = time.Since(start).Milliseconds()
		if s.CleanupReplicaDrill(run) != nil {
			err = ErrDrillCleanup
		}
	}()
	offsets := make(map[string]int64, len(selected))
	for _, e := range selected {
		offsets[string(e.Path)] = 0
	}
	var offset int64
	for _, e := range idx.Files {
		if _, ok := offsets[string(e.Path)]; ok {
			offsets[string(e.Path)] = offset
		}
		if e.Mode&unix.S_IFMT == unix.S_IFREG {
			offset += e.Size
		}
	}
	sort.Slice(selected, func(i, j int) bool { return offsets[string(selected[i].Path)] < offsets[string(selected[j].Path)] })
	a = archiveReader{ctx: ctx, o: o, r: receipt, idx: idx}
	result, err := restoreTree(ctx, id, selected, "", filepath.Join(dir, "sample"), false, func(path string, e Entry) error {
		pos := offsets[string(e.Path)]
		// Skip complete preceding parts and reuse any already validated suffix.
		if pos >= a.done+int64(len(a.buf)) {
			a.next = int(pos / partSize)
			a.done = int64(a.next) * partSize
			a.buf = nil
		}
		if _, err := io.CopyN(io.Discard, &a, pos-a.done); err != nil {
			return err
		}
		if err := writeFile(io.LimitReader(&a, e.Size), path, e); err != nil {
			return err
		}
		r.Restored++
		return nil
	})
	r.Warnings = len(result.Warnings)
	if err != nil || result.Restored != len(selected) || r.Restored != len(selected) {
		return r, ErrDrillRestore
	}
	if checkID(o, t.ID) != nil {
		return r, ErrReplicaVerify
	}
	return r, nil
}
