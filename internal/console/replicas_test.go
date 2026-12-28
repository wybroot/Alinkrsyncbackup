package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func replicaSetup(t *testing.T) (*fixture, *client, string, backup.Target) {
	f := setup(t)
	target := backup.Target{Driver: "local", Root: t.TempDir()}
	p, err := target.Probe(t.Context(), true, f.c.store.Pool)
	must(t, err)
	target.ID = p.ID
	path := filepath.Join(t.TempDir(), "targets.json")
	b, err := json.Marshal(map[string]backup.Target{"vault": target})
	must(t, err)
	must(t, os.WriteFile(path, b, 0600))
	must(t, f.c.ConfigureTargets(path))
	a := f.login(t, "boss", "admin", "")
	job := a.job(t)
	a.call(t, "POST", "jobs/"+job+"/replicas", `{"Target":"vault"}`, 403)
	a.post(t, "targets/vault/probe", "{}")
	return f, a, job, target
}

func TestReplicaQueuePinsOriginal(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	run := func() string {
		a.key = token()
		id := a.post(t, "jobs/"+job+"/runs", "{}")
		_, err := f.c.runOne(t.Context())
		must(t, err)
		return id
	}
	first := run()
	offline := filepath.Join(t.TempDir(), "offline")
	must(t, os.Rename(target.Root, offline))
	_, err := f.c.copyOne(t.Context())
	must(t, err)
	must(t, os.WriteFile(filepath.Join(f.src, "报告"), []byte("newer"), 0600))
	second := run()
	must(t, os.RemoveAll(f.src))
	rows, err := f.c.db.Query("SELECT id,origin,state FROM copies ORDER BY id")
	must(t, err)
	if len(rows) != 2 || rows[0][1] != first || rows[0][2] != "failed" || rows[1][1] != second || rows[1][2] != "queued" {
		t.Fatal(rows)
	}
	plan, err := backup.Plan(f.c.db, job, backup.Policy{Recent: 1, Zone: "UTC"}, time.Now())
	must(t, err)
	found := false
	for _, d := range plan.Versions {
		if d.ID == first {
			found = !d.Candidate && strings.Contains(d.Reason, "待复制保护")
		}
	}
	if !found {
		t.Fatal(plan)
	}
	must(t, os.Rename(offline, target.Root))
	retry := "copies/" + rows[0][0] + "/retry"
	op := f.login(t, "other", "operator", "db")
	op.call(t, "POST", retry, "{}", 403)
	if strings.Contains(op.call(t, "GET", "dashboard", "", 200), first) {
		t.Fatal("unscoped dashboard")
	}
	a.call(t, "POST", retry, "{}", 200)
	_, err = f.c.copyOne(t.Context())
	must(t, err)
	dest := filepath.Join(t.TempDir(), "restore")
	_, err = target.ReadArchive(t.Context(), filepath.Join(f.state, "config.json"), first, dest, false)
	must(t, err)
	data, err := os.ReadFile(filepath.Join(dest, "报告"))
	must(t, err)
	if string(data) != "secret file" {
		t.Fatal(string(data))
	}
	view := a.call(t, "GET", "dashboard", "", 200)
	if !strings.Contains(view, "目标逐文件读回通过") || strings.Contains(view, target.Root) {
		t.Fatal(view)
	}
	cancel := "copies/" + rows[1][0] + "/abandon"
	a.call(t, "POST", cancel, `{"Origin":"`+first+`"}`, 403)
	a.call(t, "POST", cancel, `{"Origin":"`+second+`"}`, 200)
	if more, err := f.c.copyOne(t.Context()); err != nil || more {
		t.Fatal(more, err)
	}
}

