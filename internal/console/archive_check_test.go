package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestArchiveCheckBatch(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	c := f.c
	other := f.login(t, "other", "restorer", "web")
	wrong := f.login(t, "wrong", "restorer", "db")
	root, work := t.TempDir(), t.TempDir()
	must(t, os.Chmod(work, 0700))
	c.destinations = map[string]backup.Destination{"safe": {Root: root, Work: work, Isolated: true, Allow: []string{"boss", "other", "wrong"}}}
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	must(t, os.Mkdir(filepath.Join(f.src, "dir"), 0700))
	must(t, os.WriteFile(filepath.Join(f.src, "dir", "empty"), nil, 0600))
	must(t, os.WriteFile(filepath.Join(f.src, "data"), make([]byte, 16384), 0600))
	origin := a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := c.runOne(t.Context())
	must(t, err)
	ok, err := c.copyOne(t.Context())
	must(t, err)
	if !ok {
		t.Fatal("no copy")
	}
	must(t, os.Rename(c.store.Pool, c.store.Pool+"-offline"))
	must(t, os.Rename(f.src, f.src+"-offline"))
	base := "archive-points/1/check-"
	body := `{"Target":"safe","Paths":["报告","dir/empty","data"]}`
	for _, paths := range []string{`[]`, `null`, `["../报告"]`, `["dir"]`, `["missing"]`, `["报告","报告"]`} {
		a.call(t, "POST", base+"preview", `{"Target":"safe","Paths":`+paths+"}", 403)
	}
	wrong.call(t, "POST", base+"preview", body, 403)
	preview := func(user *client, body string) string {
		var p checkPreview
		payload := user.call(t, "POST", base+"preview", body, 200)
		must(t, json.Unmarshal([]byte(payload), &p))
		if p.Origin != origin || p.Token == "" || p.Bytes <= 0 || strings.Contains(payload, target.Root) {
			t.Fatal(payload)
		}
		return `{"Token":"` + p.Token + `"}`
	}
	report := func(id string) archiveCheckReport {
		var r archiveCheckReport
		raw := a.call(t, "GET", "archive-checks/"+id, "", 200)
		if strings.Contains(raw, "secret file") || strings.Contains(raw, target.Root) {
			t.Fatal(raw)
		}
		must(t, json.Unmarshal([]byte(raw), &r))
		return r
	}
	run := func() {
		ok, e := c.checkArchiveOne(t.Context())
		must(t, e)
		if !ok {
			t.Error("no task")
		}
	}
	key := preview(a, body)
	other.call(t, "POST", base+"apply", key, 403)
	id := a.post(t, base+"apply", key)
	a.call(t, "POST", base+"apply", key, 403)
	other.call(t, "POST", base+"apply", preview(other, body), 403)
	other.call(t, "GET", "archive-checks/"+id, "", 403)
	other.call(t, "POST", "archive-checks/"+id+"/cancel", "{}", 403)
	a.call(t, "POST", "copies/1/verify", "{}", 403)
	a.call(t, "POST", "archive-checks/"+id+"/cancel", "{}", 200)
	if report(id).Run["state"] != "canceled" {
		t.Fatal(report(id))
	}
	id = a.post(t, base+"apply", preview(a, body))
	run()
	r := report(id)
	if r.Run["state"] != "succeeded" || r.Run["passed"] != "3" || len(r.Items) != 3 || r.Items[1].Bytes != 0 || r.Items[2].Path != "报告" {
		t.Fatal(r)
	}
	a.call(t, "POST", "archive-checks/"+id+"/cancel", "{}", 403)
	if !strings.Contains(a.call(t, "GET", "archive-checks", "", 200), id) || strings.Contains(other.call(t, "GET", "archive-checks", "", 200), id) {
		t.Fatal("history")
	}
	// Force the worker to wait mid-read, then cancel via the API.
	id = a.post(t, base+"apply", preview(a, body))
	c.settings.Values.CopyKiB = 1
	done := make(chan error, 1)
	go func() { _, e := c.checkArchiveOne(t.Context()); done <- e }()
	deadline := time.Now().Add(5 * time.Second)
	for report(id).Run["state"] != "running" {
		if time.Now().After(deadline) {
			t.Fatal("not running")
		}
		time.Sleep(time.Millisecond * 5)
	}
	a.call(t, "POST", "archive-checks/"+id+"/cancel", "{}", 200)
	must(t, <-done)
	c.settings.Values.CopyKiB = 0
	if report(id).Run["state"] != "canceled" {
		t.Fatal(report(id))
	}
	id = a.post(t, base+"apply", preview(a, body))
	parts, err := filepath.Glob(filepath.Join(target.Root, origin+"-*.bin"))
	must(t, err)
	if len(parts) != 1 {
		t.Fatal(parts)
	}
	data, err := os.ReadFile(parts[0])
	must(t, err)
	must(t, os.WriteFile(parts[0], []byte("bad"), 0600))
	run()
	r = report(id)
	if r.Run["state"] != "failed" || r.Run["failed"] != "2" || r.Items[1].State != "passed" || r.Items[2].Detail == "" {
		t.Fatal(r)
	}
	must(t, os.WriteFile(parts[0], data, 0600))
	retry := a.post(t, base+"apply", preview(a, `{"Target":"safe","Paths":["报告","data"]}`))
	run()
	if report(retry).Run["passed"] != "2" || report(id).Run["failed"] != "2" {
		t.Fatal(report(retry))
	}
	id = other.post(t, base+"apply", preview(other, body))
	must(t, c.db.Exec("UPDATE accounts SET revision='new' WHERE name='other'"))
	run()
	rows, err := c.db.Query("SELECT state,passed FROM archive_checks WHERE id=?", id)
	must(t, err)
	if rows[0][0] != "failed" || rows[0][1] != "0" {
		t.Fatal(rows)
	}
	entries, err := os.ReadDir(root)
	must(t, err)
	if len(entries) > 0 {
		t.Fatal(entries)
	}
}
