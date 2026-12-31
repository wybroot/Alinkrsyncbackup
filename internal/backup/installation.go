package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

type fileState struct {
	Device, Inode  uint64
	Mode, UID, GID uint32
	Time           int64
	Hash           string
}
type move struct {
	Entry        Entry
	Name, Action string
	Old, New     fileState
}
type installation struct {
	AgentPolicy
	Delivery
	root, work   int
	previewRoot  fileState
	journalStamp reviewStamp
	payload      []reviewStamp
	dir          string
	result       *DeliveryReport
	moves        []move
	parents      map[string]*fileState
	warnings     int
}

var journalChanged = errors.New("回退记录已变化或无法读回，已停止，请保留工作目录并核对已写项")
var changed = errors.New("目标有变动，已停止，请核对已写项并重新预览")

// Every parent is resolved beneath the pinned target. Never descend through a
// symlink or into another mount, including bind mounts.
func beneath(root int, path string, flags int) (int, error) {
	return unix.Openat2(root, path, &unix.OpenHow{Flags: uint64(flags | unix.O_CLOEXEC), Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV})
}
func directory(root int, path string) (int, error) {
	return beneath(root, path, unix.O_RDONLY|unix.O_DIRECTORY)
}

// An alternate name must be absent. Never read a file that another writer
// may have put there since preview.
func checkAlternateName(root int, name string) error {
	fd, err := beneath(root, name, unix.O_PATH|unix.O_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	unix.Close(fd)
	return unix.EEXIST
}

func stateAt(ctx context.Context, root int, name string) (fileState, error) {
	return observeState(ctx, root, name, nil)
}

// Observe the exact object opened for hashing. The stamp is local to this
// operation: ctime changes on rename and is not part of the durable journal.
func observeState(ctx context.Context, root int, name string, stamp *reviewStamp) (fileState, error) {
	var s fileState
	fd, err := beneath(root, name, unix.O_RDONLY|unix.O_NONBLOCK)
	if errors.Is(err, unix.ENOENT) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	f := os.NewFile(uintptr(fd), name)
	defer f.Close()
	var st unix.Stat_t
	if err = unix.Fstat(fd, &st); err != nil {
		return s, err
	}
	if stamp != nil {
		*stamp = stampRestored(&st)
	}
	s = fileState{Device: uint64(st.Dev), Inode: st.Ino, Mode: st.Mode, UID: st.Uid, GID: st.Gid, Time: st.Mtim.Nano()}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
	case unix.S_IFREG:
		h := sha256.New()
		if _, err = io.Copy(h, readbackReader{ctx, f}); err != nil {
			return s, err
		}
		s.Hash = hex.EncodeToString(h.Sum(nil))
	default:
		return s, errors.New("目标存在特殊文件，拒绝写入")
	}
	return s, nil
}
func (i *installation) plan(ctx context.Context, entries []Entry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r := i.result
	if len(entries) == 0 {
		return errors.New("没有可恢复的条目")
	}
	var stat unix.Statfs_t
	if err := unix.Fstatfs(i.root, &stat); err != nil {
		return err
	}
	total, free, ok := volumeBytes(stat)
	if !ok || stat.Files > 0 && stat.Ffree > stat.Files {
		return errors.New("无法核对目标空间或 inode")
	}
	r.Free = free
	blockSize := total / stat.Blocks
	blocks := stat.Bavail
	inodes := uint64(2) // Staging directory and rollback journal.
	if i.Isolated {
		inodes++ // The payload directory becomes the published root.
	}
	root, err := stateAt(ctx, i.root, ".")
	if err != nil {
		return err
	}
	if unix.Faccessat(i.root, ".", unix.W_OK|unix.X_OK, unix.AT_EACCESS) != nil {
		return errors.New("恢复根不可写")
	}
	if i.Isolated {
		if s, err := stateAt(ctx, i.root, i.ID); err != nil || s.Inode != 0 {
			return changed
		}
	}
	names := map[string]bool{}
	replacements := 0
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		path := string(e.Path)
		if !utf8.ValidString(path) || !filepath.IsLocal(path) || path == "." || path != filepath.Clean(path) || e.Size < 0 {
			return errors.New("恢复路径或长度无效")
		}
		name := path
		if names[name] {
			return errors.New("恢复目标重名")
		}
		names[name] = true
		var old fileState
		if !i.Isolated {
			old, err = stateAt(ctx, i.root, name)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				return fmt.Errorf("无法安全打开 %q，请检查链接、挂载和权限", name)
			}
		}
		m := move{Entry: e, Name: name, Action: "create", Old: old}
		switch e.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			if old.Inode != 0 {
				if old.Mode&unix.S_IFMT != unix.S_IFDIR {
					return errors.New("目录与目标文件冲突")
				}
				m.Action = "merge"
				if unix.Faccessat(i.root, name, unix.W_OK|unix.X_OK, unix.AT_EACCESS) != nil {
					return errors.New("已有目录不可写")
				}
			}
		case unix.S_IFLNK:
			// Never reserve a rename or promise an overwrite for a link
			// that will be skipped on the live target.
			m.Action = "skip"
			if old.Inode != 0 {
				if old.Mode&unix.S_IFMT != unix.S_IFREG {
					return errors.New("文件与目标目录冲突")
				}
				r.Conflicts++
				r.note(fmt.Sprintf("%q 重名 · 在线恢复跳过链接", name))
			} else {
				r.note(fmt.Sprintf("%q 在线恢复跳过链接", name))
			}
		case unix.S_IFREG:
			if e.Size > math.MaxInt64-r.Bytes {
				return errors.New("恢复文件总大小异常")
			}
			r.Bytes += e.Size
			if old.Inode != 0 {
				if old.Mode&unix.S_IFMT != unix.S_IFREG {
					return errors.New("文件与目标目录冲突")
				}
				r.Conflicts++
				m.Action = i.Policy
				if m.Action == "replace" {
					replacements++
				}
				if m.Action == "rename" {
					m.Name = name + ".restored-" + i.ID
					err := checkAlternateName(i.root, m.Name)
					if errors.Is(err, unix.ENAMETOOLONG) {
						return fmt.Errorf("%q 添加另存后缀后文件名或路径过长，请选择隔离目录恢复", name)
					}
					if err != nil || names[m.Name] {
						return errors.New("另存文件名冲突")
					}
					names[m.Name] = true
					r.note(fmt.Sprintf("%q 重名 · 另存为 %q", name, m.Name))
				} else {
					r.note(fmt.Sprintf("%q 重名 · %s", name, map[string]string{"skip": "跳过", "replace": "覆盖"}[m.Action]))
				}
			}
		default:
			return errors.New("不支持的文件类型")
		}
		// Bytes describes the whole selection. Skipped files travel over
		// the stream but are discarded without creating a staging file.
		switch m.Action {
		case "skip":
			r.Skipped++
		case "merge":
			// Keep the existing directory.
		default:
			inodes++
			if e.Size > 0 && e.Mode&unix.S_IFMT == unix.S_IFREG {
				required := 1 + uint64(e.Size-1)/blockSize
				if required >= blocks { // Leave at least one block for the journal.
					return errors.New("目标空间或 inode 不足")
				}
				blocks -= required
			}
		}
		i.moves = append(i.moves, m)
	}
	if blocks == 0 || stat.Files > 0 && stat.Ffree < inodes {
		return errors.New("目标空间或 inode 不足")
	}
	r.Items = len(i.moves)
	r.Rollback = i.dir
	if i.Policy == "replace" {
		// A skipped link is a name conflict but never has a rollback slot.
		r.Replacements = &replacements
		if replacements == 0 {
			r.Rollback = ""
		}
	}
	i.previewRoot = root
	before, err := planDigest(i.AgentPolicy, root, i.moves, i.Policy)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	r.Before = before
	return nil
}

