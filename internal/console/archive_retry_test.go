package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestArchiveRetrySamePool(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	c := f.c
	other := f.login(t, "other", "restorer", "web")
	second := &client{f: f, key: token()}
	second.call(t, "POST", "sessions", `{"Name":"boss","Password":"test-password"}`, 200)
	root, work := t.TempDir(), t.TempDir()
	must(t, os.Chmod(work, 0700))
	c.destinations = map[string]backup.Destination{"safe": {Isolated: true, Root: root, Work: work, Allow: []string{"boss", "other"}}}
	must(t, os.WriteFile(filepath.Join(f.src, "跳过"), []byte("omit"), 0600))
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := c.runOne(t.Context())
	must(t, err)
	_, err = c.copyOne(t.Context())
	must(t, err)
	point := "archive-points/1/"
	preview := func(user *client, url, body string) archivePreview {
		t.Helper()
		var p archivePreview
		must(t, json.Unmarshal([]byte(user.call(t, "POST", url, body, 200)), &p))
		return p
	}
	apply := func(user *client, p archivePreview) string {
		t.Helper()
		return user.post(t, point+"apply", `{"Token":"`+p.Token+`"}`)
	}
	dispatch := func() {
		ran, e := c.restoreArchiveOne(t.Context())
		must(t, e)
		if !ran {
			t.Fatal("missing restore")
		}
	}
	id := apply(a, preview(a, point+"selection", `{"Target":"safe","Paths":["报告"]}`))
	report := "archive-restores/" + id
	url := report + "/retry-preview"
	body := `{"Target":"safe","Copy":"1"}`
	a.call(t, "POST", url, body, 403)
	must(t, os.Rename(target.Root, target.Root+"-offline"))
	dispatch()
	a.call(t, "POST", url, body, 403)
	must(t, os.Rename(target.Root+"-offline", target.Root))
	other.call(t, "POST", url, body, 403)
	for _, bad := range []string{`{"Copy":"1","Target":"safe","Paths":["跳过"]}`, `{"Copy":"1","Target":"safe","Paths":null}`, `{"Copy":"1","Target":"unknown"}`, `{"Copy":"2","Target":"safe"}`} {
		a.call(t, "POST", url, bad, 403)
	}
	saved, err := c.db.Query("SELECT scope FROM replica_restore_details WHERE run=?", id)
	must(t, err)
	for _, bad := range []string{"null", strings.Replace(saved[0][0], "报告", "跳过", 1)} {
		must(t, c.db.Exec("UPDATE replica_restore_details SET scope=? WHERE run=?", bad, id))
		if raw := a.call(t, "GET", report, "", 200); !strings.Contains(raw, `"RetryAvailable":false`) || !strings.Contains(raw, `"ScopeUnconfirmed":true`) {
			t.Errorf("original selection changed to %s without warning", bad)
		}
		a.call(t, "POST", url, body, 403)
	}
	must(t, c.db.Exec("UPDATE replica_restore_details SET scope=? WHERE run=?", saved[0][0], id))
	first := preview(a, url, body)
	stale := preview(second, url, body)
	if first.RetryOf != id || first.Reference != "" || first.Scope == nil || strings.Join(first.Scope.Paths, ",") != "报告" {
		t.Fatal(first)
	}
	queued := apply(a, first)
	a.call(t, "POST", url, body, 403)
	history := func(filter string, count int) {
		t.Helper()
		var page struct{ Items []record }
		must(t, json.Unmarshal([]byte(a.call(t, "GET", "archive-restores?filter="+filter, "", 200)), &page))
		if len(page.Items) != count {
			t.Fatal(filter, page)
		}
	}
	history("active", 1)
	history("failed", 1)
	history("retry", 1)
	history("partial", 0)
	a.call(t, "GET", "archive-restores?filter=invalid", "", 403)
	a.call(t, "POST", "archive-restores/"+queued+"/cancel", "{}", 200)
	second.call(t, "POST", point+"apply", `{"Token":"`+stale.Token+`"}`, 403)
	child := apply(a, preview(a, url, body))
	dispatch()
	history("active", 0)
	history("retry", 2)
	a.call(t, "POST", url, body, 403)
	parent := a.call(t, "GET", report, "", 200)
	if !strings.Contains(parent, `"RetryAvailable":false`) || !strings.Contains(parent, child) || !strings.Contains(parent, `"state":"succeeded"`) {
		t.Fatal(parent)
	}
	detail := a.call(t, "GET", "archive-restores/"+child, "", 200)
	if !strings.Contains(detail, `"retryOf":"`+id+`"`) || !strings.Contains(detail, `"VerifiedFiles":1`) {
		t.Fatal(detail)
	}
	// Simulate an authorization change affecting only one leg of a retry.
	private := c.destinations["safe"]
	private.Allow = []string{"other"}
	c.destinations["private"] = private
	move := func(run, dest string) {
		must(t, c.db.Exec("UPDATE replica_restores SET destination=? WHERE id=?", dest, run))
	}
	move(child, "private")
	parent = a.call(t, "GET", report, "", 200)
	if strings.Contains(parent, child) || strings.Contains(parent, queued) || !strings.Contains(parent, `"RetryAvailable":false`) {
		t.Fatal(parent)
	}
	a.call(t, "POST", url, body, 403)
	move(child, "safe")
	move(id, "private")
	detail = a.call(t, "GET", "archive-restores/"+child, "", 200)
	if strings.Contains(detail, id) {
		t.Fatal(detail)
	}
	history("retry", 0)
	move(id, "safe")
	files, e := os.ReadDir(filepath.Join(root, "archive-"+child))
	must(t, e)
	if len(files) != 1 || files[0].Name() != "报告" {
		t.Fatal(files)
	}
	whole := apply(a, preview(a, point+"preview", `{"Target":"safe"}`))
	must(t, c.db.Exec("UPDATE replica_restores SET state='interrupted' WHERE id=?", whole))
	retry := preview(a, "archive-restores/"+whole+"/retry-preview", body)
	if retry.Scope != nil || retry.RetryOf != whole {
		t.Fatal(retry)
	}
	must(t, c.db.Exec("DELETE FROM replica_restore_details WHERE run=?", whole))
	a.call(t, "POST", point+"apply", `{"Token":"`+retry.Token+`"}`, 403)
}

