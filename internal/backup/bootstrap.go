package backup

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// CheckHome performs read-only checks. The installation is published as
// one new directory, so its parent must already be on the desired volume.
func CheckHome(home, source string) (Volume, error) {
	var v Volume
	for _, p := range []string{home, source} {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p || strings.ContainsAny(p, "\r\n\x00") {
			return v, errors.New("请使用规范的绝对路径")
		}
	}
	if overlap(home, source) {
		return v, errors.New("安装目录和来源不能重叠")
	}
	if _, err := os.Lstat(home); !errors.Is(err, os.ErrNotExist) {
		return v, errors.New("安装目录必须尚不存在，已有实例请使用 health 检查")
	}
	parent := filepath.Dir(home)
	for _, path := range []string{parent, source} {
		real, err := filepath.EvalSymlinks(path)
		if err != nil || real != path {
			return v, errors.New("安装父目录和来源须已存在且不含符号链接")
		}
		st, err := os.Stat(path)
		if err != nil || !st.IsDir() {
			return v, errors.New("安装父目录或来源无效")
		}
	}
	if unix.Access(source, unix.R_OK|unix.X_OK) != nil || unix.Access(parent, unix.W_OK|unix.X_OK) != nil {
		return v, errors.New("请检查来源读取和安装父目录写入权限")
	}
	if unix.Access("/usr/bin/rsync", unix.X_OK) != nil {
		return v, errors.New("需要 /usr/bin/rsync")
	}
	var st unix.Statfs_t
	if err := unix.Statfs(parent, &st); err != nil {
		return v, err
	}
	v = volume(st)
	if err := (Capacity{Pool: v, Control: v}).Check(0, 0); err != nil {
		return v, err
	}
	return v, nil
}

// StageHome never opens the requested final home for writing. A failed or
// interrupted attempt cannot be mistaken for an installed repository.
func StageHome(ctx context.Context, home, source string, prepare func(string) error) error {
	if _, err := CheckHome(home, source); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(home), ".alink-setup-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	state, pool := filepath.Join(tmp, "state"), filepath.Join(tmp, "pool")
	if err = Init(state, pool); err != nil {
		return err
	}
	if err = prepare(tmp); err != nil {
		return err
	}
	// Only this unpublished repository is relocated. Keep its ID and public key.
	stage, err := configuredStore(state)
	if err != nil {
		return err
	}
	stage.Pool = filepath.Join(home, "pool")
	raw, err := json.Marshal(stage.Config)
	if err != nil {
		return err
	}
	config := filepath.Join(state, "config.json")
	if err = writeNew(config+".new", raw); err != nil {
		return err
	}
	if err = os.Rename(config+".new", config); err != nil {
		return err
	}
	for _, p := range []string{state, pool, tmp} {
		if err = syncDir(p); err != nil {
			return err
		}
	}
	if _, err = CheckHome(home, source); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return renameNew(tmp, home)
}
