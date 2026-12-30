package backup

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// The control database journals an exact list before the commit is unlinked.
// Keys are always derived from validated archive identifiers, never raw paths.
type archiveRemoval struct {
	Pool, Origin, Attempt, Commit, Index string
	Parts                                []archivePart
}

func (t Target) cleanupFiles(ctx context.Context) (*fileObjects, error) {
	if t.Driver != "local" && t.Driver != "nas" {
		return nil, errors.New("仅支持本地盘和 NAS 清理")
	}
	if err := t.Validate(); err != nil {
		return nil, err
	}
	o, err := t.open(ctx)
	if err != nil {
		return nil, err
	}
	if err = checkID(o, t.ID); err != nil {
		o.close()
		return nil, err
	}
	return o.(*fileObjects), nil
}

var ErrRemovalListing = errors.New("无法从 NAS 目录确认两份副本完整，请核对共享和目录读取权限")

var ErrRemovalTime = errors.New("副本数据时间与签名记录不符或保留副本不够新，请核对后重新申请")

// A cached NAS handle may outlive its directory entry. Require a listing
// that includes a fresh probe and all objects from both verified archives.
func (f *fileObjects) checkRemovalListing(required map[string]bool) error {
	key := "probe-" + newID()
	if err := f.put(key, []byte(key)); err != nil {
		return &probeObjectError{key: key, operation: "清理前试写失败", cause: err}
	}
	required[key] = true
	listErr := f.walkNames(func(name string) { delete(required, name) })
	if err := f.dropProbe(key); err != nil {
		return &probeObjectError{key: key, operation: "回收清理探测对象失败", cause: err}
	}
	if listErr != nil || len(required) != 0 {
		return ErrRemovalListing
	}
	return nil
}

// Rewinding a CIFS directory can replay its cached entries. Read the first
// probe on an independent stream and reserve the original one for unlink.
func (f *fileObjects) preflightRemoval(required map[string]bool) error {
	if err := f.check(); err != nil {
		return err
	}
	fd, err := unix.Openat(int(f.dir.Fd()), ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return ErrRemovalListing
	}
	stream := *f
	stream.dir = os.NewFile(uintptr(fd), f.dir.Name())
	defer stream.close()
	return stream.checkRemovalListing(maps.Clone(required))
}

func verifyRemovalPoint(ctx context.Context, o objects, t Target, cfg Config, job string, point CopyPoint, required map[string]bool) (receipt, []archivePart, error) {
	r, err := readReceipt(o, t, cfg, point.ID)
	if err != nil {
		return r, nil, err
	}
	idx, err := readIndex(o, r, cfg, nil)
	if err != nil {
		return r, nil, err
	}
	if idx.Lock != nil {
		return r, nil, errors.New("副本包含保留策略")
	}
	if err = point.check(job, idx.Source.Version); err != nil {
		return r, nil, err
	}
	reader := archiveReader{ctx: ctx, o: o, r: r, idx: idx}
	if err = reader.verify(); err != nil {
		return r, nil, err
	}
	if required != nil {
		required[r.key()], required[r.index()] = true, true
		for n, part := range idx.Parts {
			required[r.part(n, part.Tag)] = true
		}
	}
	return r, idx.Parts, nil
}

// Recheck both signed times before journaling a deletion. Either archive can
// outlive its primary, so this cannot depend on the primary being online.
func (t Target) PrepareRemoval(ctx context.Context, cfg Config, job string, candidate, keeper CopyPoint) (string, error) {
	return t.prepareRemoval(ctx, cfg, job, candidate, keeper, nil)
}

// RemoveVerified holds the verified directory open while journal commits the
// deletion intent. A failed journal write must never remove any objects.
func (t Target) RemoveVerified(ctx context.Context, cfg Config, job string, candidate, keeper CopyPoint, journal func(string) error) error {
	if journal == nil {
		return errors.New("缺少副本清理登记")
	}
	_, err := t.prepareRemoval(ctx, cfg, job, candidate, keeper, journal)
	return err
}

func (t Target) prepareRemoval(ctx context.Context, cfg Config, job string, candidate, keeper CopyPoint, journal func(string) error) (string, error) {
	if t.Driver != "local" && t.Driver != "nas" {
		return "", errors.New("仅支持本地盘和 NAS 清理")
	}
	f, err := t.cleanupFiles(ctx)
	if err != nil {
		return "", err
	}
	defer f.close()
	return f.prepareRemoval(cfg, job, candidate, keeper, journal)
}

func (f *fileObjects) prepareRemoval(cfg Config, job string, candidate, keeper CopyPoint, journal func(string) error) (string, error) {
	manifest, checkKeeper, err := f.verifyRemoval(cfg, job, candidate, keeper)
	if err != nil || journal == nil {
		return manifest, err
	}
	if err = journal(manifest); err != nil {
		return "", err
	}
	return manifest, f.target.finishRemoval(f, candidate.ID, manifest, checkKeeper, false)
}

