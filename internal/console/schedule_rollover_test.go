package console

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestRenamePreservesOverdueSchedule(t *testing.T) {
	f := setup(t)
	a := f.login(t, "owner", "admin", "")
	job := a.job(t)
	channels := routeFile(t)
	must(t, f.c.ConfigureChannels(channels))
	loc, err := time.LoadLocation("Asia/Shanghai")
	must(t, err)
	// Three unconsumed daily slots spanning the year boundary.
	first := time.Date(time.Now().In(loc).Year()-1, 12, 30, 0, 0, 0, 0, loc)
	at := first.AddDate(0, 0, 2)
	const cron = "0 0 * * *"
	must(t, f.c.db.Exec("UPDATE plans SET cron=?,due=? WHERE id=?", cron, stamp(first.Unix()), job))
	edit := func(name, expr, zone string, enabled bool) {
		t.Helper()
		raw, e := json.Marshal(map[string]any{"Host": "web", "Name": name, "Cron": expr, "Zone": zone, "Enabled": enabled})
		must(t, e)
		a.call(t, "PUT", "jobs/"+job, string(raw), 200)
	}
	check := func(name string, due, firstDue, pending int64) {
		t.Helper()
		rows, e := f.c.db.Query("SELECT name,due,first_due,pending_due FROM plans JOIN plan_freshness ON job=id WHERE id=?", job)
		must(t, e)
		if len(rows) != 1 || rows[0][0] != name || rows[0][1] != stamp(due) || rows[0][2] != stamp(firstDue) || rows[0][3] != stamp(pending) {
			t.Fatalf("unexpected schedule after %s: %v, want due %d first %d pending %d", name, rows, due, firstDue, pending)
		}
	}
	edit("rename", cron, loc.String(), true)
	check("rename", first.Unix(), first.Unix(), 0)
	must(t, f.c.schedule(at.Unix()))
	edit("pending", "0  0 * * * ", loc.String(), true)
	check("pending", at.AddDate(0, 0, 1).Unix(), first.Unix(), first.Unix())
	for range 2 {
		f.c.Close()
		f.c, err = Open(t.Context(), f.state, f.path, f.c.store)
		must(t, err)
		f.handler = f.c.Handler()
		must(t, f.c.ConfigureChannels(channels))
		must(t, f.c.schedule(at.Unix()))
	}
	rows, err := f.c.db.Query(`SELECT q.state,(SELECT count(*) FROM events WHERE run=q.id AND message='合并 3 个到期时段'),
        (SELECT count(*) FROM incidents WHERE job=q.job AND kind IN ('freshness','missed') AND closed IS NULL),
        (SELECT count(*) FROM outbox WHERE event='raised' AND route='hook') FROM queue q WHERE q.job=?`, job)
	must(t, err)
	if len(rows) != 1 || strings.Join(rows[0], ",") != "queued,1,2,2" {
		t.Fatal(rows)
	}
	a.call(t, "POST", "sessions", `{"Name":"owner","Password":"test-password"}`, 200)
	// Real schedule changes must replace the old cursor and deadline.
	edit("zone", cron, "UTC", true)
	rows, err = f.c.db.Query("SELECT due,first_due,pending_due FROM plans JOIN plan_freshness ON job=id WHERE id=?", job)
	must(t, err)
	if len(rows) != 1 || rows[0][0] == stamp(at.AddDate(0, 0, 1).Unix()) || rows[0][0] == "0" || rows[0][0] != rows[0][1] || rows[0][2] != "0" {
		t.Fatal(rows)
	}
	edit("pause", cron, "UTC", false)
	check("pause", 0, 0, 0)
	edit("resume", cron, loc.String(), true)
	rows, err = f.c.db.Query("SELECT due,first_due,pending_due FROM plans JOIN plan_freshness ON job=id WHERE id=?", job)
	must(t, err)
	if len(rows) != 1 || rows[0][0] == "0" || rows[0][0] != rows[0][1] || rows[0][2] != "0" {
		t.Fatal(rows)
	}
	ran, err := f.c.runOne(t.Context())
	must(t, err)
	if !ran {
		t.Fatal("catch-up run missing")
	}
	rows, err = f.c.db.Query(`SELECT (SELECT count(*) FROM snapshots WHERE status='ready'),
        (SELECT count(*) FROM outbox WHERE event='resolved' AND route='hook'),
        (SELECT count(*) FROM incidents WHERE job=? AND closed IS NULL)`, job)
	must(t, err)
	if len(rows) != 1 || strings.Join(rows[0], ",") != "1,2,0" {
		t.Fatal(rows)
	}
}
