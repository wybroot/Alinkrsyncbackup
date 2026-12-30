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

func TestArchiveAlternativesOffline(t *testing.T) {
	f, a, job, first := replicaSetup(t)
	c := f.c
	second := backup.Target{Driver: "local", Root: t.TempDir()}
	probe, err := second.Probe(t.Context(), true, c.store.Pool)
	must(t, err)
	second.ID = probe.ID
	c.targets["other"] = second
	a.post(t, "targets/other/probe", "{}")
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	origin := a.post(t, "jobs/"+job+"/runs", "{}")
	_, err = c.runOne(t.Context())
	must(t, err)
	copyOne := func() {
		ok, e := c.copyOne(t.Context())
		must(t, e)
		if !ok {
			t.Fatal("copy missing")
		}
	}
	copyOne()
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"other"}`)
	copyOne()
	u := f.login(t, "reader", "restorer", "web")
	wrong := f.login(t, "wrong", "restorer", "db")
	op := f.login(t, "ops", "operator", "web")
	root, work := t.TempDir(), t.TempDir()
	must(t, os.Chmod(work, 0700))
	c.destinations = map[string]backup.Destination{"safe": {Root: root, Work: work, Isolated: true, Allow: []string{"reader", "wrong", "ops"}}}
	list := "archive-points/1/alternatives"
	for _, user := range []*client{a, wrong, op} {
		user.call(t, "GET", list, "", 403)
	}
	var initial archivePreview
	must(t, json.Unmarshal([]byte(u.call(t, "POST", "archive-points/1/selection", `{"Target":"safe","Paths":["报告"]}`, 200)), &initial))
	failed := u.post(t, "archive-points/1/apply", `{"Token":"`+initial.Token+`"}`)
	must(t, os.Rename(first.Root, first.Root+"-offline"))
	ran, err := c.restoreArchiveOne(t.Context())
	must(t, err)
	if !ran {
		t.Fatal("restore missing")
	}
	reportURL := "archive-restores/" + failed
	wrong.call(t, "GET", reportURL, "", 403)
	a.call(t, "GET", reportURL, "", 403)
	report := u.call(t, "GET", reportURL, "", 200)
	for _, field := range []string{`"RetryAvailable":true`, `"state":"failed"`, `"Paths":["报告"]`} {
		if !strings.Contains(report, field) {
			t.Fatal(report)
		}
	}
	must(t, c.db.Exec("UPDATE replica_restores SET state='interrupted' WHERE id=?", failed))
	saved, err := c.db.Query("SELECT scope FROM replica_restore_details WHERE run=?", failed)
	must(t, err)
	for _, bad := range []string{"null", `{"Paths":[]}`, `{"Paths":["../x"]}`, `{"Paths":["其他"]}`} {
		must(t, c.db.Exec("UPDATE replica_restore_details SET scope=? WHERE run=?", bad, failed))
		if raw := u.call(t, "GET", reportURL, "", 200); !strings.Contains(raw, `"RetryAvailable":false`) || !strings.Contains(raw, `"ScopeUnconfirmed":true`) {
			t.Errorf("unconfirmed scope %s treated as retryable or trusted", bad)
		}
		u.call(t, "POST", reportURL+"/retry-preview", `{"Copy":"2","Target":"safe"}`, 403)
	}
	must(t, c.db.Exec("DELETE FROM replica_restore_details WHERE run=?", failed))
	if raw := u.call(t, "GET", reportURL, "", 200); !strings.Contains(raw, `"RetryAvailable":false`) {
		t.Fatal(raw)
	}
	must(t, os.Rename(c.store.Pool, c.store.Pool+"-offline"))
	must(t, os.Rename(f.src, f.src+"-offline"))
	a.call(t, "POST", "copies/1/verify", "{}", 200)
	copyOne()
	alternatives := func() []record {
		raw := u.call(t, "GET", list, "", 200)
		var v archiveAlternatives
		must(t, json.Unmarshal([]byte(raw), &v))
		if v.Origin != origin || strings.Contains(raw, second.Root) || strings.Contains(raw, second.ID) || strings.Contains(raw, second.Fingerprint()) {
			t.Fatal(raw)
		}
		return v.Items
	}
	if x := alternatives(); len(x) != 1 || x[0]["pool"] != "other" {
		t.Fatal(x)
	}
	delete(c.targets, "other")
	if len(alternatives()) != 0 {
		t.Fatal("missing config")
	}
	c.targets["other"] = second
	must(t, c.db.Exec("UPDATE copies SET bytes=bytes+1 WHERE id=2"))
	if len(alternatives()) != 0 {
		t.Fatal("different size")
	}
	must(t, c.db.Exec("UPDATE copies SET bytes=bytes-1 WHERE id=2"))
	url := "archive-points/2/alternative-preview"
	body := `{"Base":"1","Target":"safe","Origin":"` + origin + `"}`
	chosen := strings.TrimSuffix(body, "}") + `,"Paths":["报告"]}`
	for _, bad := range []string{strings.Replace(body, origin, "other", 1), strings.Replace(body, `"1"`, `"2"`, 1), strings.TrimSuffix(body, "}") + `,"Paths":[]}`} {
		u.call(t, "POST", url, bad, 403)
	}
	wrong.call(t, "POST", url, body, 403)
	preview := func(b string) archivePreview {
		var p archivePreview
		must(t, json.Unmarshal([]byte(u.call(t, "POST", url, b, 200)), &p))
		if p.Reference != "1" || p.Copy != "2" || p.Pool != "other" || p.Origin != origin || p.Budget == nil {
			t.Fatal(p)
		}
		return p
	}
	check := "archive-points/2/alternative-check"
	wrong.call(t, "POST", check, body, 403)
	u.call(t, "POST", check, chosen, 403)
	must(t, os.Rename(second.Root, second.Root+"-offline"))
	u.call(t, "POST", check, body, 403)
	must(t, os.Rename(second.Root+"-offline", second.Root))
	checked := alternatives()[0]["checked"]
	rawCheck := u.call(t, "POST", check, body, 200)
	if strings.Contains(rawCheck, "Token") || !strings.Contains(rawCheck, `"Copy":"2"`) || !strings.Contains(rawCheck, `"Files":`) || alternatives()[0]["checked"] != checked {
		t.Fatal(rawCheck)
	}
	old := preview(body)
	must(t, c.db.Exec("INSERT INTO incidents(job,kind,opened) VALUES(?,'readback-2',unixepoch())", job))
	if alternatives()[0]["warningSince"] == "" {
		t.Fatal("missing warning")
	}
	u.call(t, "POST", check, body, 403)
	u.call(t, "POST", url, body, 403)
	u.call(t, "POST", "archive-points/2/apply", `{"Token":"`+old.Token+`"}`, 403)
	a.call(t, "POST", "copies/2/verify", "{}", 200)
	copyOne()
	preview(chosen)
	// Once the primary expires, independently recorded offsets can differ.
	// A different instant must still fail even below SQLite millisecond precision.
	must(t, c.db.Exec("INSERT INTO removals(id,deleted) VALUES(?,1)", origin))
	at, err := time.Parse(time.RFC3339Nano, initial.Time)
	must(t, err)
	setTime := func(value string) {
		t.Helper()
		must(t, c.db.Exec("UPDATE copies SET data_time=? WHERE id=2", value))
	}
	equivalent := at.In(time.FixedZone("east", 8*3600)).Format(time.RFC3339Nano)
	setTime(equivalent)
	if got := alternatives(); len(got) != 1 || got[0]["id"] != "2" {
		t.Fatal("equivalent time hid the available copy", got)
	}
	same := preview(chosen)
	setTime(at.Add(time.Nanosecond).Format(time.RFC3339Nano))
	if len(alternatives()) != 0 {
		t.Fatal("different instant matched")
	}
	u.call(t, "POST", check, body, 403)
	u.call(t, "POST", "archive-points/2/apply", `{"Token":"`+same.Token+`"}`, 403)
	setTime(equivalent)
	must(t, c.db.Exec("INSERT INTO replica_restore_details(run,scope) VALUES(?,?)", failed, saved[0][0]))
	var p archivePreview
	must(t, json.Unmarshal([]byte(u.call(t, "POST", reportURL+"/retry-preview", `{"Copy":"2","Target":"safe"}`, 200)), &p))
	if p.RetryOf != failed || p.Reference != "1" {
		t.Fatal(p)
	}
	if p.Scope == nil || len(p.Scope.Paths) != 1 {
		t.Fatal(p)
	}
	id := u.post(t, "archive-points/2/apply", `{"Token":"`+p.Token+`"}`)
	u.call(t, "POST", check, body, 403)
	if alternatives()[0]["busy"] != "1" {
		t.Fatal("missing busy status")
	}
	ok, e := c.restoreArchiveOne(t.Context())
	must(t, e)
	if !ok {
		t.Fatal("restore missing")
	}
	b, e := os.ReadFile(filepath.Join(root, "archive-"+id, "报告"))
	must(t, e)
	if string(b) != "secret file" {
		t.Fatal(string(b))
	}
	raw := u.call(t, "GET", "archive-restores/"+id, "", 200)
	for _, s := range []string{`"reference":"1"`, `"copy":"2"`, `"state":"succeeded"`, `"VerifiedFiles":1`, `"RetryAvailable":false`} {
		if !strings.Contains(raw, s) {
			t.Fatal(raw)
		}
	}
}
