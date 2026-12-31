package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"strings"
	"testing"
)

func TestHealthScopeAndCounts(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	db := f.c.db
	rep := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	must(t, db.Transaction(func() error {
		for i := 0; i < 205; i++ {
			if err := db.Exec(`INSERT INTO copies(replica,origin,state,bytes,digest,data_time) VALUES(?,?,'failed',1,'digest','2026-01-01T00:00:00Z')`, rep, stamp(int64(i))); err != nil {
				return err
			}
			if err := db.Exec("INSERT INTO incidents(job,kind,opened) VALUES(?,?,unixepoch())", job, "copy-"+stamp(int64(i))); err != nil {
				return err
			}
		}
		return nil
	}))
	must(t, backup.Alarm(db, job, "backup", "备份失败"))
	must(t, backup.Alarm(db, job, "source", "来源故障"))
	must(t, db.Exec("INSERT INTO outbox(id,fingerprint,route,event,created,state) VALUES('fail','fp','private','test',unixepoch(),'failed')"))
	a.post(t, "jobs/"+job+"/runs", "{}")
	read := func(who *client) *healthView {
		t.Helper()
		var out struct{ Health *healthView }
		must(t, json.Unmarshal([]byte(who.call(t, "GET", "dashboard?health=1", "", 200)), &out))
		return out.Health
	}
	var filtered struct{ Copies []record }
	for _, filter := range []string{"unknown", job} {
		must(t, json.Unmarshal([]byte(a.call(t, "GET", "dashboard?copyJob="+filter, "", 200)), &filtered))
		if filter == job && len(filtered.Copies) != 200 || filter != job && len(filtered.Copies) != 0 {
			t.Fatal(len(filtered.Copies))
		}
	}
	h := read(a)
	if h.Unacked == nil || *h.Unacked != 207 || h.Active != 1 {
		t.Fatal(h)
	}
	var backups, replicas, deliveries int
	for _, r := range h.Risks {
		switch r["area"] {
		case "replica":
			replicas++
			if !strings.Contains(r["message"], "205 份") || r["level"] != "critical" {
				t.Fatal(r)
			}
		case "backup":
			backups++
			if !strings.Contains(r["message"], "来源故障") || strings.Count(r["message"], "备份失败") != 1 {
				t.Fatal(r)
			}
		case "delivery":
			deliveries++
		}
	}
	if backups != 1 || replicas != 1 || deliveries != 1 {
		t.Fatal(h)
	}
	a.call(t, "POST", "notices/1/ack", "{}", 200)
	if next := read(a); *next.Unacked != 206 || len(next.Risks) != len(h.Risks) {
		t.Fatal(next)
	}
	for i, who := range []*client{f.login(t, "ops", "operator", "db"), f.login(t, "audit", "auditor", "")} {
		got := read(who)
		if got.Unacked != nil || got.Active != i {
			t.Fatal(got)
		}
		for _, r := range got.Risks {
			if r["area"] == "delivery" || i == 0 && r["job"] == job {
				t.Fatal(got)
			}
		}
	}
	if got := read(f.login(t, "restore", "restorer", "web")); got != nil {
		t.Fatal(got)
	}
}

func TestCopyTargetAndHistory(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	db := f.c.db
	rep := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	must(t, db.Exec(`INSERT INTO replicas(id,job,target,pool,config) VALUES('r2',?,'mirror','second-pool','config')`, job))
	insert := func(rep, origin string) error {
		return db.Exec(`INSERT INTO copies(replica,origin,state,bytes,digest,data_time) VALUES(?,?,'failed',1,'digest','2026-01-01T00:00:00Z')`, rep, origin)
	}
	must(t, insert("r2", "oldest"))
	must(t, db.Transaction(func() error {
		for i := range 205 {
			if err := insert(rep, stamp(int64(i))); err != nil {
				return err
			}
		}
		return nil
	}))
	read := func(who *client, query string, n int) string {
		t.Helper()
		var page struct {
			Copies   []record
			NextCopy string
		}
		must(t, json.Unmarshal([]byte(who.call(t, "GET", "dashboard?copyJob="+job+"&"+query, "", 200)), &page))
		if len(page.Copies) != n {
			t.Fatalf("%s got %d copies, want %d", query, len(page.Copies), n)
		}
		for _, r := range page.Copies {
			if !strings.Contains(query, "copyTarget="+r["target"]) || r["job"] != job {
				t.Fatal(r)
			}
		}
		return page.NextCopy
	}
	read(a, "copyTarget=mirror", 1)
	read(a, "copyTarget=unknown", 0)
	read(f.login(t, "outsider", "operator", "db"), "copyTarget=mirror&copyState=all", 0)
	op := f.login(t, "reader", "operator", "job:"+job)
	const filter = "copyTarget=vault&copyState=failed"
	before := read(op, filter, 100)
	if before != "107" {
		t.Fatal(before)
	}
	must(t, insert(rep, "new"))
	must(t, db.Exec("UPDATE copies SET state='queued' WHERE id=?", before))
	before = read(op, filter+"&copyBefore="+before, 100)
	if before != "7" || read(op, filter+"&copyBefore="+before, 5) != "" {
		t.Fatal(before)
	}
	read(op, "copyTarget=vault&copyState=pending", 1)
	read(op, "copyTarget=vault&copyState=verified", 0)
	read(op, "copyTarget=vault&copyState=all&copyBefore=102", 100)
	for _, bad := range []string{"copyState=other", "copyBefore=1", "copyState=failed&copyBefore=-1", "copyState=all&copyBefore=02"} {
		a.call(t, "GET", "dashboard?"+bad, "", 400)
	}
}

