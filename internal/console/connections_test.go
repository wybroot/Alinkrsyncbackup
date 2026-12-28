package console

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConnectionTemplates(t *testing.T) {
	raw, err := os.ReadFile("../../deploy/profiles.example.json")
	must(t, err)
	var profiles map[string]profile
	must(t, json.Unmarshal(raw, &profiles))
	if len(profiles) != 11 {
		t.Fatal("missing example")
	}
	for name, p := range profiles {
		if !p.valid() {
			t.Fatal(name)
		}
		in := connectionInput{Profile: name, ID: "demo", Name: "示例"}
		switch p.Kind {
		case "mysql", "postgresql":
			in.Database = "orders"
			if p.Kind == "mysql" {
				if _, err = p.resolve(in); err == nil {
					t.Fatal("missing DDL acknowledgement")
				}
				in.DDLPaused = true
			}
		case "windows", "smb":
			in.Windows = "OFFICE01"
		case "ssh":
		default:
			in.Path = "child"
		}
		v, err := p.resolve(in)
		must(t, err)
		if v.dst.Driver != "" {
			must(t, v.dst.Validate())
		}
		in.Path = "../escape"
		if _, err = p.resolve(in); err == nil {
			t.Fatal(name)
		}
	}
}

func TestConnectionLifecycle(t *testing.T) {
	f := setup(t)
	path := filepath.Join(t.TempDir(), "profiles.json")
	root, replica := t.TempDir(), t.TempDir()
	must(t, os.Mkdir(filepath.Join(root, "data"), 0700))
	must(t, os.WriteFile(filepath.Join(root, "data", "demo"), []byte("backup"), 0600))
	must(t, os.Symlink(f.src, filepath.Join(root, "link")))
	profiles := map[string]profile{
		"files":  {Kind: "local", Root: root},
		"copy":   {Kind: "local-target", Root: replica},
		"nested": {Kind: "local-target", Root: root},
		"win":    {Kind: "windows", Root: root},
		"remote": {Kind: "ssh", Host: "private.example", Port: 22, User: "backup", KnownHosts: "/etc/hosts", Identity: "/private/id"},
	}
	write := func() { b, e := json.Marshal(profiles); must(t, e); must(t, os.WriteFile(path, b, 0600)) }
	write()
	must(t, os.Chmod(path, 0644))
	if f.c.ConfigureStorage("", path) == nil {
		t.Fatal("accepted public templates")
	}
	must(t, os.Chmod(path, 0600))
	must(t, f.c.ConfigureStorage("", path))
	a := f.login(t, "owner", "admin", "")
	op := f.login(t, "ops", "operator", "web")
	const src = `{"Profile":"files","ID":"docs","Name":"档案","Path":"data"}`
	const save = "connections/save"
	op.call(t, "POST", save, src, 403)
	op.call(t, "GET", "dashboard?connections=1", "", 403)
	csrf := a.csrf
	a.csrf = ""
	a.call(t, "POST", save, src, 403)
	a.csrf = csrf
	for _, bad := range []string{"../data", "/tmp", "x/../data", "."} {
		a.call(t, "POST", save, strings.Replace(src, "data", bad, 1), 400)
	}
	a.call(t, "POST", save, strings.Replace(src, "data", "link", 1), 422)
	a.call(t, "POST", save, strings.Replace(src, "data", "missing", 1), 422)
	a.call(t, "POST", save, strings.Replace(src, "}", `,"Password":"x"}`, 1), 400)
	a.call(t, "POST", "connections/preview", src, 200)
	if len(f.c.connections) != 0 {
		t.Fatal("persisted preview")
	}
	a.call(t, "POST", save, src, 200)
	a.call(t, "POST", save, src, 409)
	a.call(t, "POST", save, `{"Profile":"win","ID":"w1","Windows":"PC01","Name":"Windows 批次","Path":"data"}`, 200)
	a.call(t, "POST", save, `{"Profile":"nested","ID":"bad","Name":"重复目录"}`, 400)
	view := a.call(t, "GET", "dashboard?connections=1", "", 200)
	if strings.Contains(view, root) || strings.Contains(view, "private.example") || strings.Contains(view, "/private/id") || !strings.Contains(view, "档案") {
		t.Fatal(view)
	}
	job := a.post(t, "jobs", strings.Replace(planBody, "web", "docs", 1))
	run := a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := f.c.runOne(t.Context())
	must(t, err)
	rows, err := f.c.db.Query("SELECT state FROM queue WHERE id=?", run)
	must(t, err)
	if len(rows) != 1 || rows[0][0] != "succeeded" {
		t.Fatal(rows)
	}
	const dst = `{"Profile":"copy","ID":"vault","Name":"第二份"}`
	a.call(t, "POST", "connections/preview", dst, 200)
	file := filepath.Join(replica, "keep")
	must(t, os.WriteFile(file, []byte("data"), 0600))
	a.call(t, "POST", save, dst, 422)
	logs, err := f.c.db.Query("SELECT action FROM activity WHERE target='vault' AND outcome='failed'")
	must(t, err)
	if len(logs) != 1 || !strings.Contains(logs[0][0], "目标连接测试") || strings.Contains(logs[0][0], replica) {
		t.Fatal(logs)
	}
	must(t, os.Remove(file))
	a.call(t, "POST", save, dst, 200)
	list, err := os.ReadDir(replica)
	must(t, err)
	if len(list) != 0 || f.c.poolLabels["vault"] != "第二份" {
		t.Fatal("marker or probe left before registration")
	}
	a.call(t, "POST", "targets/vault/register", `{"Target":"vault","Name":"本地二号","Token":"`+f.c.targets["vault"].Fingerprint()+`"}`, 200)
	pool := f.c.targets["vault"].ID
	f.c.Close()
	f.c, err = Open(t.Context(), f.state, f.path, f.c.store)
	must(t, err)
	must(t, f.c.ConfigureStorage("", path))
	if f.c.sources["docs"].Local != filepath.Join(root, "data") || pool == "" || f.c.targets["vault"].ID != pool {
		t.Fatal("lost connection after restart")
	}
	check := func() error { return CheckServeConfig(f.c.store, f.state, f.path, "", "", "", "", path) }
	must(t, check())
	profiles["files"] = profile{Kind: "local", Root: t.TempDir()}
	write()
	if check() == nil {
		t.Fatal("silently rebound connection")
	}
}
