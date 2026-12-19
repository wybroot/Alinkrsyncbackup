package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWizardPlan(t *testing.T) {
	f := setup(t)
	c := f.c
	cfg := routeFile(t)
	must(t, c.ConfigureChannels(cfg))
	target := backup.Target{Driver: "local", Root: t.TempDir()}
	path := filepath.Join(t.TempDir(), "targets.json")
	b, _ := json.Marshal(map[string]backup.Target{"vault": target})
	must(t, os.WriteFile(path, b, 0600))
	must(t, c.ConfigureTargets(path))
	a := f.login(t, "owner", "admin", "")
	op := f.login(t, "ops", "operator", "web")
	a.post(t, "hosts", `{"Host":"web","Name":"文档"}`)
	a.call(t, "POST", "targets/vault/register", `{"Name":"副本","Target":"vault","Token":"`+target.Fingerprint()+`"}`, 200)
	pool := c.targets["vault"].ID
	body := strings.TrimSuffix(planBody, "}") + `,"Setup":{"CopyCron":"0 5 * * *","Routes":["hook"]},"Target":"vault","Token":"` + pool + `","Recheck":true,"Policy":{"Recent":12,"Enabled":true}}`
	op.call(t, "POST", "jobs/preview", body, 403)
	op.call(t, "POST", "jobs", body, 403)
	a.call(t, "POST", "jobs", strings.Replace(body, "hook", "unknown", 1), 403)
	a.call(t, "POST", "jobs", strings.Replace(body, "0 5 * * *", "bad", 1), 400)
	a.call(t, "POST", "jobs", strings.Replace(body, `"Recent":12`, `"Recent":-1`, 1), 409)
	var preview struct{ Times, CopyTimes []string }
	must(t, json.Unmarshal([]byte(a.call(t, "POST", "jobs/preview", body, 200)), &preview))
	if len(preview.Times) != 3 || len(preview.CopyTimes) != 3 || !strings.Contains(preview.CopyTimes[0], "05:00") {
		t.Fatal(preview)
	}
	c.probeTimes["vault"] -= 901
	a.call(t, "POST", "jobs", body, 403)
	a.call(t, "POST", "targets/vault/probe", "{}", 200)
	must(t, c.db.Exec("CREATE TRIGGER stop_replica BEFORE INSERT ON replicas BEGIN SELECT RAISE(ABORT,'test rollback'); END"))
	a.call(t, "POST", "jobs", body, 500)
	must(t, c.db.Exec("DROP TRIGGER stop_replica"))
	for _, table := range []string{"plans", "replicas", "job_routes", "retention"} {
		rows, e := c.db.Query("SELECT * FROM " + table)
		must(t, e)
		if len(rows) > 0 {
			t.Fatal("partial save", table)
		}
	}
	job := a.post(t, "jobs", body)
	rows, err := c.db.Query("SELECT p.id FROM plans p JOIN replicas r ON r.job=p.id JOIN job_routes j ON j.job=p.id WHERE p.due>0 AND r.due>0 AND r.recheck=1 AND j.route='hook' AND r.pool=? AND r.zone=p.zone AND r.cron='0 5 * * *'", pool)
	must(t, err)
	if len(rows) != 1 || rows[0][0] != job {
		t.Fatal(rows)
	}
	p, err := backup.Current(c.db, job, "UTC")
	must(t, err)
	if !p.Enabled || p.Zone != "Asia/Shanghai" || p.Recent != 12 {
		t.Fatal(p)
	}
	legacy := op.post(t, "jobs", strings.Replace(planBody, "文档备份", "旧客户端", 1))
	rows, err = c.db.Query("SELECT id FROM plans WHERE due=0 AND id=?", legacy)
	must(t, err)
	if len(rows) != 1 {
		t.Fatal("legacy job activated")
	}
	op.post(t, "jobs", strings.Replace(strings.TrimSuffix(planBody, "}")+`,"Setup":{}}`, "文档备份", "运维任务", 1))
}

func TestWizardNotificationScope(t *testing.T) {
	f := setup(t)
	c := f.c
	path := routeFile(t)
	raw, err := os.ReadFile(path)
	must(t, err)
	var routes map[string]channel
	must(t, json.Unmarshal(raw, &routes))
	second := routes["hook"]
	second.URL = "https://example.invalid/other"
	routes["other"] = second
	raw, err = json.Marshal(routes)
	must(t, err)
	must(t, os.WriteFile(path, raw, 0600))
	must(t, c.ConfigureChannels(path))
	a := f.login(t, "owner", "admin", "")
	op := f.login(t, "operator", "operator", "web")
	a.post(t, "hosts", `{"Host":"web","Name":"文档"}`)
	body := strings.TrimSuffix(planBody, "}") + `,"Setup":{"Routes":[]}}`
	local := a.post(t, "jobs", body)
	named := a.post(t, "jobs", strings.Replace(strings.Replace(body, "[]", `["hook"]`, 1), "文档备份", "指定渠道", 1))
	for _, job := range []string{local, named, "@system"} {
		must(t, backup.Alarm(c.db, job, "backup", "error"))
	}
	must(t, c.ConfigureChannels(path))
	check := func(job, event string, n int) {
		rows, e := c.db.Query("SELECT route FROM outbox o JOIN incidents i ON i.id=o.incident WHERE i.job=? AND o.event=?", job, event)
		must(t, e)
		if len(rows) != n || n == 1 && rows[0][0] != "hook" {
			t.Fatal(job, event, rows)
		}
	}
	check(local, "raised", 0)
	check(named, "raised", 1)
	check("@system", "raised", 2)
	url := "jobs/" + local + "/notifications"
	op.call(t, "PUT", url, `{"Setup":{}}`, 403)
	a.call(t, "PUT", url, `{"Setup":{"Routes":["hook","hook"]}}`, 403)
	a.call(t, "PUT", url, `{"Setup":{}}`, 200)
	must(t, backup.Alarm(c.db, local, "backup", ""))
	must(t, backup.Alarm(c.db, named, "backup", ""))
	check(local, "resolved", 0)
	check(named, "resolved", 1)
	must(t, backup.Alarm(c.db, local, "backup", "error again"))
	check(local, "raised", 2)
}
