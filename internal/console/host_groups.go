package console

import (
	"context"
	"errors"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"

	"alinkbackup/internal/backup"
)

// Groups only organize sources. Membership never changes the session scope.
func (c *Console) setHostGroup(s session, id, group, revision string) error {
	group = strings.TrimSpace(group)
	if s.Role != "admin" || !s.allowed(id) || len(group) > 128 || !utf8.ValidString(group) || strings.IndexFunc(group, unicode.IsControl) >= 0 || group == "未分组" {
		return problem("需要管理员权限和有效分组名，留空可移出分组")
	}
	rows, err := c.db.Query("SELECT coalesce(g.revision,''),coalesce(g.label,'') FROM hosts h LEFT JOIN host_groups g ON g.host=h.id WHERE h.id=?", id)
	if err != nil {
		return err
	}
	if len(rows) != 1 || rows[0][0] != revision {
		return problem("来源分组已变化，请刷新后重新核对")
	}
	if rows[0][1] == group {
		return nil
	}
	if err = c.db.Exec("INSERT INTO host_groups(host,label,revision) VALUES(?,?,?) ON CONFLICT(host) DO UPDATE SET label=excluded.label,revision=excluded.revision", id, group, token()); err != nil {
		return err
	}
	op := "调整来源分组"
	if group == "" {
		op = "移出来源分组"
	}
	return auditResult(c.db, s.Name, op, id, "succeeded")
}

// Do not forward stderr, remote banners, source paths or credential filenames.
func probeReason(src backup.Source, err error) string {
	if src.Database != nil {
		return reason(err)
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "连接超时，请检查网络和来源负载"
	case strings.Contains(err.Error(), "来源已移除或变更"):
		return "来源配置已变化，请核对登记信息"
	}
	if label := connectionFailure(err); label != "" {
		return label
	}
	switch {
	case src.Host != "" && errors.Is(err, os.ErrNotExist):
		return "SSH 身份或主机公钥配置文件缺失"
	case src.Local != "" && (errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission)):
		return "源目录不可用，请检查路径和读取权限"
	default:
		return reason(err)
	}
}

type diagnostic string

func (d diagnostic) has(parts ...string) bool {
	for _, p := range parts {
		if strings.Contains(string(d), p) {
			return true
		}
	}
	return false
}

// A timeout can accompany a key error. Use the same evidence for the
// public message and the decision to suppress automatic retries.
func (d diagnostic) sshFailure() string {
	switch {
	case d.has("Host key verification failed", "REMOTE HOST IDENTIFICATION HAS CHANGED"):
		return "SSH 主机公钥核对失败"
	case d.has("Permission denied (publickey", "Load key ", "Bad permissions", "UNPROTECTED PRIVATE KEY FILE", "invalid format"):
		return "SSH 身份验证失败，请检查账号与密钥权限"
	}
	return ""
}

// Both connection checks and failed transfers use these fixed public labels.
// Never include the SSH banner or the original rsync diagnostic.
func connectionFailure(err error) string {
	d := diagnostic(err.Error())
	if label := d.sshFailure(); label != "" {
		return label
	}
	has := d.has
	switch {
	case has("change_dir", "unable to chdir to restricted dir", "opendir", "link_stat", "本地源目录不可用", "源必须是独立", "源目录为空"):
		return "源目录不可用，请检查路径和读取权限"
	case has("Permission denied"):
		return "SSH 或源目录访问被拒绝"
	case has("timeout in data send/receive"):
		return "传输超时，请检查网络和来源负载"
	case has("Connection timed out", "Connection timeout", "Timeout, server", "timed out during banner exchange"):
		return "连接超时，请检查网络和来源负载"
	case has("Could not resolve hostname", "Name or service not known", "Temporary failure in name resolution"):
		return "SSH 名称解析失败，请检查主机名与 DNS"
	case has("No route to host", "Connection refused", "Network is unreachable", "Connection reset by peer"):
		return "网络连接失败，请检查地址、端口和 SSH 服务"
	case has("rsync: not found", "rsync: command not found", "protocol version mismatch", "unknown option", "unrecognized option"), errors.Is(err, os.ErrNotExist) && has("/usr/bin/rsync", "/usr/bin/ssh"):
		return "传输工具不可用，请检查 rsync 与 SSH 的安装和版本"
	}
	return ""
}
