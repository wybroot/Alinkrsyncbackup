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
	if r := view(); r["latestOrigin"] != origin || r["pending"] != "1" || r["drillable"] != "0" || r["lastChecked"] == "" {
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

func TestReplicaAvailabilityAcrossViews(t *testing.T) {
	f, a, job, vault := replicaSetup(t)
	c := f.c
	rep := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	save := func() string {
		t.Helper()
		a.key = token()
		id := a.post(t, "jobs/"+job+"/runs", "{}")
		ok, err := c.runOne(t.Context())
		must(t, err)
		if !ok {
			t.Fatal("missing backup")
		}
		ok, err = c.copyOne(t.Context())
		must(t, err)
		if !ok {
			t.Fatal("missing copy")
		}
		return id
	}
	old, latest := save(), save()
	t.Logf("job=%s replica=%s old=%s latest=%s", job, rep, old, latest)
	must(t, os.Rename(f.src, f.src+".offline"))
	check := func(step, want string, count int, reason string) {
		t.Helper()
		var view struct {
			Replicas, Copies []record
			Report           backupReport
			Health           healthView
		}
		must(t, json.Unmarshal([]byte(a.call(t, "GET", "dashboard?health=1&reports=1&copyState=verified", "", 200)), &view))
		replica := view.Replicas[0]
		if (replica["drillable"] == "1") != (count > 0) {
			t.Errorf("%s: drill availability %q", step, replica["drillable"])
		}
		if replica["latestOrigin"] != want || len(view.Copies) != count || int(view.Report.Total.Covered) != count {
			t.Errorf("%s: latest=%q verified=%d covered=%d", step, replica["latestOrigin"], len(view.Copies), view.Report.Total.Covered)
		}
		if want == "" && (replica["latest"] != "" || replica["lastChecked"] != "") {
			t.Errorf("%s: stale timestamp", step)
		}
		detail := readCopyDetail(t, a, "2").Copy
		if detail["state"] != "succeeded" || detail["checked"] == "0" || !strings.Contains(detail["unavailable"], reason) || reason == "" && detail["unavailable"] != "" {
			t.Errorf("%s: unexpected copy detail %q", step, detail["unavailable"])
		}
		if want == "" {
			found := false
			for _, r := range view.Health.Risks {
				if r["location"] != "vault" {
					continue
				}
				if r["area"] == "replica" {
					found = true
				}
				if r["area"] == "drill" && strings.Contains(r["message"], "已有可用版本") {
					t.Errorf("%s: suggested an unavailable drill", step)
				}
			}
			if !found {
				t.Errorf("%s: missing replica risk", step)
			}
		}
	}
	check("healthy", latest, 2, "")
	checked, err := c.db.Query("SELECT checked,data_time,bytes FROM copies ORDER BY id")
	must(t, err)
	must(t, c.db.Exec("UPDATE copies SET checked=unixepoch()+3600 WHERE id=2"))
	check("future check", old, 1, "时间")
	var coverage coverageReport
	must(t, json.Unmarshal([]byte(a.call(t, "GET", "replicas/"+rep+"/coverage", "", 200)), &coverage))
	if coverage.Counts["unverified"] != 1 || coverage.Counts["succeeded"] != 1 {
		t.Error("future check counted in coverage", coverage.Counts)
	}
	at, err := time.Parse(time.RFC3339Nano, checked[1][1])
	must(t, err)
	must(t, c.db.Exec("UPDATE copies SET checked=? WHERE id=2", stamp(at.Unix()-1)))
	check("check before data", old, 1, "时间")
	preview, err := c.replicaRetention(session{Role: "admin", Name: "boss", Scope: "*"}, rep, action{ReplicaPolicy: &replicaPolicy{Enabled: true, Recent: 1}})
	must(t, err)
	if preview.(replicaPreview).Candidates != 0 {
		t.Error("a copy checked before its data time authorized cleanup")
	}
	drillOlder := func() {
		t.Helper()
		run := a.post(t, "replicas/"+rep+"/drills/run", "{}")
		ran, err := c.runDrillLane(t.Context(), copyLane)
		must(t, err)
		result, err := c.db.Query("SELECT version,state FROM replica_drills WHERE id=?", run)
		must(t, err)
		if !ran || len(result) != 1 || result[0][0] != old || result[0][1] != "succeeded" {
			t.Error("did not drill independent older copy", result)
		}
	}
	drillOlder()
	must(t, c.db.Exec("UPDATE copies SET checked=unixepoch()+3600"))
	check("all checks in future", "", 0, "时间")
	must(t, c.db.Exec("UPDATE copies SET checked=CASE id WHEN 1 THEN ? ELSE ? END", checked[0][0], checked[1][0]))
	check("restored check times", latest, 2, "")

	must(t, c.db.Exec("UPDATE copies SET state='queued' WHERE id=2"))
	rows, err := c.replicaOverview("*", rep, now())
	must(t, err)
	if rows[0]["latestOrigin"] != latest || rows[0]["drillable"] != "1" {
		t.Fatal("rechecking the latest copy hid an eligible older copy")
	}
	must(t, c.db.Exec("UPDATE copies SET state='succeeded' WHERE id=2"))
	must(t, c.db.Exec("INSERT INTO replica_cleanup(copy,ticket,state,due) VALUES(2,'test','waiting',unixepoch()+86400)"))
	check("cleanup fallback", old, 1, "清理")
	must(t, c.db.Exec("UPDATE replica_cleanup SET state='deleting'"))
	check("deleting", old, 1, "清理")
	must(t, c.db.Exec("UPDATE replica_cleanup SET state='canceled'"))
	check("withdrawn", latest, 2, "")
	must(t, c.db.Exec("UPDATE copies SET bytes=bytes+1 WHERE id=2"))
	check("mismatch", old, 1, "不一致")
	must(t, c.db.Exec("UPDATE copies SET bytes=bytes-1 WHERE id=2"))
	changed := vault
	changed.Root = t.TempDir()
	c.targets["vault"] = changed
	check("changed target", "", 0, "配置")
	delete(c.targets, "vault")
	check("missing target", "", 0, "配置")
	c.targets["vault"] = vault
	must(t, c.db.Exec("INSERT INTO removals SELECT id,1 FROM runs WHERE job=?", job))
	check("expired primaries", latest, 2, "")
	// Once the primary is gone, a malformed catalog entry must not mask
	// an independently recoverable older point.
	saved, err := c.db.Query("SELECT digest,bytes FROM copies WHERE id=2")
	must(t, err)
	for _, tc := range []struct{ field, value string }{
		{"digest", strings.Repeat("g", 64)}, {"digest", "abc"},
		{"bytes", "-1"}, {"bytes", "1.5"}, {"bytes", "unknown"}, {"origin", strings.Repeat("A", 32)},
	} {
		must(t, c.db.Exec("UPDATE copies SET "+tc.field+"=? WHERE id=2", tc.value))
		check(tc.field, old, 1, "副本版本、摘要或字节数异常")
		points, e := c.db.Query("SELECT c.id"+archiveEligible, "*")
		must(t, e)
		if len(points) != 1 || points[0][0] != "1" {
			t.Errorf("%s: unexpected recovery points %v", tc.field, points)
		}
		if tc.field == "bytes" {
			rows, e := c.replicaOverview("*", rep, now())
			must(t, e)
			if rows[0]["used"] != checked[0][2] {
				t.Errorf("invalid size %q changed known usage to %s", tc.value, rows[0]["used"])
			}
		}
		if tc.value == "abc" {
			drillOlder()
		}
		must(t, c.db.Exec("UPDATE copies SET origin=?,digest=?,bytes=? WHERE id=2", latest, saved[0][0], saved[0][1]))
	}
	check("repaired catalog", latest, 2, "")
	must(t, c.db.Exec("UPDATE copies SET data_time='invalid'"))
	check("invalid times", "", 0, "时间")
	// Once the primary expires there is no live primary timestamp to compare.
	// Do not offer a point whose recorded time the signed reader cannot parse.
	checkPoints := func(value, want string) {
		t.Helper()
		must(t, c.db.Exec("UPDATE copies SET data_time=?", value))
		points, e := c.db.Query("SELECT count(*)"+archiveEligible, "*")
		must(t, e)
		if points[0][0] != want {
			t.Errorf("%s: selectable=%s, want %s", value, points[0][0], want)
		}
	}
	for _, value := range []string{
		"2024-02-31T00:00:00Z", "2023-02-29T08:00:00+08:00", "2024-01-01T24:00:00Z",
		"2024-01-01 00:00:00Z", "2024-01-01T00:00:00.1 Z", "2024-01-01T00:00:00",
	} {
		checkPoints(value, "0")
		check(value, "", 0, "时间")
	}
	for _, value := range []string{"2024-02-29T00:00:00Z", "2024-02-29T23:59:59.999999999-04:30", "2024-03-01T00:00:00.1+08:00"} {
		checkPoints(value, "2")
		check(value, latest, 2, "")
	}
	// Last nanosecond of the recorded second is valid, also across offsets.
	for i, r := range checked {
		at, err := time.Parse(time.RFC3339Nano, r[1])
		must(t, err)
		edge := at.Truncate(time.Second).Add(time.Second - time.Nanosecond).In(time.FixedZone("east", 8*3600))
		must(t, c.db.Exec("UPDATE copies SET data_time=?,checked=? WHERE id=?", edge.Format(time.RFC3339Nano), stamp(edge.Unix()), stamp(int64(i+1))))
	}
	check("same whole second", latest, 2, "")
}