// Bind the new journal format to the signed preview. A missing Root in a
// current record must never silently downgrade it to RC1 validation.
const rollbackPrefix = "r2:"

func planDigest(policy AgentPolicy, root fileState, moves []move, action string) (string, error) {
	raw, err := json.Marshal([]any{policy, root, moves})
	if err != nil {
		return "", err
	}
	if action == "replace" {
		return rollbackPrefix + digest(raw), nil
	}
	return digest(raw), nil
}

// Keep the rollback journal and staged files together even if a configured
// directory moves during the transfer. Only publish under the original names.
func (i *installation) parentsCurrent() bool {
	return archiveRootCurrent(i.root, i.Root) && archiveRootCurrent(i.work, i.Work)
}

func (i *installation) current(stage int) bool {
	return i.parentsCurrent() && archiveRootCurrent(stage, i.dir)
}

// Revalidate the journal name before each live change, including undo.
// A readable descriptor can outlive the record needed by the next process.
func (i *installation) checkLive(stage int) error {
	if !i.current(stage) {
		return changed
	}
	if i.journalStamp.mode != 0 && !i.journalStamp.current(stage, "journal.json") {
		return journalChanged
	}
	return nil
}

func (i *installation) preflightLive(ctx context.Context, fd int, raw []byte, slots []reviewStamp) error {
	// The transfer may have taken hours. Check every precondition again
	// before exposing even the first file. Individual swaps recheck too.
	for _, m := range i.moves {
		st, e := stateAt(ctx, i.root, string(m.Entry.Path))
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if e != nil || st != m.Old {
			return changed
		}
		if m.Action == "rename" && checkAlternateName(i.root, m.Name) != nil {
			return changed
		}
	}
	// The journal must be recoverable before the first live change,
	// even when a create precedes the first replacement in the plan.
	if i.Policy == "replace" {
		onDisk, err := observeState(ctx, fd, "journal.json", &i.journalStamp)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || onDisk.Hash != digest(raw) {
			return journalChanged
		}
	}
	for n, stamp := range slots {
		if err := ctx.Err(); err != nil {
			return err
		}
		if stamp.mode != 0 && !stamp.current(fd, fmt.Sprint(n)) {
			return changed
		}
	}
	return i.checkLive(fd)
}

