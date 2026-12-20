package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type RestoreResult struct {
	ID, Destination, State string
	Restored               int
	Warnings               []string
}

func copyFile(source *os.Root, target string, e Entry) error {
	in, err := source.OpenFile(string(e.Path), os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	return writeFile(in, target, e)
}

func writeFile(in io.Reader, target string, e Entry) error {
	return writeFileContext(context.Background(), in, target, e)
}

type readbackReader struct {
	ctx  context.Context
	file *os.File
}

func (r readbackReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.file.Read(b)
}

func writeFileContext(ctx context.Context, in io.Reader, target string, e Entry) error {
	out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err = io.Copy(out, in); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = out.Sync(); err != nil {
		return err
	}
	if _, err = out.Seek(0, 0); err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(h, readbackReader{ctx, out})
	if err != nil {
		return err
	}
	if n != e.Size || hex.EncodeToString(h.Sum(nil)) != e.SHA256 {
		return fmt.Errorf("恢复内容校验失败 %q", e.Path)
	}
	return nil
}

func metadata(path string, e Entry, owners bool) error {
	var problems []error
	isLink := e.Mode&unix.S_IFMT == unix.S_IFLNK
	if owners {
		if err := os.Lchown(path, int(e.UID), int(e.GID)); err != nil {
			problems = append(problems, err)
		}
	}
	if !isLink {
		if err := os.Chmod(path, os.FileMode(e.Mode&0777)); err != nil {
			problems = append(problems, err)
		}
	}
	stamp := time.Unix(0, e.MtimeNS)
	ts := unix.NsecToTimespec(stamp.UnixNano())
	if err := unix.UtimesNanoAt(unix.AT_FDCWD, path, []unix.Timespec{ts, ts}, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		problems = append(problems, err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	st := info.Sys().(*syscall.Stat_t)
	if e.Mode != st.Mode || e.UID != st.Uid || e.GID != st.Gid || e.MtimeNS != info.ModTime().UnixNano() {
		problems = append(problems, fmt.Errorf("预期 %04o %d:%d mtime=%d，实际 %04o %d:%d mtime=%d", e.Mode&07777, e.UID, e.GID, e.MtimeNS, st.Mode&07777, st.Uid, st.Gid, info.ModTime().UnixNano()))
	}
	return errors.Join(problems...)
}

func (s *Store) Restore(ctx context.Context, id, selection, to string, owners bool) (result RestoreResult, err error) {
	dest, err := canonical(to)
	if err != nil {
		return result, err
	}
	if overlap(dest, s.state) || overlap(dest, s.Pool) {
		return result, errors.New("恢复位置不能与控制目录或存储池重叠")
	}
	if _, err = os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		return result, errors.New("恢复位置必须为尚不存在的新目录")
	}
	if selection != "" && (!filepath.IsLocal(selection) || selection == "." || filepath.Clean(selection) != selection) {
		return result, errors.New("请选择版本中的相对路径")
	}
	s.Progress("校验版本")
	_, entries, err := s.Verify(ctx, id)
	if err != nil {
		return result, err
	}
	result = RestoreResult{ID: id, Destination: dest, State: "failed"}
	defer func() {
		err = errors.Join(err, s.db.Exec("INSERT INTO audit(action,version,result) VALUES('restore',?,?)", id, result.State))
	}()
	root, err := os.OpenRoot(filepath.Join(s.version(id), "tree"))
	if err != nil {
		return result, err
	}
	defer root.Close()
	s.Progress("复制并读回恢复文件")
	result, err = restoreTree(ctx, id, entries, selection, dest, owners, func(target string, e Entry) error { return copyFile(root, target, e) })
	if err == nil && result.State == "succeeded" && selection == "" {
		err = s.db.Transaction(func() error {
			if err := s.db.Exec("UPDATE protection SET drill=0 WHERE id IN (SELECT id FROM runs WHERE job=(SELECT job FROM runs WHERE id=?))", id); err != nil {
				return err
			}
			return s.db.Exec("UPDATE protection SET drill=1,expires=0 WHERE id=?", id)
		})
	}
	return result, err
}

func restoreTree(ctx context.Context, id string, entries []Entry, selection, dest string, owners bool, copyEntry func(string, Entry) error) (result RestoreResult, err error) {
	return restoreTreeFrom(ctx, id, entries, selection, dest, filepath.Dir(dest), owners, copyEntry, nil)
}

func restoreTreeFrom(ctx context.Context, id string, entries []Entry, selection, dest, work string, owners bool, copyEntry func(string, Entry) error, beforePublish func() error) (result RestoreResult, err error) {
	result = RestoreResult{ID: id, Destination: dest, State: "failed"}
	stage, err := os.MkdirTemp(work, ".alink-restore-")
	if err != nil {
		return result, err
	}
	defer os.RemoveAll(stage)
	var written []Entry
	for _, e := range entries {
		if err = ctx.Err(); err != nil {
			return result, err
		}
		name := string(e.Path)
		if selection != "" && name != selection && !strings.HasPrefix(name, selection+"/") {
			continue
		}
		target := filepath.Join(stage, name)
		if err = os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return result, err
		}
		switch e.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			err = os.Mkdir(target, 0700)
		case unix.S_IFREG:
			err = copyEntry(target, e)
		case unix.S_IFLNK:
			link := string(e.Link)
			if !filepath.IsLocal(link) || strings.Contains("/"+link+"/", "/../") {
				result.Warnings = append(result.Warnings, fmt.Sprintf("%q 跳过不安全链接", name))
				continue
			}
			err = os.Symlink(link, target)
		default:
			err = errors.New("不支持的条目类型")
		}
		if err != nil {
			return result, err
		}
		written = append(written, e)
	}
	if len(written) == 0 {
		return result, errors.New("没有可恢复的条目")
	}
	for i := len(written) - 1; i >= 0; i-- {
		if err = ctx.Err(); err != nil {
			return result, err
		}
		e := written[i]
		if metaErr := metadata(filepath.Join(stage, string(e.Path)), e, owners); metaErr != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("%q %s", e.Path, metaErr))
		}
	}
	if err = ctx.Err(); err != nil {
		return result, err
	}
	if beforePublish != nil {
		if err = beforePublish(); err != nil {
			return result, err
		}
	}
	if err = renameNew(stage, dest); err != nil {
		return result, err
	}
	result.Restored = len(written)
	result.State = "succeeded"
	if len(result.Warnings) > 0 {
		result.State = "partial"
	}
	return result, err
}
