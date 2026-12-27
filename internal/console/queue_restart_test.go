package console

import (
	"alinkbackup/internal/backup"
	"strings"
	"testing"
	"time"
)

func TestCatchUpAfterRepeatedRestart(t *testing.T) {
	f := setup(t)
	a := f.login(t, "admin", "admin", "")
	job := a.job(t)
	at := time.Now().Truncate(5*time.Minute).Unix() + 300
	due := at - 24*3600
	must(t, f.c.db.Exec("UPDATE plans SET due=? WHERE id=?", stamp(due), job))
	restart := func() {
		t.Helper()
		store := f.c.store
		f.c.Close()
		c, err := Open(t.Context(), f.state, f.path, store)
		must(t, err)
		f.c = c
	}
	restart()
	var run string
	for i := 0; i < 3; i++ {
		must(t, f.c.schedule(at))
		rows, err := f.c.db.Query(`SELECT q.id,q.actor,q.state,p.due,f.pending_due,
 (SELECT count(*) FROM events WHERE run=q.id AND message='合并 289 个到期时段')
 FROM queue q JOIN plans p ON p.id=q.job JOIN plan_freshness f ON f.job=p.id WHERE q.job=?`, job)
		must(t, err)
		if len(rows) != 1 {
			t.Fatal(rows)
		}
		row := rows[0]
		if i == 0 {
			run = row[0]
		}
		if row[0] != run || row[1] != "@timer" || row[2] != "queued" || row[3] != stamp(at+300) || row[4] != stamp(due) || row[5] != "1" {
			t.Fatal(row)
		}
		restart()
	}
	ran, err := f.c.runOne(t.Context())
	must(t, err)
	if !ran {
		t.Fatal("missing catch-up run")
	}
	restart()
	must(t, f.c.schedule(at))
	if ran, err = f.c.runOne(t.Context()); ran || err != nil {
		t.Fatal("repeated catch-up", err)
	}
	rows, err := f.c.db.Query("SELECT q.state,f.pending_due,b.status FROM queue q JOIN plan_freshness f ON f.job=q.job JOIN snapshots b ON b.id=q.id WHERE q.id=?", run)
	must(t, err)
	if len(rows) != 1 || rows[0][0] != "succeeded" || rows[0][1] != "0" || rows[0][2] != "ready" {
		t.Fatal(rows)
	}
}

