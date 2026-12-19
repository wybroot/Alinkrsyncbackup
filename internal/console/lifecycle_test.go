package console

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func lifecycleFor(t *testing.T, a *client, job string) lifecycle {
	t.Helper()
	var v lifecycle
	must(t, json.Unmarshal([]byte(a.call(t, "GET", "jobs/"+job+"/lifecycle", "", 200)), &v))
	return v
}
func transition(t *testing.T, a *client, job, op, name string, v lifecycle, code int) string {
	t.Helper()
	body, _ := json.Marshal(record{"Name": name, "Token": v.Token})
	return a.call(t, "POST", "jobs/"+job+"/lifecycle/"+op, string(body), code)
}

func TestLifecycleCloneAndDelete(t *testing.T) {
	f := setup(t)
	a := f.login(t, "admin", "admin", "")
	ops := f.login(t, "ops", "operator", "web")
	other := f.login(t, "other", "operator", "db")
	a.post(t, "hosts", `{"Name":"文件主机","Host":"web"}`)
	job := a.post(t, "jobs", strings.TrimSuffix(planBody, "}")+`,"Policy":{"Enabled":true,"Recent":17},"Setup":{"Routes":[]}}`)
	other.call(t, "GET", "jobs/"+job+"/lifecycle", "", 403)
	v := lifecycleFor(t, ops, job)
	if !v.Config.Enabled || v.History != nil || v.Config.Routes != nil {
		t.Fatal(v)
	}
	transition(t, ops, job, "archive", v.Config.Name, v, 403)
	transition(t, ops, job, "pause", "", v, 200)
	transition(t, ops, job, "resume", "", v, 403)
	transition(t, ops, job, "resume", "", lifecycleFor(t, ops, job), 200)
	v = lifecycleFor(t, a, job)
	if !v.Config.Enabled || len(v.History) != 3 {
		t.Fatal(v)
	}
	var result record
	must(t, json.Unmarshal([]byte(transition(t, a, job, "clone", "测试克隆", v, 200)), &result))
	clone := result["id"]
	cv := lifecycleFor(t, a, clone)
	if cv.Config.Enabled || cv.Config.Policy.Enabled || cv.Config.Policy.Recent != 17 || cv.Config.Routes == nil || cv.Config.Cron != v.Config.Cron || clone == job {
		t.Fatal(cv)
	}
	transition(t, a, clone, "delete", cv.Config.Name, cv, 403)
	transition(t, a, clone, "archive", "错误名称", cv, 403)
	transition(t, a, clone, "archive", cv.Config.Name, cv, 200)
	cv = lifecycleFor(t, a, clone)
	if !cv.CanDelete {
		t.Fatal(cv)
	}
	transition(t, a, clone, "delete", "错误", cv, 403)
	transition(t, a, clone, "delete", cv.Config.Name, cv, 200)
	a.call(t, "GET", "jobs/"+clone+"/lifecycle", "", 403)
	rows, err := f.c.db.Query("SELECT action FROM plan_changes WHERE job=? ORDER BY seq DESC", clone)
	must(t, err)
	if len(rows) != 3 || rows[0][0] != "删除空任务" {
		t.Fatal(rows)
	}
	if !lifecycleFor(t, a, job).Config.Enabled {
		t.Fatal("changed original")
	}
}

