package console

import (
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
