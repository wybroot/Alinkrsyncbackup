package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestFreshnessMergedSlotsAndRecovery(t *testing.T) {
	f := setup(t)
	c := f.c
	must(t, c.ConfigureChannels(routeFile(t)))
	a := f.login(t, "boss", "admin", "")
	job := a.job(t)
	first := now() - 8000
	must(t, c.db.Exec("UPDATE plans SET due=?", stamp(first)))
	must(t, c.schedule(first))
	rows, err := c.db.Query("SELECT id FROM queue WHERE job=?", job)
	must(t, err)
	a.post(t, "runs/"+rows[0][0]+"/cancel", "{}")
	must(t, c.schedule(first+7200))
	rows, err = c.db.Query("SELECT first_due,pending_due,(SELECT count(*) FROM alarms) FROM plan_freshness")
	must(t, err)
	if rows[0][0] != stamp(first) || rows[0][1] != stamp(first) || rows[0][2] != "0" {
		t.Fatal(rows)
	}
	// Reopening the catalog must not move the deadline to the next slot.
	db, err := openDB(f.state)
	must(t, err)
	db.Close()
	for _, at := range []int64{first + 7201, first + 7500, now()} {
		must(t, c.schedule(at))
	}
	check := func(want string) {
		t.Helper()
		rows, err := c.db.Query("SELECT count(*),count(closed) FROM incidents WHERE job=? AND kind IN ('freshness','missed')", job)
		must(t, err)
		if rows[0][0] != "2" || rows[0][1] != want {
			t.Fatal(rows)
		}
	}
	check("0")
	var dashboard struct{ Jobs []record }
	must(t, json.Unmarshal([]byte(a.call(t, "GET", "dashboard", "", 200)), &dashboard))
	j := dashboard.Jobs[0]
	if j["dataDeadline"] != stamp(first+7200) || j["startDeadline"] != j["dataDeadline"] || j["missed"] == "" || !strings.Contains(j["stale"], "首次") {
		t.Fatal(j)
	}
	_, err = c.runOne(t.Context())
	must(t, err)
	check("2")
	rows, err = c.db.Query(`SELECT kind,group_concat(event,',') FROM (
 SELECT kind,event FROM outbox o JOIN incidents i ON i.id=o.incident
 WHERE i.job=? AND o.route='hook' ORDER BY o.rowid) GROUP BY kind`, job)
	must(t, err)
	if len(rows) != 2 || rows[0][1] != "raised,resolved" || rows[1][1] != "raised,resolved" {
		t.Fatal(rows)
	}
	rows, err = c.db.Query("SELECT pending_due,(SELECT count(*) FROM alarms) FROM plan_freshness")
	must(t, err)
	if rows[0][0] != "0" || rows[0][1] != "0" {
		t.Fatal(rows)
	}
}

func TestFreshnessDataTimeAndPolicy(t *testing.T) {
	f := setup(t)
	a := f.login(t, "boss", "admin", "")
	job := a.job(t)
	db := f.c.db
	at := now()
	must(t, db.Exec("UPDATE plans SET due=?", stamp(at+600)))
	must(t, db.Exec("INSERT INTO jobs VALUES(?,?)", job, f.src))
	publish := func(id string, seconds int64, zone *time.Location) string {
		data := time.Unix(seconds, 0).In(zone).Format(time.RFC3339)
		must(t, db.Exec("INSERT INTO runs(id,job,started,state) VALUES(?,?,?,'succeeded')", id, job, time.Now().Format(time.RFC3339)))
		must(t, db.Exec("INSERT INTO snapshots VALUES(?,'test',1,2,'ready')", id))
		must(t, db.Exec("INSERT INTO protection(id,data_time,expires) VALUES(?,?,123)", id, data))
		return data
	}
	latest := publish("new", at-26*3600, time.UTC)
	publish("old", at-30*3600, time.FixedZone("east", 8*3600))
	check := func(msg string) {
		t.Helper()
		rows, e := db.Query("SELECT message FROM alarms WHERE kind='freshness'")
		must(t, e)
		if msg == "" && len(rows) > 0 || msg != "" && (len(rows) != 1 || !strings.Contains(rows[0][0], msg)) {
			t.Fatal(rows, msg)
		}
	}
	must(t, f.c.schedule(at))
	check("")
	must(t, f.c.schedule(at+1))
	check("过期")
	rows, e := db.Query("SELECT max(expires) FROM protection")
	must(t, e)
	if rows[0][0] != "0" {
		t.Fatal(rows)
	}
	var dashboard struct{ Jobs []record }
	must(t, json.Unmarshal([]byte(a.call(t, "GET", "dashboard", "", 200)), &dashboard))
	if dashboard.Jobs[0]["latest"] != latest {
		t.Fatal(dashboard)
	}
	v := lifecycleFor(t, a, job)
	path := "jobs/" + job + "/freshness"
	body := `{"Token":"` + v.Token + `","Freshness":{"MaxHours":28,"GraceMinutes":15}}`
	f.login(t, "ops", "operator", "web").call(t, "PUT", path, body, 403)
	a.call(t, "PUT", path, strings.Replace(body, "15}", "0}", 1), 403)
	a.call(t, "PUT", path, body, 200)
	a.call(t, "PUT", path, body, 403)
	check("")
	v = lifecycleFor(t, a, job)
	if v.Config.Freshness != (freshnessPolicy{28, 15}) || v.History[0]["action"] != "修改备份时效" {
		t.Fatal(v)
	}
	must(t, db.Exec("INSERT INTO removals VALUES('new',0)"))
	must(t, f.c.schedule(at+5))
	check("过期")
	must(t, db.Exec("UPDATE snapshots SET status='suspect' WHERE id='old'"))
	must(t, f.c.schedule(at+10))
	check("已无有效")
	must(t, backup.Alarm(db, job, "backup", "test"))
	transition(t, a, job, "pause", "", lifecycleFor(t, a, job), 200)
	must(t, f.c.schedule(at+10000))
	check("")
	rows, e = db.Query("SELECT kind FROM alarms")
	must(t, e)
	if len(rows) != 1 || rows[0][0] != "backup" {
		t.Fatal(rows)
	}
	transition(t, a, job, "resume", "", lifecycleFor(t, a, job), 200)
	must(t, f.c.schedule(now()))
	check("已无有效")
}

