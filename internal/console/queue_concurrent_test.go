package console

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// Concurrent requests share keys within a job and reuse them across jobs.
// The timer competes for both slots, then the process restarts before either
// transfer. A replay must still resolve to the same published version.
func TestConcurrentManualAndScheduledRuns(t *testing.T) {
	f := setup(t)
	a := f.login(t, "owner", "admin", "")
	web := a.job(t)
	a.post(t, "hosts", `{"Name":"DB","Host":"db"}`)
	db := a.post(t, "jobs", `{"Name":"数据库导出","Host":"db","Cron":"*/5 * * * *","Zone":"UTC"}`)
	at := time.Now().Truncate(5*time.Minute).Unix() + 300
	must(t, f.c.db.Exec("UPDATE plans SET due=?", stamp(at-300)))
	keys := []string{token(), token(), token(), token()}
	type result struct {
		job, id string
		err     error
	}
	const submissions = 16
	results := make(chan result, 2*submissions)
	var ready sync.WaitGroup
	start := make(chan struct{})
	for _, job := range []string{web, db} {
		for i := range submissions {
			ready.Add(1)
			go func() {
				req := httptest.NewRequest("POST", "https://localhost/api/v1/jobs/"+job+"/runs", strings.NewReader("{}"))
				req.AddCookie(a.cookie)
				req.Header.Set("X-CSRF-Token", a.csrf)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Idempotency-Key", keys[i%len(keys)])
				w := httptest.NewRecorder()
				ready.Done()
				<-start
				f.handler.ServeHTTP(w, req)
				var out record
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil || out["id"] == "" {
					results <- result{err: fmt.Errorf("trigger: HTTP %d %s", w.Code, w.Body)}
					return
				}
				results <- result{job: job, id: out["id"]}
			}()
		}
	}
	ready.Wait()
	close(start)
	err := f.c.schedule(at)
	runs := map[string]string{}
	for range cap(results) {
		r := <-results
		if r.err != nil {
			t.Error(r.err)
			continue
		}
		if prev := runs[r.job]; prev != "" && prev != r.id {
			t.Errorf("duplicate runs %s and %s", prev, r.id)
		}
		runs[r.job] = r.id
	}
	must(t, err)
	if len(runs) != 2 || runs[web] == runs[db] {
		t.Fatal(runs)
	}
	store := f.c.store
	f.c.Close()
	c, e := Open(t.Context(), f.state, f.path, store)
	must(t, e)
	f.c = c
	f.handler = c.Handler()
	a.call(t, "POST", "sessions", `{"Name":"owner","Password":"test-password"}`, 200)
	must(t, c.schedule(at))
	for range 2 {
		ran, e := c.runOne(t.Context())
		must(t, e)
		if !ran {
			t.Fatal("missing run")
		}
	}
	for job, id := range runs {
		for _, key := range keys {
			a.key = key
			if got := a.post(t, "jobs/"+job+"/runs", "{}"); got != id {
				t.Fatal(job, got, id)
			}
		}
	}
	rows, e := c.db.Query(`SELECT count(*),(SELECT count(*) FROM requests),
 (SELECT count(*) FROM snapshots WHERE status='ready'),
 (SELECT count(*) FROM events WHERE message='合并 2 个到期时段'),
 (SELECT count(*) FROM plans WHERE due=?) FROM queue`, stamp(at+300))
	must(t, e)
	if strings.Join(rows[0], ",") != "2,8,2,2,2" {
		t.Fatal(rows)
	}
}
