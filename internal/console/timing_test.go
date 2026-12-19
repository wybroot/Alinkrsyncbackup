package console

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// Measure the production timer, including the delay until its next tick.
// The opt-in run takes at least 15s even when nothing is queued.
func TestScheduledFailureLatency(t *testing.T) {
	if os.Getenv("ALINK_MEASURE_SCHEDULE") != "1" {
		t.Skip("opt-in live timer measurement")
	}
	f := setup(t)
	a := f.login(t, "admin", "admin", "")
	job := a.job(t)
	must(t, os.Rename(f.src, f.src+".offline"))
	due := time.Now().Truncate(time.Second).Add(2 * time.Second)
	must(t, f.c.db.Exec("UPDATE plans SET due=? WHERE id=?", stamp(due.Unix()), job))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 2)
	go func() { done <- f.c.timer(ctx) }()
	go func() { done <- f.c.worker(ctx) }()
	defer func() {
		cancel()
		for range 2 {
			must(t, <-done)
		}
	}()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(time.Until(due) + 60*time.Second)
	defer deadline.Stop()
	for {
		select {
		case <-deadline.C:
			t.Fatal("missing alarm within 60s")
		case <-ticker.C:
			view := a.call(t, "GET", "dashboard", "", 200)
			// The startup source monitor may raise a separate warning first.
			if !strings.Contains(view, `"kind":"backup"`) || !strings.Contains(view, `"state":"failed"`) {
				continue
			}
			f.c.mu.Lock()
			rows, err := f.c.db.Query("SELECT q.started-?, a.at-q.started, q.state FROM queue q JOIN alarms a ON q.job=a.job WHERE q.job=? AND a.kind='backup'", stamp(due.Unix()), job)
			f.c.mu.Unlock()
			must(t, err)
			if len(rows) != 1 || rows[0][2] != "failed" || time.Now().Before(due) {
				t.Fatal(rows)
			}
			t.Logf("schedule to start %ss, start to alarm %ss (whole-second timestamps), due to dashboard %s", rows[0][0], rows[0][1], time.Since(due))
			return
		}
	}
}
