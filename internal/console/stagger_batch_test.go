package console

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestStaggerBatchLifecycle(t *testing.T) {
	f := setup(t)
	a := f.login(t, "admin", "admin", "")
	op := f.login(t, "ops", "operator", "*")
	refs := []scheduleRef{{Job: a.job(t)}}
	for _, name := range []string{"second", "third"} {
		refs = append(refs, scheduleRef{Job: a.post(t, "jobs", `{"Name":"`+name+`","Host":"web","Cron":"30 * * * *","Zone":"UTC"}`)})
	}
	at := time.Now().UTC().Add(6 * time.Hour).Truncate(time.Hour)
	expr := "0 " + at.Format("15") + " * * *"
	db := f.c.db
	must(t, db.Exec("UPDATE plans SET cron=?,zone='UTC',due=?", expr, stamp(at.Unix())))
	path := "stagger-batches"
	raw, _ := json.Marshal(action{Selections: refs})
	op.call(t, "POST", path+"/preview", string(raw), 403)
	op.call(t, "GET", path, "", 403)
	for _, invalid := range [][]scheduleRef{refs[:1], {refs[0], refs[0]}, make([]scheduleRef, 11)} {
		body, _ := json.Marshal(action{Selections: invalid})
		a.call(t, "POST", path+"/preview", string(body), 403)
	}
	preview := func() string {
		var b staggerBatch
		must(t, json.Unmarshal([]byte(a.call(t, "POST", path+"/preview", string(raw), 200)), &b))
		if b.Token == "" || b.Changed != 2 || len(b.Items) != 3 {
			t.Fatal(b)
		}
		for _, p := range b.Items {
			if p.Token != "" || p.Before.TotalConflicts != 21 || p.After.TotalConflicts != 0 || p.After.Conflicts != 0 || p.After.Runs != 7 {
				t.Fatal(p)
			}
		}
		return `{"Token":"` + b.Token + `","Cron":"* * * * *"}`
	}
	check := func(n string) {
		t.Helper()
		rows, e := db.Query("SELECT count(*) FROM plans WHERE cron=?", expr)
		must(t, e)
		if rows[0][0] != n {
			t.Fatal(rows)
		}
	}
	body := preview()
	check("3")
	op.call(t, "POST", path+"/apply", body, 403)
	f.login(t, "admin2", "admin", "").call(t, "POST", path+"/apply", body, 403)
	must(t, db.Exec("UPDATE plans SET due=due+60 WHERE id=?", refs[2].Job))
	a.call(t, "POST", path+"/apply", body, 403)
	must(t, db.Exec("UPDATE plans SET due=due-60 WHERE id=?", refs[2].Job))
	body = preview()
	must(t, db.Exec(`CREATE TRIGGER fail_batch BEFORE INSERT ON stagger_history BEGIN SELECT RAISE(ABORT,'rollback'); END`))
	a.call(t, "POST", path+"/apply", body, 500)
	check("3")
	must(t, db.Exec("DROP TRIGGER fail_batch"))
	id := a.post(t, path+"/apply", body)
	check("1")
	a.call(t, "POST", path+"/apply", body, 403)
	pathID := path + "/" + id
	op.call(t, "GET", pathID, "", 403)
	op.call(t, "POST", pathID+"/restore", "{}", 403)
	if strings.TrimSpace(a.call(t, "GET", path+"?before="+id, "", 200)) != "[]" {
		t.Fatal("bad cursor")
	}
	a.call(t, "GET", path+"?before=oops", "", 403)
	if !strings.Contains(a.call(t, "GET", path, "", 200), `"changed":"2"`) {
		t.Fatal("history missing")
	}
	store := f.c.store
	f.c.Close()
	var err error
	f.c, err = Open(t.Context(), f.state, f.path, store)
	must(t, err)
	f.handler = f.c.Handler()
	db = f.c.db
	a = f.login(t, "restorer", "admin", "")
	detail := a.call(t, "GET", pathID, "", 200)
	var report staggerReport
	must(t, json.Unmarshal([]byte(detail), &report))
	if report.ID != id || report.Actor != "admin" || len(report.Outcomes) != 2 || strings.Contains(detail, "Binding") || strings.Contains(detail, `"Token":"`+strings.Split(body, `"`)[3]) {
		t.Fatal(detail)
	}
	start := report.Applied
	for i, offset := range []int64{-70, 0, 50, 99, 100} {
		must(t, db.Exec("INSERT INTO queue(id,job,actor,created,started,state) VALUES(?,?, '@timer',?,?,'succeeded')", stamp(int64(i)), refs[0].Job, stamp(start+offset), stamp(start+offset+int64(i+1)*4)))
	}
	must(t, db.Exec("INSERT INTO queue(id,job,actor,created,started,state) VALUES('manual',?,'user',?,?,'failed')", refs[0].Job, stamp(start+10), stamp(start+50)))
	v, err := f.c.batchReport(session{Role: "admin"}, id, start+100)
	must(t, err)
	if v.From != start-100 || v.Until != start+100 || v.Outcomes[0].Before != (staggerStats{1, 1, 4}) || v.Outcomes[0].After != (staggerStats{3, 2, 10}) {
		t.Fatal(v.Outcomes)
	}
	must(t, db.Exec("UPDATE plans SET due=due+86400"))
	must(t, db.Exec(`CREATE TRIGGER fail_restore BEFORE UPDATE ON stagger_history BEGIN SELECT RAISE(ABORT,'rollback'); END`))
	a.call(t, "POST", pathID+"/restore", "{}", 500)
	check("1")
	must(t, db.Exec("DROP TRIGGER fail_restore"))
	a.call(t, "POST", pathID+"/restore", "{}", 200)
	check("3")
	a.call(t, "POST", pathID+"/restore", "{}", 403)
	rows, e := db.Query("SELECT count(*) FROM plans WHERE due=?", stamp(at.Unix()))
	must(t, e)
	if rows[0][0] != "2" {
		t.Fatal(rows)
	}
	v, err = f.c.batchReport(session{Role: "admin"}, id, start+900000)
	must(t, err)
	if v.Restorer != "restorer" || v.Until != v.Restored {
		t.Fatal(v)
	}
}

