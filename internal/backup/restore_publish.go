package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

var ErrRestoreStageChanged = errors.New("恢复暂存内容已变化或无法复核，未发布，请保留现场并核对工作目录后重试")
var ErrRestoreSync = errors.New("隔离目录已生成，但同步失败，请核对目标目录和存储状态")
var ErrRestorePublishedChanged = errors.New("隔离目录发布后位置发生变化，请核对原目录和当前目录")

// Pin both parents before a potentially long verification. A new directory
// at either configured path is not part of the original restore.
type restoreDirs struct {
	root, work      int
	parent, scratch string
}

func openRestoreDirs(parent, scratch string) (restoreDirs, error) {
	root, err := openArchiveDir(unix.AT_FDCWD, parent)
	if err != nil {
		return restoreDirs{}, errors.Join(ErrArchiveDestination, err)
	}
	work := root
	if scratch != parent {
		work, err = openArchiveDir(unix.AT_FDCWD, scratch)
		if err != nil {
			unix.Close(root)
			return restoreDirs{}, errors.Join(ErrArchiveDestination, err)
		}
	}
	return restoreDirs{root, work, parent, scratch}, nil
}

func (d restoreDirs) close() {
	if d.work != d.root {
		unix.Close(d.work)
	}
	unix.Close(d.root)
}

func (d restoreDirs) current() bool {
	return archiveRootCurrent(d.root, d.parent) && (d.root == d.work || archiveRootCurrent(d.work, d.scratch))
}

func dirFDPath(fd int) string { return fmt.Sprintf("/proc/self/fd/%d", fd) }

// The random entry name belongs to us only while it identifies our open
// directory. Keep writing through its descriptor if the parent moves.
type restoreStage struct {
	restoreDirs
	fd        int
	name      string
	published bool
	retain    bool
	dirs      map[string]*stagedDirectory
}

func (d restoreDirs) stage() (*restoreStage, error) {
	if !d.current() {
		return nil, ErrArchiveDestination
	}
	path, err := os.MkdirTemp(dirFDPath(d.work), ".alink-restore-")
	if err != nil {
		return nil, err
	}
	name := filepath.Base(path)
	fd, err := openArchiveDir(d.work, name)
	if err != nil {
		return nil, err
	}
	return &restoreStage{restoreDirs: d, fd: fd, name: name, dirs: map[string]*stagedDirectory{".": {}}}, nil
}

func (s *restoreStage) close() {
	defer unix.Close(s.fd)
	if s.published || s.retain {
		return
	}
	path := filepath.Join(dirFDPath(s.work), s.name)
	if archiveRootCurrent(s.fd, path) {
		_ = os.RemoveAll(path)
	}
}

type stageCopy func(string, Entry, *reviewStamp) error

type stagedEntry struct {
	entry *Entry
	stamp reviewStamp
}

func (s *restoreStage) changed() error {
	s.retain = true
	return ErrRestoreStageChanged
}

type stagedDirectory struct {
	stamp    reviewStamp
	children int
}

// Samples can omit their parent entries. Only create missing parents once.
// An existing name must still refer to the directory we created.
func (s *restoreStage) openParent(name string) (int, error) {
	if name == "." {
		return s.fd, nil
	}
	if s.dirs[name] == nil {
		parent, err := s.openParent(filepath.Dir(name))
		if err != nil {
			return -1, err
		}
		err = s.mkdir(parent, name)
		if parent != s.fd {
			unix.Close(parent)
		}
		if err != nil {
			return -1, err
		}
	}
	fd, err := directory(s.fd, name)
	if err != nil {
		return -1, s.changed()
	}
	var st unix.Stat_t
	prev := s.dirs[name].stamp
	if unix.Fstat(fd, &st) != nil || uint64(st.Dev) != prev.dev || st.Ino != prev.ino {
		unix.Close(fd)
		return -1, s.changed()
	}
	return fd, nil
}

func (s *restoreStage) mkdir(parent int, name string) error {
	base := filepath.Base(name)
	if err := unix.Mkdirat(parent, base, 0700); err != nil {
		if errors.Is(err, unix.EEXIST) {
			return s.changed()
		}
		return err
	}
	var st unix.Stat_t
	if unix.Fstatat(parent, base, &st, unix.AT_SYMLINK_NOFOLLOW) != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return s.changed()
	}
	s.dirs[name] = &stagedDirectory{stamp: stampRestored(&st)}
	s.dirs[filepath.Dir(name)].children++
	return nil
}

