package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIncidentReadbackReview(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	c := f.c
	user := f.login(t, "reader", "restorer", "web")
	work := t.TempDir()
	must(t, os.Chmod(work, 0700))
	c.destinations = map[string]backup.Destination{"safe": {Root: t.TempDir(), Work: work, Isolated: true, Allow: []string{"boss", "reader"}}}
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	must(t, os.Mkdir(filepath.Join(f.src, "dir"), 0700))
	origin := a.post(t, "jobs/"+job+"/runs", "{}")
	_, e := c.runOne(t.Context())
	must(t, e)
	run := func() {
		ok, e := c.copyOne(t.Context())
		must(t, e)
		if !ok {
			t.Fatal("expected a copy task")
		}
	}
	run()
	base := "archive-points/1/"
	body := `{"Target":"safe","Path":"报告"}`
	for _, p := range []string{"absent", "dir", "../报告"} {
		user.call(t, "POST", base+"verify-file", `{"Target":"safe","Path":"`+p+`"}`, 403)
	}
	commit := filepath.Join(target.Root, origin+".commit")
	must(t, os.Rename(commit, commit+".hold"))
	user.call(t, "POST", base+"verify-file", body, 403)
	must(t, os.Rename(commit+".hold", commit))
	rows, e := c.db.Query("SELECT incident FROM readback_warnings")
	must(t, e)
	if len(rows) != 0 {
		t.Fatal(rows)
	}
	parts, e := filepath.Glob(filepath.Join(target.Root, origin+"-*.bin"))
	must(t, e)
	if len(parts) != 1 {
		t.Fatal(parts)
	}
	must(t, os.Rename(parts[0], parts[0]+".hold"))
	for range 2 {
		msg := user.call(t, "POST", base+"verify-file", body, 403)
		if !strings.Contains(msg, "待整版复核") {
			t.Fatal(msg)
		}
	}
	rows, e = c.db.Query("SELECT incident FROM readback_warnings")
	must(t, e)
	if len(rows) != 1 {
		t.Fatal(rows)
	}
	url := "incidents/" + rows[0][0]
	detail := func() incidentView {
		raw := a.call(t, "GET", url, "", 200)
		if strings.Contains(raw, "报告") || strings.Contains(raw, target.Root) || strings.Contains(raw, "secret file") {
			t.Fatal(raw)
		}
		var v incidentView
		must(t, json.Unmarshal([]byte(raw), &v))
		return v
	}
	initial := detail()
	if initial.Readback["copy"] != "1" || initial.Readback["origin"] != origin || initial.Readback["target"] != "vault" || initial.Readback["token"] == "" || len(initial.Events) != 2 || initial.Events[0]["action"] != "single-read" {
		t.Fatal(initial)
	}
	if !strings.Contains(user.call(t, "POST", base+"timeline", body, 200), "WarningSince") {
		t.Fatal("missing warning")
	}
	submit := func(who *client, key string, code int) {
		who.call(t, "POST", url+"/recheck", `{"Token":"`+key+`"}`, code)
	}
	user.call(t, "GET", url, "", 403)
	submit(user, initial.Readback["token"], 403)
	var p checkPreview
	must(t, json.Unmarshal([]byte(user.call(t, "POST", base+"check-preview", `{"Target":"safe","Paths":["报告"]}`, 200)), &p))
	user.post(t, base+"check-apply", `{"Token":"`+p.Token+`"}`)
	if busy := detail().Readback; busy["token"] != "" || busy["busy"] != "1" {
		t.Fatal(busy)
	}
	submit(a, initial.Readback["token"], 403)
	ok, e := c.checkArchiveOne(t.Context())
	must(t, e)
	if !ok {
		t.Fatal("missing batch")
	}
	afterBatch := detail()
	if afterBatch.Events[0]["action"] != "batch-read" || len(afterBatch.Events) != 3 {
		t.Fatal(afterBatch)
	}
	submit(a, initial.Readback["token"], 403)
	must(t, os.Rename(parts[0]+".hold", parts[0]))
	if !strings.Contains(user.call(t, "POST", base+"verify-file", body, 200), "WarningSince") {
		t.Fatal("partial success cleared warning")
	}
	must(t, os.Rename(parts[0], parts[0]+".hold"))
	submit(a, afterBatch.Readback["token"], 200)
	submit(a, afterBatch.Readback["token"], 403)
	run()
	failed := detail()
	if failed.Readback["state"] != "failed" || failed.Events[0]["action"] != "recheck" || failed.Events[0]["actor"] != "boss" {
		t.Fatal(failed)
	}
	must(t, os.Rename(parts[0]+".hold", parts[0]))
	submit(a, failed.Readback["token"], 200)
	run()
	final := detail()
	if final.Incident["status"] != "resolved" || final.Readback["token"] != "" || final.Readback["state"] != "succeeded" {
		t.Fatal(final)
	}
	submit(a, failed.Readback["token"], 403)
}