func TestHealthDrillsAndStorage(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	c := f.c
	rep := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := c.runOne(t.Context())
	must(t, err)
	_, err = c.copyOne(t.Context())
	must(t, err)
	s := session{Role: "admin", Scope: "*"}
	at := now()
	view := func() []record {
		t.Helper()
		d, e := c.dashboard(nil, s, nil)
		must(t, e)
		d["capacity"] = backup.Capacity{Pool: backup.Volume{Status: "unknown"}, Control: backup.Volume{Status: "ok"}}
		h, e := c.health(s, d, at)
		must(t, e)
		if len(h.Risks) == 0 || h.Risks[0]["area"] != "storage" || h.Risks[0]["level"] != "critical" {
			t.Fatal(h)
		}
		return h.Risks[1:]
	}
	if r := view(); len(r) != 2 || r[0]["level"] != "review" || r[1]["location"] != "vault" {
		t.Fatal(r)
	}
	must(t, c.db.Exec("INSERT INTO drill_plans VALUES(?,1,5,256,?)", job, stamp(at+60)))
	must(t, c.db.Exec("INSERT INTO drills(id,job,actor,created,samples,mib,state,phase,ended) VALUES('x',?,'boss',1,5,256,'succeeded','ok',?)", job, stamp(at-86400)))
	must(t, c.db.Exec("INSERT INTO replica_drills(id,replica,actor,created,samples,mib,state,phase) VALUES('y',?,'boss',1,5,256,'running','start')", rep))
	if r := view(); len(r) != 0 {
		t.Fatal(r)
	}
	at++
	if r := view(); len(r) != 1 || r[0]["level"] != "warning" {
		t.Fatal(r)
	}
	must(t, backup.Alarm(c.db, job, "drill", "未通过"))
	d, e := c.dashboard(nil, s, nil)
	must(t, e)
	d["capacity"] = backup.Capacity{Pool: backup.Volume{Status: "ok"}, Control: backup.Volume{Status: "ok"}}
	h, e := c.health(s, d, at)
	must(t, e)
	if len(h.Risks) != 1 || h.Risks[0]["level"] != "critical" || h.Risks[0]["message"] != "未通过" {
		t.Fatal(h)
	}
}

func TestLiveCopyPriority(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	db := f.c.db
	rep := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	must(t, db.Exec(`WITH RECURSIVE seq(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM seq WHERE n<210)
 INSERT INTO copies(replica,origin,data_time,digest,bytes,state,checked)
 SELECT ?,printf('%032x',n),'2024-01-01T00:00:00Z',printf('%064x',n),11,
 CASE n WHEN 1 THEN 'running' WHEN 3 THEN 'failed' ELSE 'succeeded' END,unixepoch() FROM seq`, rep))
	// The two oldest live issues must survive the limit. A closed warning
	// and a same-numbered incident from another job must not promote #4.
	must(t, db.Exec(`INSERT INTO incidents(job,kind,opened,closed) VALUES
 (?1,'readback-2',123,NULL),(?1,'readback-4',456,789),('other','readback-4',789,NULL)`, job))
	read := func(who *client, filter string) []record {
		t.Helper()
		var out struct{ Copies []record }
		must(t, json.Unmarshal([]byte(who.call(t, "GET", "dashboard?copyTarget=vault"+filter, "", 200)), &out))
		return out.Copies
	}
	op := f.login(t, "reader", "operator", "job:"+job)
	rows := read(op, "")
	if len(rows) != 200 || rows[0]["id"] != "1" || rows[1]["id"] != "2" || rows[2]["id"] != "3" || rows[3]["id"] != "210" || rows[199]["id"] != "14" {
		t.Fatal("unexpected live copy priority or limit")
	}
	if rows[1]["warningSince"] != "123" || !strings.Contains(rows[1]["unavailable"], "读回失败") {
		t.Fatal(rows[1])
	}
	if rows = read(op, "&copyState=warning"); len(rows) != 1 || rows[0]["id"] != "2" {
		t.Fatal(rows)
	}
	if len(read(f.login(t, "other", "operator", "db"), "")) != 0 {
		t.Error("unauthorized copies visible")
	}
}
