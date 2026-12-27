package backup

import (
	"context"
	"encoding/json"
	"errors"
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

type RemovalPoint struct {
	ID, Digest, DataTime string
}

var ErrRemovalTime = errors.New("副本数据时间与签名记录不符或保留副本不够新，请核对后重新申请")

// Recheck both signed times before journaling a deletion. Either archive can
// outlive its primary, so this cannot depend on the primary being online.
func (t Target) PrepareRemoval(ctx context.Context, cfg Config, job string, candidate, keeper RemovalPoint) (string, error) {
	if t.Driver != "local" && t.Driver != "nas" {
		return "", errors.New("仅支持本地盘和 NAS 清理")
	}
	older, e1 := time.Parse(time.RFC3339Nano, candidate.DataTime)
	newer, e2 := time.Parse(time.RFC3339Nano, keeper.DataTime)
	if e1 != nil || e2 != nil || candidate.ID == keeper.ID || !newer.After(older) || newer.After(time.Now()) {
		return "", ErrRemovalTime
	}
	result, err := t.readArchive(ctx, cfg, keeper.ID, "", false, nil, true)
	if err != nil {
		return "", err
	}
	retained := result.(Version)
	if retained.Job != job || retained.Digest != keeper.Digest {
		return "", errors.New("保留副本身份不符")
	}
	if !matchesDataTime(newer, retained.dataTime()) {
		return "", ErrRemovalTime
	}
	id := candidate.ID
	f, err := t.cleanupFiles(ctx)
	if err != nil {
		return "", err
	}
	defer f.close()
	o := pacedObjects(ctx, f)
	r, err := readReceipt(o, t, cfg, id)
	if err != nil {
		return "", err
	}
	idx, err := readIndex(o, r, cfg, nil)
	if err != nil {
		return "", err
	}
	v := idx.Source.Version
	if v.Job != job || v.Digest != candidate.Digest || idx.Lock != nil {
		return "", errors.New("副本身份不符或包含保留策略")
	}
	if !matchesDataTime(older, v.dataTime()) {
		return "", ErrRemovalTime
	}
	reader := archiveReader{ctx: ctx, o: o, r: r, idx: idx}
	if err = reader.verify(); err != nil {
		return "", err
	}
	raw, err := f.get(r.key(), 4096)
	if err != nil {
		return "", err
	}
	expected, err := json.Marshal(r)
	if err != nil || digest(raw) != digest(expected) {
		return "", errors.New("副本提交已变化")
	}
	manifest, err := json.Marshal(archiveRemoval{t.ID, id, r.Attempt, digest(raw), r.Index, idx.Parts})
	return string(manifest), err
}

// Only committed removal intents may call this. Missing objects are expected
// after a crash. A changed object stops the operation without unlinking it.
func (t Target) FinishRemoval(ctx context.Context, id, manifest string) error {
	var m archiveRemoval
	if json.Unmarshal([]byte(manifest), &m) != nil || m.Pool != t.ID || m.Origin != id || !idPattern.MatchString(id) || !idPattern.MatchString(m.Attempt) {
		return errors.New("副本清理记录与目标不符")
	}
	for _, p := range m.Parts {
		if !idPattern.MatchString(p.Tag) {
			return errors.New("副本分卷标识无效")
		}
	}
	f, err := t.cleanupFiles(ctx)
	if err != nil {
		return err
	}
	defer f.close()
	r := receipt{Origin: id, Attempt: m.Attempt}
	remove := func(name, hash string, limit int64) error {
		if e := checkID(f, t.ID); e != nil {
			return e
		}
		b, e := f.get(name, limit)
		if errors.Is(e, os.ErrNotExist) {
			return nil
		}
		if e != nil {
			return e
		}
		if digest(b) != hash {
			return errors.New("对象内容已变化，停止清理")
		}
		if e = f.check(); e != nil {
			return e
		}
		return unix.Unlinkat(int(f.dir.Fd()), name, 0)
	}
	if err = remove(r.key(), m.Commit, 4096); err != nil {
		return err
	}
	if err = f.dir.Sync(); err != nil {
		return err
	}
	for n, p := range m.Parts {
		if err = remove(r.part(n, p.Tag), p.Sum, partSize); err != nil {
			return err
		}
	}
	if err = remove(r.index(), m.Index, indexLimit); err != nil {
		return err
	}
	if err = f.dir.Sync(); err != nil {
		return err
	}
	if _, err = f.get(r.key(), 4096); !errors.Is(err, os.ErrNotExist) {
		return errors.New("副本提交仍存在或不可核对")
	}
	return checkID(f, t.ID)
}
