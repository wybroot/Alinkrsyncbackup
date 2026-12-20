package console

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDiagnosticPolicyAndAutomaticConnections(t *testing.T) {
	f, a, _, _ := replicaSetup(t)
	c := f.c
	op := f.login(t, "ops", "operator", "*")
	read := func() diagnosticSchedule {
		t.Helper()
		var v struct{ Diagnostics diagnosticReport }
		must(t, json.Unmarshal([]byte(a.call(t, "GET", "dashboard?diagnostics=1", "", 200)), &v))
		return *v.Diagnostics.Schedule
	}
	put := func(who *client, v diagnosticSchedule, status int) {
		t.Helper()
		raw, e := json.Marshal(action{Token: v.Token, Diagnostics: &v.Policy})
		must(t, e)
		who.call(t, "PUT", "diagnostics/policy", string(raw), status)
	}
	v := read()
	if v.Policy != (diagnosticPolicy{LocalMinutes: 60, Failures: 1}) || v.NextConnections != 0 {
		t.Fatal(v)
	}
	if strings.Contains(op.call(t, "GET", "dashboard?diagnostics=1", "", 200), "ConnectionMinutes") {
		t.Fatal("operator can see policy")
	}
	put(op, v, 403)
	for _, p := range []diagnosticPolicy{{4, 15, 1, 0}, {1441, 15, 1, 0}, {5, 14, 1, 0}, {5, 10081, 1, 0}, {5, 15, 0, 0}, {5, 15, 11, 0}, {5, 15, 1, -1}, {5, 15, 1, 3651}} {
		v.Policy = p
		put(a, v, 403)
	}
	v.Policy = diagnosticPolicy{5, 15, 2, 7}
	at := now()
	put(a, v, 200)
	put(a, v, 403)
	v = read()
	if v.NextConnections < at+900 || v.NextConnections > now()+900 || v.Token == "initial" {
		t.Fatal(v)
	}
	c.automaticDiagnostics(t.Context(), now())
	first := read()
	if first.NextLocal != c.diagnostics.progress.Ended+300 || c.diagnostics.progress.Mode != "auto" || len(c.diagnostics.targets) != 0 {
		t.Fatal(first)
	}
	c.automaticDiagnostics(t.Context(), first.NextLocal-1)
	v.Policy.KeepDays = 30
	put(a, v, 200)
	if read().NextConnections != first.NextConnections {
		t.Fatal("unrelated edit shifted connection check")
	}
	// Make both schedules due. A single combined scan should reserve the next slot.
	c.diagnostics.lastAuto = now() - 300
	must(t, c.db.Exec("UPDATE diagnostic_policy SET due=unixepoch()"))
	c.automaticDiagnostics(t.Context(), now())
	p := c.diagnostics.progress
	if p.Mode != "auto-connections" || p.Error != "" || p.Total != 5 || !c.diagnostics.targets["vault"].ok {
		t.Fatal(p)
	}
	v = read()
	if v.NextConnections != p.Ended+900 || v.NextLocal != p.Ended+300 {
		t.Fatal(v)
	}
	raw, e := c.db.Query("SELECT mode FROM diagnostic_runs ORDER BY id")
	must(t, e)
	if len(raw) != 2 || raw[1][0] != "auto-connections" {
		t.Fatal(raw)
	}
	reopened, e := Open(t.Context(), f.state, f.path, c.store)
	must(t, e)
	defer reopened.Close()
	plan, e := reopened.diagnosticPlan()
	must(t, e)
	if plan.NextConnections != v.NextConnections || plan.Policy != v.Policy || plan.Token != v.Token {
		t.Fatal(plan)
	}
	reopened.automaticDiagnostics(t.Context(), now())
	if reopened.diagnostics.progress.Mode != "auto" {
		t.Fatal("startup repeated remote check")
	}
	a.call(t, "POST", "diagnostics/local", "{}", 200)
	put(a, v, 403)
	c.runDiagnostics(t.Context(), <-c.diagnostics.requests == "connections")
	v.Policy.ConnectionMinutes = 0
	put(a, v, 200)
	if read().NextConnections != 0 {
		t.Fatal("remote still scheduled")
	}
	rows, e := c.db.Query("SELECT actor FROM activity WHERE action='设置巡检策略'")
	must(t, e)
	if len(rows) != 3 || rows[0][0] != "boss" {
		t.Fatal(rows)
	}
}

