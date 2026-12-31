package backup

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

const partSize = 16 << 20
const indexLimit = 256 << 20

type archiveIndex struct {
	Lock   *objectRetention `json:",omitempty"`
	Source commit
	Files  []Entry
	Parts  []archivePart
}
type archivePart struct {
	Sum, Tag string
}
type receipt struct {
	Pool, Origin, Attempt, Index string
	Signature                    []byte
}

func (r receipt) message() []byte {
	return []byte("alinkbackup/archive/v1\x00" + r.Pool + ":" + r.Origin + ":" + r.Attempt + ":" + r.Index)
}
func (r receipt) key() string   { return r.Origin + ".commit" }
func (r receipt) index() string { return r.Origin + "-" + r.Attempt + ".index" }
func (r receipt) part(n int, tag string) string {
	return fmt.Sprintf("%s-%s-%08d.bin", r.Origin, tag, n)
}

type CopyProgress struct {
	ProtectedUntil int64 // Earliest observed expiry across the complete archive.
	LockedThrough  int64 // Latest observed object expiry, used for cleanup.
	Phase          string
	Done, Total    int64
	VerifiedBytes  int64 `json:",omitempty"`
	Entries, Count int
}
type ProgressFunc func(CopyProgress)

func (p ProgressFunc) emit(phase string, n int64, count int, v Version) {
	if p != nil {
		p(CopyProgress{Phase: phase, Done: n, Total: v.Bytes, Entries: count, Count: v.Entries})
	}
}

type archiveWriter struct {
	ctx      context.Context
	o        objects
	r        receipt
	idx      *archiveIndex
	buf      []byte
	written  int64
	free     *uint64
	files    int
	progress ProgressFunc
}

type partWriteError struct {
	number int
	cause  error
}

func (e *partWriteError) Error() string {
	return fmt.Sprintf("分卷 %d 写入失败: %v", e.number, e.cause)
}

func (e *partWriteError) Unwrap() error { return e.cause }

// Charge only fresh writes, including the index and receipt. Probe values are
// estimates, so the caller must also handle errors from the actual write.
func (w *archiveWriter) reserve(size int) error {
	if w.free != nil {
		if *w.free < uint64(size) {
			return errors.New("目标可用空间不足")
		}
		*w.free -= uint64(size)
	}
	return nil
}

func (w *archiveWriter) flush() error {
	if len(w.buf) == 0 {
		return nil
	}
	if err := w.ctx.Err(); err != nil {
		return err
	}
	// Derive the key from this snapshot and part so a retry can validate
	// completed transfers without trusting local checkpoints or object ETags.
	sum := digest(w.buf)
	part := archivePart{Sum: sum, Tag: sum[:32]}
	n := len(w.idx.Parts)
	key := w.r.part(n, part.Tag)
	// A retained orphan from a previous attempt may expire sooner. Never
	// extend or overwrite it implicitly. Allocate a fresh key for this attempt.
	var old []byte
	err := error(os.ErrNotExist)
	if w.idx.Lock == nil {
		old, err = w.o.get(key, partSize)
	} else {
		part.Tag = newID()
		key = w.r.part(n, part.Tag)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("分卷 %d 无法检查: %w", n+1, err)
	}
	if err != nil || digest(old) != sum {
		if err == nil {
			// Keep damaged objects intact. Only the new signed index points to the replacement.
			part.Tag = newID()
			key = w.r.part(n, part.Tag)
		}
		if err := w.reserve(len(w.buf)); err != nil {
			return err
		}
		if err := w.o.put(key, w.buf); err != nil {
			return &partWriteError{number: n + 1, cause: err}
		}
	}
	w.idx.Parts = append(w.idx.Parts, part)
	w.written += int64(len(w.buf))
	w.buf = w.buf[:0]
	w.progress.emit("传输", w.written, w.files, w.idx.Source.Version)
	return nil
}
func (w *archiveWriter) Write(data []byte) (int, error) {
	n := len(data)
	for len(data) > 0 {
		if err := w.ctx.Err(); err != nil {
			return 0, err
		}
		k := min(partSize-len(w.buf), len(data))
		w.buf = append(w.buf, data[:k]...)
		data = data[k:]
		if len(w.buf) == partSize {
			if err := w.flush(); err != nil {
				return 0, err
			}
		}
	}
	return n, nil
}

