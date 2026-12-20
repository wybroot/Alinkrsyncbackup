package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"strings"
	"testing"
)

func groupRequest(t *testing.T, a *client, op string, g diagnosticGroup, status int) {
	t.Helper()
	b, e := json.Marshal(action{DiagnosticGroup: &g})
	must(t, e)
	a.call(t, "POST", "diagnostic-groups/"+op, string(b), status)
}

func TestDiagnosticGroupIsolation(t *testing.T) {
	f, a, _, _ := replicaSetup(t)
	c := f.c
	read := func() diagnosticSchedule {
		t.Helper()
		var v struct{ Diagnostics diagnosticReport }
		must(t, json.Unmarshal([]byte(a.call(t, "GET", "dashboard?diagnostics=1", "", 200)), &v))
		return *v.Diagnostics.Schedule
	}
	v := read()
	if len(v.Objects) != 2 || v.Objects[0]["category"] != "source" || v.Objects[1]["category"] != "target" {
		t.Fatal(v)
	}
	src, dst := v.Objects[0]["kind"], v.Objects[1]["kind"]
	g := diagnosticGroup{Name: "文件来源", Minutes: 30, Members: []string{src}}
	op := f.login(t, "groupop", "operator", "*")
	groupRequest(t, op, "save", g, 403)
	for _, bad := range []diagnosticGroup{
		{Name: "", Members: []string{src}}, {Name: "none"}, {Name: "unknown", Members: []string{"alien"}},
		{Name: "repeat", Members: []string{src, src}}, {Name: "short", Minutes: 14, Members: []string{src}},
		{Name: "past", Start: now() - 300, End: now() - 100, Members: []string{src}},
	} {
		groupRequest(t, a, "save", bad, 403)
	}
	groupRequest(t, a, "save", g, 200)
	g = read().Groups[0]
	if g.Due <= now() || g.Token == "" {
		t.Fatal(g)
	}
	groupRequest(t, a, "save", diagnosticGroup{Name: "重复", Members: []string{src}}, 403)
	if strings.Contains(op.call(t, "GET", "dashboard?diagnostics=1", "", 200), g.Token) {
		t.Fatal("operator can see group")
	}
	// Group time comes due with global connections disabled.
	must(t, c.db.Exec("UPDATE diagnostic_groups SET due=1"))
	c.automaticDiagnostics(t.Context(), now())
	if c.diagnostics.progress.Done != 4 || len(c.diagnostics.targets) != 0 || read().Groups[0].Due <= now() {
		t.Fatal(c.diagnostics.progress)
	}
	// Global scan checks the target only, leaving the source group's time alone.
	a.call(t, "PUT", "diagnostics/policy", `{"Token":"initial","Diagnostics":{"LocalMinutes":60,"ConnectionMinutes":15,"Failures":1}}`, 200)
	must(t, c.db.Exec("UPDATE diagnostic_policy SET due=1"))
	must(t, c.db.Exec("UPDATE hosts SET checked=0"))
	due := read().Groups[0].Due
	c.automaticDiagnostics(t.Context(), now())
	r, e := c.db.Query("SELECT checked FROM hosts")
	must(t, e)
	if r[0][0] != "0" || !c.diagnostics.targets["vault"].ok || read().Groups[0].Due != due {
		t.Fatal(r, read())
	}
	// Both groups due at once and an active maintenance window on the source.
	g.Start, g.End = now()-50, now()+3600
	groupRequest(t, a, "save", g, 200)
	groupRequest(t, a, "delete", g, 403)
	g = read().Groups[0]
	groupRequest(t, a, "save", diagnosticGroup{Name: "池", Minutes: 60, Members: []string{dst}}, 200)
	must(t, c.db.Exec("UPDATE diagnostic_groups SET due=1"))
	c.automaticDiagnostics(t.Context(), now())
	if c.diagnostics.progress.Total != 4 {
		t.Fatal(c.diagnostics.progress)
	}
	a.call(t, "POST", "diagnostics/connections", "{}", 200)
	groupRequest(t, a, "delete", g, 403)
	c.runDiagnostics(t.Context(), <-c.diagnostics.requests == "connections")
	if c.diagnostics.progress.Done != 4 {
		t.Fatal(c.diagnostics.progress)
	}
	r, e = c.db.Query("SELECT checked FROM hosts")
	must(t, e)
	if r[0][0] != "0" {
		t.Fatal(r)
	}
	// Editing only the window retains the group's overdue slot.
	g.Start, g.End = 0, 0
	groupRequest(t, a, "save", g, 200)
	c.automaticDiagnostics(t.Context(), now())
	r, e = c.db.Query("SELECT checked FROM hosts")
	must(t, e)
	if r[0][0] == "0" {
		t.Fatal("missed resumed group")
	}
	reopened, e := Open(t.Context(), f.state, f.path, c.store)
	must(t, e)
	defer reopened.Close()
	groups, e := reopened.diagnosticGroups()
	must(t, e)
	if len(groups) != 2 {
		t.Fatal(groups)
	}
	for _, group := range groups {
		groupRequest(t, a, "delete", group, 200)
	}
	if len(read().Groups) != 0 {
		t.Fatal("delete failed")
	}
	rows, e := c.db.Query("SELECT count(*) FROM diagnostic_members")
	must(t, e)
	if rows[0][0] != "0" {
		t.Fatal(rows)
	}
}

