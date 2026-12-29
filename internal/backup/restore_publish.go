package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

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
	if s.published {
		return
	}
	path := filepath.Join(dirFDPath(s.work), s.name)
	if archiveRootCurrent(s.fd, path) {
		_ = os.RemoveAll(path)
	}
}

func (s *restoreStage) publish(ctx context.Context, dest string) error {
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
