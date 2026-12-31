package console

import (
	"alinkbackup/internal/backup"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Fail only after the work itself has completed, including any checkpoints
// that were saved independently of the final outcome.
func TestArchiveResultCommitFailure(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	c := f.c
	root, work := t.TempDir(), t.TempDir()
	must(t, os.Chmod(work, 0700))
	c.destinations = map[string]backup.Destination{"safe": {Root: root, Work: work, Isolated: true, Allow: []string{"boss"}}}
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	origin := a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := c.runOne(t.Context())
	must(t, err)
	_, err = c.copyOne(t.Context())
	must(t, err)
	must(t, os.Rename(f.src, f.src+"-offline"))
	const point = "archive-points/1/"
	const selection = `{"Target":"safe","Paths":["报告"]}`
	queue := func(t *testing.T, path, body, apply string) string {
		t.Helper()
		var preview struct{ Token string }
		must(t, json.Unmarshal([]byte(a.call(t, "POST", path, body, 200)), &preview))
		return a.post(t, point+apply, `{"Token":"`+preview.Token+`"}`)
	}
	lostResult := func(t *testing.T, id, report string, dispatch func(context.Context) (bool, error)) {
		t.Helper()
		must(t, c.db.Exec(`CREATE TRIGGER reject_outcome BEFORE INSERT ON activity
			WHEN NEW.outcome IN ('succeeded','partial') BEGIN SELECT RAISE(ABORT,'synthetic write failure'); END`))
		ran, err := dispatch(t.Context())
		must(t, c.db.Exec("DROP TRIGGER reject_outcome"))
		if err != nil || !ran {
			t.Errorf("worker stopped after %s: %v", report, err)
		}
		var r struct{ Run record }
		raw := a.call(t, "GET", report+id, "", 200)
		must(t, json.Unmarshal([]byte(raw), &r))
		if r.Run["state"] != "interrupted" || r.Run["ended"] == "" || !strings.Contains(r.Run["phase"], "未能保存") || strings.Contains(raw, "synthetic write failure") {
			t.Errorf("lost outcome %s: state=%s phase=%s", report, r.Run["state"], r.Run["phase"])
		}
		checkAuditCount(t, c, "boss", id, origin, "failed", 1)
		checkAuditCount(t, c, "boss", id, origin, "succeeded", 0)
	}
	t.Run("check", func(t *testing.T) {
		id := queue(t, point+"check-preview", selection, "check-apply")
		lostResult(t, id, "archive-checks/", c.checkArchiveOne)
		var r archiveCheckReport
		must(t, json.Unmarshal([]byte(a.call(t, "GET", "archive-checks/"+id, "", 200)), &r))
		if len(r.Items) != 1 || r.Items[0].State != "passed" || r.Run["passed"] != "1" {
			t.Fatal("lost completed file")
		}
	})
	// Restore and review share the same copy. Each can proceed once its
	// predecessor has a durable interruption record.
	t.Run("restore", func(t *testing.T) {
		id := queue(t, point+"selection", selection, "apply")
		lostResult(t, id, "archive-restores/", c.restoreArchiveOne)
		report := "archive-restores/" + id
		var r archiveReportData
		must(t, json.Unmarshal([]byte(a.call(t, "GET", report, "", 200)), &r))
		if !r.RetryAvailable || r.Result != nil {
			t.Fatal("unconfirmed restore must allow a fresh retry")
		}
		retry := queue(t, report+"/retry-preview", `{"Target":"safe","Copy":"1"}`, "apply")
		ran, err := c.restoreArchiveOne(t.Context())
		must(t, err)
		if !ran || id == retry {
			t.Fatal("no new restore")
		}
		for _, run := range []string{id, retry} {
			b, err := os.ReadFile(filepath.Join(root, "archive-"+run, "报告"))
			must(t, err)
			if string(b) != "secret file" {
				t.Fatal("wrong restored bytes")
			}
		}
	})
	t.Run("review", func(t *testing.T) {
		id := queue(t, point+"selection", selection, "apply")
		_, err := c.restoreArchiveOne(t.Context())
		must(t, err)
		must(t, os.WriteFile(filepath.Join(root, "archive-"+id, "报告"), []byte("changed"), 0600))
		start := "archive-restores/" + id + "/reviews"
		key := a.post(t, start, "{}")
		lostResult(t, key, "restore-reviews/", c.reviewOne)
		rows, err := c.db.Query("SELECT count(*) FROM restore_review_issues WHERE review=?", key)
		must(t, err)
		if rows[0][0] != "0" {
			t.Fatal("unconfirmed differences survived")
		}
		next := a.post(t, start, "{}")
		_, err = c.reviewOne(t.Context())
		must(t, err)
		var r reviewReport
		must(t, json.Unmarshal([]byte(a.call(t, "GET", "restore-reviews/"+next, "", 200)), &r))
		if r.Run["state"] != "partial" || r.Result == nil || r.Result.Differences != 1 {
			t.Fatal("recheck lost the difference")
		}
	})
}

func TestArchiveResultFailureScope(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	c := f.c
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	origin := a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := c.runOne(t.Context())
	must(t, err)
	_, err = c.copyOne(t.Context())
	must(t, err)
	for _, state := range []string{"running", "canceling", "queued", "succeeded"} {
		must(t, c.db.Exec(`INSERT INTO replica_restores(id,copy,actor,revision,destination,binding,created,state,phase)
			VALUES(?,1,'reader','old','safe','x',1,'succeeded','')`, "restore-"+state))
		must(t, c.db.Exec(`INSERT INTO restore_reviews(id,run,revision,state,created,phase) VALUES(?,?,'old',?,1,'')`, state, "restore-"+state, state))
		must(t, c.db.Exec(`INSERT INTO restore_review_issues VALUES(?,1,'sample','[]',1)`, state))
	}
	lose := func(id string) error {
		return c.saveArchiveOutcome(archiveReviewWork, id, func() error {
			return errors.New("lost result")
		})
	}
	// Failure of the interruption transaction must not silently discard issues.
	must(t, c.db.Exec(`CREATE TRIGGER reject_interruption BEFORE UPDATE OF state ON restore_reviews
		WHEN NEW.state='interrupted' BEGIN SELECT RAISE(ABORT,'persistent failure'); END`))
	if lose("canceling") == nil {
		t.Fatal("unrecorded outcome swallowed")
	}
	must(t, c.db.Exec("DROP TRIGGER reject_interruption"))
	check := func(want int) {
		t.Helper()
		rows, err := c.db.Query(`SELECT count(*) FROM restore_reviews r JOIN restore_review_issues i ON i.review=r.id WHERE r.id=r.state`)
		must(t, err)
		if rows[0][0] != stamp(int64(want)) {
			t.Fatal("unrelated or partially committed review", rows)
		}
	}
	check(4)
	checkAuditCount(t, c, "reader", "canceling", origin, "failed", 0)
	must(t, lose("canceling"))
	for _, id := range []string{"canceling", "queued", "succeeded"} {
		if lose(id) == nil {
			t.Fatalf("changed inactive operation %s", id)
		}
	}
	check(3)
	checkAuditCount(t, c, "reader", "canceling", origin, "failed", 1)
}
