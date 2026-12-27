package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
)

func TestHostGroups(t *testing.T) {
	f := setup(t)
	a := f.login(t, "boss", "admin", "")
	a.call(t, "POST", "hosts", `{"Host":"web","Name":"web","HostGroup":"未分组"}`, 403)
	a.call(t, "POST", "hosts", `{"Host":"web","Name":"web","HostGroup":"前端"}`, 200)
	a.call(t, "POST", "hosts", `{"Host":"db","Name":"db","HostGroup":"机密分组"}`, 200)
	op := f.login(t, "ops", "operator", "web")
	if strings.Contains(op.call(t, "GET", "dashboard", "", 200), "机密分组") {
		t.Fatal("scope leaked")
	}
	path := "hosts/web/group"
	var v struct{ Hosts []record }
	must(t, json.Unmarshal([]byte(op.call(t, "GET", "dashboard", "", 200)), &v))
	if len(v.Hosts) != 1 || v.Hosts[0]["group"] != "前端" {
		t.Fatal(v)
	}
	body := `{"HostGroup":"","Token":"` + v.Hosts[0]["groupToken"] + `"}`
	op.call(t, "PUT", path, body, 403)
	a.call(t, "PUT", path, body, 200)
	a.call(t, "PUT", path, body, 403)
	a.call(t, "PUT", path, `{"HostGroup":"后端"}`, 403)
	if !strings.Contains(a.call(t, "POST", "hosts/web/probe", "{}", 200), "连接正常") {
		t.Fatal("probe")
	}
	must(t, os.Rename(f.src, f.src+"-offline"))
	res := a.call(t, "POST", "hosts/web/probe", "{}", 200)
	if strings.Contains(res, f.src) || !strings.Contains(res, "源目录不可用") {
		t.Fatal(res)
	}
}
func TestHostProbeReason(t *testing.T) {
	for message, want := range map[string]string{
		"Host key verification failed":         "主机公钥",
		"Permission denied (publickey)":        "身份验证",
		"Could not resolve hostname":           "名称解析",
		"Connection refused":                   "网络连接",
		"rsync: command not found":             "传输工具",
		"change_dir failed: Permission denied": "源目录",
		"rrsync error: unable to chdir to restricted dir: [Errno 13] Permission denied":        "源目录",
		"rrsync error: unable to chdir to restricted dir: [Errno 2] No such file or directory": "源目录",
	} {
		label := probeReason(backup.Source{Host: "server"}, errors.New(message+" private banner"))
		if !strings.Contains(label, want) || strings.Contains(label, "private") {
			t.Fatal(label)
		}
	}
}
