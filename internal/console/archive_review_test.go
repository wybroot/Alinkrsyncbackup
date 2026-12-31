package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestArchiveReview(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	c := f.c
	other := f.login(t, "other", "restorer", "web")
	root, work := t.TempDir(), t.TempDir()
	must(t, os.Chmod(work, 0700))
	d := backup.Destination{Root: root, Work: work, Isolated: true, Allow: []string{"boss", "other"}}
	c.destinations = map[string]backup.Destination{"safe": d}
	replicaID := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	must(t, os.WriteFile(filepath.Join(f.src, "跳过"), []byte("unused"), 0600))
	origin := a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := c.runOne(t.Context())
	must(t, err)
	_, err = c.copyOne(t.Context())
	must(t, err)
	point := "archive-points/1/"
	var p archivePreview
	must(t, json.Unmarshal([]byte(a.call(t, "POST", point+"selection", `{"Target":"safe","Paths":["报告"]}`, 200)), &p))
	id := a.post(t, point+"apply", `{"Token":"`+p.Token+`"}`)
	start := "archive-restores/" + id + "/reviews"
	a.call(t, "POST", start, "{}", 403)
	_, err = c.restoreArchiveOne(t.Context())
	must(t, err)
	other.call(t, "POST", start, "{}", 403)
	const base = "restore-reviews/"
	const first = `{"PreviousReview":""}`
	key := a.post(t, start, first)
	checkBusyReplica(t, a, replicaID)
	other.call(t, "GET", base+key, "", 403)
	other.call(t, "POST", base+key+"/cancel", "{}", 403)
	a.call(t, "POST", start, "{}", 403)
	a.call(t, "POST", base+key+"/cancel", "{}", 200)
	checkAuditCount(t, c, "boss", key, origin, "canceled", 1)
	// A stale page cannot start a second review even after the first ends.
	a.call(t, "POST", start, first, 403)
	next := `{"PreviousReview":"` + key + `"}`
	other.call(t, "POST", start, next, 403)
	second := a.post(t, start, next)
	ran, err := c.reviewOne(t.Context())
	must(t, err)
	if !ran {
		t.Fatal("missing second review")
	}
	a.call(t, "POST", start, next, 403)
	var refreshed archiveReportData
	must(t, json.Unmarshal([]byte(a.call(t, "GET", "archive-restores/"+id, "", 200)), &refreshed))
	if len(refreshed.Reviews) != 2 || refreshed.Reviews[0]["id"] != second || refreshed.Reviews[0]["state"] != "succeeded" {
		t.Fatal("unexpected review history")
	}
	review := func(want string) reviewReport {
		t.Helper()
		key := a.post(t, start, "{}")
		ran, e := c.reviewOne(t.Context())
		must(t, e)
		if !ran {
			t.Fatal("missing review")
		}
		var r reviewReport
		raw := a.call(t, "GET", base+key, "", 200)
		must(t, json.Unmarshal([]byte(raw), &r))
		if r.Run["state"] != want || strings.Contains(raw, root) {
			t.Fatal(raw)
		}
		return r
	}
	must(t, c.db.Exec("UPDATE copies SET checked=checked+1 WHERE id=1"))
	if r := review("succeeded"); r.Result.VerifiedFiles != 1 || r.Result.Matched != 1 {
		t.Fatal(r)
	}
	dir := filepath.Join(root, "archive-"+id)
	file := filepath.Join(dir, "报告")
	info, err := os.Stat(file)
	must(t, err)
	must(t, os.WriteFile(file, []byte("secret filE"), 0600))
	must(t, os.Chtimes(file, info.ModTime(), info.ModTime()))
	must(t, os.Symlink(f.src, filepath.Join(dir, "额外")))
	r := review("partial")
	if r.Result.Counts["content"] != 1 || r.Result.Differences != 2 || r.Result.Extra != 1 {
		t.Fatal(r.Result)
	}
	if !strings.Contains(a.call(t, "GET", "archive-restores?filter=differences", "", 200), id) {
		t.Fatal("history")
	}
	url := base + r.Run["id"] + "/repair-preview"
	idx := 0
	if r.Result.Issues[0].Path != "报告" {
		idx = 1
	}
	body := `{"Issues":[` + stamp(int64(idx)) + `]}`
	other.call(t, "POST", url, body, 403)
	for _, bad := range []string{`{"Issues":[]}`, `{"Issues":[-1]}`, `{"Issues":[0,0]}`, `{"Issues":[` + stamp(int64(1-idx)) + `]}`, `{"Issues":[0],"Paths":["跳过"]}`} {
		a.call(t, "POST", url, bad, 403)
	}
	must(t, json.Unmarshal([]byte(a.call(t, "POST", url, body, 200)), &p))
	if p.Review != r.Run["id"] || strings.Join(p.Scope.Paths, ",") != "报告" {
		t.Fatal(p)
	}
	child := a.post(t, point+"apply", `{"Token":"`+p.Token+`"}`)
	_, err = c.restoreArchiveOne(t.Context())
	must(t, err)
	if !strings.Contains(a.call(t, "GET", "archive-restores/"+child, "", 200), p.Review) {
		t.Fatal("no link")
	}
	b, err := os.ReadFile(filepath.Join(root, "archive-"+child, "报告"))
	must(t, err)
	if string(b) != "secret file" {
		t.Fatal(string(b))
	}
	b, err = os.ReadFile(file)
	must(t, err)
	if string(b) != "secret filE" {
		t.Fatal("changed original")
	}
	must(t, os.Rename(dir, dir+"-before"))
	must(t, os.Symlink(dir+"-before", dir))
	review("failed")
	key = a.post(t, start, "{}")
	d.Root = t.TempDir()
	c.destinations["safe"] = d
	_, err = c.reviewOne(t.Context())
	must(t, err)
	if !strings.Contains(a.call(t, "GET", base+key, "", 200), `"state":"failed"`) {
		t.Fatal("rebound target")
	}
	a.call(t, "POST", start, "{}", 403)
}
