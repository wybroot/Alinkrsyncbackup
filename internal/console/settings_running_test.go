package console

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Exercise an actual throttled rsync. Both plans enter the queue before the
// change, but only the transfer already running keeps the old global limits.
func TestRunningBackupSettings(t *testing.T) {
	f := setup(t)
	a := f.login(t, "admin", "admin", "")
	job := a.job(t)
	other := a.post(t, "jobs", strings.Replace(planBody, "文档备份", "排队任务", 1))
	apply := func(base int64, rate, hours int) {
		t.Helper()
		v := runtimeSettings{Concurrency: 2, RsyncKiB: rate, BackupHours: hours, CopyHours: 12}
		body, e := json.Marshal(settingsRequest{Base: base, Values: &v, Current: "test-password"})
		must(t, e)
		a.call(t, "POST", "settings/apply", string(body), 200)
	}
	apply(1, 256, 2)
	must(t, os.WriteFile(filepath.Join(f.src, "data"), make([]byte, 1<<20), 0600))
	first := a.post(t, "jobs/"+job+"/runs", "{}")
	second := a.post(t, "jobs/"+other+"/runs", "{}")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	done := make(chan struct{})
	defer func() { cancel(); <-done }()
	var err error
	go func() {
		defer close(done)
		_, err = f.c.runOne(ctx)
	}()
	var detail struct {
		Run record `json:"run"`
	}
	read := func(id string) record {
		t.Helper()
		must(t, json.Unmarshal([]byte(a.call(t, "GET", "runs/"+id, "", 200)), &detail))
		return detail.Run
	}
	for {
		r := read(first)
		if r["state"] == "running" && strings.HasPrefix(r["phase"], "传输") {
			break
		}
		select {
		case <-done:
			t.Fatal("ended before settings change", r, err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(30 * time.Millisecond):
		}
	}
	apply(2, 1024, 10)
	check := func(id, rate, hours, state string) {
		t.Helper()
		r := read(id)
		if r["rate"] != rate || r["hours"] != hours || r["state"] != state {
			t.Fatal(r)
		}
	}
	check(first, "256", "2", "running")
	check(second, "", "", "queued")
	<-done
	must(t, err)
	check(first, "256", "2", "succeeded")
	_, err = f.c.runOne(ctx)
	must(t, err)
	check(second, "1024", "10", "succeeded")
}