func TestFuturePrimaryCannotClearFreshness(t *testing.T) {
	f := setup(t)
	a := f.login(t, "boss", "admin", "")
	job := a.job(t)
	db := f.c.db
	at := now()
	must(t, db.Exec("UPDATE plans SET due=?", stamp(at+600)))
	must(t, db.Exec("INSERT INTO jobs VALUES(?,?)", job, f.src))
	must(t, db.Exec("INSERT INTO runs(id,job,started,state) VALUES('future',?,?,'succeeded')", job, time.Now().Format(time.RFC3339)))
	must(t, db.Exec("INSERT INTO snapshots VALUES('future','test',1,2,'ready')"))
	zone := time.FixedZone("west", -4*3600)
	data := time.Unix(at+60, 999999999).In(zone).Format(time.RFC3339Nano)
	must(t, db.Exec("INSERT INTO protection(id,data_time) VALUES('future',?)", data))
	must(t, backup.Alarm(db, job, "freshness", "过期"))
	must(t, f.c.schedule(at))
	var dashboard struct{ Jobs []record }
	must(t, json.Unmarshal([]byte(a.call(t, "GET", "dashboard", "", 200)), &dashboard))
	status := dashboard.Jobs[0]
	if !strings.Contains(status["stale"], "未来") || status["dataDeadline"] != "" {
		t.Error("future timestamp produced a normal freshness deadline")
	}
	alarms, err := db.Query("SELECT message FROM alarms WHERE kind='freshness'")
	must(t, err)
	if len(alarms) != 1 || !strings.Contains(alarms[0][0], "未来") {
		t.Error("future timestamp cleared the freshness warning")
	}
	// Scheduling uses whole seconds. A fractional timestamp in the current
	// second should no longer trigger a clock warning.
	must(t, f.c.schedule(at+60))
	alarms, err = db.Query("SELECT message FROM alarms WHERE kind='freshness'")
	must(t, err)
	if len(alarms) != 0 {
		t.Error("clock warning did not clear when time caught up")
	}
}

func TestFreshnessWeeklyAndUpgrade(t *testing.T) {
	f := setup(t)
	job := f.login(t, "boss", "admin", "").job(t)
	db := f.c.db
	must(t, db.Exec("UPDATE plans SET cron='0 1 * * 1',zone='UTC',due=123 WHERE id=?", job))
	must(t, db.Exec("DELETE FROM plan_freshness"))
	must(t, freshnessSchema(db))
	rows, e := db.Query("SELECT first_due,grace_minutes,max_hours FROM plan_freshness")
	must(t, e)
	if strings.Join(rows[0], ",") != "123,120,0" {
		t.Fatal(rows)
	}
	r := record{"due": "123", "pendingDue": "0", "latest": "2026-01-05T01:01:00Z", "graceMinutes": "120", "maxHours": "0", "cron": "0 1 * * 1", "zone": "UTC"}
	limit := time.Date(2026, 1, 12, 3, 0, 0, 0, time.UTC).Unix()
	stale, _, e := freshnessStatus(r, limit)
	must(t, e)
	if stale != "" || r["dataDeadline"] != stamp(limit) {
		t.Fatal(r)
	}
	stale, _, e = freshnessStatus(r, limit+1)
	must(t, e)
	if stale == "" {
		t.Fatal(r)
	}
}
