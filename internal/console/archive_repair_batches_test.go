package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestArchiveRepairBatches(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	c := f.c
	another := &client{f: f, key: token()}
	another.call(t, "POST", "sessions", `{"Name":"boss","Password":"test-password"}`, 200)
	other := f.login(t, "other", "restorer", "web")
	root, work := t.TempDir(), t.TempDir()
	must(t, os.Chmod(work, 0700))
	c.destinations = map[string]backup.Destination{"safe": {Root: root, Work: work, Isolated: true, Allow: []string{"boss", "other"}}}
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	name := func(i int) string { return fmt.Sprintf("数据-%04d", i) }
	for i := 0; i < 1005; i++ {
		must(t, os.WriteFile(filepath.Join(f.src, name(i)), []byte("ok"), 0600))
	}
	a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := c.runOne(t.Context())
	must(t, err)
	_, err = c.copyOne(t.Context())
	must(t, err)
	point := "archive-points/1/"
	preview := func(user *client, url, body string) archivePreview {
		t.Helper()
		var plan archivePreview
		must(t, json.Unmarshal([]byte(user.call(t, "POST", url, body, 200)), &plan))
		return plan
	}
	apply := func(p archivePreview) string {
		t.Helper()
		return a.post(t, point+"apply", `{"Token":"`+p.Token+`"}`)
	}
	dispatch := func() {
		t.Helper()
		ok, e := c.restoreArchiveOne(t.Context())
		must(t, e)
		if !ok {
			t.Fatal("missing restore")
		}
	}
	id := apply(preview(a, point+"preview", `{"Target":"safe"}`))
	dispatch()
	dir := filepath.Join(root, "archive-"+id)
	for i := 0; i < 1005; i++ {
		must(t, os.Remove(filepath.Join(dir, name(i))))
	}
	must(t, os.WriteFile(filepath.Join(dir, "保留"), nil, 0600))
	key := a.post(t, "archive-restores/"+id+"/reviews", "{}")
	_, err = c.reviewOne(t.Context())
	must(t, err)
	url := "restore-reviews/" + key
	next := url + "/next-preview"
	const body = `{"Limit":1000,"Filter":"missing"}`
	get := func(q string) reviewReport {
		t.Helper()
		var out reviewReport
		must(t, json.Unmarshal([]byte(a.call(t, "GET", url+q, "", 200)), &out))
		if out.Coverage == nil {
			t.Fatal(out.Run)
		}
		return out
	}
	other.call(t, "POST", next, body, 403)
	for _, bad := range []string{`{}`, `{"Limit":1001}`, `{"Limit":1,"Issues":[1]}`, `{"Limit":5,"Filter":"extra"}`, `{"Limit":10,"Paths":["报告"]}`} {
		a.call(t, "POST", next, bad, 403)
	}
	a.call(t, "GET", url+"?pending=yes", "", 403)
	narrow := preview(a, next, `{"Limit":20,"Query":"数据-100"}`)
	if narrow.Scope.Files != 5 || narrow.Batch.Pending != 5 {
		t.Fatal(narrow.Batch)
	}
	stale := preview(another, next, body)
	first := preview(a, next, body)
	if first.Scope.Files != 1000 || first.Batch.Pending != 1005 || first.Scope.Paths[999] != name(999) {
		t.Fatal(first.Batch)
	}
	run := apply(first)
	queued := get("?pending=1")
	fileURL := func(idx int) string { return fmt.Sprintf("%s/files/%d", url, idx) }
	history := func(idx int, query string) repairHistory {
		t.Helper()
		var out repairHistory
		raw := a.call(t, "GET", fileURL(idx)+query, "", 200)
		if strings.Contains(raw, root) || strings.Contains(raw, `"body"`) {
			t.Fatal("unexpected disclosure")
		}
		must(t, json.Unmarshal([]byte(raw), &out))
		return out
	}
	idx := queued.Result.Issues[0].Index
	firstIdx := idx - 1000
	other.call(t, "GET", fileURL(idx), "", 403)
	for _, suffix := range []string{"-1", "01", "x", "10099", "0", "1?published=yes", "1?before=-2"} {
		a.call(t, "GET", url+"/files/"+suffix, "", 403)
	}
	if h := history(firstIdx, ""); len(h.Items) != 1 || h.Items[0]["relative"] != "" || h.Items[0]["state"] != "queued" || get("").FileStates[firstIdx] != "active" {
		t.Fatal(h)
	}
	if h := history(firstIdx, "?published=1"); len(h.Items) != 0 {
		t.Fatal(h)
	}
	if queued.Coverage.Active != 1000 || queued.Coverage.Pending != 5 || len(queued.Result.Issues) != 5 || queued.Result.Issues[0].Path != name(1000) {
		t.Fatal(queued.Coverage)
	}
	a.call(t, "POST", "archive-restores/"+run+"/cancel", "{}", 200)
	if get("").Coverage.Pending != 1005 {
		t.Fatal("canceled batch counted")
	}
	run = apply(preview(a, next, body))
	dispatch()
	if got := get(""); *got.Coverage != (repairCoverage{Total: 1005, Completed: 1000, Pending: 5}) {
		t.Fatal(got.Coverage)
	}
	another.call(t, "POST", point+"apply", `{"Token":"`+stale.Token+`"}`, 403)
	last := preview(a, next, body)
	if last.Scope.Files != 5 || last.Scope.Paths[0] != name(1000) {
		t.Fatal(last.Scope.Files)
	}
	failed := apply(last)
	must(t, c.db.Exec("UPDATE replica_restores SET state='failed' WHERE id=?", failed))
	if get("").Coverage.Pending != 5 {
		t.Fatal("failed batch counted")
	}
	retry := preview(a, "archive-restores/"+failed+"/retry-preview", `{"Copy":"1","Target":"safe"}`)
	child := apply(retry)
	dispatch()
	if got := get("?pending=1"); got.Coverage.Completed != 1005 || len(got.Result.Issues) != 0 || got.Repairs[0]["id"] != child {
		t.Fatal(got.Coverage)
	}
	if raw := a.call(t, "GET", "archive-restores/"+child, "", 200); !strings.Contains(raw, `"review":"`+key+`"`) {
		t.Fatal(raw)
	}
	h := history(idx, "")
	if h.Path != name(1000) || len(h.Items) != 2 || h.Items[0]["retryOf"] != failed || h.Items[0]["relative"] != "archive-"+child+"/"+h.Path || h.Items[1]["relative"] != "" || h.Items[1]["state"] != "failed" {
		t.Fatal(h)
	}
	if got := history(idx, "?published=1"); !got.Published || len(got.Items) != 1 || got.Items[0]["check"] != "unchecked" {
		t.Fatal(got)
	}
	if got := get("?q=1000"); got.FileStates[idx] != "succeeded" || len(got.FileStates) != 1 {
		t.Fatal(got.FileStates)
	}
	a.call(t, "POST", next, body, 403)
	must(t, c.db.Exec("UPDATE replica_restores SET state='partial' WHERE id=?", run))
	if got := get(""); got.FileStates[firstIdx] != "partial" || got.Coverage.Partial != 1000 || got.Coverage.Completed != 5 || got.Coverage.Pending != 0 {
		t.Fatal(got.Coverage)
	}
	// Older publications remain discoverable even after 20 failed attempts.
	for i := 0; i < 20; i++ {
		attempt := fmt.Sprintf("attempt-%02d", i)
		must(t, c.db.Exec(`INSERT INTO replica_restores(id,copy,actor,revision,destination,binding,created,state,phase)
 SELECT ?,copy,actor,revision,destination,binding,created,'failed',phase FROM replica_restores WHERE id=?`, attempt, child))
		must(t, c.db.Exec(`INSERT INTO replica_restore_details(run,scope) VALUES(?,?)`, attempt, `{"Paths":["dir/数据-1001","数据-1000"]}`))
		must(t, c.db.Exec("INSERT INTO restore_repairs(run,review) VALUES(?,?)", attempt, key))
	}
	page := history(idx, "")
	if len(page.Items) != 20 || page.Next == "" || page.Items[19]["id"] != "attempt-00" {
		t.Fatal(page)
	}
	if older := history(idx, "?before="+page.Next); len(older.Items) != 2 || older.Next != "" || older.Items[0]["id"] != child {
		t.Fatal(older)
	}
	if got := history(idx+1, ""); len(got.Items) != 2 {
		t.Fatal(got)
	}
	if got := history(idx, "?published=1"); len(got.Items) != 1 || got.Items[0]["id"] != child {
		t.Fatal(got)
	}
	dirs := url + "/directories"
	directories := func(query string) directoryPage {
		t.Helper()
		var out directoryPage
		raw := a.call(t, "GET", dirs+query, "", 200)
		if strings.Contains(raw, root) || strings.Contains(raw, "binding") {
			t.Fatal("exposed internal location")
		}
		must(t, json.Unmarshal([]byte(raw), &out))
		return out
	}
	other.call(t, "GET", dirs, "", 403)
	a.call(t, "GET", dirs+"?filter=invalid", "", 403)
	a.call(t, "GET", dirs+"?before=0", "", 403)
	if d := directories(""); d.Filter != "pending" || d.Counts["unchecked"] != 2 || d.Counts["all"] != 2 || len(d.Items) != 2 || d.Items[0]["id"] != child || d.Items[1]["published"] != "partial" {
		t.Fatal(d)
	}
	request := func(ids ...string) string {
		b, e := json.Marshal(action{Origins: ids})
		must(t, e)
		return string(b)
	}
	prepare := func() directoryPreview {
		t.Helper()
		var p directoryPreview
		must(t, json.Unmarshal([]byte(a.call(t, "POST", dirs+"/preview", request(run, child), 200)), &p))
		if len(p.Items) != 2 || p.Files != 1005 || p.Bytes != 2010 || p.Token == "" || p.Review != key {
			t.Fatal(p)
		}
		return p
	}
	for _, bad := range []string{"{}", request(child, child), request(id), request(run, failed), request(make([]string, 21)...)} {
		a.call(t, "POST", dirs+"/preview", bad, 403)
	}
	other.call(t, "POST", dirs+"/preview", request(run), 403)
	submit := func(user *client, p directoryPreview, status int) string {
		t.Helper()
		return user.call(t, "POST", dirs+"/apply", `{"Token":"`+p.Token+`"}`, status)
	}
	plan := prepare()
	submit(another, plan, 403)
	// Starting and then canceling a review of the second directory must
	// invalidate the entire preview.
	changed := a.post(t, "archive-restores/"+run+"/reviews", "{}")
	a.call(t, "POST", dirs+"/preview", request(run), 403)
	a.call(t, "POST", "restore-reviews/"+changed+"/cancel", "{}", 200)
	submit(a, plan, 403)
	if d := directories(""); d.Counts["pending"] != 2 || d.Counts["unchecked"] != 1 || d.Counts["incomplete"] != 1 {
		t.Fatal(d)
	}
	plan = prepare()
	original := c.destinations["safe"]
	delete(c.destinations, "safe")
	if directories("").Items[0]["blocked"] == "" {
		t.Fatal("missing blocked reason")
	}
	submit(a, plan, 403)
	c.destinations["safe"] = original
	plan = prepare()
	must(t, c.db.Exec(`CREATE TRIGGER fail_directory BEFORE INSERT ON restore_reviews WHEN NEW.run='`+run+`' BEGIN SELECT RAISE(ABORT,'second review failed'); END`))
	submit(a, plan, 500)
	must(t, c.db.Exec("DROP TRIGGER fail_directory"))
	if d := directories(""); d.Counts["pending"] != 2 || d.Counts["active"] != 0 {
		t.Fatal("batch did not roll back", d)
	}
	var started []record
	must(t, json.Unmarshal([]byte(submit(a, plan, 200)), &started))
	if len(started) != 2 || started[0]["run"] != child || started[1]["run"] != run {
		t.Fatal(started)
	}
	submit(a, plan, 403)
	if d := directories("?filter=active"); len(d.Items) != 2 || d.Counts["pending"] != 0 || d.Items[0]["review"] != started[0]["id"] {
		t.Fatal(d)
	}
	for rid, n := range map[string]int{run: 1000, child: 5} {
		files, e := os.ReadDir(filepath.Join(root, "archive-"+rid))
		must(t, e)
		if len(files) != n {
			t.Fatal(len(files))
		}
	}
	must(t, os.Remove(filepath.Join(root, "archive-"+child, name(1000))))
	for range 2 {
		did, e := c.reviewOne(t.Context())
		must(t, e)
		if !did {
			t.Fatal("missing review")
		}
	}
	if d := directories("?filter=different"); len(d.Items) != 1 || d.Items[0]["id"] != child || d.Counts["passed"] != 1 || d.Counts["active"] != 0 {
		t.Fatal(d)
	}
	if d := directories(""); len(d.Items) != 0 || d.Counts["pending"] != 0 {
		t.Fatal(d)
	}
	if got := history(idx, "?published=1"); got.Items[0]["check"] != "different" {
		t.Fatal(got)
	}
	must(t, c.db.Exec("UPDATE replica_restores SET state='succeeded' WHERE id LIKE 'attempt-%'"))
	d := directories("?filter=all")
	if len(d.Items) != 20 || d.Next == "" || d.Counts["all"] != 22 {
		t.Fatal(d)
	}
	if older := directories("?filter=all&before=" + d.Next); len(older.Items) != 2 || older.Items[0]["id"] != child || older.Next != "" {
		t.Fatal(older)
	}
}