func (i *installation) apply(ctx context.Context, in io.Reader) error {
	if !i.parentsCurrent() {
		return changed
	}
	if err := unix.Mkdirat(i.work, i.ID, 0700); err != nil {
		return errors.New("计划已使用或回退目录不可写")
	}
	if err := unix.Fsync(i.work); err != nil {
		return err
	}
	fd, err := directory(i.work, i.ID)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	stage := dirFDPath(fd)
	var slots []reviewStamp
	if !i.Isolated {
		slots = make([]reviewStamp, len(i.moves))
	}
	for n := range i.moves {
		if err = ctx.Err(); err != nil {
			return err
		}
		m := &i.moves[n]
		if m.Entry.Mode&unix.S_IFMT != unix.S_IFREG {
			continue
		}
		slot := fmt.Sprint(n)
		path := filepath.Join(stage, slot)
		if m.Action == "skip" {
			if _, err = io.CopyN(io.Discard, readbackReader{ctx, in}, m.Entry.Size); err != nil {
				return err
			}
			continue
		}
		if err = writeFileContext(ctx, io.LimitReader(in, m.Entry.Size), path, m.Entry, nil); err != nil {
			return err
		}
		if err = metadata(path, m.Entry, i.Delivery.Owners); err != nil {
			i.warn(m.Name, err)
		}
		var stamp *reviewStamp
		if !i.Isolated {
			stamp = &slots[n]
		}
		m.New, err = observeState(ctx, fd, slot, stamp)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil ||
			m.New.Hash != m.Entry.SHA256 {
			return errors.New("暂存内容无法读回")
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Persist the full intended exchange before making any business change.
	// After a crash the two inode/hash pairs unambiguously identify its outcome.
	raw, err := json.Marshal(journal{Request: i.Delivery, Moves: i.moves, Root: &i.previewRoot})
	if err != nil {
		return err
	}
	if err = writeNew(filepath.Join(stage, "journal.json"), raw); err != nil {
		return err
	}
	if err = unix.Fsync(fd); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if !i.current(fd) {
		return changed
	}
	if !i.Isolated {
		if err := i.preflightLive(ctx, fd, raw, slots); err != nil {
			return err
		}
	}
	dest := i.root
	var children map[string]int
	if i.Isolated {
		i.payload = make([]reviewStamp, len(i.moves))
		children = make(map[string]int)
		if err = unix.Mkdirat(fd, "payload", 0700); err != nil {
			return err
		}
		dest, err = directory(fd, "payload")
		if err != nil {
			return err
		}
		defer unix.Close(dest)
	}
	i.parents = installParents(i.moves)
	staged := 0
	for n, m := range i.moves {
		if err = ctx.Err(); err != nil {
			return err
		}
		switch m.Action {
		case "skip", "merge":
			continue
		}
		if err = i.applyMove(ctx, dest, fd, n); err != nil {
			return err
		}
		if i.Isolated {
			children[filepath.Dir(m.Name)]++
			staged++
		}
	}
	for n := len(i.moves) - 1; n >= 0; n-- {
		m := i.moves[n]
		if m.Entry.Mode&unix.S_IFMT != unix.S_IFDIR {
			continue
		}
		if m.Action == "merge" {
			s, err := stateAt(ctx, dest, m.Name)
			if err != nil || s.Device != m.Old.Device || s.Inode != m.Old.Inode || s.Mode&unix.S_IFMT != unix.S_IFDIR {
				return changed
			}
			if diff := attributeDifference(m.Entry, s, false, "合并已有目录，保留目标目录属性"); diff != nil {
				i.warn(m.Name, diff)
			}
			continue
		}
		if i.Isolated {
			// Count children before applying restrictive directory modes.
			i.payload[n], err = checkStagedDirectory(ctx, dest, m.Name, children[m.Name])
			if err != nil {
				return err
			}
		} else if err := i.checkLive(fd); err != nil {
			return err
		}
		if err = dirMeta(dest, m, i.Delivery.Owners, i.payloadStamp(n)); err != nil {
			if errors.Is(err, changed) || errors.Is(err, ErrRestoreStageChanged) {
				return fmt.Errorf("设置目录 %q 属性失败: %w", m.Name, err)
			}
			i.warn(m.Name, err)
		}
	}
	if i.Isolated {
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = unix.Fsync(dest); err != nil {
			return err
		}
		if err = i.verifyPayload(ctx, dest, children["."]); err != nil {
			return err
		}
		if !i.current(fd) || !archiveRootCurrent(dest, filepath.Join(stage, "payload")) {
			return changed
		}
		if err = unix.Renameat2(fd, "payload", i.root, i.ID, unix.RENAME_NOREPLACE); err != nil {
			return err
		}
		i.result.Written = staged
		err = errors.Join(unix.Fsync(i.root), unix.Fsync(fd))
		if !i.current(fd) || !archiveRootCurrent(dest, filepath.Join(i.Root, i.ID)) {
			return errors.Join(ErrRestorePublishedChanged, err)
		}
		if err != nil {
			return fmt.Errorf("隔离目录已发布，但目录同步失败，请核对恢复结果: %w", err)
		}
	} else if err := i.checkLive(fd); err != nil {
		return err
	}
	i.result.State = "succeeded"
	if i.result.Skipped > 0 {
		i.result.State = "partial"
	}
	return nil
}

func (i *installation) payloadStamp(n int) *reviewStamp {
	if !i.Isolated {
		return nil
	}
	return &i.payload[n]
}

// The receiver has already hashed each installed file. Recheck the same
// objects just before publishing without rereading all file contents.
func (i *installation) verifyPayload(ctx context.Context, dest, children int) error {
	root, err := checkStagedDirectory(ctx, dest, ".", children)
	if err != nil {
		return err
	}
	for n, m := range i.moves {
		if err := ctx.Err(); err != nil {
			return err
		}
		if m.Action != "skip" && !i.payload[n].current(dest, m.Name) {
			return ErrRestoreStageChanged
		}
	}
	if !root.current(dest, ".") {
		return ErrRestoreStageChanged
	}
	return ctx.Err()
}

// A live rename or mkdir is visible even when the following sync fails.
// Isolated entries are only visible after publishing the whole payload.
func (i *installation) applyMove(ctx context.Context, dest, stage, n int) error {
	m := &i.moves[n]
	written, err := i.installOne(ctx, dest, stage, n, m, install)
	if written && !i.Isolated {
		i.result.Written++
		if err != nil && !errors.Is(err, changed) {
			return fmt.Errorf("已写入 %q，但目录同步失败，已写 %d 项: %w", m.Name, i.result.Written, err)
		}
	}
	if err != nil {
		return fmt.Errorf("写入 %q 失败，已写 %d 项: %w", m.Name, i.result.Written, err)
	}
	return nil
}

// Create in the target parent to inherit its group and default ACL. Record
// the directory identity before installing children changes its timestamp.
func makeDirectory(parent int, m *move) (bool, error) {
	base := filepath.Base(m.Name)
	if err := unix.Mkdirat(parent, base, 0700); err != nil {
		if errors.Is(err, unix.EEXIST) {
			return false, changed
		}
		return false, err
	}
	var st unix.Stat_t
	err := unix.Fstatat(parent, base, &st, unix.AT_SYMLINK_NOFOLLOW)
	if err != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return true, errors.Join(changed, err, unix.Fsync(parent))
	}
	m.New = fileState{Device: uint64(st.Dev), Inode: st.Ino}
	return true, unix.Fsync(parent)
}

func (i *installation) warn(name string, err error) {
	r := i.result
	r.Skipped++
	// Plan notes may already fill the report. Keep the first attribute
	// warnings ahead of them, including when a later write fails.
	if i.warnings >= deliveryDetailLimit {
		return
	}
	r.note("")
	copy(r.Details[i.warnings+1:], r.Details[i.warnings:])
	r.Details[i.warnings] = fmt.Sprintf("%q 属性差异 · %s", name, err)
	i.warnings++
}
func dirMeta(root int, m move, owners bool, observed *reviewStamp) error {
	fd, err := directory(root, m.Name)
	if err != nil {
		return errors.Join(changed, err)
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if m.Action == "create" {
		if err = unix.Fstat(fd, &st); err != nil || uint64(st.Dev) != m.New.Device || st.Ino != m.New.Inode {
			return errors.Join(changed, err)
		}
	}
	e := m.Entry
	if observed != nil && *observed != stampRestored(&st) {
		return ErrRestoreStageChanged
	}
	// Apply each supported attribute even if ownership cannot be changed.
	// Keep using the pinned descriptor for both updates and readback.
	var ownerErr error
	if owners {
		ownerErr = unix.Fchown(fd, int(e.UID), int(e.GID))
	}
	modeErr := unix.Fchmod(fd, e.Mode&0777)
	stamp := unix.NsecToTimespec(e.MtimeNS)
	timeErr := unix.UtimesNanoAt(fd, "", []unix.Timespec{stamp, stamp}, unix.AT_EMPTY_PATH)
	checkErr := attributeError("读回属性", unix.Fstat(fd, &st))
	if observed != nil {
		if checkErr != nil {
			return ErrRestoreStageChanged
		}
		*observed = stampRestored(&st)
	}
	if checkErr == nil {
		actual := fileState{Mode: st.Mode, UID: st.Uid, GID: st.Gid, Time: st.Mtim.Nano()}
		checkErr = attributeDifference(e, actual, owners, "")
	}
	return errors.Join(attributeError("设置属主和属组", ownerErr), attributeError("设置权限", modeErr),
		attributeError("设置修改时间", timeErr), checkErr, attributeError("同步目录", unix.Fsync(fd)))
}

type installMode int

const (
	install installMode = iota
	checkRollback
	undoInstall
)

// Use the identity recorded at preview for merged directories, and the
// one filled in by makeDirectory for newly created parents. Child writes
// change directory timestamps, so only compare device and inode.
func installParents(moves []move) map[string]*fileState {
	parents := make(map[string]*fileState)
	for n := range moves {
		m := &moves[n]
		if m.Entry.Mode&unix.S_IFMT == unix.S_IFDIR {
			if m.Action == "merge" {
				parents[m.Name] = &m.Old
			} else {
				parents[m.Name] = &m.New
			}
		}
	}
	return parents
}

// The boolean reports a completed write, excluding checks and idempotent retries.
func (i *installation) installOne(ctx context.Context, root, stage, n int, m *move, mode installMode) (bool, error) {
	dir := filepath.Dir(m.Name)
	parent, err := directory(root, dir)
	if err != nil {
		return false, err
	}
	defer unix.Close(parent)
	if dir != "." {
		want := i.parents[dir]
		var st unix.Stat_t
		if want == nil || unix.Fstat(parent, &st) != nil || uint64(st.Dev) != want.Device || st.Ino != want.Inode {
			return false, changed
		}
	}
	if m.Entry.Mode&unix.S_IFMT == unix.S_IFDIR {
		if !i.Isolated {
			if err := i.checkLive(stage); err != nil {
				return false, err
			}
		}
		return makeDirectory(parent, m)
	}
	base := filepath.Base(m.Name)
	slot := fmt.Sprint(n)
	current, err := stateAt(ctx, parent, base)
	if err != nil {
		return false, err
	}
	before, after := m.Old, m.New
	flags := uint(unix.RENAME_EXCHANGE)
	if m.Action != "replace" {
		before = fileState{}
		flags = unix.RENAME_NOREPLACE
	}
	if mode != install {
		before, after = after, before
	}
	saved, err := stateAt(ctx, stage, slot)
	if err != nil {
		return false, err
	}
	if mode != install && current == after && saved == before {
		if mode == undoInstall {
			// The previous exchange may have completed without a successful
			// directory sync. Retry durability without exchanging again.
			if err := errors.Join(unix.Fsync(parent), unix.Fsync(stage)); err != nil {
				return false, fmt.Errorf("文件已是原状，但目录同步失败，请核对后重试: %w", err)
			}
		}
		return false, nil
	}
	if current != before || saved != after {
		return false, changed
	}
	if mode == checkRollback {
		return false, nil
	}
	if err = ctx.Err(); err != nil {
		return false, err
	}
	if !i.Isolated {
		if err := i.checkLive(stage); err != nil {
			return false, err
		}
	}
	if err = unix.Renameat2(stage, slot, parent, base, flags); err != nil {
		return false, err
	}
	// Finish verifying and syncing the exchange before honoring a
	// cancellation. A racing write may still require an immediate undo.
	ctx = context.WithoutCancel(ctx)
	actual, err := observeState(ctx, parent, base, i.payloadStamp(n))
	if err != nil || actual != after {
		return false, changed
	}
	if flags == unix.RENAME_EXCHANGE {
		previous, err := stateAt(ctx, stage, slot)
		if err != nil || previous != before {
			// A concurrent writer won the race immediately before the exchange.
			// Keep its bytes, and undo only while the installed inode is still ours.
			if s, e := stateAt(ctx, parent, base); e == nil && s == after {
				if e = unix.Renameat2(stage, slot, parent, base, unix.RENAME_EXCHANGE); e != nil {
					return false, errors.Join(changed, e)
				}
			}
			return false, changed
		}
	}
	return true, errors.Join(unix.Fsync(parent), unix.Fsync(stage))
}

type journal struct {
	Request Delivery
	Moves   []move
	Root    *fileState `json:",omitempty"`
}

func (i *installation) matches(ctx context.Context, j journal) bool {
	q := j.Request
	if len(j.Moves) == 0 || q.Operation != "apply" || q.Policy != "replace" ||
		q.ID != i.ID || q.Target != i.Target || q.Actor != i.Actor || q.Version != i.Version ||
		q.Job != i.Job || q.Digest != i.Digest || q.Before == "" || q.Before != i.Before ||
		q.Path != i.Path || q.Isolated != i.Isolated || q.Owners != i.Delivery.Owners {
		return false
	}
	for _, m := range j.Moves {
		if m.Name != string(m.Entry.Path) || !filepath.IsLocal(m.Name) || filepath.Clean(m.Name) != m.Name || m.Name == "." {
			return false
		}
		switch m.Action {
		case "replace":
			if q.Isolated || m.Entry.Mode&unix.S_IFMT != unix.S_IFREG ||
				m.Old.Mode&unix.S_IFMT != unix.S_IFREG || m.New.Mode&unix.S_IFMT != unix.S_IFREG ||
				m.New.Hash != m.Entry.SHA256 || m.Old.Inode == 0 || m.New.Inode == 0 {
				return false
			}
		case "create", "merge", "skip":
			if m.Old.Mode&unix.S_IFMT == unix.S_IFREG && m.Entry.Mode&unix.S_IFMT == unix.S_IFREG {
				return false
			}
		default:
			return false
		}
	}
	// RC1 journals predate the root snapshot. Both formats still require
	// matching live and saved file states before each exchange.
	if j.Root == nil {
		return !strings.HasPrefix(i.Before, rollbackPrefix) && len(i.Before) == sha256.Size*2
	}
	root, err := stateAt(ctx, i.root, ".")
	if err != nil || root.Device != j.Root.Device || root.Inode != j.Root.Inode {
		return false
	}
	// Only New is populated after preview. Rebuild the signed request's
	// preview digest to detect a damaged or incomplete list of moves.
	planned := make([]move, len(j.Moves))
	for n, m := range j.Moves {
		m.New = fileState{}
		planned[n] = m
	}
	before, err := planDigest(i.AgentPolicy, *j.Root, planned, q.Policy)
	return err == nil && before == i.Before
}

func (i *installation) rollback(ctx context.Context) error {
	if !i.parentsCurrent() {
		return changed
	}
	missing := errors.New("未找到可核对的回退记录")
	stage, err := directory(i.work, i.ID)
	if err != nil {
		return missing
	}
	defer unix.Close(stage)
	fd, err := beneath(stage, "journal.json", unix.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		return missing
	}
	file := os.NewFile(uintptr(fd), "journal.json")
	defer file.Close()
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
		return missing
	}
	i.journalStamp = stampRestored(&st)
	var j journal
	dec := json.NewDecoder(readbackReader{ctx, file})
	if dec.Decode(&j) != nil || dec.Decode(new(any)) != io.EOF || !i.matches(ctx, j) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("回退记录与原计划不符")
	}
	if err := i.checkLive(stage); err != nil {
		return err
	}
	i.parents = installParents(j.Moves)
	i.result.Rollback = i.dir
	for _, m := range j.Moves {
		if m.Action == "replace" {
			i.result.Conflicts++
		}
	}
	i.result.Items = i.result.Conflicts
	// Refuse known conflicts before touching any file. Check again during
	// the reverse pass because business writers do not hold our work lock.
	for _, mode := range []installMode{checkRollback, undoInstall} {
		for n := len(j.Moves) - 1; n >= 0; n-- {
			if err = ctx.Err(); err != nil {
				return err
			}
			m := j.Moves[n]
			if m.Action != "replace" {
				continue
			}
			written, err := i.installOne(ctx, i.root, stage, n, &m, mode)
			if written {
				i.result.Written++
				if err != nil {
					return fmt.Errorf("已回退 %q，但目录同步失败，请核对后重试: %w", m.Name, err)
				}
			} else if mode == undoInstall && err == nil {
				i.result.Unchanged++
			}
			if err != nil {
				return fmt.Errorf("回退 %q 失败: %w", m.Name, err)
			}
		}
	}
	if err := i.checkLive(stage); err != nil {
		return err
	}
	i.result.State = "succeeded"
	return nil
}
