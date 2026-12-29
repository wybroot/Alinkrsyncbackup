package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Target contains server-side references only. Never serialize it into HTTP responses.
type Target struct {
	Driver, ID, Root, Mount, Share            string
	Host, User, Identity, KnownHosts          string
	Port                                      int
	Endpoint, Region, Bucket, Credentials, CA string
	ObjectLockMode                            string `json:",omitempty"`
	ObjectLockDays                            int    `json:",omitempty"`
}

func (t Target) Fingerprint() string { b, _ := json.Marshal(t); return digest(b) }
func LoadTargets(path string) (map[string]Target, error) {
	data, err := readRegular(path)
	if err != nil {
		return nil, err
	}
	var ts map[string]Target
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err = dec.Decode(&ts); err != nil || dec.Decode(new(any)) != io.EOF || len(ts) == 0 {
		return nil, errors.New("目标池配置无效")
	}
	ids := map[string]bool{}
	for name, t := range ts {
		if !jobPattern.MatchString(name) || t.ID != "" && (!idPattern.MatchString(t.ID) || ids[t.ID]) {
			return nil, errors.New("目标池名称或标识无效、重复")
		}
		ids[t.ID] = true
		if err := t.Validate(); err != nil {
			return nil, err
		}
	}
	return ts, nil
}
func (t Target) validateLock() error {
	if t.ObjectLockMode == "" && t.ObjectLockDays == 0 {
		return nil
	}
	if t.Driver != "s3" || (t.ObjectLockMode != "GOVERNANCE" && t.ObjectLockMode != "COMPLIANCE") || t.ObjectLockDays < 1 || t.ObjectLockDays > 3650 {
		return errors.New("S3 Object Lock 需要 GOVERNANCE 或 COMPLIANCE 模式及 1 至 3650 天保留期")
	}
	return nil
}
func (t Target) Validate() error {
	if e := t.validateLock(); e != nil {
		return e
	}
	switch t.Driver {
	case "local", "nas":
		if t.Root == "/" || !filepath.IsAbs(t.Root) || filepath.Clean(t.Root) != t.Root {
			return errors.New("需要独立的目标绝对路径")
		}
		if t.Driver == "nas" && (!filepath.IsAbs(t.Mount) || t.Share == "" || !(t.Root == t.Mount || strings.HasPrefix(t.Root, t.Mount+"/"))) {
			return errors.New("请指定 NAS 的挂载点和共享标识")
		}
	case "sftp", "s3":
		if err := t.validateRemote(); err != nil {
			return err
		}
	default:
		return errors.New("无效的目标池类型")
	}
	return nil
}
func (t Target) CheckPaths(paths ...string) error {
	if t.Driver != "local" && t.Driver != "nas" {
		return nil
	}
	for _, path := range paths {
		if path != "" && overlap(filepath.Clean(path), t.Root) {
			return errors.New("目标池不能与来源、主池或控制目录重叠")
		}
	}
	return nil
}
func (s *Store) CheckTarget(t Target) error {
	if t.ID == s.Repo {
		return errors.New("禁止复制到原仓库")
	}
	for _, p := range s.Primaries {
		if err := t.CheckPaths(p.Root); err != nil {
			return err
		}
	}
	return t.CheckPaths(s.Pool, s.state)
}

type objects interface {
	get(string, int64) ([]byte, error)
	put(string, []byte) error
	dropProbe(string) error
	close()
}

const marker = "alink-archive.id"

func readMountInfo() ([]byte, error) { return os.ReadFile("/proc/self/mountinfo") }

func (t Target) open(ctx context.Context) (objects, error) {
	if e := t.validateLock(); e != nil {
		return nil, e
	}
	if t.Driver == "s3" || t.Driver == "sftp" {
		return t.remote(ctx)
	}
	if t.Driver != "nas" && t.Driver != "local" {
		return nil, errors.New("未知驱动")
	}
	if t.Driver == "nas" {
		data, err := readMountInfo()
		if err != nil {
			return nil, err
		}
		if !matchesMount(string(data), t.Mount, t.Share, "") {
			return nil, errors.New("NAS 未挂载或共享不匹配")
		}
	}
	real, err := filepath.EvalSymlinks(t.Root)
	if err != nil || real != t.Root {
		return nil, errors.New("目标根缺失或包含符号链接")
	}
	dir, err := os.Open(t.Root)
	if err != nil {
		return nil, err
	}
	f := &fileObjects{dir: dir, ctx: ctx, target: t, mountInfo: readMountInfo}
	if err = f.check(); err != nil {
		dir.Close()
		return nil, err
	}
	if t.Driver == "nas" {
		var stat unix.Statfs_t
		if err = unix.Fstatfs(int(dir.Fd()), &stat); err != nil {
			dir.Close()
			return nil, err
		}
		f.nfs = stat.Type == unix.NFS_SUPER_MAGIC
	}
	return f, nil
}

