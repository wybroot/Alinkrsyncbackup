package console

import (
	"os/exec"
	"strings"
	"testing"
)

func TestRetrySchedule(t *testing.T) {
	for _, item := range []struct {
		code  string
		retry bool
	}{{"30", true}, {"35", true}, {"23", false}, {"255", false}} {
		if transientTransfer(exec.Command("sh", "-c", "exit "+item.code).Run()) != item.retry {
			t.Fatal(item)
		}
	}
	f := setup(t)
	c := f.c
	a := f.login(t, "admin", "admin", "")
	job := a.job(t)
	first := a.post(t, "jobs/"+job+"/runs", "{}")
	id := first
	for i := 1; i <= 3; i++ {
		must(t, c.finish(id, "failed", "timeout"))
		stage, label := "transfer", "传输超时"
		if i == 1 {
			stage, label = "estimate", "容量估算超时"
		}
		must(t, c.retryBackup(id, job, stage))
		rows, err := c.db.Query("SELECT id,origin,attempt,phase FROM queue JOIN backup_retries ON run=id WHERE state='queued'")
		must(t, err)
		if i == 3 {
			if len(rows) != 0 {
				t.Fatal(rows)
			}
			break
		}
		if len(rows) != 1 || rows[0][0] == id || rows[0][1] != first || rows[0][2] != stamp(int64(i)) || !strings.HasPrefix(rows[0][3], label) {
			t.Fatal(rows)
		}
		id = rows[0][0]
		if more, err := c.runOne(t.Context()); err != nil || more {
			t.Fatal("executed too soon", err)
		}
	}
}
