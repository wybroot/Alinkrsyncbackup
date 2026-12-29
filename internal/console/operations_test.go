package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestOperationsAndEventFilters(t *testing.T) {
	f := setup(t)
	a := f.login(t, "boss", "admin", "")
	id := a.job(t)
	a.post(t, "hosts", `{"Name":"另一个来源","Host":"db"}`)
	other := a.post(t, "jobs", `{"Host":"db","Name":"另一任务","Cron":"0 2 * * *","Zone":"UTC"}`)
	db := f.c.db
	at := now() - 1
	insert := func(run, job, state string, end int64) {
		must(t, db.Exec("INSERT INTO queue(id,job,actor,created,ended,state) VALUES(?,?,'example',?,?,?)", run, job, stamp(end), stamp(end), state))
	}
	must(t, db.Transaction(func() error {
		insert("private", other, "failed", at)
		must(t, f.c.event("private", "仅限另一来源"))
		insert("old", id, "failed", at-86401)
		insert("broken", id, "failed", at)
		for i := 0; i < 213; i++ {
			insert("ok"+stamp(int64(i)), id, "succeeded", at)
		}
		for i := 0; i < 53; i++ {
			must(t, db.Exec("INSERT INTO events(run,at,message) VALUES('broken',?,?)", stamp(at), "错误"+stamp(int64(i))))
		}
		return nil
	}))
	a.post(t, "jobs/"+id+"/runs", "{}")
	path := "dashboard?operations=1"
	admin := a.call(t, "GET", path, "", 200)
	if !strings.Contains(admin, Version) || strings.Contains(admin, f.src) {
		t.Fatal("invalid config")
	}
	op := f.login(t, "scoped", "operator", "web")
	readRuns := func(suffix string) ([]record, string) {
		var page struct {
			Runs    []record
			NextRun string
		}
		must(t, json.Unmarshal([]byte(op.call(t, "GET", "dashboard?runs=1"+suffix, "", 200)), &page))
		return page.Runs, page.NextRun
	}
	page, cursor := readRuns("&status=succeeded")
	if len(page) != 50 || cursor == "" || page[0]["id"] != "ok212" {
		t.Fatal(len(page), cursor)
	}
	insert("after", id, "succeeded", at-86402)
	page, _ = readRuns("&status=succeeded&before=" + cursor)
	if len(page) != 50 || page[0]["id"] != "ok162" {
		t.Fatal("cursor")
	}
	page, _ = readRuns("&status=active")
	if len(page) != 1 {
		t.Fatal(page)
	}
	page, _ = readRuns("&status=failed&from=" + stamp(at) + "&until=" + stamp(at+1))
	if len(page) != 1 || page[0]["id"] != "broken" {
		t.Fatal(page)
	}
	page, _ = readRuns("&q=PRIVATE")
	if len(page) != 0 {
		t.Fatal("cross scope history")
	}
	for _, bad := range []string{"before=0", "until=-1", "job=..", "status=bad", "q=%00"} {
		op.call(t, "GET", "dashboard?runs=1&"+bad, "", 400)
	}
	op.call(t, "GET", "runs/private", "", 403)
	op.call(t, "GET", "runs/old", "", 200)
	a.call(t, "GET", "runs/private", "", 200)
	var view struct {
		Operations struct {
			Runs, Completed []record
			Config          any
		}
	}
	got := op.call(t, "GET", path, "", 200)
	must(t, json.Unmarshal([]byte(got), &view))
	counts := map[string]string{}
	for _, r := range view.Operations.Runs {
		counts[r["state"]] = r["count"]
	}
	if counts["succeeded"] != "213" || counts["failed"] != "1" || counts["queued"] != "1" || len(view.Operations.Completed) != 1 || view.Operations.Completed[0]["state"] != "succeeded" || view.Operations.Config != nil || strings.Contains(got, "另一任务") {
		t.Fatal(counts, view)
	}
	logs := "dashboard?events=1"
	type response struct {
		Events    []record
		NextEvent string
	}
	read := func(s string) response {
		var p response
		must(t, json.Unmarshal([]byte(op.call(t, "GET", logs+s, "", 200)), &p))
		return p
	}
	q := "&status=failed&job=" + id + "&from=" + stamp(at) + "&until=" + stamp(at+1) + "&q=" + url.QueryEscape("错误")
	first := read(q)
	if len(first.Events) != 50 || first.NextEvent == "" || first.Events[0]["message"] != "错误52" {
		t.Fatal(first)
	}
	must(t, f.c.event("broken", "错误 new"))
	last := read(q + "&before=" + first.NextEvent)
	if len(last.Events) != 3 || last.NextEvent != "" || last.Events[0]["message"] != "错误2" {
		t.Fatal(last)
	}
	if len(read("&job="+other).Events) > 0 || len(read("&q=private").Events) > 0 || len(read("&until="+stamp(at)).Events) > 0 {
		t.Fatal("scope or date leak")
	}
	for _, bad := range []string{"&from=5&until=5", "&from=-1", "&q=%00", "&job=..", "&status=ready", "&before=0"} {
		op.call(t, "GET", logs+bad, "", 400)
	}
	for _, role := range []string{"auditor", "restorer"} {
		u := f.login(t, role, role, "*")
		u.call(t, "GET", path, "", 403)
		u.call(t, "GET", logs, "", 403)
	}
}
func TestHourlySamples(t *testing.T) {
	f := setup(t)
	c := f.c
	at := now() / 3600 * 3600
	v := backup.Capacity{Pool: backup.Volume{Total: 100, Free: 32}, Control: backup.Volume{Status: "unknown"}}
	must(t, c.sampleCapacity(at-historyHours*3600, v, nil))
	must(t, c.sampleCapacity(at-7200, v, nil))
	must(t, c.sampleCapacity(at, v, nil))
	v.Pool.Free = 10
	c.sampledAt = 0
	must(t, c.sampleCapacity(at+1, v, nil))
	rows, err := c.db.Query("SELECT at,pool_free FROM volume_history ORDER BY hour")
	must(t, err)
	if len(rows) != 2 || rows[0][0] != stamp(at-7200) || rows[1][1] != "32" {
		t.Fatal(rows)
	}
	result := map[string]any{}
	must(t, c.operations(session{Role: "admin", Scope: "*"}, result, at))
	trend := result["operations"].(map[string]any)["trend"].([]record)
	if len(trend) != 2 || trend[0]["controlTotal"] != "0" {
		t.Fatal(trend)
	}
}

