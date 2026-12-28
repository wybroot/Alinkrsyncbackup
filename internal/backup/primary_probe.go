package backup

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

type PrimaryProbe struct {
	Name                                           string
	Volume                                         Volume
	Identity, Written, ReadBack, HardLink, Cleaned bool
	Message                                        string
}

// Probe only the selected pool. All changes are relative to the open work
// directory so a mount replacement cannot redirect cleanup to a new volume.
func (s *Store) ProbePrimary(name string) (p PrimaryProbe, err error) {
	p.Name = name
	p.Message = "主池标识或目录检查失败"
	if name == "default" {
		name = ""
	}
	if err = s.checkPrimary(name); err != nil {
		return p, err
	}
	p.Identity = true
	p.Volume = s.readVolume(s.root(name))
	lock := s.lock
	if name != "" {
		lock = s.primaryLocks[name]
	}
	if lock == nil {
		return p, errors.New("主池未加锁")
	}
	fd, e := unix.Openat(int(lock.Fd()), "work", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if e != nil {
		return p, e
	}
	defer unix.Close(fd)
	p.Message = "试写失败"
	key := ".probe-" + newID()
	link := key + "-link"
	w, e := unix.Openat(fd, key, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if e != nil {
		return p, e
	}
	linked := false
	defer func() {
		var cleanup error
		if linked {
			cleanup = unix.Unlinkat(fd, link, 0)
		}
		cleanup = errors.Join(cleanup, unix.Unlinkat(fd, key, 0), unix.Fsync(fd))
		p.Cleaned = cleanup == nil
		if cleanup != nil {
			p.Message = "探测文件清理或落盘失败，请核对 " + key
			if linked {
				p.Message += " 和 " + link
			}
			err = errors.Join(err, cleanup)
		}
	}()
	content := make([]byte, 4096)
	rand.Read(content)
	f := os.NewFile(uintptr(w), key)
	_, e = f.Write(content)
	if e = errors.Join(e, f.Sync(), f.Close()); e != nil {
		return p, e
	}
	p.Written = true
	p.Message = "读回校验失败"
	r, e := unix.Openat(fd, key, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if e != nil {
		return p, e
	}
	in := os.NewFile(uintptr(r), key)
	data, e := io.ReadAll(io.LimitReader(in, int64(len(content)+1)))
	if e = errors.Join(e, in.Close()); e != nil {
		return p, e
	}
	if !bytes.Equal(content, data) {
		return p, errors.New(p.Message)
	}
	p.ReadBack = true
	p.Message = "硬链接验证失败"
	if e = unix.Linkat(fd, key, fd, link, 0); e != nil {
		return p, e
	}
	linked = true
	var original, copy unix.Stat_t
	if e = unix.Fstatat(fd, key, &original, unix.AT_SYMLINK_NOFOLLOW); e != nil {
		return p, e
	}
	if e = unix.Fstatat(fd, link, &copy, unix.AT_SYMLINK_NOFOLLOW); e != nil {
		return p, e
	}
	if original.Ino != copy.Ino || original.Dev != copy.Dev || original.Nlink != 2 {
		return p, errors.New(p.Message)
	}
	p.HardLink = true
	if e = s.checkPrimary(name); e != nil {
		p.Identity = false
		p.Message = "检测期间主池发生变化"
		return p, e
	}
	p.Message = "检测通过"
	return p, nil
}
