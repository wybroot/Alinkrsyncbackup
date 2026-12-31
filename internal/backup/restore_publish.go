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
	// Root and implicit parents of sampled files have no manifest entry.
	parents map[string]reviewStamp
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
	return &restoreStage{restoreDirs: d, fd: fd, name: name}, nil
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

// Children change their parent's timestamps as we populate the tree.
// Count them before setting restrictive permissions. Individual identity
// checks account for every expected name, so an extra name cannot fit.
func (s *restoreStage) checkDirectories(ctx context.Context, written []stagedEntry) error {
	type dir struct {
		children int
		item     *stagedEntry
	}
	dirs := map[string]*dir{".": {}}
	for i := range written {
		if err := ctx.Err(); err != nil {
			return err
		}
		item := &written[i]
		name := string(item.entry.Path)
		if item.entry.Mode&unix.S_IFMT == unix.S_IFDIR {
			dirs[name] = &dir{item: item}
		}
		for parent := filepath.Dir(name); ; parent = filepath.Dir(parent) {
			if d := dirs[parent]; d != nil {
				d.children++
				break
			}
			dirs[parent] = &dir{children: 1}
		}
	}
	s.parents = make(map[string]reviewStamp)
	for name, d := range dirs {
		if err := ctx.Err(); err != nil {
			return err
		}
		stamp, err := s.checkDirectory(ctx, name, d.children)
		if err != nil {
			return err
		}
		if d.item == nil {
			s.parents[name] = stamp
		} else if prev := d.item.stamp; prev.dev != stamp.dev || prev.ino != stamp.ino {
			return s.changed()
		} else {
			d.item.stamp = stamp
		}
	}
	return nil
}

func (s *restoreStage) checkDirectory(ctx context.Context, name string, count int) (reviewStamp, error) {
	fd, err := directory(s.fd, name)
	if err != nil {
		return reviewStamp{}, s.changed()
	}
	dir := os.NewFile(uintptr(fd), "stage")
	defer dir.Close()
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil {
		return reviewStamp{}, s.changed()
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
			return reviewStamp{}, s.changed()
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
	for name, stamp := range s.parents {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !stamp.current(s.fd, name) {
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