func TestNamedPrimaryForecast(t *testing.T) {
	c := setupWithPrimary(t, "cold").c
	end := now() / 3600 * 3600
	v := backup.Capacity{Pool: backup.Volume{Total: 10000, Free: 5000, Filesystem: "main"}}
	for i := int64(0); i <= 24; i++ {
		extra := map[string]backup.Volume{"cold": {Total: 10000, Free: uint64(3140 - i*10), Filesystem: "one"}}
		must(t, c.sampleCapacity(end-86400+i*3600, v, extra))
	}
	admin := session{Role: "admin", Scope: "*"}
	report := func(s session, at int64) backupReport {
		r, e := c.reportSource().build(c.db, s, nil, time.Unix(at, 0))
		must(t, e)
		return r
	}
	f := report(admin, end).PrimaryForecasts["cold"]
	if f.Days == nil || *f.Days != 10 || f.DailyGrowth != 240 {
		t.Fatal(f)
	}
	for _, s := range []session{{Role: "operator", Scope: "web"}, {Role: "operator", Scope: "*"}, {Role: "auditor", Scope: "*"}} {
		if len(report(s, end).PrimaryForecasts) != 0 {
			t.Fatal("forecast scope")
		}
	}
	for _, s := range []session{admin, {Role: "operator", Scope: "web"}} {
		out := map[string]any{}
		must(t, c.operations(s, out, end))
		trends, ok := out["operations"].(map[string]any)["primaryTrends"].(map[string][]record)
		if ok != (s.Role == "admin") || ok && len(trends["cold"]) != 25 {
			t.Fatal("trend scope")
		}
	}
	must(t, c.sampleCapacity(end+3600, v, map[string]backup.Volume{"cold": {Total: 10000, Free: 2800, Filesystem: "two"}}))
	f = report(admin, end+3600).PrimaryForecasts["cold"]
	if f.Samples != 1 || f.Days != nil || f.ResetReason != "文件系统已变更" {
		t.Fatal("different filesystems combined", f)
	}
	must(t, c.sampleCapacity(end+7200, v, nil))
	f = report(admin, end+7200).PrimaryForecasts["cold"]
	if f.Samples != 0 || f.Days != nil || f.ResetReason != "采样不可用" {
		t.Fatal("offline forecast", f)
	}
	must(t, c.sampleCapacity(end+historyHours*3600, v, nil))
	rows, e := c.db.Query("SELECT count(*) FROM primary_volume_history WHERE name='cold'")
	must(t, e)
	if rows[0][0] != "3" {
		t.Fatal("expired history", rows)
	}
}

func TestCapacityAfterClockRollback(t *testing.T) {
	c := setupWithPrimary(t, "cold").c
	admin := session{Role: "admin", Scope: "*"}
	hour := now() / 3600 * 3600
	sample := func(at int64, free uint64) {
		t.Helper()
		v := backup.Volume{Total: 10000, Free: free, Filesystem: "disk"}
		must(t, c.sampleCapacity(at, backup.Capacity{Pool: v, Control: v}, map[string]backup.Volume{"cold": v}))
	}
	check := func(at, observed int64, free string) {
		t.Helper()
		out := map[string]any{}
		must(t, c.operations(admin, out, at))
		ops := out["operations"].(map[string]any)
		r, e := c.reportSource().build(c.db, admin, nil, time.Unix(at, 0))
		must(t, e)
		for name, rows := range map[string][]record{"": ops["trend"].([]record), "cold": ops["primaryTrends"].(map[string][]record)["cold"]} {
			f := r.PrimaryForecasts[name]
			if name == "" {
				f = *r.Forecast
			}
			if observed == 0 {
				if len(rows) != 0 || f.Samples != 0 || f.Days != nil {
					t.Fatal(name, rows, f)
				}
				continue
			}
			if len(rows) != 1 || rows[0]["at"] != stamp(observed) || rows[0]["poolFree"] != free || name == "" && rows[0]["controlFree"] != free || f.Samples != 1 || f.Last != observed || stamp(int64(f.Free)) != free {
				t.Fatal(name, rows, f)
			}
		}
	}
	sample(hour+3500, 100)
	check(hour+1800, 0, "")
	sample(hour+1800, 4000)
	check(hour+1800, hour+1800, "4000")
	c.sampledAt = 0
	sample(hour+1200, 5000)
	sample(hour+3599, 1000)
	check(hour+3599, hour+1200, "5000")
}
