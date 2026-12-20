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

func TestArchiveReviewPages(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	c := f.c
	other := f.login(t, "other", "restorer", "web")
	root, work := t.TempDir(), t.TempDir()
	must(t, os.Chmod(work, 0700))
	c.destinations = map[string]backup.Destination{"safe": {Root: root, Work: work, Isolated: true, Allow: []string{"boss", "other"}}}
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	name := func(i int) string { return fmt.Sprintf("合同%%_%03d", i) }
	for i := 0; i < 205; i++ {
		must(t, os.WriteFile(filepath.Join(f.src, name(i)), []byte("ok"), 0600))
	}
	a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := c.runOne(t.Context())
	must(t, err)
	_, err = c.copyOne(t.Context())
	must(t, err)
	const point = "archive-points/1/"
	var p archivePreview
	must(t, json.Unmarshal([]byte(a.call(t, "POST", point+"preview", `{"Target":"safe"}`, 200)), &p))
	id := a.post(t, point+"apply", `{"Token":"`+p.Token+`"}`)
	_, err = c.restoreArchiveOne(t.Context())
	must(t, err)
	dir := filepath.Join(root, "archive-"+id)
	for i := 0; i < 205; i++ {
		must(t, os.Remove(filepath.Join(dir, name(i))))
	}
	must(t, os.WriteFile(filepath.Join(dir, "额外"), nil, 0600))
	start := "archive-restores/" + id + "/reviews"
	key := a.post(t, start, "{}")
	path := "restore-reviews/" + key
	a.call(t, "GET", path+"/export", "", 409)
	_, err = c.reviewOne(t.Context())
	must(t, err)
	get := func(suffix string) reviewReport {
		t.Helper()
		raw := a.call(t, "GET", path+suffix, "", 200)
		var report reviewReport
		must(t, json.Unmarshal([]byte(raw), &report))
		return report
	}
	other.call(t, "GET", path+"?from=100", "", 403)
	other.call(t, "GET", path+"/export", "", 403)
	for _, bad := range []string{"?from=-1", "?from=999", "?kind=other", "?q=%00"} {
		a.call(t, "GET", path+bad, "", 403)
	}
	first := get("")
	if first.Next != "100" || len(first.Result.Issues) != 100 || first.Stored != 206 || first.Truncated {
		t.Fatal(first)
	}
	second := get("?from=" + first.Next)
	last := get("?from=" + second.Next)
	if last.Next != "" || len(last.Result.Issues) != 6 || last.Result.Issues[5].Index != 205 {
		t.Fatal(last)
	}
	matches := get("?kind=missing&q=合同%25_20")
	if len(matches.Result.Issues) != 5 || matches.Result.Issues[4].Index != 205 {
		t.Fatal(matches)
	}
	if len(get("?kind=extra&q=合同").Result.Issues) != 0 {
		t.Fatal("filter mismatch")
	}
	all := get("/export")
	if len(all.Result.Issues) != 206 || all.Next != "" {
		t.Fatal(all.Stored)
	}
	for i, item := range all.Result.Issues {
		if item.Index != i || (i > 0 && item.Path != name(i-1)) {
			t.Fatal(i, item)
		}
	}
	url := path + "/repair-preview"
	must(t, json.Unmarshal([]byte(a.call(t, "POST", url, `{"Issues":[205,1,101]}`, 200)), &p))
	if strings.Join(p.Scope.Paths, ",") != strings.Join([]string{name(204), name(0), name(100)}, ",") {
		t.Fatal(p.Scope.Paths)
	}
	for _, bad := range []string{`{"Issues":[205,205]}`, `{"Issues":[0,100]}`, `{"Issues":[206]}`} {
		a.call(t, "POST", url, bad, 403)
	}
	// Simulate a pre-index report with a truncated embedded list.
	const old = `{"Differences":500,"Counts":{"missing":500},"Issues":[{"Path":"合同%_000","Kinds":["missing"],"Recoverable":true}]}`
	must(t, c.db.Exec("UPDATE restore_reviews SET body=? WHERE id=?", old, key))
	for _, suffix := range []string{"?kind=missing", "/export"} {
		legacy := get(suffix)
		if !legacy.Truncated || legacy.Stored != 1 || legacy.Result.Issues[0].Index != 0 {
			t.Fatal(legacy)
		}
	}
	a.call(t, "POST", url, `{"Issues":[1]}`, 403)
	// A storage error in a later batch must not expose the first batch.
	must(t, c.db.Exec(`CREATE TRIGGER fail_review BEFORE INSERT ON restore_review_issues WHEN NEW.seq=105 BEGIN SELECT RAISE(ABORT,'injected batch failure'); END`))
	key = a.post(t, start, "{}")
	path = "restore-reviews/" + key
	_, err = c.reviewOne(t.Context())
	must(t, err)
	failed := get("")
	if failed.Run["state"] != "failed" || failed.Result != nil {
		t.Fatal(failed)
	}
	rows, err := c.db.Query("SELECT count(*) FROM restore_review_issues WHERE review=?", key)
	must(t, err)
	if rows[0][0] != "0" {
		t.Fatal(rows)
	}
}
