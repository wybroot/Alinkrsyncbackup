package winbatch

import (
	"golang.org/x/sys/unix"
	"io/fs"
)

func reparse(info fs.FileInfo) bool { return info.Mode()&fs.ModeSymlink != 0 }
func publish(from, to string) error {
	return unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE)
}

func expandDirectory(path string) (string, error) { return path, nil }