// Keep the checked parent open until the write has finished.
func (s *restoreStage) write(item *stagedEntry, copyEntry stageCopy) error {
	e := item.entry
	name := string(e.Path)
	dir, base := filepath.Dir(name), filepath.Base(name)
	parent, err := s.openParent(dir)
	if err != nil {
		return err
	}
	if parent != s.fd {
		defer unix.Close(parent)
	}
	switch e.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		return s.mkdir(parent, name)
	case unix.S_IFREG:
		err = copyEntry(filepath.Join(dirFDPath(parent), base), *e, &item.stamp)
	case unix.S_IFLNK:
		err = unix.Symlinkat(string(e.Link), parent, base)
		if err == nil {
			var st unix.Stat_t
			if unix.Fstatat(parent, base, &st, unix.AT_SYMLINK_NOFOLLOW) != nil || st.Mode&unix.S_IFMT != unix.S_IFLNK {
				return s.changed()
			}
			item.stamp = stampRestored(&st)
		}
	default:
		return errors.New("不支持的条目类型")
	}
	if errors.Is(err, unix.EEXIST) {
		return s.changed()
	}
	if err == nil {
		s.dirs[dir].children++
	}
	return err
}

// Children change their parent's timestamps as we populate the tree.
// Count them before setting restrictive permissions. Individual identity
// checks account for every expected name, so an extra name cannot fit.
func (s *restoreStage) checkDirectories(ctx context.Context) error {
	for name, d := range s.dirs {
		if err := ctx.Err(); err != nil {
			return err
		}
		stamp, err := checkStagedDirectory(ctx, s.fd, name, d.children)
		if errors.Is(err, ErrRestoreStageChanged) {
			return s.changed()
		}
		if err != nil {
			return err
		}
		if name != "." && (d.stamp.dev != stamp.dev || d.stamp.ino != stamp.ino) {
			return s.changed()
		}
		d.stamp = stamp
	}
	return nil
}

func checkStagedDirectory(ctx context.Context, root int, name string, count int) (reviewStamp, error) {
	fd, err := directory(root, name)
	if err != nil {
		return reviewStamp{}, ErrRestoreStageChanged
	}
	dir := os.NewFile(uintptr(fd), "stage")
	defer dir.Close()
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil {
		return reviewStamp{}, ErrRestoreStageChanged
	}
	for {
		if err := ctx.Err(); err != nil {
			return reviewStamp{}, err
		}
		names, err := dir.Readdirnames(256)
		count -= len(names)
		if err == io.EOF && count == 0 {
			return stampRestored(&st), nil
		}
		if err != nil || count < 0 {
			return reviewStamp{}, ErrRestoreStageChanged
		}
	}
}

func (s *restoreStage) publish(ctx context.Context, dest string, written []stagedEntry) error {
	if !archiveRootCurrent(s.fd, filepath.Join(dirFDPath(s.work), s.name)) {
		return ErrArchiveDestination
	}
	for _, item := range written {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !item.stamp.current(s.fd, string(item.entry.Path)) {
			return s.changed()
		}
	}
	// Root and implicit sample parents have no manifest entry.
	for name, dir := range s.dirs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !dir.stamp.current(s.fd, name) {
			return s.changed()
		}
	}
	if !s.current() || !archiveRootCurrent(s.fd, filepath.Join(dirFDPath(s.work), s.name)) {
		return ErrArchiveDestination
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := unix.Renameat2(s.work, s.name, s.root, filepath.Base(dest), unix.RENAME_NOREPLACE); err != nil {
		return err
	}
	s.published = true
	err := unix.Fsync(s.root)
	if s.root != s.work {
		err = errors.Join(err, unix.Fsync(s.work))
	}
	if !s.current() || !archiveRootCurrent(s.fd, dest) {
		return errors.Join(ErrRestorePublishedChanged, err)
	}
	if err != nil {
		return errors.Join(ErrRestoreSync, err)
	}
	return nil
}
