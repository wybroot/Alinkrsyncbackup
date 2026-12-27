//go:build mailpit

package console

import (
	"alinkbackup/internal/backup"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The CI harness owns the disposable loopback receivers. Exercise the real
// worker with wall-clock retries and export only synthetic delivery IDs.
func TestMailboxDelivery(t *testing.T) {
	dir := os.Getenv("ALINK_MAILBOX_FIXTURE")
	if dir == "" {
		t.Fatal("run with .github/ci/mailbox.py")
	}
	f := setup(t)
	c := f.c
	must(t, c.ConfigureChannels(filepath.Join(dir, "routes.json")))
	job := f.login(t, "boss", "admin", "").job(t)
	ctx, cancel := context.WithTimeout(t.Context(), 110*time.Second)
	done := make(chan error, 1)
	go func() { done <- c.notificationWorker(ctx) }()
	defer func() { cancel(); must(t, <-done) }()
	start := time.Now()
	for _, body := range []string{"synthetic alarm", "synthetic alarm", ""} {
		c.mu.Lock()
		err := backup.Alarm(c.db, job, "backup", body)
		c.mu.Unlock()
		must(t, err)
	}
	for {
		c.mu.Lock()
		rows, err := c.db.Query("SELECT route,event,id,state,attempts FROM outbox ORDER BY rowid")
		c.mu.Unlock()
		must(t, err)
		if len(rows) != 4 {
			t.Fatalf("unexpected notifications: %v", rows)
		}
		ids := map[string]string{}
		for _, r := range rows {
			if r[3] == "failed" {
				t.Fatalf("failed delivery: %v", r)
			}
			if r[3] != "succeeded" {
				continue
			}
			key := r[0] + "/" + r[1]
			attempts := "1"
			if key == "hook/raised" {
				attempts = "2"
			}
			if r[4] != attempts {
				t.Fatalf("unexpected attempts: %v", r)
			}
			ids[key] = r[2]
		}
		if len(ids) == 4 {
			ids["job"] = job
			raw, err := json.Marshal(ids)
			must(t, err)
			must(t, os.WriteFile(filepath.Join(dir, "ids.json"), raw, 0600))
			t.Logf("all receipts after %s", time.Since(start))
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("notification deadline: %v", rows)
		case <-time.After(250 * time.Millisecond):
		}
	}
}
