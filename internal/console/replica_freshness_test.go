package console

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func TestReplicaFreshnessCatchUp(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	c := f.c
	must(t, c.ConfigureChannels(routeFile(t)))
	id := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault","Cron":"0 1 * * *"}`)
	path := "replicas/" + id + "/"
	view := func() record {
		t.Helper()
		var d struct{ Replicas []record }
		must(t, json.Unmarshal([]byte(a.call(t, "GET", "dashboard", "", 200)), &d))
		return d.Replicas[0]
	}
	a.call(t, "POST", path+"pause", "{}", 200)
	backup := func() string {
		a.key = token()
		origin := a.post(t, "jobs/"+job+"/runs", "{}")
		ok, e := c.runOne(t.Context())
		must(t, e)
		if !ok {
			t.Fatal("missing backup")
		}
		return origin
	}
	first := backup()
	if r := view(); r["gap"] != "" || r["sourceOrigin"] != first {
		t.Fatal(r)
	}
	a.call(t, "POST", path+"resume", "{}", 200)
	events, err := c.db.Query("SELECT 1 FROM incidents WHERE closed IS NULL AND kind=?", "replica-gap-"+id)
	must(t, err)
	if len(events) != 1 {
		t.Fatal("missing gap incident after resume")
	}
	if r := view(); r["gap"] == "" || r["pending"] != "0" {
		t.Fatal(r)
	}
	latest := backup()
	// A publication between review and confirmation makes the request stale.
	body := `{"Origin":"` + first + `"}`
	a.call(t, "POST", path+"catch-up", body, 403)
	if r := view(); r["sourceOrigin"] != latest || r["sourceState"] != "waiting" || r["gap"] != "" {
		t.Fatal(r)
	}
	a.call(t, "POST", path+"pause", "{}", 200)
	origin := backup()
	body = `{"Origin":"` + origin + `"}`
	a.call(t, "POST", path+"catch-up", body, 403)
	a.call(t, "POST", path+"resume", "{}", 200)
	op := f.login(t, "ops", "operator", "db")
	op.call(t, "POST", path+"catch-up", body, 403)
	if strings.Contains(op.call(t, "GET", "dashboard", "", 200), origin) {
		t.Fatal("scope")
	}
	a.call(t, "POST", path+"catch-up", body, 200)
	a.call(t, "POST", path+"catch-up", body, 403)
	must(t, os.RemoveAll(f.src))
	ok, e := c.copyOne(t.Context())
	must(t, e)
	if !ok {
		t.Fatal("missing catch-up")
	}
	if r := view(); r["latestOrigin"] != origin || r["sourceState"] != "succeeded" || r["pending"] != "1" {
		t.Fatal(r)
	}
	// Only the waiting original is counted, even during a recheck.
	a.call(t, "POST", "copies/2/verify", "{}", 200)
	if r := view(); r["latestOrigin"] != origin || r["pending"] != "1" {
		t.Fatal(r)
	}
	must(t, c.db.Exec("UPDATE copies SET created=unixepoch()-86410"))
	for range 2 {
		must(t, c.schedule(now()))
	}
	if r := view(); r["lag"] == "" {
		t.Fatal(r)
	}
	a.call(t, "POST", "copies/1/abandon", `{"Origin":"`+latest+`"}`, 200)
	if r := view(); r["lag"] != "" || r["pending"] != "0" {
		t.Fatal(r)
	}
	rows, e := c.db.Query(`SELECT event,count(*) FROM outbox o JOIN incidents i ON i.id=o.incident
 WHERE kind=? GROUP BY event ORDER BY event`, "replica-lag-"+id)
	must(t, e)
	if len(rows) != 2 || rows[0][0] != "raised" || rows[1][0] != "resolved" || rows[0][1] != "1" || rows[1][1] != "1" {
		t.Fatal(rows)
	}
}

func TestReplicaFreshnessLimitsAndDifference(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	c := f.c
	id := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	origin := a.post(t, "jobs/"+job+"/runs", "{}")
	_, e := c.runOne(t.Context())
	must(t, e)
	path := "replicas/" + id + "/freshness"
	body := `{"Token":"initial","ReplicaLimits":{"LagHours":1,"MaxHours":2}}`
	f.login(t, "operator", "operator", "web").call(t, "POST", path, body, 403)
	a.call(t, "POST", path, strings.Replace(body, "1,", "0,", 1), 403)
	a.call(t, "POST", path, body, 200)
	a.call(t, "POST", path, body, 403)
	rows, e := c.db.Query("SELECT data_time FROM copies")
	must(t, e)
	at, e := time.Parse(time.RFC3339Nano, rows[0][0])
	must(t, e)
	view := func(sec int64) record {
		t.Helper()
		v, e := c.replicaOverview("*", id, sec)
		must(t, e)
		return v[0]
	}
	must(t, c.db.Exec("UPDATE copies SET created=?", stamp(at.Unix())))
	if r := view(at.Unix() + 3600); r["lag"] != "" || r["lagDeadline"] != stamp(at.Unix()+3600) {
		t.Fatal(r, rows)
	}
	if r := view(at.Unix() + 3601); r["lag"] == "" {
		t.Fatal(r)
	}
	_, e = c.copyOne(t.Context())
	must(t, e)
	limit := at.Unix() + 7200
	if r := view(limit); r["expired"] != "" || r["dataDeadline"] != stamp(limit) {
		t.Fatal(r)
	}
	must(t, c.schedule(limit+1))
	if r := view(limit + 1); r["expired"] == "" {
		t.Fatal(r)
	}
	must(t, c.db.Exec("UPDATE copies SET bytes=bytes+1"))
	must(t, c.schedule(now()))
	if r := view(now()); r["mismatch"] != origin || r["latest"] != "" || r["difference"] == "" {
		t.Fatal(r)
	}
	a.call(t, "POST", "copies/1/verify", "{}", 200)
	_, e = c.copyOne(t.Context())
	must(t, e)
	if r := view(now()); r["sourceState"] != "failed" {
		t.Fatal(r)
	}
	must(t, c.db.Exec("UPDATE copies SET bytes=bytes-1"))
	a.call(t, "POST", "copies/1/retry", "{}", 200)
	if r := view(now()); r["latest"] != "" {
		t.Fatal("retry of failed copy treated as verified", r)
	}
	_, e = c.copyOne(t.Context())
	must(t, e)
	must(t, c.db.Exec("INSERT INTO removals VALUES(?,1)", origin))
	if r := view(limit + 1); r["sourceOrigin"] != "" || r["latestOrigin"] != origin || r["difference"] != "" || r["expired"] == "" {
		t.Fatal(r)
	}
	rows, e = c.db.Query("SELECT kind FROM incidents WHERE closed IS NULL")
	must(t, e)
	if len(rows) != 0 {
		t.Fatal(rows)
	}
}