func TestArchiveRetryScopeUpgrade(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	c := f.c
	work := t.TempDir()
	must(t, os.Chmod(work, 0700))
	d := backup.Destination{Root: t.TempDir(), Work: work, Isolated: true, Allow: []string{"boss"}}
	c.destinations = map[string]backup.Destination{"safe": d}
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := c.runOne(t.Context())
	must(t, err)
	_, err = c.copyOne(t.Context())
	must(t, err)
	var p archivePreview
	must(t, json.Unmarshal([]byte(a.call(t, "POST", "archive-points/1/selection", `{"Target":"safe","Paths":["报告"]}`, 200)), &p))
	id := a.post(t, "archive-points/1/apply", `{"Token":"`+p.Token+`"}`)
	must(t, c.db.Exec("UPDATE replica_restores SET state='interrupted' WHERE id=?", id))
	report := "archive-restores/" + id
	check := func(want bool) {
		t.Helper()
		var r archiveReportData
		must(t, json.Unmarshal([]byte(a.call(t, "GET", report, "", 200)), &r))
		if r.RetryAvailable != want || r.ScopeUnconfirmed == want || (r.Scope != nil) != want {
			t.Fatal("unexpected retry selection", r.RetryAvailable, r.ScopeUnconfirmed)
		}
	}
	// A new approval remains usable when replacing an unavailable destination.
	delete(c.destinations, "safe")
	c.destinations["new"] = d
	check(true)
	var retry archivePreview
	must(t, json.Unmarshal([]byte(a.call(t, "POST", report+"/retry-preview", `{"Copy":"1","Target":"new"}`, 200)), &retry))
	if retry.Scope == nil || strings.Join(retry.Scope.Paths, ",") != "报告" || retry.Destination != "new" {
		t.Fatal("lost selection after changing destination")
	}
	c.destinations["safe"] = d
	delete(c.destinations, "new")
	// Reopen a pre-upgrade database twice. Do not bless a changed scope.
	saved, err := c.db.Query("SELECT scope FROM replica_restore_details WHERE run=?", id)
	must(t, err)
	must(t, c.db.Exec("ALTER TABLE restore_locations DROP COLUMN selection"))
	must(t, c.db.Exec("UPDATE replica_restore_details SET scope='null' WHERE run=?", id))
	for range 2 {
		db, e := openDB(f.state)
		must(t, e)
		db.Close()
		check(false)
	}
	must(t, c.db.Exec("UPDATE replica_restore_details SET scope=? WHERE run=?", saved[0][0], id))
	check(true)
	must(t, c.db.Exec("DELETE FROM restore_locations WHERE run=?", id))
	check(true)
	must(t, c.db.Exec("UPDATE replica_restore_details SET scope='null' WHERE run=?", id))
	check(false)
}