func TestQueueRecoveryAlarm(t *testing.T) {
	f := setup(t)
	a := f.login(t, "owner", "admin", "")
	job := a.job(t)
	a.call(t, "PUT", "jobs/"+job, planBody, 200)
	store := f.c.store
	start := func(state string) string {
		t.Helper()
		var id string
		must(t, f.c.db.Transaction(func() error {
			var e error
			id, e = f.c.enqueue(job, "owner", "")
			return e
		}))
		must(t, f.c.db.Exec("UPDATE queue SET state=?,started=unixepoch() WHERE id=?", state, id))
		return id
	}
	reopen := func() {
		t.Helper()
		f.c.Close()
		c, e := Open(t.Context(), f.state, f.path, store)
		must(t, e)
		f.c = c
	}
	check := func(id, state, alarm string) {
		t.Helper()
		for range 2 {
			reopen()
			rows, e := f.c.db.Query(`SELECT state,ended IS NOT NULL,
			(SELECT count(*) FROM activity WHERE actor='@worker' AND target=q.id AND outcome=q.state),
			(SELECT message FROM alarms WHERE job=q.job AND kind='backup')
			FROM queue q WHERE id=?`, id)
			must(t, e)
			if len(rows) != 1 || rows[0][0] != state || rows[0][1] != "1" || rows[0][2] != "1" || !strings.Contains(rows[0][3], alarm) || (alarm == "" && rows[0][3] != "") {
				t.Fatal(rows)
			}
		}
	}
	first := start("running")
	_, e := store.BackupWithID(t.Context(), job, backup.Source{Local: f.src}, first)
	must(t, e)
	must(t, backup.Alarm(f.c.db, job, "freshness", "旧时效告警"))
	check(first, "succeeded", "")
	must(t, f.c.db.Exec("UPDATE protection SET expires=1234 WHERE id=?", first))
	check(start("canceling"), "canceled", "")
	id := start("running")
	// A failed recovery must roll back both the alarm and the terminal state.
	must(t, f.c.db.Exec("CREATE TRIGGER reject_recovery BEFORE INSERT ON activity WHEN NEW.actor='@worker' BEGIN SELECT RAISE(ABORT,'reject recovery');END"))
	if c, e := Open(t.Context(), f.state, f.path, store); e == nil {
		c.Close()
		t.Fatal("expected recovery rollback")
	}
	must(t, f.c.db.Exec("DROP TRIGGER reject_recovery"))
	read := func(state, expiry string) {
		rows, e := f.c.db.Query(`SELECT q.state,k.expires,(SELECT count(*) FROM alarms WHERE job=q.job) FROM queue q JOIN protection k ON k.id=? WHERE q.id=?`, first, id)
		must(t, e)
		if len(rows) != 1 || rows[0][0] != state || rows[0][1] != expiry || (rows[0][2] == "0") != (state == "running") {
			t.Fatal(rows)
		}
	}
	read("running", "1234")
	check(id, "failed", "已冻结清理")
	read("failed", "0")
	must(t, backup.Alarm(f.c.db, job, "backup", "原始故障信息"))
	check(start("running"), "failed", "原始故障信息")
	retry := start("running")
	_, e = store.BackupWithID(t.Context(), job, backup.Source{Local: f.src}, retry)
	must(t, e)
	check(retry, "succeeded", "")
	// A later successful CLI run already resolved the interruption.
	late := start("running")
	must(t, f.c.db.Exec("UPDATE queue SET started=unixepoch()-10 WHERE id=?", late))
	_, e = store.Backup(t.Context(), job, backup.Source{Local: f.src})
	must(t, e)
	check(late, "failed", "")
}

func TestCancelingTriggerIsolation(t *testing.T) {
	f := setup(t)
	c := f.c
	a := f.login(t, "owner", "admin", "")
	parent := a.job(t)
	a.post(t, "hosts", `{"Name":"DB","Host":"db"}`)
	job := func(name string) string {
		return a.post(t, "jobs", `{"Name":"`+name+`","Host":"db","Cron":"*/5 * * * *","Zone":"UTC"}`)
	}
	middle, child, independent := job("中间"), job("下游"), job("独立")
	writeFlow(t, a, middle, flowRule{Before: parent}, 200)
	writeFlow(t, a, child, flowRule{Before: middle}, 200)
	path := "jobs/" + parent + "/runs"
	old := a.post(t, path, "{}")
	must(t, c.db.Exec("UPDATE queue SET state='running',started=unixepoch() WHERE id=?", old))
	c.cancel = func() {}
	a.post(t, "runs/"+old+"/cancel", "{}")
	if got := a.post(t, path, "{}"); got != old {
		t.Fatal(got)
	}
	a.key = token()
	for _, id := range []string{parent, child} {
		if body := a.call(t, "POST", "jobs/"+id+"/runs", "{}", 409); !strings.Contains(body, "正在取消") {
			t.Fatal(body)
		}
	}
	at := time.Now().Truncate(5*time.Minute).Unix() + 300
	due := stamp(at - 300)
	must(t, c.db.Exec("UPDATE plans SET due=? WHERE id<>?", due, middle))
	for range 2 {
		must(t, c.schedule(at))
	}
	rows, e := c.db.Query(`SELECT (SELECT count(*) FROM queue),
 (SELECT count(*) FROM queue WHERE job=? AND state='queued'),
 (SELECT count(*) FROM plans WHERE due=?),
 (SELECT count(*) FROM requests),(SELECT count(*) FROM run_flows),
 (SELECT count(*) FROM activity WHERE action='合并触发')`, independent, due)
	must(t, e)
	if strings.Join(rows[0], ",") != "2,1,2,1,0,0" {
		t.Fatal(rows)
	}
	must(t, c.db.Transaction(func() error {
		if err := c.due(at, parent); err != nil {
			return err
		}
		return c.finish(old, "canceled", "已取消")
	}))
	for range 2 {
		must(t, c.schedule(at))
	}
	retry := a.post(t, path, "{}")
	if retry == old {
		t.Fatal("new key bound to canceled attempt")
	}
	rows, e = c.db.Query(`SELECT count(*),count(DISTINCT q.job),sum(p.due=?),sum(f.pending_due=?)
 FROM queue q JOIN plans p ON p.id=q.job JOIN plan_freshness f ON f.job=q.job WHERE q.state='queued'`, stamp(at+300), due)
	must(t, e)
	if strings.Join(rows[0], ",") != "4,4,3,3" {
		t.Fatal(rows)
	}
	for range 4 {
		ran, e := c.runOne(t.Context())
		must(t, e)
		if !ran {
			t.Fatal("missing run")
		}
	}
	rows, e = c.db.Query(`SELECT q.job FROM queue q JOIN snapshots s ON s.id=q.id WHERE q.state='succeeded' AND s.status='ready' ORDER BY q.rowid`)
	must(t, e)
	if len(rows) != 4 || rows[0][0] != independent {
		t.Fatal(rows)
	}
}

