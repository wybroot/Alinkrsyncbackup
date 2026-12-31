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
	"time"
)

type RestoreResult struct {
	ID, Destination, State string
	Restored               int
	// Also visible in archive reports. Use only quoted logical paths and
	// attribute diagnostics stripped of any private filesystem paths.
	Warnings []string
}

func copyFile(ctx context.Context, source *os.Root, target string, e Entry, stamp *reviewStamp) error {
	in, err := source.OpenFile(string(e.Path), os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	return writeFileContext(ctx, in, target, e, stamp)
}

type readbackReader struct {
	ctx  context.Context
	file io.Reader
}

func (r readbackReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.file.Read(b)
}

func writeFileContext(ctx context.Context, in io.Reader, target string, e Entry, stamp *reviewStamp) error {
	out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer out.Close()
	if file, ok := in.(*os.File); ok {
		// Keep the kernel file-to-file copy path, but bound the work
		// between cancellation checks and detect a growing source.
		for remaining := e.Size; remaining > 0; {
			if err = ctx.Err(); err != nil {
				return err
			}
			n, err := io.CopyN(out, file, min(remaining, 4<<20))
			if err != nil {
				return err
			}
			remaining -= n
		}
		if n, err := file.Read(make([]byte, 1)); n != 0 || err != io.EOF {
			return fmt.Errorf("恢复源长度校验失败 %q", e.Path)
		}
	} else if _, err = io.Copy(out, readbackReader{ctx, in}); err != nil {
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
	// Bind the readback to the open file before any progress callback
	// can change its name or content. Reading may change atime only.
	if stamp != nil {
		var st unix.Stat_t
		if err = unix.Fstat(int(out.Fd()), &st); err != nil {
			return err
		}
		*stamp = stampRestored(&st)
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

// Report the logical backup path at the call site, never a staging filename.
func attributeError(action string, err error) error {
	if err == nil {
		return nil
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		err = pathErr.Err
	}
	return fmt.Errorf("%s失败（%w）", action, err)
}

func attributeDifference(e Entry, actual fileState, owners bool, reason string) error {
	if e.Mode == actual.Mode && e.UID == actual.UID && e.GID == actual.GID && e.MtimeNS == actual.Time {
		return nil
	}
	if reason == "" {
		switch {
		case !owners && (e.UID != actual.UID || e.GID != actual.GID):
			reason = "未启用属主和属组还原"
		case e.Mode&07000 != actual.Mode&07000:
			reason = "仅设置普通权限位"
		default:
			reason = "属性读回不符"
		}
	}
	return fmt.Errorf("%s，预期 %04o %d:%d mtime=%d，实际 %04o %d:%d mtime=%d", reason,
		e.Mode&07777, e.UID, e.GID, e.MtimeNS, actual.Mode&07777, actual.UID, actual.GID, actual.Time)
}

func metadata(path string, e Entry, owners bool) error {
	return applyMetadata(path, e, owners, nil)
}

func applyMetadata(path string, e Entry, owners bool, observed *reviewStamp) error {
	var problems []error
	isLink := e.Mode&unix.S_IFMT == unix.S_IFLNK
	if owners {
		if err := os.Lchown(path, int(e.UID), int(e.GID)); err != nil {
			problems = append(problems, attributeError("设置属主和属组", err))
		}
	}
	if !isLink {
		if err := os.Chmod(path, os.FileMode(e.Mode&0777)); err != nil {
			problems = append(problems, attributeError("设置权限", err))
		}
	}
	stamp := time.Unix(0, e.MtimeNS)
	ts := unix.NsecToTimespec(stamp.UnixNano())
	if err := unix.UtimesNanoAt(unix.AT_FDCWD, path, []unix.Timespec{ts, ts}, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		problems = append(problems, attributeError("设置修改时间", err))
	}
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return errors.Join(append(problems, attributeError("读回属性", err))...)
	}
	if observed != nil {
		*observed = stampRestored(&st)
	}
	actual := fileState{Mode: st.Mode, UID: st.Uid, GID: st.Gid, Time: st.Mtim.Nano()}
	if diff := attributeDifference(e, actual, owners, ""); diff != nil {
		problems = append(problems, diff)
	}
	return errors.Join(problems...)
}

func (s *Store) Restore(ctx context.Context, id, selection, to string, owners bool) (result RestoreResult, err error) {
	dest, err := canonical(to)
	if err != nil {
		return result, err
	}
	if overlap(dest, s.state) || s.overlapsPrimary(dest) {
		return result, errors.New("恢复位置不能与控制目录或存储池重叠")
	}
	if _, err = os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		return result, errors.New("恢复位置必须为尚不存在的新目录")
	}
	if selection != "" && (!filepath.IsLocal(selection) || selection == "." || filepath.Clean(selection) != selection) {
		return result, errors.New("请选择版本中的相对路径")
	}
	dirs, err := openRestoreDirs(filepath.Dir(dest), filepath.Dir(dest))
	if err != nil {
		return result, err
	}
	defer dirs.close()
	s.Progress("校验版本")
	v, entries, err := s.Verify(ctx, id)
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
	// Copying may take hours. Recheck the signed facts before publishing
	// and again in the transaction that moves last-full-restore protection.
	current := func() error {
		status, err := s.indexStatus(s.db, v)
		if err != nil {
			return err
		}
		if status != "ready" {
			return errors.New("恢复期间版本状态或索引发生变化，请重新校验")
		}
		return nil
	}
	result, err = restoreTreeFrom(ctx, id, entries, selection, dest, dirs, owners, func(target string, e Entry, stamp *reviewStamp) error {
		return copyFile(ctx, root, target, e, stamp)
	}, func() error {
		if err := s.checkPrimary(v.Primary); err != nil {
			return err
		}
		return current()
	})
	if err == nil && result.State == "succeeded" && selection == "" {
		err = s.db.Transaction(func() error {
			if err := current(); err != nil {
				return err
			}
			if err := s.db.Exec("UPDATE protection SET drill=0 WHERE id IN (SELECT id FROM runs WHERE job=?)", v.Job); err != nil {
				return err
			}
			return s.db.Exec("UPDATE protection SET drill=1,expires=0 WHERE id=?", id)
		})
		if err != nil {
			return result, fmt.Errorf("恢复目录已生成，但未能确认最近完整恢复的保护状态，请核对保留规则：%w", err)
		}
	}
	return result, err
}

func restoreTree(ctx context.Context, id string, entries []Entry, selection, dest string, owners bool, copyEntry stageCopy) (result RestoreResult, err error) {
	dirs, err := openRestoreDirs(filepath.Dir(dest), filepath.Dir(dest))
	if err != nil {
		return result, err
	}
	defer dirs.close()
	return restoreTreeFrom(ctx, id, entries, selection, dest, dirs, owners, copyEntry, nil)
}

func restoreTreeFrom(ctx context.Context, id string, entries []Entry, selection, dest string, dirs restoreDirs, owners bool, copyEntry stageCopy, beforePublish func() error) (result RestoreResult, err error) {
	result = RestoreResult{ID: id, Destination: dest, State: "failed"}
	pending, err := dirs.stage()
	if err != nil {
		return result, err
	}
	defer pending.close()
	stage := dirFDPath(pending.fd)
	var written []stagedEntry
	// A path restore creates its ancestors too. Apply their signed
	// metadata last, without counting them as explicitly restored items.
	ancestors := 0
	for i := range entries {
		e := entries[i]
		if err = ctx.Err(); err != nil {
			return result, err
		}
		name := string(e.Path)
		if selection != "" && name != selection && !strings.HasPrefix(name, selection+"/") {
			if e.Mode&unix.S_IFMT != unix.S_IFDIR || !strings.HasPrefix(selection, name+"/") {
				continue
			}
			ancestors++
		}
		item := stagedEntry{entry: &entries[i]}
		target := filepath.Join(stage, name)
		if err = os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return result, err
		}
		switch e.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			err = os.Mkdir(target, 0700)
		case unix.S_IFREG:
			err = copyEntry(target, e, &item.stamp)
		case unix.S_IFLNK:
			link := string(e.Link)
			if unsafeRestoreLink(link) {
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
		if e.Mode&unix.S_IFMT != unix.S_IFREG {
			var st unix.Stat_t
			if unix.Lstat(target, &st) != nil || st.Mode&unix.S_IFMT != e.Mode&unix.S_IFMT {
				return result, pending.changed()
			}
			item.stamp = stampRestored(&st)
		}
		written = append(written, item)
	}
	if len(written) == ancestors {
		return result, errors.New("没有可恢复的条目")
	}
	if err = pending.checkDirectories(ctx, written); err != nil {
		return result, err
	}
	var attributeWarnings []string
	for i := len(written) - 1; i >= 0; i-- {
		if err = ctx.Err(); err != nil {
			return result, err
		}
		item := &written[i]
		e := item.entry
		if !item.stamp.current(pending.fd, string(e.Path)) {
			return result, pending.changed()
		}
		var after reviewStamp
		metaErr := applyMetadata(filepath.Join(stage, string(e.Path)), *e, owners, &after)
		if after.dev != item.stamp.dev || after.ino != item.stamp.ino || after.size != item.stamp.size {
			return result, pending.changed()
		}
		item.stamp = after
		if metaErr != nil {
			attributeWarnings = append(attributeWarnings, fmt.Sprintf("%q %s", e.Path, metaErr))
		}
	}
	// Bounded reports should show differences on restored files before
	// skipped links. Keep all warnings for the total and the CLI.
	if len(attributeWarnings) > 0 {
		result.Warnings = append(attributeWarnings, result.Warnings...)
	}
	if err = ctx.Err(); err != nil {
		return result, err
	}
	// Flush staging before the last authorization and version checks.
	if err = unix.Fsync(pending.fd); err != nil {
		return result, err
	}
	if err = ctx.Err(); err != nil {
		return result, err
	}
	if beforePublish != nil {
		if err = beforePublish(); err != nil {
			return result, err
		}
	}
	if err = pending.publish(ctx, dest, written); err != nil {
		if errors.Is(err, ErrRestoreSync) {
			result.Restored = len(written) - ancestors
		}
		return result, err
	}
	result.Restored = len(written) - ancestors
	result.State = "succeeded"
	if len(result.Warnings) > 0 {
		result.State = "partial"
	}
	return result, err
}
