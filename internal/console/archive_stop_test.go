package console

import (
	"alinkbackup/internal/backup"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestArchiveStopRunning(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	c := f.c
	other := f.login(t, "other", "restorer", "web")
	root, work := t.TempDir(), t.TempDir()
	must(t, os.Chmod(work, 0700))
	c.destinations = map[string]backup.Destination{"safe": {Root: root, Work: work, Isolated: true, Allow: []string{"boss", "other"}}}
	must(t, os.WriteFile(filepath.Join(f.src, "large"), make([]byte, 256<<10), 0600))
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := c.runOne(t.Context())
	must(t, err)
	_, err = c.copyOne(t.Context())
	must(t, err)
	c.settings.Values.CopyKiB = 1
	const point = "archive-points/1/"
	var p archivePreview
	must(t, json.Unmarshal([]byte(a.call(t, "POST", point+"selection", `{"Target":"safe","Paths":["large"]}`, 200)), &p))
	id := a.post(t, point+"apply", `{"Token":"`+p.Token+`"}`)
	report := "archive-restores/" + id
	stop := report + "/stop"
	a.call(t, "POST", stop, "{}", 403)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, e := c.restoreArchiveOne(ctx); done <- e }()
	deadline := time.Now().Add(15 * time.Second)
	for {
		raw := a.call(t, "GET", report, "", 200)
		if strings.Contains(raw, `"Known":true`) && strings.Contains(raw, `"canStop":"1"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(raw)
		}
		time.Sleep(10 * time.Millisecond)
	}
	other.call(t, "POST", stop, "{}", 403)
	a.call(t, "POST", report+"/cancel", "{}", 403)
	a.call(t, "POST", stop, "{}", 200)
	a.call(t, "POST", stop, "{}", 403)
	select {
	case e := <-done:
		must(t, e)
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not stop")
	}
	var result archiveReportData
	must(t, json.Unmarshal([]byte(a.call(t, "GET", report, "", 200)), &result))
	if result.Run["state"] != "stopped" || !result.RetryAvailable || result.Result != nil || result.Progress == nil || result.Progress.TotalBytes != 256<<10 || result.Progress.VerifiedFiles != 0 {
		t.Fatal(result)
	}
	for _, path := range []string{work, root} {
		files, e := os.ReadDir(path)
		must(t, e)
		if len(files) > 0 {
			t.Fatal(files)
		}
	}
	if !strings.Contains(a.call(t, "GET", "archive-restores?filter=stopped", "", 200), id) {
		t.Fatal("missing stopped task")
	}
	c.settings.Values.CopyKiB = 0
	must(t, json.Unmarshal([]byte(a.call(t, "POST", report+"/retry-preview", `{"Target":"safe","Copy":"1"}`, 200)), &p))
	child := a.post(t, point+"apply", `{"Token":"`+p.Token+`"}`)
	_, err = c.restoreArchiveOne(t.Context())
	must(t, err)
	a.call(t, "POST", "archive-restores/"+child+"/stop", "{}", 403)
	var success archiveReportData
	must(t, json.Unmarshal([]byte(a.call(t, "GET", "archive-restores/"+child, "", 200)), &success))
	if success.Run["state"] != "succeeded" || success.Run["retryOf"] != id || success.Progress == nil || success.Progress.VerifiedFiles != 1 || success.Progress.VerifiedBytes != 256<<10 {
		t.Fatal(success)
	}
	entries, e := os.ReadDir(filepath.Join(root, "archive-"+child))
	must(t, e)
	if len(entries) != 1 || entries[0].Name() != "large" {
		t.Fatal(entries)
	}
}

func TestArchiveStopPublicationBoundary(t *testing.T) {
	run := &archiveRun{}
	run.observe(backup.CopyProgress{Done: 100, Total: 100, Entries: 1, Count: 2, VerifiedBytes: 30})
	r := record{}
	run.describe(r)
	if !strings.Contains(r["phase"], "99%") || r["canStop"] != "1" {
		t.Fatal(r)
	}
	snapshot := run.snapshot()
	run.observe(backup.CopyProgress{Done: 100, Total: 100, Entries: 2, Count: 2, VerifiedBytes: 100})
	if snapshot.VerifiedBytes != 30 {
		t.Fatal(snapshot)
	}
	run.publishing = true
	r = record{}
	run.describe(r)
	if r["canStop"] != "" || !strings.Contains(r["phase"], "发布") {
		t.Fatal(r)
	}
}
