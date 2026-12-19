package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
	root   int
	dir    string
	result *DeliveryReport
	moves  []move
}

var changed = errors.New("目标有变动，已停止，请核对已写项并重新预览")

// Every parent is resolved beneath the pinned target. Never descend through a
// symlink or into another mount, including bind mounts.
func beneath(root int, path string, flags int) (int, error) {
	return unix.Openat2(root, path, &unix.OpenHow{Flags: uint64(flags | unix.O_CLOEXEC), Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV})
}
func directory(root int, path string) (int, error) {
	return beneath(root, path, unix.O_RDONLY|unix.O_DIRECTORY)
}
func stateAt(root int, name string) (fileState, error) {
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
	s = fileState{Device: uint64(st.Dev), Inode: st.Ino, Mode: st.Mode, UID: st.Uid, GID: st.Gid, Time: st.Mtim.Nano()}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
	case unix.S_IFREG:
		h := sha256.New()
		if _, err = io.Copy(h, f); err != nil {
			return s, err
		}
		s.Hash = hex.EncodeToString(h.Sum(nil))
	default:
		return s, errors.New("目标存在特殊文件，拒绝写入")
	}
	return s, nil
}
func (i *installation) plan(entries []Entry) error {
	r := i.result
	if len(entries) == 0 {
		return errors.New("没有可恢复的条目")
	}
	var stat unix.Statfs_t
	if err := unix.Fstatfs(i.root, &stat); err != nil {
		return err
	}
	r.Free = stat.Bavail * uint64(stat.Bsize)
	root, err := stateAt(i.root, ".")
	if err != nil {
		return err
	}
	if unix.Faccessat(i.root, ".", unix.W_OK|unix.X_OK, unix.AT_EACCESS) != nil {
		return errors.New("恢复根不可写")
	}
	if i.Isolated {
		if s, err := stateAt(i.root, i.ID); err != nil || s.Inode != 0 {
			return changed
		}
	}
	names := map[string]bool{}
	for _, e := range entries {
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
			old, err = stateAt(i.root, name)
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
		case unix.S_IFREG, unix.S_IFLNK:
			if e.Mode&unix.S_IFMT == unix.S_IFREG {
				r.Bytes += e.Size
			}
			if old.Inode != 0 {
				if old.Mode&unix.S_IFMT != unix.S_IFREG {
					return errors.New("文件与目标目录冲突")
				}
				r.Conflicts++
				m.Action = i.Policy
				if m.Action == "rename" {
					m.Name = name + ".restored-" + i.ID
					if s, err := stateAt(i.root, m.Name); err != nil || s.Inode != 0 || names[m.Name] {
						return errors.New("另存文件名冲突")
					}
					names[m.Name] = true
				}
				r.note(fmt.Sprintf("%q 重名 · %s", name, map[string]string{"skip": "跳过", "replace": "覆盖", "rename": "另存为 " + m.Name}[m.Action]))
			}
			if e.Mode&unix.S_IFMT == unix.S_IFLNK {
				// Link chains on a live host could resolve outside the target.
				m.Action = "skip"
				r.note(fmt.Sprintf("%q 在线恢复跳过链接", name))
			}
		default:
			return errors.New("不支持的文件类型")
		}
		if m.Action == "skip" {
			r.Skipped++
		}
		i.moves = append(i.moves, m)
	}
	if r.Bytes < 0 || uint64(r.Bytes) > r.Free || stat.Files > 0 && stat.Ffree < uint64(len(entries)+2) {
		return errors.New("目标空间或 inode 不足")
	}
	r.Items = len(i.moves)
	r.Rollback = i.dir
	raw, err := json.Marshal([]any{i.AgentPolicy, root, i.moves})
	if err != nil {
		return err
	}
	r.Before = digest(raw)
	return nil
}
func (i *installation) apply(ctx context.Context, in io.Reader) error {
	if err := os.Mkdir(i.dir, 0700); err != nil {
		return errors.New("计划已使用或回退目录不可写")
	}
	if err := syncDir(i.Work); err != nil {
		return err
	}
	stage, err := os.Open(i.dir)
	if err != nil {
		return err
	}
	defer stage.Close()
	fd := int(stage.Fd())
	for n := range i.moves {
		if err = ctx.Err(); err != nil {
			return err
		}
		m := &i.moves[n]
		if m.Entry.Mode&unix.S_IFMT != unix.S_IFREG {
			continue
		}
		slot := fmt.Sprint(n)
		path := filepath.Join(i.dir, slot)
		if m.Action == "skip" {
			if _, err = io.CopyN(io.Discard, in, m.Entry.Size); err != nil {
				return err
			}
			continue
		}
		if err = writeFile(io.LimitReader(in, m.Entry.Size), path, m.Entry); err != nil {
			return err
		}
		if err = metadata(path, m.Entry, i.Delivery.Owners); err != nil {
			i.warn(m.Name, err)
		}
		m.New, err = stateAt(fd, slot)
		if err != nil || m.New.Hash != m.Entry.SHA256 {
			return errors.New("暂存内容无法读回")
		}
	}
	// Persist the full intended exchange before making any business change.
	// After a crash the two inode/hash pairs unambiguously identify its outcome.
	raw, err := json.Marshal(journal{i.Delivery, i.moves})
	if err != nil {
		return err
	}
	if err = writeNew(filepath.Join(i.dir, "journal.json"), raw); err != nil {
		return err
	}
	if err = stage.Sync(); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	// The transfer may have taken hours. Check every precondition again
	// before exposing even the first file. Individual swaps recheck too.
	for _, m := range i.moves {
		if i.Isolated {
			break
		}
		st, e := stateAt(i.root, string(m.Entry.Path))
		if e != nil || st != m.Old {
			return changed
		}
	}
	dest := i.root
	if i.Isolated {
		if err = unix.Mkdirat(fd, "payload", 0700); err != nil {
			return err
		}
		dest, err = directory(fd, "payload")
		if err != nil {
			return err
		}
		defer unix.Close(dest)
	}
	for n, m := range i.moves {
		if err = ctx.Err(); err != nil {
			return err
		}
		switch m.Action {
		case "skip", "merge":
			continue
		}
		if err = installOne(dest, fd, n, m, false); err != nil {
			return fmt.Errorf("写入 %q 失败，已写 %d 项: %w", m.Name, i.result.Written, err)
		}
		i.result.Written++
	}
	for n := len(i.moves) - 1; n >= 0; n-- {
		m := i.moves[n]
		if m.Entry.Mode&unix.S_IFMT != unix.S_IFDIR {
			continue
		}
		if m.Action == "merge" {
			s, err := stateAt(dest, m.Name)
			if err != nil || s.Inode != m.Old.Inode {
				return changed
			}
			if s.Mode != m.Entry.Mode || s.UID != m.Entry.UID || s.GID != m.Entry.GID || s.Time != m.Entry.MtimeNS {
				i.warn(m.Name, errors.New("合并已有目录，保留目标目录属性"))
			}
			continue
		}
		if err = dirMeta(dest, m, i.Delivery.Owners); err != nil {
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
		if err = unix.Renameat2(fd, "payload", i.root, i.ID, unix.RENAME_NOREPLACE); err != nil {
			return err
		}
		if err = errors.Join(unix.Fsync(i.root), stage.Sync()); err != nil {
			return err
		}
	}
	i.result.State = "succeeded"
	if i.result.Skipped > 0 {
		i.result.State = "partial"
	}
	return nil
}
func (i *installation) warn(name string, err error) {
	i.result.Skipped++
	i.result.note(fmt.Sprintf("%q 属性差异 · %s", name, err))
}
func dirMeta(root int, m move, owners bool) error {
	fd, err := directory(root, m.Name)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	e := m.Entry
	if owners {
		if err = unix.Fchown(fd, int(e.UID), int(e.GID)); err != nil {
			return err
		}
	}
	if err = unix.Fchmod(fd, e.Mode&0777); err != nil {
		return err
	}
	stamp := unix.NsecToTimespec(e.MtimeNS)
	if err = unix.UtimesNanoAt(fd, "", []unix.Timespec{stamp, stamp}, unix.AT_EMPTY_PATH); err != nil {
		return err
	}
	var st unix.Stat_t
	if err = unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Mode != e.Mode || st.Uid != e.UID || st.Gid != e.GID || st.Mtim.Nano() != e.MtimeNS {
		return errors.New("目录权限、属主或时间未完整还原")
	}
	return unix.Fsync(fd)
}
func installOne(root, stage, n int, m move, rollback bool) error {
	parent, err := directory(root, filepath.Dir(m.Name))
	if err != nil {
		return err
	}
	defer unix.Close(parent)
	base := filepath.Base(m.Name)
	slot := fmt.Sprint(n)
	current, err := stateAt(parent, base)
	if err != nil {
		return err
	}
	if m.Entry.Mode&unix.S_IFMT == unix.S_IFDIR {
		if current.Inode != 0 {
			return changed
		}
		if err = unix.Mkdirat(parent, base, 0700); err != nil {
			return err
		}
		return unix.Fsync(parent)
	}
	before, after := m.Old, m.New
	flags := uint(unix.RENAME_EXCHANGE)
	if m.Action != "replace" {
		before = fileState{}
		flags = unix.RENAME_NOREPLACE
	}
	if rollback {
		before, after = after, before
	}
	saved, err := stateAt(stage, slot)
	if err != nil {
		return err
	}
	if rollback && current == after && saved == before {
		return nil
	}
	if current != before || saved != after {
		return changed
	}
	if err = unix.Renameat2(stage, slot, parent, base, flags); err != nil {
		return err
	}
	actual, err := stateAt(parent, base)
	if err != nil || actual != after {
		return changed
	}
	if flags == unix.RENAME_EXCHANGE {
		previous, err := stateAt(stage, slot)
		if err != nil || previous != before {
			// A concurrent writer won the race immediately before the exchange.
			// Keep its bytes, and undo only while the installed inode is still ours.
			if s, e := stateAt(parent, base); e == nil && s == after {
				if e = unix.Renameat2(stage, slot, parent, base, unix.RENAME_EXCHANGE); e != nil {
					return errors.Join(changed, e)
				}
			}
			return changed
		}
	}
	return errors.Join(unix.Fsync(parent), unix.Fsync(stage))
}

type journal struct {
	Request Delivery
	Moves   []move
}

func (i *installation) rollback(ctx context.Context) error {
	raw, err := readRegular(filepath.Join(i.dir, "journal.json"))
	if err != nil {
		return errors.New("未找到可核对的回退记录")
	}
	var j journal
	if json.Unmarshal(raw, &j) != nil || j.Request.Target != i.Target || j.Request.ID != i.ID || j.Request.Version != i.Version || j.Request.Before != i.Before || j.Request.Actor != i.Actor || j.Request.Policy != "replace" {
		return errors.New("回退记录与原计划不符")
	}
	stage, err := os.Open(i.dir)
	if err != nil {
		return err
	}
	defer stage.Close()
	i.result.Rollback = i.dir
	for _, m := range j.Moves {
		if m.Action == "replace" {
			i.result.Conflicts++
		}
	}
	i.result.Items = i.result.Conflicts
	for n := len(j.Moves) - 1; n >= 0; n-- {
		if err = ctx.Err(); err != nil {
			return err
		}
		m := j.Moves[n]
		if m.Action != "replace" {
			continue
		}
		if err = installOne(i.root, int(stage.Fd()), n, m, true); err != nil {
			return fmt.Errorf("回退 %q 失败: %w", m.Name, err)
		}
		i.result.Written++
	}
	i.result.State = "succeeded"
	return nil
}