func TestStaggerBatchReplicaGuard(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	db := f.c.db
	rid := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault","Cron":"0 12 * * *"}`)
	due := time.Now().UTC().Add(8 * time.Hour).Truncate(time.Hour)
	expr := "0 " + due.Format("15") + " * * *"
	must(t, db.Exec("UPDATE replicas SET cron=?,due=?,zone='UTC' WHERE id=?", expr, stamp(due.Unix()), rid))
	must(t, db.Exec("UPDATE plans SET cron=?,due=?,zone='UTC' WHERE id=?", expr, stamp(due.Unix()), job))
	g := diagnosticGroup{Name: "weekly", Minutes: -1, Start: due.Unix(), End: due.Unix() + 3600, Window: maintenanceWindow{Copies: true, Backups: true}, Members: []string{diagnosticKind("target", "vault"), diagnosticKind("source", "web")}}
	groupRequest(t, a, "save", g, 200)
	raw, _ := json.Marshal(action{Selections: []scheduleRef{{Job: job}, {Job: job, Target: "vault"}}})
	var b staggerBatch
	must(t, json.Unmarshal([]byte(a.call(t, "POST", "stagger-batches/preview", string(raw), 200)), &b))
	if b.Token == "" || b.Items[1].Shift == 0 {
		t.Fatal(b)
	}
	id := a.post(t, "stagger-batches/apply", `{"Token":"`+b.Token+`"}`)
	must(t, db.Exec("INSERT INTO copies(replica,origin,data_time,digest,bytes,created,state) VALUES(?,'a','t','d',10,100,'succeeded')", rid))
	must(t, db.Exec("INSERT INTO replica_copy_facts SELECT id,125,0 FROM copies WHERE replica=? AND origin='a'", rid))
	stats, e := f.c.staggerStats(job, rid, 100, 130)
	must(t, e)
	if stats != (staggerStats{1, 1, 25}) {
		t.Fatal(stats)
	}
	must(t, db.Exec("UPDATE replicas SET config=config||' ' WHERE id=?", rid))
	path := "stagger-batches/" + id + "/restore"
	a.call(t, "POST", path, "{}", 403)
	must(t, db.Exec("UPDATE replicas SET config=rtrim(config) WHERE id=?", rid))
	must(t, f.c.recordPlan("admin", job, "new revision"))
	a.call(t, "POST", path, "{}", 403)
}
