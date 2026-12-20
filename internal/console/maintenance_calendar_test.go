package console

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestMaintenanceCalendarAPI(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	c := f.c
	a.call(t, "PUT", "jobs/"+job, planBody, 200)
	path := "maintenance-calendar"
	f.login(t, "ops", "operator", "*").call(t, "GET", path, "", 403)
	a.call(t, "GET", path+"?days=100", "", 400)
	rid := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	start := time.Now().Add(time.Hour).Truncate(time.Minute).Unix()
	must(t, c.db.Exec("INSERT INTO drill_plans VALUES(?,1,2,32,?)", job, stamp(start)))
	must(t, c.db.Exec("INSERT INTO replica_drill_plans VALUES(?,1,2,32,?)", rid, stamp(start+5)))
	g := diagnosticGroup{Name: "来源", Minutes: -1, Start: start, End: start + 3600, Members: []string{diagnosticKind("source", "web")}, Window: maintenanceWindow{Backups: true, Drills: true, Repeat: "weekly", Zone: "UTC"}}
	groupRequest(t, a, "save", g, 200)
	g.Name, g.Members, g.Start = "异地", []string{diagnosticKind("target", "vault")}, start+5
	g.Window = maintenanceWindow{Copies: true, Drills: true}
	groupRequest(t, a, "save", g, 200)
	var v maintenanceCalendar
	raw := a.call(t, "GET", path, "", 200)
	must(t, json.Unmarshal([]byte(raw), &v))
	if v.Days != 30 || len(v.Entries) != 6 || strings.Contains(raw, f.src) {
		t.Fatal(raw)
	}
	first, second := v.Entries[0], v.Entries[1]
	if first.Overlaps != 1 || second.Overlaps != 1 || v.Entries[2].Overlaps != 0 || len(first.Impacts) != 2 || len(second.Impacts) != 2 {
		t.Fatal(raw)
	}
	if second.Impacts[0].Type != "copy" || second.Impacts[0].First != 0 || second.Impacts[1].First != start+5 {
		t.Fatal(second)
	}
	for _, i := range first.Impacts {
		if i.First < start || i.First >= start+3600 {
			t.Fatal(i)
		}
	}
	must(t, json.Unmarshal([]byte(a.call(t, "GET", path+"?days=7", "", 200)), &v))
	if len(v.Entries) != 2 {
		t.Fatal(v)
	}
}

func TestMaintenanceCalendarBoundaries(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).Unix()
	g := diagnosticGroup{Start: at - 500, End: at + 600, Window: maintenanceWindow{Copies: true}, Members: []string{diagnosticKind("target", "vault")}}
	other := g
	other.Start, other.End = at+600, at+1200
	p := record{"kind": "copy", "target": "vault", "name": "copy", "cron": "10 8 * * *", "zone": "Asia/Shanghai", "due": stamp(at - 86400 + 600)}
	v := buildCalendar([]diagnosticGroup{other, g}, []record{p}, at, 7)
	if len(v.Entries) != 2 || v.Entries[0].Overlaps != 0 || len(v.Entries[0].Impacts) != 0 || len(v.Entries[1].Impacts) != 1 || v.Entries[1].Impacts[0].First != other.Start {
		t.Fatal(v)
	}
}

func TestMaintenanceAdvanceNotice(t *testing.T) {
	f, a, _, _ := replicaSetup(t)
	c := f.c
	at := now()
	g := diagnosticGroup{Name: "private-name", Minutes: -1, Start: at + 3600, End: at + 7200, Members: []string{diagnosticKind("source", "web")}, Window: maintenanceWindow{LeadMinutes: 10081, Repeat: "weekly", Zone: "UTC"}}
	groupRequest(t, a, "save", g, 403)
	g.Window.LeadMinutes = 30
	groupRequest(t, a, "save", g, 200)
	groups, e := c.diagnosticGroups()
	must(t, e)
	g = groups[0]
	must(t, c.db.Exec("INSERT INTO notice_routes VALUES('route','digest')"))
	count := func(want int) {
		t.Helper()
		rows, e := c.db.Query("SELECT id FROM outbox WHERE event='maintenance' AND state='queued'")
		must(t, e)
		if len(rows) != want {
			t.Fatal(rows)
		}
	}
	must(t, c.schedule(at+1799))
	count(0)
	must(t, c.schedule(at+1800))
	must(t, c.schedule(at+1801))
	count(1)
	reopened, e := Open(t.Context(), f.state, f.path, c.store)
	must(t, e)
	defer reopened.Close()
	must(t, reopened.scheduleMaintenanceNotices(at+1802))
	count(1)
	p, e := reopened.claimNotice(at + 1803)
	must(t, e)
	if p.Event != "maintenance" || p.Start != g.Start || p.End != g.End || p.Group != g.ID || p.Kind != "maintenance-window" {
		t.Fatal(p)
	}
	data, e := json.Marshal(p.notification)
	must(t, e)
	if strings.Contains(string(data), g.Name) {
		t.Fatal(string(data))
	}
	must(t, c.db.Exec("UPDATE outbox SET state='succeeded' WHERE id=?", p.ID))
	next := at + 7*86400 + 1800
	must(t, c.scheduleMaintenanceNotices(next))
	count(1)
	late, e := c.claimNotice(next + 1800)
	must(t, e)
	if late.ID != "" {
		t.Fatal("sent expired notice")
	}
	count(0)
	must(t, c.scheduleMaintenanceNotices(next+7*86400))
	count(1)
	groupRequest(t, a, "delete", g, 200)
	count(0)
	rows, e := c.db.Query("SELECT id FROM incidents WHERE kind='maintenance-window'")
	must(t, e)
	if len(rows) > 0 {
		t.Fatal(rows)
	}
}