func (w *archiveWriter) upload(tree string) error {
	root, err := os.OpenRoot(tree)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, e := range w.idx.Files {
		if err = w.ctx.Err(); err != nil {
			return err
		}
		if e.Mode&unix.S_IFMT == unix.S_IFREG {
			// The previous full part flushed before its last file digest
			// was checked. Report completed entries before the next part.
			if len(w.buf) == 0 && w.files > 0 && e.Size > 0 {
				w.progress.emit("传输", w.written, w.files, w.idx.Source.Version)
			}
			f, err := root.OpenFile(string(e.Path), os.O_RDONLY|unix.O_NOFOLLOW, 0)
			if err != nil {
				return err
			}
			h := sha256.New()
			n, err := io.Copy(io.MultiWriter(w, h), io.LimitReader(f, e.Size+1))
			f.Close()
			if err != nil {
				return err
			}
			if n != e.Size || hex.EncodeToString(h.Sum(nil)) != e.SHA256 {
				return errors.New("源文件在复制期间发生变化")
			}
		}
		w.files++
	}
	if len(w.buf) == 0 {
		w.progress.emit("传输", w.written, w.files, w.idx.Source.Version)
		return nil
	}
	return w.flush()
}

type archiveReader struct {
	ctx      context.Context
	o        objects
	r        receipt
	idx      *archiveIndex
	next     int
	buf      []byte
	done     int64
	files    int
	progress ProgressFunc
	onPart   func(int64) error
}

func (a *archiveReader) Read(p []byte) (int, error) {
	if err := a.ctx.Err(); err != nil {
		return 0, err
	}
	v := a.idx.Source.Version
	if len(a.buf) == 0 {
		if a.next >= len(a.idx.Parts) {
			return 0, io.EOF
		}
		size := min(int64(partSize), v.Bytes-a.done)
		part := a.idx.Parts[a.next]
		if !idPattern.MatchString(part.Tag) {
			return 0, errors.New("分卷标识无效")
		}
		data, err := a.o.get(a.r.part(a.next, part.Tag), size)
		if err != nil {
			return 0, fmt.Errorf("分卷 %d 不可读: %w", a.next+1, err)
		}
		if int64(len(data)) != size || digest(data) != part.Sum {
			return 0, fmt.Errorf("分卷 %d 内容摘要或长度不同", a.next+1)
		}
		if a.onPart != nil {
			if err := a.onPart(size); err != nil {
				return 0, err
			}
		}
		a.buf = data
		a.next++
	}
	n := copy(p, a.buf)
	a.buf = a.buf[n:]
	a.done += int64(n)
	if len(a.buf) == 0 {
		a.progress.emit("目标读回校验", a.done, a.files, v)
	}
	return n, nil
}
func (a *archiveReader) verify() error {
	for i, e := range a.idx.Files {
		if err := a.ctx.Err(); err != nil {
			return err
		}
		if e.Mode&unix.S_IFMT == unix.S_IFREG {
			// Read reports bytes before the entry digest is known. Include
			// newly verified entries even if the next part is unreadable.
			if len(a.buf) == 0 && a.files > 0 && e.Size > 0 {
				a.progress.emit("目标读回校验", a.done, a.files, a.idx.Source.Version)
			}
			h := sha256.New()
			n, err := io.CopyN(h, a, e.Size)
			if err != nil {
				return err
			}
			if n != e.Size || hex.EncodeToString(h.Sum(nil)) != e.SHA256 {
				return fmt.Errorf("条目 %d 内容不一致", i+1)
			}
		}
		a.files++
	}
	if a.done != a.idx.Source.Version.Bytes || a.next != len(a.idx.Parts) || len(a.buf) > 0 {
		return errors.New("副本存在额外或缺失数据")
	}
	a.progress.emit("目标读回校验", a.done, a.files, a.idx.Source.Version)
	return nil
}

func difference(want, got []Entry) error {
	for i, e := range want {
		if i >= len(got) {
			return fmt.Errorf("条目 %d 缺失", i+1)
		}
		d := got[i]
		var kind string
		switch {
		case !bytes.Equal(e.Path, d.Path):
			kind = "路径缺失、多余或顺序错误"
		case e.Mode&unix.S_IFMT != d.Mode&unix.S_IFMT:
			kind = "类型"
		case e.Mode != d.Mode:
			kind = "权限"
		case e.UID != d.UID || e.GID != d.GID:
			kind = "属主或属组"
		case e.MtimeNS != d.MtimeNS:
			kind = "修改时间"
		case e.Size != d.Size || e.SHA256 != d.SHA256 || !bytes.Equal(e.Link, d.Link):
			kind = "内容"
		default:
			continue
		}
		return fmt.Errorf("条目 %d %s不一致", i+1, kind)
	}
	if len(got) > len(want) {
		return errors.New("多余条目")
	}
	return nil
}