// Linux mountinfo quotes these characters as octal escapes. Decode in one
// pass so a literal backslash followed by digits stays literal.
var mountEscapes = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)

func matchesMount(data, mount, share, mountID string) bool {
	found := false
	for _, line := range strings.Split(data, "\n") {
		a, b, ok := strings.Cut(line, " - ")
		pre, post := strings.Fields(a), strings.Fields(b)
		if !ok || len(pre) < 6 || len(post) < 2 || mountEscapes.Replace(pre[4]) != mount {
			continue
		}
		if found || mountEscapes.Replace(post[1]) != share || mountID != "" && pre[0] != mountID {
			return false
		}
		switch post[0] {
		case "nfs", "nfs4", "cifs", "smb3":
			found = true
		default:
			return false
		}
	}
	return found
}

type fileObjects struct {
	dir       *os.File
	ctx       context.Context
	target    Target
	mountInfo func() ([]byte, error)
	nfs       bool
}

func (f *fileObjects) close() { f.dir.Close() }
func (f *fileObjects) check() error {
	if err := f.ctx.Err(); err != nil {
		return err
	}
	st, err := f.dir.Stat()
	if err != nil {
		return err
	}
	cur, err := os.Lstat(f.target.Root)
	if err != nil || !st.IsDir() || !os.SameFile(st, cur) {
		return errors.New("目标池已切换")
	}
	if f.target.Driver == "nas" {
		var stat unix.Statx_t
		if err := unix.Statx(int(f.dir.Fd()), "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID, &stat); err != nil || stat.Mask&unix.STATX_MNT_ID == 0 {
			return errors.New("NAS 无法核对挂载 ID")
		}
		var current unix.Statx_t
		if err := unix.Statx(unix.AT_FDCWD, f.target.Root, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID, &current); err != nil || current.Mask&unix.STATX_MNT_ID == 0 || current.Mnt_id != stat.Mnt_id {
			return errors.New("NAS 目标路径的挂载 ID 已变化")
		}
		data, e := f.mountInfo()
		if e != nil || !matchesMount(string(data), f.target.Mount, f.target.Share, strconv.FormatUint(stat.Mnt_id, 10)) {
			return errors.New("NAS 挂载已变更")
		}
	}
	return nil
}
func (f *fileObjects) get(key string, limit int64) ([]byte, error) {
	if err := f.check(); err != nil {
		return nil, err
	}
	flags := unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
	// A same-size, same-mtime server-side rewrite can leave the NFS
	// page cache stale even with actimeo=0. Fail closed on direct I/O
	// errors. Linux NFS supports unaligned reads including tiny receipts.
	if f.nfs {
		flags |= unix.O_DIRECT
	}
	fd, err := unix.Openat(int(f.dir.Fd()), key, flags, 0)
	if err != nil {
		if f.target.Driver == "nas" && errors.Is(err, os.ErrNotExist) {
			if verify := f.check(); verify != nil {
				return nil, verify
			}
		}
		return nil, err
	}
	in := os.NewFile(uintptr(fd), key)
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > limit {
		return nil, errors.New("目标对象类型或大小异常")
	}
	data, err := readBounded(in, limit)
	if err != nil {
		return nil, err
	}
	if f.target.Driver == "nas" {
		if err = f.check(); err != nil {
			return nil, err
		}
	}
	return data, nil
}
func readBounded(in io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(in, limit+1))
	if int64(len(data)) > limit {
		return nil, errors.New("目标对象超过预期大小")
	}
	return data, err
}
func (f *fileObjects) put(key string, data []byte) error {
	if err := f.check(); err != nil {
		return err
	}
	dir := int(f.dir.Fd())
	tmp := ".tmp-" + newID()
	fd, err := unix.Openat(dir, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	defer unix.Unlinkat(dir, tmp, 0)
	out := os.NewFile(uintptr(fd), tmp)
	_, err = out.Write(data)
	if err = errors.Join(err, out.Sync(), out.Close()); err != nil {
		return err
	}
	if err = f.check(); err != nil {
		return err
	}
	if err = publishObject(dir, tmp, key, f.target.Driver == "nas"); err != nil {
		return err
	}
	if err = f.dir.Sync(); err != nil {
		return err
	}
	if f.target.Driver == "nas" {
		return f.check()
	}
	return nil
}

// Linux NFS clients can reject RENAME_NOREPLACE. A hard link publishes
// the same fully synced inode without replacing an existing object. The
// caller always unlinks the private temporary name, even on failure.
func publishObject(dir int, tmp, key string, nas bool) error {
	err := unix.Renameat2(dir, tmp, dir, key, unix.RENAME_NOREPLACE)
	if nas && (errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOSYS)) {
		return linkObject(dir, tmp, key)
	}
	return err
}
func linkObject(dir int, tmp, key string) error {
	if err := unix.Linkat(dir, tmp, dir, key, 0); err != nil {
		return fmt.Errorf("NAS 无法以硬链接发布对象，已保留已有内容: %w", err)
	}
	return nil
}

