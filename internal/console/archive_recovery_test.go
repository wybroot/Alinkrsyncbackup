package console

import (
	"strings"
	"testing"
)

func TestArchiveInterruptedAudit(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	origin := a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := f.c.runOne(t.Context())
	must(t, err)
	ok, err := f.c.copyOne(t.Context())
	must(t, err)
	if !ok {
		t.Fatal("missing copy")
	}
	db := f.c.db
	for _, q := range []string{
		`INSERT INTO replica_restores(id,copy,actor,revision,destination,binding,created,state,phase) VALUES
		('restoring',1,'writer','old','safe','x',1,'running',''),
		('published',1,'reviewer','old','safe','x',1,'succeeded','')`,
		`INSERT INTO archive_checks(id,copy,actor,revision,destination,binding,created,state,phase,items,total) VALUES('reading',1,'reader','old','safe','x',1,'canceling','','[]',1)`,
		`INSERT INTO restore_reviews(id,run,revision,state,created,phase) VALUES('reviewing','published','old','running',1,'')`,
		`INSERT INTO restore_review_issues VALUES('reviewing',1,'private-name','[]',1)`,
		`CREATE TRIGGER abort_archive_recovery BEFORE UPDATE OF state ON replica_restores
		WHEN NEW.state='interrupted' BEGIN SELECT RAISE(ABORT,'stop recovery'); END`,
	} {
		must(t, db.Exec(q))
	}
	if c, e := Open(t.Context(), f.state, f.path, f.c.store); e == nil {
		c.Close()
		t.Fatal("expected recovery transaction rollback")
	}
	must(t, db.Exec("DROP TRIGGER abort_archive_recovery"))
	rows, err := db.Query(`SELECT (SELECT count(*) FROM activity WHERE actor IN ('writer','reader','reviewer')),
		(SELECT count(*) FROM restore_review_issues),(SELECT state FROM archive_checks),(SELECT state FROM restore_reviews)`)
	must(t, err)
	if len(rows) != 1 || strings.Join(rows[0], ",") != "0,1,canceling,running" {
		t.Fatal("partial recovery", rows)
	}
	// A pending review has not been dispatched and should survive a restart.
	must(t, db.Exec(`INSERT INTO replica_restores(id,copy,actor,revision,destination,binding,created,state,phase)
		VALUES('older',1,'reviewer','old','safe','x',1,'partial','')`))
	must(t, db.Exec(`INSERT INTO restore_reviews(id,run,revision,state,created,phase)
		VALUES('pending','older','old','queued',1,'')`))
	for range 2 {
		c, e := Open(t.Context(), f.state, f.path, f.c.store)
		must(t, e)
		c.Close()
	}
	rows, err = db.Query(`SELECT (SELECT count(*) FROM restore_review_issues),
		(SELECT state FROM archive_checks),(SELECT state FROM replica_restores WHERE id='restoring'),
		(SELECT state FROM restore_reviews WHERE id='reviewing'),(SELECT state FROM restore_reviews WHERE id='pending')`)
	must(t, err)
	if len(rows) != 1 || strings.Join(rows[0], ",") != "0,interrupted,interrupted,interrupted,queued" {
		t.Fatal("unexpected checkpoint recovery", rows)
	}
	for _, tc := range []struct{ actor, op string }{
		{"writer", "副本隔离恢复 restoring"}, {"reader", "副本批量读回 reading"}, {"reviewer", "隔离目录复查 reviewing"},
	} {
		rows, err = db.Query("SELECT action,target,outcome FROM activity WHERE actor=?", tc.actor)
		must(t, err)
		if len(rows) != 1 || !strings.Contains(rows[0][0], tc.op) || !strings.Contains(rows[0][0], "中断") || rows[0][1] != origin || rows[0][2] != "failed" || strings.Contains(rows[0][0], "private-name") {
			t.Errorf("missing or duplicate interrupted result for %s: %v", tc.actor, rows)
		}
	}
}