func readIndex(o objects, r receipt, cfg Config, want []Entry) (*archiveIndex, error) {
	raw, err := o.get(r.index(), indexLimit)
	if err != nil {
		return nil, err
	}
	var idx archiveIndex
	if json.Unmarshal(raw, &idx) != nil {
		return nil, errors.New("目标索引无法解析")
	}
	if want != nil {
		if err := difference(want, idx.Files); err != nil {
			return nil, err
		}
	}
	if digest(raw) != r.Index {
		return nil, errors.New("目标索引摘要不同")
	}
	v := idx.Source.Version
	if len(cfg.Public) != ed25519.PublicKeySize || v.ID != r.Origin || v.Repo != cfg.Repo || !ed25519.Verify(cfg.Public, message(v), idx.Source.Signature) {
		return nil, errors.New("源版本签名或身份不符")
	}
	manifestData, err := manifest(idx.Files)
	if err != nil || digest(manifestData) != v.Digest || len(idx.Files) != v.Entries {
		return nil, errors.New("目标逻辑清单不一致")
	}
	if v.Bytes < 0 || int64(len(idx.Parts)) != (v.Bytes+partSize-1)/partSize {
		return nil, errors.New("分卷数量无效")
	}
	return &idx, nil
}
func readReceipt(o objects, t Target, cfg Config, id string) (receipt, error) {
	var r receipt
	if !idPattern.MatchString(id) {
		return r, errors.New("无效版本标识")
	}
	raw, err := o.get(id+".commit", 4096)
	if err != nil {
		return r, err
	}
	if json.Unmarshal(raw, &r) != nil || r.Pool != t.ID || r.Origin != id || !idPattern.MatchString(r.Attempt) || len(cfg.Public) != ed25519.PublicKeySize || !ed25519.Verify(cfg.Public, r.message(), r.Signature) {
		return r, errors.New("异地提交签名或身份不符")
	}
	return r, nil
}

// Replicate takes a snapshot ID, never a business source or credential.
func (s *Store) Replicate(ctx context.Context, t Target, id string, p ProgressFunc) (Version, error) {
	var empty Version
	if err := s.CheckTarget(t); err != nil {
		return empty, err
	}
	p.emit("读取源版本", 0, 0, empty)
	v, files, err := s.Verify(ctx, id)
	if err != nil {
		return empty, fmt.Errorf("源版本校验失败: %w", err)
	}
	return s.sendArchive(ctx, t, v, files, p)
}

// CopyPoint binds a queue entry to the same signed version even after the
// source pool has gone offline or the primary has expired.
type CopyPoint struct {
	ID, Digest, DataTime string
	Bytes                int64
}

func (v Version) copyPoint() CopyPoint {
	return CopyPoint{v.ID, v.Digest, v.dataTime(), v.Bytes}
}

func (point CopyPoint) check(job string, v Version) error {
	if v.ID != point.ID || v.Job != job || v.Digest != point.Digest {
		return errors.New("源版本标识或摘要不同")
	}
	if v.Bytes != point.Bytes {
		return errors.New("源版本字节数与签名记录不符")
	}
	at, err := ParseTimestamp(point.DataTime)
	if err != nil || !matchesDataTime(at, v.dataTime()) {
		return ErrCopyTime
	}
	return nil
}

var ErrCopyTime = errors.New("源版本数据时间与签名记录不符")

// CopyPinned is used by the dedicated copy worker. Its durable queue row
// protects the snapshot while the main worker owns the catalog connection.
func (s *Store) CopyPinned(ctx context.Context, t Target, job string, point CopyPoint, p ProgressFunc) (Version, error) {
	id := point.ID
	if !idPattern.MatchString(id) {
		return Version{}, errors.New("无效版本标识")
	}
	if err := s.CheckTarget(t); err != nil {
		return Version{}, err
	}
	if err := s.checkPrimary(s.location(id)); err != nil {
		return Version{}, err
	}
	p.emit("读取源版本", 0, 0, Version{})
	v, files, err := s.verifyTree(ctx, s.version(id), id)
	if err != nil {
		return Version{}, errors.New("源版本签名或读回校验失败")
	}
	if err := point.check(job, v); err != nil {
		return Version{}, err
	}
	return s.sendArchive(ctx, t, v, files, p)
}

