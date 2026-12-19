package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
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
	must(t, c.sampleCapacity(at-historyHours*3600, v))
	must(t, c.sampleCapacity(at-7200, v))
	must(t, c.sampleCapacity(at, v))
	v.Pool.Free = 10
	c.sampledHour = 0
	must(t, c.sampleCapacity(at+1, v))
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