func (f *fileObjects) dropProbe(k string) error {
	if !strings.HasPrefix(k, "probe-") {
		return errors.New("拒绝删除非探测对象")
	}
	if err := f.check(); err != nil {
		return err
	}
	return unix.Unlinkat(int(f.dir.Fd()), k, 0)
}
func checkID(o objects, id string) error {
	if !idPattern.MatchString(id) {
		return errors.New("请先初始化并登记池标识")
	}
	data, err := o.get(marker, 64)
	if err != nil || string(data) != id {
		if failure := RemoteFailure(err); failure != nil {
			return failure
		}
		return errors.New("目标池标识不符或不可访问")
	}
	return nil
}

// CheckIdentity only reads the existing marker. Unlike Probe it grants no
// evidence of write access and cannot register a new destination.
func (t Target) CheckIdentity(ctx context.Context) error {
	if !idPattern.MatchString(t.ID) {
		return errors.New("目标池尚未登记")
	}
	o, err := t.open(ctx)
	if err != nil {
		return err
	}
	defer o.close()
	return checkID(o, t.ID)
}

// A failed write can have created the probe even when its acknowledgement
// was lost. Identify the attempt without claiming the object still exists.
type probeObjectError struct {
	key       string
	operation string
	cause     error
}

func (e *probeObjectError) Error() string {
	msg := e.operation + "，请核对探测对象 " + e.key
	if failure := RemoteFailure(e.cause); failure != nil {
		msg += "。" + failure.Error()
	}
	return msg
}
func (e *probeObjectError) Unwrap() error { return e.cause }

type ProbeResult struct {
	ID, Driver, Placement string
	Free                  *uint64
	Total                 *uint64
}

func (t Target) Probe(ctx context.Context, init bool, primary string) (ProbeResult, error) {
	return t.probe(ctx, init, primary, PoolReservation{}, false)
}

// PoolReservation binds a web registration to the marker and, when locked,
// the exact deadline saved before its most recent conditional write.
type PoolReservation struct {
	ID           string
	LockUntil    int64
	SaveDeadline func(int64) error
}

// Register resumes only the exact repository ID reserved before writing.
func (t Target) Register(ctx context.Context, primary string, reserved PoolReservation) (ProbeResult, error) {
	if !idPattern.MatchString(reserved.ID) || t.ID != "" || t.ObjectLockMode != "" && reserved.SaveDeadline == nil {
		return ProbeResult{}, errors.New("目标池登记标识无效")
	}
	return t.probe(ctx, true, primary, reserved, false)
}

// Preview tests a new pool without publishing a repository marker.
func (t Target) Preview(ctx context.Context, primary string) (ProbeResult, error) {
	return t.probe(ctx, true, primary, PoolReservation{}, true)
}