func (s *Store) sendArchive(ctx context.Context, t Target, v Version, files []Entry, p ProgressFunc) (Version, error) {
	var empty Version
	report, err := t.Probe(ctx, false, s.root(v.Primary))
	if err != nil {
		return empty, err
	}
	o, err := t.open(ctx)
	if err != nil {
		return empty, err
	}
	defer o.close()
	return s.publishArchive(ctx, t, pacedObjects(ctx, o), report, v, files, p)
}

func (s *Store) publishArchive(ctx context.Context, t Target, o objects, report ProbeResult, v Version, files []Entry, p ProgressFunc) (Version, error) {
	var empty Version
	if err := checkID(o, t.ID); err != nil {
		return empty, err
	}
	proof, err := t.startProof(o)
	if err != nil {
		return empty, err
	}
	prior, err := readReceipt(o, t, s.Config, v.ID)
	if err == nil {
		idx, err := readIndex(o, prior, s.Config, files)
		if err != nil {
			return empty, err
		}
		if err := v.copyPoint().check(v.Job, idx.Source.Version); err != nil {
			return empty, err
		}
		a := archiveReader{ctx: ctx, o: o, r: prior, idx: idx, progress: p}
		if err = a.verify(); err != nil {
			return empty, err
		}
		if err = proof.verify(t, idx, true, p); err != nil {
			return empty, err
		}
		if err = t.confirmPublication(ctx, o, prior, idx, p); err != nil {
			return empty, err
		}
		return v, checkID(o, t.ID)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return empty, err
	}
	priv, err := s.signer()
	if err != nil {
		return empty, err
	}
	source, err := readRegular(filepath.Join(s.version(v.ID), "commit.json"))
	if err != nil {
		return empty, err
	}
	idx := archiveIndex{Files: files}
	if proof != nil {
		idx.Lock = &objectRetention{Mode: t.ObjectLockMode, Days: t.ObjectLockDays, Until: proof.deadline}
	}
	if err = json.Unmarshal(source, &idx.Source); err != nil {
		return empty, err
	}
	if err := v.copyPoint().check(v.Job, idx.Source.Version); err != nil {
		return empty, err
	}
	r := receipt{Pool: t.ID, Origin: v.ID, Attempt: newID()}
	p.emit("传输", 0, 0, v)
	writer := archiveWriter{ctx: ctx, o: o, r: r, idx: &idx, progress: p, free: report.Free}
	if err = writer.upload(filepath.Join(s.version(v.ID), "tree")); err != nil {
		return empty, err
	}
	raw, err := json.Marshal(idx)
	if err != nil {
		return empty, err
	}
	if len(raw) > indexLimit {
		return empty, errors.New("目标索引超过 256 MiB")
	}
	r.Index = digest(raw)
	r.Signature = ed25519.Sign(priv, r.message())
	data, err := json.Marshal(r)
	if err != nil {
		return empty, err
	}
	if err = writer.reserve(len(raw) + len(data)); err != nil {
		return empty, err
	}
	if err = o.put(r.index(), raw); err != nil {
		return empty, err
	}
	p.emit("目标读回校验", 0, 0, v)
	fetched, err := readIndex(o, r, s.Config, files)
	if err != nil {
		return empty, err
	}
	a := archiveReader{ctx: ctx, o: o, r: r, idx: fetched, progress: p}
	if err = a.verify(); err != nil {
		return empty, err
	}
	if err = proof.verify(t, fetched, false, p); err != nil {
		return empty, err
	}
	if err = s.checkPrimary(v.Primary); err != nil {
		return empty, err
	}
	if err = checkID(o, t.ID); err != nil {
		return empty, err
	}
	if err = ctx.Err(); err != nil {
		return empty, err
	}
	// Readback is complete, but the receipt has yet to be committed and
	// confirmed. Publication has no measurable byte progress.
	p.emit("发布", 0, 0, Version{})
	putErr := o.put(r.key(), data)
	got, err := readReceipt(o, t, s.Config, v.ID)
	if err != nil {
		return empty, errors.Join(putErr, err)
	}
	if got.Attempt != r.Attempt || got.Index != r.Index {
		return empty, errors.New("目标提交冲突，请重新核验")
	}
	if err = proof.verify(t, fetched, true, p); err != nil {
		return empty, err
	}
	if err = t.confirmPublication(ctx, o, r, fetched, p); err != nil {
		return empty, err
	}
	return v, checkID(o, t.ID)
}