func TestArchiveKeepsRestore(t *testing.T) {
	f := setup(t)
	a := f.login(t, "owner", "admin", "")
	job := a.job(t)
	run := a.post(t, "jobs/"+job+"/runs", "{}")
	v := lifecycleFor(t, a, job)
	if !v.Busy {
		t.Fatal(v)
	}
	transition(t, a, job, "archive", v.Config.Name, v, 403)
	_, err := f.c.runOne(t.Context())
	must(t, err)
	must(t, f.c.db.Exec("UPDATE protection SET expires=1 WHERE id=?", run))
	v = lifecycleFor(t, a, job)
	transition(t, a, job, "archive", v.Config.Name, v, 200)
	f.c.Close()
	f.c, err = Open(t.Context(), f.state, f.path, f.c.store)
	must(t, err)
	f.handler = f.c.Handler()
	a = f.login(t, "owner", "admin", "")
	v = lifecycleFor(t, a, job)
	if !v.Config.Archived || v.CanDelete || v.Config.Enabled || v.Config.Policy.Enabled {
		t.Fatal(v)
	}
	transition(t, a, job, "delete", v.Config.Name, v, 403)
	a.call(t, "POST", "jobs/"+job+"/runs", "{}", 403)
	a.call(t, "PUT", "jobs/"+job, planBody, 403)
	a.call(t, "POST", "jobs/"+job+"/retention", `{"Token":"old","Policy":{"Enabled":true}}`, 403)
	if _, err = f.c.store.Backup(t.Context(), job, f.c.sources["web"]); err == nil {
		t.Fatal("archived backup accepted")
	}
	must(t, f.c.schedule(now()+86400))
	must(t, f.c.store.Maintain(t.Context(), time.Now().Add(72*time.Hour)))
	rows, err := f.c.db.Query("SELECT expires FROM protection WHERE id=?", run)
	must(t, err)
	if len(rows) != 1 || rows[0][0] != "0" {
		t.Fatal(rows)
	}
	dest := filepath.Join(t.TempDir(), "recovered")
	_, err = f.c.store.Restore(t.Context(), run, "", dest, false)
	must(t, err)
	content, err := os.ReadFile(filepath.Join(dest, "报告"))
	must(t, err)
	if string(content) != "secret file" {
		t.Fatal("wrong version")
	}
	transition(t, a, job, "unarchive", "", v, 200)
	v = lifecycleFor(t, a, job)
	if v.Config.Archived || v.Config.Enabled || v.Config.Policy.Enabled {
		t.Fatal(v)
	}
	a.post(t, "jobs/"+job+"/runs", "{}")
}

func TestArchiveKeepsIndependentCopy(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	id := a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := f.c.runOne(t.Context())
	must(t, err)
	v := lifecycleFor(t, a, job)
	transition(t, a, job, "archive", v.Config.Name, v, 200)
	must(t, os.Rename(f.src, f.src+"-offline"))
	_, err = f.c.copyOne(t.Context())
	must(t, err)
	rows, err := f.c.db.Query("SELECT state FROM copies WHERE origin=?", id)
	must(t, err)
	if len(rows) != 1 || rows[0][0] != "succeeded" {
		t.Fatal(rows)
	}
	if lifecycleFor(t, a, job).CanDelete {
		t.Fatal("archived job still owns a copy")
	}
}

func TestLifecycleStaleDeleteAndArchiveRollback(t *testing.T) {
	f := setup(t)
	a := f.login(t, "owner", "admin", "")
	job := a.job(t)
	v := lifecycleFor(t, a, job)
	must(t, f.c.db.Exec("CREATE TRIGGER fail_archive BEFORE INSERT ON plan_archives BEGIN SELECT RAISE(ABORT,'simulate archive failure'); END"))
	transition(t, a, job, "archive", v.Config.Name, v, 500)
	must(t, f.c.db.Exec("DROP TRIGGER fail_archive"))
	if lifecycleFor(t, a, job).Token != v.Token {
		t.Fatal("partial change on abort")
	}
	transition(t, a, job, "archive", v.Config.Name, v, 200)
	archived := lifecycleFor(t, a, job)
	a.call(t, "PUT", "jobs/"+job+"/notifications", `{"Setup":{"Routes":[]}}`, 200)
	transition(t, a, job, "delete", v.Config.Name, archived, 403)
	current := lifecycleFor(t, a, job)
	if !current.CanDelete || current.Token == archived.Token {
		t.Fatal(current)
	}
}