func TestScheduledReplicaPauseResume(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := f.c.runOne(t.Context())
	must(t, err)
	replica := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault","Cron":"0 1 * * *","Recheck":true}`)
	a.call(t, "POST", "replicas/"+replica+"/pause", "{}", 200)
	future := time.Now().Add(48 * time.Hour)
	must(t, f.c.releaseCopies(future))
	check := func(want string) {
		rows, err := f.c.db.Query("SELECT state FROM copies")
		must(t, err)
		if len(rows) != 1 || rows[0][0] != want {
			t.Fatal(rows)
		}
	}
	check("waiting")
	paused := func(action string) {
		t.Helper()
		if msg := a.call(t, "POST", "copies/1/"+action, "{}", 403); !strings.Contains(msg, "复制任务已暂停") {
			t.Fatal(msg)
		}
		var view struct{ Copies []record }
		must(t, json.Unmarshal([]byte(a.call(t, "GET", "dashboard?copyState=all", "", 200)), &view))
		if len(view.Copies) != 1 || view.Copies[0]["enabled"] != "0" {
			t.Fatal(view)
		}
		if ran, e := f.c.copyOne(t.Context()); e != nil || ran {
			t.Fatal(ran, e)
		}
	}
	paused("retry")
	check("waiting")
	a.call(t, "POST", "replicas/"+replica+"/resume", "{}", 200)
	must(t, f.c.releaseCopies(future))
	check("queued")
	_, err = f.c.copyOne(t.Context())
	must(t, err)
	check("succeeded")
	a.call(t, "POST", "replicas/"+replica+"/pause", "{}", 200)
	paused("verify")
	check("succeeded")
	a.call(t, "POST", "replicas/"+replica+"/resume", "{}", 200)
	// Rechecks must work after the primary disappears and must never republish
	// or silently repair damaged target bytes.
	must(t, os.Rename(f.c.store.Pool, f.c.store.Pool+".offline"))
	must(t, f.c.db.Exec("UPDATE copies SET checked=unixepoch()-31*86400"))
	if more, err := f.c.copyOne(t.Context()); !more || err != nil {
		t.Fatal(more, err)
	}
	check("succeeded")
	parts, err := filepath.Glob(filepath.Join(target.Root, "*.bin"))
	must(t, err)
	must(t, os.WriteFile(parts[0], []byte("bad"), 0600))
	a.call(t, "POST", "copies/1/verify", "{}", 200)
	_, err = f.c.copyOne(t.Context())
	must(t, err)
	check("failed")
	a.call(t, "POST", "replicas/"+replica+"/pause", "{}", 200)
	paused("retry")
	check("failed")
	a.call(t, "POST", "replicas/"+replica+"/resume", "{}", 200)
	view := a.call(t, "GET", "dashboard", "", 200)
	if !strings.Contains(view, "副本复核失败") {
		t.Fatal(view)
	}
}

func TestCopyRemoteErrors(t *testing.T) {
	for _, failure := range []error{backup.ErrSFTPHostKey, backup.ErrSFTPUpload, backup.ErrSFTPPending, backup.ErrSFTPSync, backup.ErrS3Throttle, backup.ErrS3Denied, backup.ErrS3Unavailable, backup.ErrS3Transport, backup.ErrObjectLock} {
		for _, prefix := range []string{"分卷 7 读取失败", "分卷 7 写入失败"} {
			if got := copyError(fmt.Errorf("%s: private detail %w", prefix, failure)); got != failure.Error() {
				t.Fatal(got)
			}
		}
	}
}

func TestTargetProbeAuditOutcome(t *testing.T) {
	f, a, _, target := replicaSetup(t)
	offline := target.Root + ".offline"
	must(t, os.Rename(target.Root, offline))
	msg := a.call(t, "POST", "targets/vault/probe", "{}", 409)
	must(t, os.Rename(offline, target.Root))
	if strings.Contains(msg, target.Root) || f.c.selectable("vault") {
		t.Fatal(msg)
	}
	a.post(t, "targets/vault/probe", "{}")
	rows, err := f.c.db.Query("SELECT outcome FROM activity WHERE target='vault' ORDER BY seq")
	must(t, err)
	if fmt.Sprint(rows) != "[[succeeded] [failed] [succeeded]]" {
		t.Fatal(rows)
	}
}
