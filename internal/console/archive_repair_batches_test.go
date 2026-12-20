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
	a.call(t, "POST", next, body, 403)
	must(t, c.db.Exec("UPDATE replica_restores SET state='partial' WHERE id=?", run))
	if got := get(""); got.Coverage.Partial != 1000 || got.Coverage.Completed != 5 || got.Coverage.Pending != 0 {
		t.Fatal(got.Coverage)
	}
	for rid, n := range map[string]int{run: 1000, child: 5} {
		files, e := os.ReadDir(filepath.Join(root, "archive-"+rid))
		must(t, e)
		if len(files) != n {
			t.Fatal(len(files))
		}
	}
}