// A visible receipt can follow a lost acknowledgement or a failed directory
// sync. Confirm it again before accepting a retry, even without the primary.
func (t Target) confirmPublication(ctx context.Context, o objects, r receipt, idx *archiveIndex, p ProgressFunc) error {
	if t.Driver == "sftp" {
		if p != nil {
			p(CopyProgress{Phase: "确认 SFTP 文件和目录落盘"})
		}
		return t.sftpBarrier(ctx, nil, r, idx)
	}
	if paced, ok := o.(pacedStore); ok {
		o = paced.objects
	}
	if f, ok := o.(*fileObjects); ok {
		return f.dir.Sync()
	}
	return nil
}

// ReadArchive verifies and optionally restores without opening the primary pool.
func (t Target) ReadArchive(ctx context.Context, trust, id, dest string, owners bool) (any, error) {
	return t.ReadArchiveFrom(ctx, trust, "", id, dest, owners)
}
func (t Target) ReadArchiveFrom(ctx context.Context, file, key, id, dest string, owners bool) (any, error) {
	cfg, err := RecoveryConfig(file, key)
	if err != nil {
		return nil, err
	}
	return t.readArchive(ctx, cfg, id, dest, owners, nil, archiveRead)
}

var errNoReceipt = errors.New("目标尚无发布记录")

// ReconcileCopy accepts a previously committed upload only after verifying it
// independently. Only absence of the receipt permits another upload. Missing
// indexes, parts, or pool markers must not trigger writes.
func (t Target) ReconcileCopy(ctx context.Context, cfg Config, job string, point CopyPoint, p ProgressFunc) (bool, error) {
	result, err := t.readArchive(ctx, cfg, point.ID, "", false, p, archiveReconcile)
	if err == nil {
		err = point.check(job, result.(Version))
	}
	if errors.Is(err, errNoReceipt) {
		return false, nil
	}
	return err == nil, err
}

// Recheck needs only the trusted public configuration, even after primary expiry.
func (t Target) Recheck(ctx context.Context, cfg Config, job string, point CopyPoint, p ProgressFunc) error {
	result, err := t.readArchive(ctx, cfg, point.ID, "", false, p, archiveRecheck)
	if err != nil {
		return err
	}
	return point.check(job, result.(Version))
}

type archiveMode uint8

const (
	archiveRead archiveMode = iota
	archiveRecheck
	archiveReconcile
)

func (t Target) readArchive(ctx context.Context, cfg Config, id, dest string, owners bool, p ProgressFunc, mode archiveMode) (any, error) {
	checkLock := mode != archiveRead
	o, err := t.open(ctx)
	if err != nil {
		return nil, err
	}
	defer o.close()
	var proof *lockProof
	if checkLock {
		proof, err = t.startProof(o)
		if err != nil {
			return nil, err
		}
	}
	o = pacedObjects(ctx, o)
	if err = checkID(o, t.ID); err != nil {
		return nil, err
	}
	r, err := readReceipt(o, t, cfg, id)
	if checkLock && errors.Is(err, os.ErrNotExist) {
		return nil, errors.Join(errNoReceipt, err)
	}
	if err != nil {
		return nil, err
	}
	idx, err := readIndex(o, r, cfg, nil)
	if err != nil {
		return nil, err
	}
	a := archiveReader{ctx: ctx, o: o, r: r, idx: idx, progress: p}
	if dest == "" {
		p.emit("目标读回校验", 0, 0, idx.Source.Version)
		if err = a.verify(); err != nil {
			return nil, err
		}
		if err = proof.verify(t, idx, true, p); err != nil {
			return nil, err
		}
		if mode == archiveReconcile {
			if err = t.confirmPublication(ctx, o, r, idx, p); err != nil {
				return nil, err
			}
		}
		return idx.Source.Version, checkID(o, t.ID)
	}
	dest, err = canonical(dest)
	if err != nil {
		return nil, err
	}
	if err = t.CheckPaths(dest); err != nil {
		return nil, err
	}
	if cfg.overlapsPrimary(dest) {
		return nil, errors.New("恢复位置与原存储池重叠")
	}
	if _, err = os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("需要新的隔离恢复目录")
	}
	return restoreTree(ctx, id, idx.Files, "", dest, owners, func(path string, e Entry, stamp *reviewStamp) error {
		return writeFileContext(ctx, io.LimitReader(&a, e.Size), path, e, stamp)
	})
}