// The returned check must run after the ledger update, on this open directory.
func (f *fileObjects) verifyRemoval(cfg Config, job string, candidate, keeper CopyPoint) (string, func() error, error) {
	older, e1 := time.Parse(time.RFC3339Nano, candidate.DataTime)
	newer, e2 := time.Parse(time.RFC3339Nano, keeper.DataTime)
	if e1 != nil || e2 != nil || candidate.ID == keeper.ID || !newer.After(older) || newer.After(time.Now()) {
		return "", nil, ErrRemovalTime
	}
	t, ctx := f.target, f.ctx
	var required map[string]bool
	if t.Driver == "nas" {
		required = map[string]bool{marker: true}
	}
	o := pacedObjects(ctx, f)
	kept, _, err := verifyRemovalPoint(ctx, o, t, cfg, job, keeper, required)
	if err != nil {
		return "", nil, err
	}
	r, parts, err := verifyRemovalPoint(ctx, o, t, cfg, job, candidate, required)
	if err != nil {
		return "", nil, err
	}
	if required != nil {
		// Keep read-only or incomplete shares out of the deletion journal.
		// The second probe must see a new listing on the same directory.
		if err = f.preflightRemoval(required); err != nil {
			return "", nil, err
		}
	}
	if err = checkID(f, t.ID); err != nil {
		return "", nil, err
	}
	if current, e := readReceipt(f, t, cfg, keeper.ID); e != nil || current.Attempt != kept.Attempt || current.Index != kept.Index {
		return "", nil, errors.New("保留副本提交已变化")
	}
	raw, err := f.get(r.key(), 4096)
	if err != nil {
		return "", nil, err
	}
	expected, err := json.Marshal(r)
	if err != nil || digest(raw) != digest(expected) {
		return "", nil, errors.New("副本提交已变化")
	}
	manifest, err := json.Marshal(archiveRemoval{t.ID, candidate.ID, r.Attempt, digest(raw), r.Index, parts})
	if err != nil {
		return "", nil, err
	}
	checkKeeper := func() error {
		// SMB may still return cached reads from the original directory
		// while an unlink resolves against its replacement.
		if required != nil {
			if err := f.checkRemovalListing(required); err != nil {
				return err
			}
		}
		current, err := readReceipt(f, t, cfg, keeper.ID)
		if err != nil || current.Attempt != kept.Attempt || current.Index != kept.Index {
			return errors.New("保留副本提交已变化")
		}
		return nil
	}
	return string(manifest), checkKeeper, nil
}

// FinishRemoval resumes a journaled deletion. If its commit still exists,
// resolve the current pair before and after verifying it on the open directory.
func (t Target) FinishRemoval(ctx context.Context, cfg Config, job, id, manifest string, resolve func() (CopyPoint, CopyPoint, error)) error {
	if resolve == nil {
		return errors.New("缺少副本清理复核")
	}
	f, err := t.cleanupFiles(ctx)
	if err != nil {
		return err
	}
	defer f.close()
	recheck := func() error {
		candidate, keeper, err := resolve()
		if err != nil {
			return err
		}
		current, checkKeeper, err := f.verifyRemoval(cfg, job, candidate, keeper)
		if err != nil {
			return err
		}
		if current != manifest {
			return errors.New("副本清理清单已变化")
		}
		old, keep, err := resolve()
		if err != nil {
			return err
		}
		if old != candidate || keep != keeper {
			return errors.New("副本记录已变化")
		}
		return checkKeeper()
	}
	return t.finishRemoval(f, id, manifest, recheck, true)
}

func (t Target) finishRemoval(f *fileObjects, id, manifest string, recheck func() error, resume bool) error {
	var m archiveRemoval
	if json.Unmarshal([]byte(manifest), &m) != nil || m.Pool != t.ID || m.Origin != id || !idPattern.MatchString(id) || !idPattern.MatchString(m.Attempt) {
		return errors.New("副本清理记录与目标不符")
	}
	for _, p := range m.Parts {
		if !idPattern.MatchString(p.Tag) {
			return errors.New("副本分卷标识无效")
		}
	}
	r := receipt{Origin: id, Attempt: m.Attempt}
	remove := func(name, hash string, limit int64, before func() error) error {
		if e := checkID(f, t.ID); e != nil {
			return e
		}
		b, e := f.get(name, limit)
		if resume && errors.Is(e, os.ErrNotExist) {
			return nil
		}
		if e != nil {
			return e
		}
		if digest(b) != hash {
			return errors.New("对象内容已变化，停止清理")
		}
		if before != nil {
			if e = before(); e != nil {
				return e
			}
			// Verification may have taken a long time. Re-read the pool
			// marker and the exact receipt through the original directory.
			if e = checkID(f, t.ID); e != nil {
				return e
			}
			current, err := f.get(name, limit)
			if err != nil || digest(current) != hash {
				return errors.New("副本提交已变化")
			}
		}
		if e = f.check(); e != nil {
			return e
		}
		return unix.Unlinkat(int(f.dir.Fd()), name, 0)
	}
	if err := remove(r.key(), m.Commit, 4096, recheck); err != nil {
		return err
	}
	if err := f.dir.Sync(); err != nil {
		return err
	}
	for n, p := range m.Parts {
		if err := remove(r.part(n, p.Tag), p.Sum, partSize, nil); err != nil {
			return err
		}
	}
	if err := remove(r.index(), m.Index, indexLimit, nil); err != nil {
		return err
	}
	if err := f.dir.Sync(); err != nil {
		return err
	}
	if _, err := f.get(r.key(), 4096); !errors.Is(err, os.ErrNotExist) {
		return errors.New("副本提交仍存在或不可核对")
	}
	return checkID(f, t.ID)
}