func (t Target) probe(ctx context.Context, init bool, primary string, reserved PoolReservation, preview bool) (ProbeResult, error) {
	report := ProbeResult{Driver: t.Driver, ID: t.ID, Placement: "独立存储，物理位置待核对"}
	o, err := t.open(ctx)
	if err != nil {
		return report, err
	}
	defer o.close()
	if init && reserved.ID != "" {
		if t.ObjectLockMode != "" {
			err = o.(*remoteObjects).checkLockedMarker(reserved.ID, reserved.LockUntil)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return report, err
			}
		} else {
			err = checkID(o, reserved.ID)
		}
		if err == nil {
			init = false
			report.ID = reserved.ID
		}
	}
	if init {
		if t.ID != "" {
			return report, errors.New("新池初始化时请留空 ID")
		}
		if f, ok := o.(*fileObjects); ok {
			list, err := f.dir.ReadDir(1)
			if err != nil && err != io.EOF {
				return report, errors.New("无法读取目标目录，请核对目录权限和存储挂载")
			}
			if len(list) != 0 || err != io.EOF {
				return report, errors.New("请使用已有的空目录")
			}
		}
		if _, err := o.get(marker, 64); !errors.Is(err, os.ErrNotExist) {
			if failure := RemoteFailure(err); failure != nil {
				return report, failure
			}
			return report, errors.New("目标已有标识或无法确认目标空闲")
		}
		report.ID = reserved.ID
		if report.ID == "" && !preview {
			report.ID = newID()
		}
	} else if reserved.ID == "" {
		if err = checkID(o, report.ID); err != nil {
			return report, err
		}
	}
	if t.ObjectLockMode != "" {
		// An ordinary write/delete probe can leave retained test objects behind.
		if _, err = o.(*remoteObjects).run("capabilities", "", nil, 0); err != nil {
			if failure := RemoteFailure(err); failure != nil {
				return report, failure
			}
			return report, ErrObjectLock
		}
		report.Placement = "桶版本控制与 Object Lock 已启用，写入时核验保留期"
	} else {
		k := "probe-" + newID()
		if err = o.put(k, []byte(k)); err != nil {
			return report, &probeObjectError{key: k, operation: "试写失败", cause: err}
		}
		var conflict error
		if t.Driver == "s3" {
			conflict = o.put(k, []byte("overwrite"))
		}
		data, readErr := o.get(k, 128)
		if err = o.dropProbe(k); err != nil {
			return report, &probeObjectError{key: k, operation: "清理失败", cause: err}
		}
		if t.Driver == "s3" && !errors.Is(conflict, os.ErrExist) {
			if failure := RemoteFailure(conflict); failure != nil {
				return report, failure
			}
			return report, errors.New("S3 未确认条件写入冲突")
		}
		if readErr != nil || string(data) != k {
			if failure := RemoteFailure(readErr); failure != nil {
				return report, failure
			}
			return report, errors.New("探测读回失败")
		}
	}
	if init && !preview {
		// Confirm directory fsync support before creating a persistent marker.
		if err = t.sftpBarrier(ctx, nil, receipt{}, nil); err != nil {
			return report, err
		}
		if t.ObjectLockMode != "" && reserved.ID != "" {
			if err := reserved.SaveDeadline(o.(*remoteObjects).until); err != nil {
				return report, err
			}
		}
		putErr := o.put(marker, []byte(report.ID))
		if t.ObjectLockMode != "" {
			err = o.(*remoteObjects).confirmNewMarker(report.ID, putErr)
		} else if err = checkID(o, report.ID); err != nil {
			err = errors.Join(putErr, err)
		}
		if err != nil {
			return report, fmt.Errorf("初始化目标池失败: %w", err)
		}
	}
	if err = t.sftpBarrier(ctx, &report, receipt{}, nil); err != nil {
		return report, err
	}
	if f, ok := o.(*fileObjects); ok {
		if err = f.dir.Sync(); err != nil {
			return report, err
		}
		var stat unix.Statfs_t
		if unix.Fstatfs(int(f.dir.Fd()), &stat) == nil {
			free := stat.Bavail * uint64(stat.Bsize)
			report.Free = &free
			total := stat.Blocks * uint64(stat.Bsize)
			report.Total = &total
		}
		var src, dst unix.Stat_t
		if unix.Stat(primary, &src) == nil && unix.Fstat(int(f.dir.Fd()), &dst) == nil && src.Dev == dst.Dev {
			report.Placement = "同设备本地副本"
		}
	}
	return report, nil
}
