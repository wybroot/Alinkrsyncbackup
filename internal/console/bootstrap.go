package console

import (
	"alinkbackup/internal/backup"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

type Setup struct {
	Home, Source, Admin string
	Port                int
}
type SetupResult struct {
	Setup
	State, Address, Repo, Plan string
	Volume                     backup.Volume
}

func (o Setup) PlanInstall() (SetupResult, error) {
	if !key.MatchString(o.Admin) || o.Port < 1 || o.Port > 65535 {
		return SetupResult{}, errors.New("管理员账号或端口无效")
	}
	for _, p := range []string{o.Home, o.Source} {
		if !utf8.ValidString(p) || strings.IndexFunc(p, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
			return SetupResult{}, errors.New("路径必须是有效 UTF-8 且不能包含控制字符")
		}
	}
	v, err := backup.CheckHome(o.Home, o.Source)
	return SetupResult{Setup: o, State: "checked", Volume: v, Address: fmt.Sprintf("127.0.0.1:%d", o.Port)}, err
}

func installFile(path string, mode os.FileMode, src io.Reader) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_EXCL|os.O_CREATE, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, src)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

func (o Setup) Install(ctx context.Context, password string) (SetupResult, error) {
	result, err := o.PlanInstall()
	if err != nil {
		return result, err
	}
	if !utf8.ValidString(password) || strings.ContainsAny(password, "\r\n\x00") || len(password) < 12 || len(password) > 256 {
		return result, errors.New("管理员密码需要 12 到 256 字节的单行文本")
	}
	err = backup.StageHome(ctx, o.Home, o.Source, func(tmp string) error {
		state := filepath.Join(tmp, "state")
		for _, name := range []string{"recovered", "restore-work", "inbox", "replica"} {
			if err := os.Mkdir(filepath.Join(tmp, name), 0700); err != nil {
				return err
			}
		}
		if err := Account(state, o.Admin, "admin", "*", password); err != nil {
			return err
		}
		sources := filepath.Join(tmp, "sources.json")
		source := backup.Source{Local: o.Source}
		config, err := json.MarshalIndent(map[string]backup.Source{"docs": source}, "", "  ")
		if err != nil {
			return err
		}
		if err = installFile(sources, 0600, strings.NewReader(string(config))); err != nil {
			return err
		}
		profiles, _ := json.MarshalIndent(map[string]profile{
			"linux":   {Kind: "local", Root: filepath.Join(o.Home, "inbox")},
			"windows": {Kind: "windows", Root: filepath.Join(o.Home, "inbox")},
			"replica": {Kind: "local-target", Root: filepath.Join(o.Home, "replica")},
		}, "", "  ")
		if err = installFile(filepath.Join(tmp, "profiles.json"), 0600, strings.NewReader(string(profiles))); err != nil {
			return err
		}
		dest := func(base string) string {
			raw, _ := json.MarshalIndent(map[string]any{"sandbox": map[string]any{
				"Isolated": true, "Root": filepath.Join(base, "recovered"), "Work": filepath.Join(base, "restore-work"), "Allow": []string{o.Admin},
			}}, "", "  ")
			return string(raw)
		}
		test := filepath.Join(tmp, ".check.json")
		if err = installFile(test, 0600, strings.NewReader(dest(tmp))); err != nil {
			return err
		}
		store, err := backup.Open(state)
		if err != nil {
			return err
		}
		defer store.Close()
		if err = CheckConfig(store, sources, "", test, "", ""); err != nil {
			return err
		}
		if err = os.Remove(test); err != nil {
			return err
		}
		if err = installFile(filepath.Join(tmp, "destinations.json"), 0600, strings.NewReader(dest(o.Home))); err != nil {
			return err
		}
		probe, stop := context.WithTimeout(ctx, 30*time.Second)
		defer stop()
		if err = store.Probe(probe, source); err != nil {
			return errors.New("rsync 读取来源失败，请检查目录权限")
		}
		c, err := Open(ctx, state, sources, store)
		if err != nil {
			return err
		}
		defer c.Close()
		actor := session{Name: o.Admin, Role: "admin", Scope: "*"}
		if err = c.db.Transaction(func() error {
			if _, _, e := c.change(actor, "POST /api/v1/hosts", "", "", action{Name: "本机文件", Host: "docs"}); e != nil {
				return e
			}
			out, _, e := c.change(actor, "POST /api/v1/jobs", "", "", action{Name: "本机文件备份", Host: "docs", Cron: "0 2 * * *", Zone: "Asia/Shanghai"})
			if e != nil {
				return e
			}
			result.Plan = out.(map[string]string)["id"]
			return c.db.Exec("UPDATE hosts SET checked=unixepoch(),probe='连接正常' WHERE id='docs'")
		}); err != nil {
			return err
		}
		result.Repo = store.Repo
		in, err := os.Open("/proc/self/exe")
		if err != nil {
			return err
		}
		defer in.Close()
		if err = installFile(filepath.Join(tmp, "alinkbackup"), 0700, in); err != nil {
			return err
		}
		script := strings.ReplaceAll(launcher, "@ADDRESS@", result.Address)
		if err = installFile(filepath.Join(tmp, "console"), 0700, strings.NewReader(script)); err != nil {
			return err
		}
		escaped := strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "%", "%%", "$", "$$").Replace(filepath.Join(o.Home, "console"))
		if err = installFile(filepath.Join(tmp, "alinkbackup.service"), 0600, strings.NewReader(strings.ReplaceAll(unit, "@LAUNCHER@", escaped))); err != nil {
			return err
		}
		return store.Capacity().Check(0, 0)
	})
	if err != nil {
		return SetupResult{}, err
	}
	result.State = "installed"
	return result, nil
}

const launcher = `#!/bin/sh
set -eu
umask 077
base=$(CDPATH= cd -P -- "$(dirname -- "$0")" && pwd)
case "${1:-serve}" in
    health) exec "$base/alinkbackup" health -state "$base/state" ;;
    check) shift; set -- -check "$@" ;;
    primary-add) shift; exec "$base/alinkbackup" primary-add -state "$base/state" -sources "$base/sources.json" -profiles "$base/profiles.json" -destinations "$base/destinations.json" "$@" ;;
    serve) if [ "$#" -gt 0 ]; then shift; fi ;;
    *) echo '用法 console [serve|check|health|primary-add]' >&2; exit 2 ;;
esac
exec "$base/alinkbackup" serve -state "$base/state" -sources "$base/sources.json" -profiles "$base/profiles.json" -destinations "$base/destinations.json" -listen @ADDRESS@ "$@"
`

const unit = `[Unit]
Description=AlinkRsyncBackup local console

[Service]
Type=simple
UMask=0077
ExecStart="@LAUNCHER@" serve
Restart=on-failure
RestartSec=10
TimeoutStopSec=120
NoNewPrivileges=true

[Install]
WantedBy=default.target
`
