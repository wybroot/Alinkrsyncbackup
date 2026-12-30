package console

import (
	"alinkbackup/internal/catalog"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDiagnosticWorker(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	c := f.c
	op := f.login(t, "ops", "operator", "db")
	op.call(t, "POST", "diagnostics/connections", "{}", 403)
	f.login(t, "restore", "restorer", "web").call(t, "GET", "dashboard?diagnostics=1", "", 403)
	a.call(t, "POST", "diagnostics/other", "{}", 403)
	delete(c.probes, "vault")
	read := func(who *client) diagnosticReport {
		t.Helper()
		var result struct{ Diagnostics diagnosticReport }
		raw := who.call(t, "GET", "dashboard?diagnostics=1", "", 200)
		if strings.Contains(raw, f.state) || strings.Contains(raw, target.Root) || strings.Contains(raw, f.src) {
			t.Fatal("path leaked")
		}
		must(t, json.Unmarshal([]byte(raw), &result))
		return result.Diagnostics
	}
	check := func(v diagnosticReport, name, state string) {
		t.Helper()
		for _, r := range v.Checks {
			if r["name"] == name {
				if r["state"] != state {
					t.Fatal(name, state, r)
				}
				return
			}
		}
		t.Fatal("missing", name, v)
	}
	check(read(a), "控制库", "unknown")
	must(t, c.schedule(now()))
	a.call(t, "POST", "diagnostics/connections", "{}", 200)
	a.call(t, "POST", "diagnostics/local", "{}", 403)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); c.diagnosticWorker(ctx) }()
	defer func() { cancel(); <-done }()
	wait := func() diagnosticReport {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			v := read(a)
			if !v.Progress.Running {
				if v.Progress.Total != 5 || v.Progress.Done != 5 || v.Progress.Error != "" {
					t.Fatal(v)
				}
				return v
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("diagnostics timeout")
		return diagnosticReport{}
	}
	v := wait()
	for _, name := range []string{"调度心跳", "rsync", "主池身份", "控制库", "文件主机", "vault"} {
		check(v, name, "ok")
	}
	if c.selectable("vault") {
		t.Fatal("read check granted write approval")
	}
	scoped := read(op)
	if scoped.Progress != nil {
		t.Fatal(scoped)
	}
	for _, r := range scoped.Checks {
		if r["group"] == "source" || r["group"] == "target" {
			t.Fatal(r)
		}
	}
	a.post(t, "targets/vault/probe", "{}")
	if !c.selectable("vault") {
		t.Fatal("manual probe did not enable target")
	}
	must(t, os.Rename(f.src, f.src+".offline"))
	must(t, os.Rename(target.Root, target.Root+".offline"))
	a.call(t, "POST", "diagnostics/connections", "{}", 200)
	v = wait()
	check(v, "文件主机", "failed")
	check(v, "vault", "failed")
	check(v, "控制库", "ok")
	if c.selectable("vault") {
		t.Error("stale probe survived a failed identity check")
	}
	var view struct{ Targets []record }
	must(t, json.Unmarshal([]byte(a.call(t, "GET", "dashboard", "", 200)), &view))
	if len(view.Targets) != 1 || view.Targets[0]["selectable"] != "false" || !strings.Contains(view.Targets[0]["status"], "重新测试") {
		t.Fatal("target list retained stale approval", view.Targets)
	}
	a.call(t, "POST", "jobs/"+job+"/replicas", `{"Target":"vault"}`, 403)
	must(t, os.Rename(target.Root+".offline", target.Root))
	a.call(t, "POST", "diagnostics/connections", "{}", 200)
	check(wait(), "vault", "ok")
	if c.selectable("vault") {
		t.Fatal("read-only recovery revived stale approval")
	}
	a.post(t, "targets/vault/probe", "{}")
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
}

func TestDiagnosticHeartbeatAndReadOnlyCatalog(t *testing.T) {
	f := setup(t)
	c := f.c
	path := c.diagnostics.catalog
	must(t, catalog.Diagnose(t.Context(), path))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if catalog.Diagnose(ctx, path) == nil {
		t.Fatal("cancellation ignored")
	}
	missing := filepath.Join(t.TempDir(), "missing.db")
	if catalog.Diagnose(t.Context(), missing) == nil {
		t.Fatal("accepted missing db")
	}
	if _, e := os.Stat(missing); !os.IsNotExist(e) {
		t.Fatal(e)
	}
	link := missing + ".link"
	must(t, os.Symlink(path, link))
	if catalog.Diagnose(t.Context(), link) == nil {
		t.Fatal("followed catalog link")
	}
	must(t, c.db.Exec("PRAGMA foreign_keys=OFF"))
	must(t, c.db.Exec("INSERT INTO drill_plans VALUES('orphan',1,1,1,0)"))
	must(t, c.db.Exec("PRAGMA foreign_keys=ON"))
	if catalog.Diagnose(t.Context(), path) == nil {
		t.Fatal("missed invalid reference")
	}
	at := now()
	must(t, c.schedule(at))
	s := session{Role: "admin", Scope: "*"}
	d, e := c.dashboard(nil, s, nil)
	must(t, e)
	for _, tc := range []struct {
		offset int64
		want   string
	}{{60, "ok"}, {61, "failed"}, {-1, "warning"}} {
		v, e := c.diagnosticView(s, d, at+tc.offset)
		must(t, e)
		if r := v.Checks[0]; r["state"] != tc.want {
			t.Fatal(r)
		}
	}
}

func TestDiagnosticAutomaticLocalOnly(t *testing.T) {
	f, _, _, _ := replicaSetup(t)
	c := f.c
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); c.diagnosticWorker(ctx) }()
	defer func() { cancel(); <-done }()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		p := c.diagnostics.progress
		n := len(c.diagnostics.targets)
		c.mu.Unlock()
		if p.Ended > 0 {
			if p.Done != 3 || n != 0 || p.Mode != "auto" {
				t.Fatal(p, n)
			}
			rows, e := c.db.Query("SELECT checked FROM hosts")
			must(t, e)
			if rows[0][0] != "0" {
				t.Fatal(rows)
			}
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("automatic scan missing")
}
