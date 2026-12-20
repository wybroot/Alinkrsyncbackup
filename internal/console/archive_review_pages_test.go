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

func TestArchiveReviewLegacyFileCheck(t *testing.T) {
	const truncated = `{"Differences":2,"Issues":[{"Path":"a","Kinds":["size","mtime"],"Recoverable":true}]}`
	for _, tc := range []struct{ body, path, check, kinds string }{
		{truncated, "a", "different", "size,mtime"},
		{truncated, "dir/a", "unknown", ""},
		{strings.Replace(truncated, "2", "1", 1), "dir/a", "matched", ""},
		{"broken", "a", "unknown", ""},
	} {
		row := record{"reviewState": "partial", "body": tc.body}
		describeFileCheck(row, tc.path)
		if row["check"] != tc.check || row["kinds"] != tc.kinds || row["body"] != "" {
			t.Fatal(row)
		}
	}
}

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
	other.call(t, "GET", path+"/selection", "", 403)
	a.call(t, "GET", path+"/selection?kind=bad", "", 403)
	selected := func(query string) []repairFile {
		var files []repairFile
		must(t, json.Unmarshal([]byte(a.call(t, "GET", path+"/selection"+query, "", 200)), &files))
		return files
	}
	if len(selected("?kind=extra")) != 0 || len(selected("?kind=missing&q=合同%25_20")) != 5 {
		t.Fatal("unmatched selection")
	}
	files := selected("")
	if len(files) != 205 {
		t.Fatal(len(files))
	}
	var indices []int
	var paths []string
	for i, item := range files {
		if item.Index != i+1 || item.Path != name(i) {
			t.Fatal(item)
		}
		indices = append(indices, item.Index)
		paths = append(paths, item.Path)
	}
	manual, _ := json.Marshal(map[string]any{"Target": "safe", "Paths": paths})
	a.call(t, "POST", point+"selection", string(manual), 403)
	batch, _ := json.Marshal(map[string]any{"Issues": indices})
	var plan archivePreview
	must(t, json.Unmarshal([]byte(a.call(t, "POST", url, string(batch), 200)), &plan))
	if plan.Scope == nil || plan.Scope.Files != 205 || plan.Scope.Bytes != 410 {
		t.Fatal(plan.Scope)
	}
	child := a.post(t, point+"apply", `{"Token":"`+plan.Token+`"}`)
	queued := get("")
	if len(queued.Repairs) != 1 || queued.Repairs[0]["id"] != child || queued.Repairs[0]["state"] != "queued" {
		t.Fatal(queued.Repairs)
	}
	_, err = c.restoreArchiveOne(t.Context())
	must(t, err)
	if get("").Repairs[0]["state"] != "succeeded" {
		t.Fatal("restore failed")
	}
	restored, err := os.ReadDir(filepath.Join(root, "archive-"+child))
	must(t, err)
	if len(restored) != 205 {
		t.Fatal(len(restored))
	}
	check := a.post(t, "archive-restores/"+child+"/reviews", "{}")
	_, err = c.reviewOne(t.Context())
	must(t, err)
	if raw := a.call(t, "GET", "restore-reviews/"+check, "", 200); !strings.Contains(raw, `"VerifiedFiles":205`) || !strings.Contains(raw, `"Differences":0`) {
		t.Fatal(raw)
	}
	fileCheck := func(index int, want string) record {
		t.Helper()
		var out repairHistory
		must(t, json.Unmarshal([]byte(a.call(t, "GET", fmt.Sprintf("%s/files/%d", path, index), "", 200)), &out))
		if len(out.Items) != 1 || out.Items[0]["check"] != want || out.Items[0]["review"] != check {
			t.Fatalf("want %s got %+v", want, out)
		}
		return out.Items[0]
	}
	fileCheck(1, "matched")
	must(t, os.Remove(filepath.Join(root, "archive-"+child, name(0))))
	check = a.post(t, "archive-restores/"+child+"/reviews", "{}")
	fileCheck(1, "unknown")
	_, err = c.reviewOne(t.Context())
	must(t, err)
	if fileCheck(1, "different")["kinds"] != "missing" {
		t.Fatal("missing file was not reported")
	}
	fileCheck(2, "matched")
	check = a.post(t, "archive-restores/"+child+"/reviews", "{}")
	a.call(t, "POST", "restore-reviews/"+check+"/cancel", "{}", 200)
	fileCheck(2, "unknown")
	// Force a failed attempt to exercise the same scope on retry.
	must(t, json.Unmarshal([]byte(a.call(t, "POST", url, string(batch), 200)), &plan))
	failed := a.post(t, point+"apply", `{"Token":"`+plan.Token+`"}`)
	must(t, c.db.Exec("UPDATE replica_restores SET state='failed' WHERE id=?", failed))
	var retry archivePreview
	must(t, json.Unmarshal([]byte(a.call(t, "POST", "archive-restores/"+failed+"/retry-preview", `{"Copy":"1","Target":"safe"}`, 200)), &retry))
	if retry.Scope == nil || retry.Scope.Files != 205 || retry.RetryOf != failed {
		t.Fatal("lost retry scope")
	}
	must(t, c.db.Exec(`WITH RECURSIVE nums(n) AS (VALUES(206) UNION ALL SELECT n+1 FROM nums WHERE n<1001)
    INSERT INTO restore_review_issues(review,seq,path,kinds,recoverable) SELECT ?,n,'batch/'||n,'missing',1 FROM nums`, key))
	must(t, c.db.Exec("UPDATE restore_reviews SET body=? WHERE id=?", `{"Differences":1002,"Indexed":true}`, key))
	a.call(t, "GET", path+"/selection", "", 403)
	if len(selected("?q=batch")) != 796 {
		t.Fatal("narrow filter failed")
	}
	// Simulate a pre-index report with a truncated embedded list.
	const old = `{"Differences":500,"Counts":{"missing":500},"Issues":[{"Path":"合同%_000","Kinds":["missing"],"Recoverable":true}]}`
	must(t, c.db.Exec("UPDATE restore_reviews SET body=? WHERE id=?", old, key))
	a.call(t, "GET", path+"/selection", "", 403)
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
	failedReport := get("")
	if failedReport.Run["state"] != "failed" || failedReport.Result != nil {
		t.Fatal(failedReport)
	}
	rows, err := c.db.Query("SELECT count(*) FROM restore_review_issues WHERE review=?", key)
	must(t, err)
	if rows[0][0] != "0" {
		t.Fatal(rows)
	}
}