func TestDiagnosticMaintenanceNotifications(t *testing.T) {
	f, a, _, _ := replicaSetup(t)
	c := f.c
	objects, e := c.diagnosticObjects()
	must(t, e)
	src, dst := objects[0]["kind"], objects[1]["kind"]
	at := now()
	g := diagnosticGroup{Name: "机房维护", Start: at, End: at + 3600, Members: []string{src}, Minutes: -1}
	groupRequest(t, a, "save", g, 200)
	must(t, c.db.Exec("INSERT INTO notice_routes VALUES('route','digest')"))
	must(t, backup.Alarm(c.db, "@system", src, "故障"))
	must(t, backup.Alarm(c.db, "@system", dst, "故障"))
	for _, tc := range []struct {
		when int64
		kind string
	}{{at, dst}, {at + 3599, ""}, {at + 3600, src}} {
		p, e := c.claimNotice(tc.when)
		must(t, e)
		if p.Kind != tc.kind {
			t.Fatal(tc, p)
		}
	}
	must(t, c.db.Exec("UPDATE outbox SET state='succeeded'"))
	a.call(t, "PUT", "reminders", `{"Token":"initial","Reminders":{"UnclaimedMinutes":5,"Zone":"UTC"}}`, 200)
	must(t, c.scheduleReminders(at+600))
	rows, e := c.db.Query("SELECT kind FROM outbox o JOIN incidents i ON i.id=o.incident WHERE o.state='queued'")
	must(t, e)
	if len(rows) != 1 || rows[0][0] != dst {
		t.Fatal(rows)
	}
	must(t, c.scheduleReminders(at+3600))
	rows, e = c.db.Query("SELECT count(*) FROM outbox WHERE state='queued'")
	must(t, e)
	if rows[0][0] != "2" {
		t.Fatal(rows)
	}
}

func TestDiagnosticGroupModes(t *testing.T) {
	p := diagnosticProgress{Mode: "auto-connections", slots: diagnosticSlots{"": 30}}
	g := diagnosticGroup{ID: "g", Start: 10, End: 20}
	if p.includes(g, 20) {
		t.Fatal("manual group swept")
	}
	g.Minutes = -1
	if !p.includes(g, 9) || p.includes(g, 10) || !p.includes(g, 20) {
		t.Fatal("inherit or window boundary")
	}
	g.Minutes = 15
	if p.includes(g, 20) {
		t.Fatal("group not due")
	}
	p.slots["g"] = 15
	if !p.includes(g, 20) {
		t.Fatal("due group ignored")
	}
}