func TestDiagnosticFailureThresholdRetentionAndRestart(t *testing.T) {
	f := setup(t)
	c := f.c
	a := f.login(t, "admin", "admin", "")
	a.call(t, "PUT", "diagnostics/policy", `{"Token":"initial","Diagnostics":{"LocalMinutes":60,"ConnectionMinutes":0,"Failures":2,"KeepDays":1}}`, 200)
	at := now()
	save := func(group, state string, ended int64) {
		t.Helper()
		must(t, c.saveDiagnostics(diagnosticProgress{Mode: "connections", Actor: "admin", Started: ended, Ended: ended}, []record{{"name": "sample", "subject": "object", "group": group, "state": state, "checked": stamp(ended), "message": "probe"}}))
	}
	expect := func(alarms, events, pending int) {
		t.Helper()
		rows, e := c.db.Query("SELECT kind FROM alarms")
		must(t, e)
		incidents, e := c.db.Query("SELECT id FROM incidents")
		must(t, e)
		v, e := c.diagnosticScheduleView()
		must(t, e)
		if len(rows) != alarms || len(incidents) != events || len(v.Pending) != pending {
			t.Fatal(rows, incidents, v)
		}
	}
	save("source", "failed", at-86401)
	save("system", "ok", at)
	expect(0, 0, 1)
	rows, e := c.db.Query("SELECT id FROM diagnostic_runs")
	must(t, e)
	if len(rows) != 1 || rows[0][0] != "2" {
		t.Fatal(rows)
	}
	rows, e = c.db.Query("SELECT run FROM diagnostic_results")
	must(t, e)
	if len(rows) != 1 || rows[0][0] != "2" {
		t.Fatal(rows)
	}
	c, e = Open(t.Context(), f.state, f.path, c.store)
	must(t, e)
	defer c.Close()
	save("source", "failed", at)
	save("source", "failed", at)
	expect(1, 1, 0)
	save("source", "unknown", at)
	expect(1, 1, 0)
	save("source", "ok", at)
	expect(0, 1, 0)
	save("source", "failed", at)
	save("source", "warning", at)
	save("source", "failed", at)
	expect(0, 1, 1)
	save("source", "failed", at)
	expect(1, 2, 0)
}

func TestDiagnosticRetentionBatchAndRollback(t *testing.T) {
	f := setup(t)
	c := f.c
	at := now()
	must(t, c.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<102)
 INSERT INTO diagnostic_runs(mode,actor,started,ended) SELECT 'auto','@system',1,1 FROM n`))
	p := diagnosticProgress{Mode: "auto", Actor: "@system", Started: at, Ended: at}
	checks := []record{{"name": "rsync", "group": "system", "state": "failed", "message": "test", "checked": stamp(at)}}
	count := func(want string) {
		t.Helper()
		rows, e := c.db.Query("SELECT count(*) FROM diagnostic_runs WHERE ended=1")
		must(t, e)
		if rows[0][0] != want {
			t.Fatal(rows)
		}
	}
	must(t, c.saveDiagnostics(p, checks))
	count("102")
	f.login(t, "admin", "admin", "").call(t, "PUT", "diagnostics/policy", `{"Token":"initial","Diagnostics":{"LocalMinutes":60,"Failures":2,"KeepDays":1}}`, 200)
	must(t, c.db.Exec(`CREATE TRIGGER stop_delete BEFORE DELETE ON diagnostic_runs BEGIN SELECT RAISE(ABORT,'stop'); END`))
	if c.saveDiagnostics(p, checks) == nil {
		t.Fatal("expected failure")
	}
	count("102")
	rows, e := c.db.Query("SELECT failures FROM diagnostic_failures")
	must(t, e)
	if len(rows) != 1 || rows[0][0] != "1" {
		t.Fatal(rows)
	}
	must(t, c.db.Exec("DROP TRIGGER stop_delete"))
	must(t, c.saveDiagnostics(p, checks))
	count("2")
	must(t, c.saveDiagnostics(p, checks))
	count("0")
}
