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