func TestDueBehindCanceledDependency(t *testing.T) {
	f := setup(t)
	c := f.c
	a := f.login(t, "owner", "admin", "")
	first := a.job(t)
	middle := a.post(t, "jobs", strings.Replace(planBody, "文档备份", "中间", 1))
	last := a.post(t, "jobs", strings.Replace(planBody, "文档备份", "后置", 1))
	writeFlow(t, a, middle, flowRule{Before: first}, 200)
	writeFlow(t, a, last, flowRule{Before: middle}, 200)
	path := "jobs/" + last + "/runs"
	old := a.post(t, path, "{}")
	parent := a.post(t, "jobs/"+first+"/runs", "{}")
	select {
	case <-c.wake:
	default:
		t.Fatal("missing enqueue notification")
	}
	a.post(t, "runs/"+parent+"/cancel", "{}")
	select {
	case <-c.wake:
	default:
		t.Fatal("waiting descendants not notified")
	}
	a.key = token()
	a.call(t, "POST", path, "{}", 409)
	at := time.Now().Truncate(5*time.Minute).Unix() + 300
	must(t, c.db.Exec("UPDATE plans SET due=? WHERE id=?", stamp(at), last))
	must(t, c.schedule(at))
	rows, e := c.db.Query("SELECT p.due,f.pending_due FROM plans p JOIN plan_freshness f ON f.job=p.id WHERE p.id=?", last)
	must(t, e)
	if len(rows) != 1 || rows[0][0] != stamp(at) || rows[0][1] != stamp(at) {
		t.Fatal(rows)
	}
	// The original chain must fail against its own canceled prerequisite.
	for range 2 {
		ready, err := c.readyRun(time.Now())
		must(t, err)
		if ready != nil {
			t.Fatal(ready)
		}
	}
	must(t, c.schedule(at))
	next := a.post(t, path, "{}")
	if next == old {
		t.Fatal("slot lost to failed chain")
	}
	rows, e = c.db.Query("SELECT state,count(*) FROM queue GROUP BY state ORDER BY state")
	must(t, e)
	if len(rows) != 3 || rows[0][0] != "canceled" || rows[0][1] != "1" || rows[1][0] != "failed" || rows[1][1] != "2" || rows[2][0] != "queued" || rows[2][1] != "3" {
		t.Fatal(rows)
	}
}
