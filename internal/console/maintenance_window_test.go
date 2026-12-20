package console

import (
	"alinkbackup/internal/backup"
	"strings"
	"testing"
	"time"
)

func TestMaintenanceWindowCalendar(t *testing.T) {
	loc, e := time.LoadLocation("America/New_York")
	must(t, e)
	at := func(month, day, hour int) int64 {
		return time.Date(2026, time.Month(month), day, hour, 30, 0, 0, loc).Unix()
	}
	g := diagnosticGroup{Start: at(1, 31, 23), End: at(2, 1, 1), Window: maintenanceWindow{Repeat: "monthly", Zone: loc.String()}, location: loc}
	for _, tc := range []struct {
		at   int64
		want bool
	}{{g.Start - 1, false}, {g.Start, true}, {g.End, false}, {at(2, 28, 23), false}, {at(3, 31, 23), true}, {at(4, 1, 0), true}, {at(4, 1, 1), false}} {
		if g.paused(tc.at) != tc.want {
			t.Fatal(time.Unix(tc.at, 0).In(loc))
		}
	}
	start, end := g.occurrence(at(2, 2, 0))
	if start != at(3, 31, 23) || end != at(4, 1, 1) {
		t.Fatal(start, end)
	}
	g.Start, g.End, g.Window.Repeat = at(3, 1, 2), at(3, 1, 3), "weekly"
	start, end = g.occurrence(at(3, 7, 1))
	if start != at(3, 15, 2) || end != at(3, 15, 3) {
		t.Fatal("nonexistent local hour was not skipped", start, end)
	}
	if g.paused(at(3, 15, 1)) || !g.paused(at(3, 15, 2)) || g.paused(at(3, 15, 3)) {
		t.Fatal("DST drift")
	}
}

func TestMaintenanceWindowTaskQueues(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	c := f.c
	rid := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	a.post(t, "jobs/"+job+"/runs", "{}")
	worked, e := c.runOne(t.Context())
	must(t, e)
	if !worked {
		t.Fatal("missing baseline")
	}
	a.key = token()
	a.post(t, "jobs/"+job+"/runs", "{}")
	a.post(t, "jobs/"+job+"/drills/run", "{}")
	a.post(t, "replicas/"+rid+"/drills/run", "{}")
	at := now()
	g := diagnosticGroup{Name: "周维护", Minutes: 15, Start: at - 7*86400 - 300, End: at - 7*86400 + 3600,
		Window:  maintenanceWindow{Repeat: "weekly", Zone: "UTC", Backups: true, Copies: true, Drills: true},
		Members: []string{diagnosticKind("source", "web"), diagnosticKind("target", "vault")}}
	for _, bad := range []maintenanceWindow{{Repeat: "often", Zone: "UTC"}, {Repeat: "weekly", Zone: "Unknown/Zone"}, {Repeat: "monthly"}} {
		invalid := g
		invalid.Window = bad
		groupRequest(t, a, "save", invalid, 403)
	}
	groupRequest(t, a, "save", g, 200)
	groups, e := c.diagnosticGroups()
	must(t, e)
	g = groups[0]
	if !g.paused(at) || g.Window.Zone != "UTC" {
		t.Fatal(g)
	}
	must(t, c.db.Exec("UPDATE diagnostic_groups SET due=1"))
	c.automaticDiagnostics(t.Context(), at)
	if c.diagnostics.progress.Total != 3 {
		t.Fatal("scheduled connections ran during maintenance")
	}
	check := func(worked bool, err error) {
		t.Helper()
		must(t, err)
		if worked {
			t.Fatal("maintenance allowed work")
		}
	}
	check(c.runOne(t.Context()))
	check(c.copyOne(t.Context()))
	check(c.runDrill(t.Context()))
	check(c.runDrillLane(t.Context(), copyLane))
	raw := a.call(t, "GET", "dashboard?drills=1", "", 200)
	if strings.Count(raw, "维护中，等待窗口结束") != 4 {
		t.Fatal("missing phase labels", strings.Count(raw, "维护中，等待窗口结束"))
	}
	// A different host can run even when the first backup is paused.
	a.post(t, "hosts", `{"Name":"其他主机","Host":"db"}`)
	other := a.post(t, "jobs", `{"Name":"其他备份","Host":"db","Cron":"*/5 * * * *","Zone":"UTC","Enabled":true}`)
	a.key = token()
	a.post(t, "jobs/"+other+"/runs", "{}")
	row, e := c.readyRun(time.Now())
	must(t, e)
	if len(row) == 0 || row[1] != other {
		t.Fatal(row)
	}
	// Only source maintenance remains. A pinned version still copies and drills.
	g.Members = g.Members[:0]
	g.Members = append(g.Members, diagnosticKind("source", "web"))
	groupRequest(t, a, "save", g, 200)
	resume := func(ok bool, err error) {
		t.Helper()
		must(t, err)
		if !ok {
			t.Fatal("work failed to resume")
		}
	}
	resume(c.copyOne(t.Context()))
	resume(c.runDrillLane(t.Context(), copyLane))
	check(c.runDrill(t.Context()))
	groups, e = c.diagnosticGroups()
	must(t, e)
	groupRequest(t, a, "delete", groups[0], 200)
	resume(c.runOne(t.Context()))
	resume(c.runDrill(t.Context()))
	rows, e := c.db.Query("SELECT state FROM replica_drills UNION ALL SELECT state FROM drills UNION ALL SELECT state FROM copies WHERE checked>0")
	must(t, e)
	if len(rows) != 3 {
		t.Fatal(rows)
	}
	for _, r := range rows {
		if r[0] != "succeeded" {
			t.Fatal(rows)
		}
	}
}

func TestMaintenanceWindowRestartAndMute(t *testing.T) {
	f, a, _, _ := replicaSetup(t)
	c := f.c
	src := diagnosticKind("source", "web")
	at := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	g := diagnosticGroup{Name: "每月", Minutes: -1, Start: at.AddDate(0, -2, 0).Unix(), End: at.AddDate(0, -2, 0).Unix() + 3600,
		Window: maintenanceWindow{Repeat: "monthly", Zone: "Asia/Shanghai"}, Members: []string{src}}
	groupRequest(t, a, "save", g, 200)
	c, e := Open(t.Context(), f.state, f.path, c.store)
	must(t, e)
	defer c.Close()
	must(t, c.db.Exec("INSERT INTO notice_routes VALUES('route','digest')"))
	must(t, backup.Alarm(c.db, "@system", src, "故障"))
	p, e := c.claimNotice(at.Unix())
	must(t, e)
	if p.ID != "" {
		t.Fatal("monthly mute failed")
	}
	p, e = c.claimNotice(at.Unix() + 3600)
	must(t, e)
	if p.Kind != src {
		t.Fatal("notification not released")
	}
}
