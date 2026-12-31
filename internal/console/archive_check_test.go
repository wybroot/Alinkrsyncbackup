package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"fmt"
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
	replicaID := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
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
	recursive := `{"Target":"safe","Paths":["dir","dir/empty","data"],"Recursive":true}`
	var plan checkPreview
	must(t, json.Unmarshal([]byte(a.call(t, "POST", base+"preview", recursive, 200)), &plan))
	if plan.Directories != 1 || len(plan.Items) != 2 || plan.Bytes != 16384 || plan.Parts != 1 || plan.ReadBytes != 16395 {
		t.Fatal(plan)
	}
	// A preview identifies a possible run but neither enqueues nor authorizes it.
	a.call(t, "GET", "archive-checks/"+plan.ID, "", 403)
	a.call(t, "POST", base+"apply", `{"Token":"`+plan.ID+`"}`, 403)
	dirID := a.post(t, base+"apply", `{"Token":"`+plan.Token+`"}`)
	if plan.ID == "" || dirID != plan.ID || dirID == plan.Token {
		t.Fatal("check did not use its reserved ID")
	}
	if got := report(dirID).Run; got["plannedBytes"] != "16395" || got["readBytes"] != "0" {
		t.Fatal(got)
	}
	run()
	if got := report(dirID).Run; got["readBytes"] != "16395" || got["directories"] != "1" || got["readParts"] != "1" || got["logicalBytes"] != "16384" || got["passed"] != "2" {
		t.Fatal(got)
	}
	// An M66 record has file counts but no associated part statistics.
	must(t, c.db.Exec("DELETE FROM archive_check_stats WHERE run=?", dirID))
	if got := report(dirID).Run; got["plannedBytes"] != "" || got["readBytes"] != "" || got["passed"] != "2" || got["state"] != "succeeded" {
		t.Fatal(got)
	}
	if !strings.Contains(a.call(t, "GET", "archive-checks", "", 200), dirID) {
		t.Fatal("missing legacy report")
	}
	key := preview(a, body)
	other.call(t, "POST", base+"apply", key, 403)
	id := a.post(t, base+"apply", key)
	a.call(t, "POST", base+"apply", key, 403)
	other.call(t, "POST", base+"apply", preview(other, body), 403)
	other.call(t, "GET", "archive-checks/"+id, "", 403)
	other.call(t, "POST", "archive-checks/"+id+"/cancel", "{}", 403)
	a.call(t, "POST", "copies/1/verify", "{}", 403)
	checkBusyReplica(t, a, replicaID)
	a.call(t, "POST", "archive-checks/"+id+"/cancel", "{}", 200)
	checkAuditCount(t, c, "boss", id, origin, "canceled", 1)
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
	checkAuditCount(t, c, "boss", "取消副本批量读回 "+id, origin, "recorded", 1)
	checkAuditCount(t, c, "boss", id, origin, "canceled", 1)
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
	if r.Run["state"] != "failed" || r.Run["failed"] != "2" || r.Run["readBytes"] != "0" || r.Items[1].State != "passed" || r.Items[2].Detail == "" {
		t.Fatal(r)
	}
	must(t, os.WriteFile(parts[0], data, 0600))
	// Swapping file results preserves all counts but changes the retry range.
	original, err := json.Marshal(r.Items)
	must(t, err)
	r.Items[0].State, r.Items[1].State = r.Items[1].State, r.Items[0].State
	r.Items[0].Detail, r.Items[1].Detail = r.Items[1].Detail, r.Items[0].Detail
	swapped, err := json.Marshal(r.Items)
	must(t, err)
	must(t, c.db.Exec("UPDATE archive_checks SET items=? WHERE id=?", string(swapped), id))
	a.call(t, "POST", "archive-checks/"+id+"/retry-preview", "{}", 403)
	// The original selection is recoverable for legacy completed checkpoints.
	must(t, c.db.Exec("UPDATE archive_checks SET items=?,receipt='' WHERE id=?", string(original), id))
	a.call(t, "POST", "archive-checks/"+id+"/retry-preview", "{}", 200)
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

func TestArchiveCheckLargeRetry(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	c := f.c
	other := f.login(t, "other", "restorer", "web")
	root, work := t.TempDir(), t.TempDir()
	must(t, os.Chmod(work, 0700))
	c.destinations = map[string]backup.Destination{"safe": {Root: root, Work: work, Isolated: true, Allow: []string{"boss", "other"}}}
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	folder := filepath.Join(f.src, "large")
	must(t, os.Mkdir(folder, 0700))
	for i := 0; i < 205; i++ {
		data := []byte("sample")
		if i == 100 {
			data = nil
		}
		must(t, os.WriteFile(filepath.Join(folder, fmt.Sprintf("%03d", i)), data, 0600))
	}
	origin := a.post(t, "jobs/"+job+"/runs", "{}")
	started, err := c.runOne(t.Context())
	must(t, err)
	// Dispatch can succeed even when the backup itself fails. Preserve the
	// publication and copy states if this fixture never reaches readback.
	rows, err := c.db.Query(`SELECT q.state,q.phase,c.state FROM queue q
 LEFT JOIN copies c ON c.origin=q.id WHERE q.id=?`, origin)
	must(t, err)
	if !started || len(rows) != 1 || rows[0][0] != "succeeded" || rows[0][2] == "" {
		t.Fatalf("readback setup: started=%t, backup state/phase and copy state=%v", started, rows)
	}
	ok, err := c.copyOne(t.Context())
	must(t, err)
	if !ok {
		t.Fatalf("copy not dispatched from state %q", rows[0][2])
	}
	base := "archive-points/1/check-"
	body := `{"Target":"safe","Paths":["large","large/100"],"Recursive":true}`
	preview := func(url, body string) checkPreview {
		var p checkPreview
		must(t, json.Unmarshal([]byte(a.call(t, "POST", url, body, 200)), &p))
		return p
	}
	apply := func(p checkPreview) string {
		return a.post(t, base+"apply", `{"Token":"`+p.Token+`"}`)
	}
	run := func() {
		ok, e := c.checkArchiveOne(t.Context())
		must(t, e)
		if !ok {
			t.Fatal("no check")
		}
	}
	report := func(id string) archiveCheckReport {
		var r archiveCheckReport
		must(t, json.Unmarshal([]byte(a.call(t, "GET", "archive-checks/"+id, "", 200)), &r))
		return r
	}
	plan := preview(base+"preview", body)
	if len(plan.Items) != 205 || plan.BatchSize != 100 || plan.Batches != 3 || plan.Parts != 1 {
		t.Fatal(plan.Batches)
	}
	id := apply(plan)
	retry := "archive-checks/" + id + "/retry-preview"
	a.call(t, "POST", retry, "{}", 403)
	parts, err := filepath.Glob(filepath.Join(target.Root, origin+"-*.bin"))
	must(t, err)
	if len(parts) != 1 {
		t.Fatal(parts)
	}
	must(t, os.Rename(parts[0], parts[0]+".offline"))
	run()
	r := report(id)
	if r.Run["failed"] != "204" || r.Items[100].State != "passed" || r.Items[204].State != "failed" {
		t.Fatal(r.Run)
	}
	other.call(t, "POST", retry, "{}", 403)
	for _, bad := range []string{`{"Paths":["报告"]}`, `{"Filter":"passed"}`, `{"Filter":"pending"}`, `{"Target":"safe"}`} {
		a.call(t, "POST", retry, bad, 403)
	}
	must(t, os.Rename(parts[0]+".offline", parts[0]))
	p := preview(retry, `{"Filter":"failed"}`)
	if p.RetryOf != id || len(p.Items) != 204 || p.Items[100].Path != "large/101" {
		t.Fatal(len(p.Items))
	}
	retried := apply(p)
	if retried != p.ID || retried == id {
		t.Fatal("retry did not use a fresh preview ID")
	}
	run()
	got := report(retried)
	if got.Run["retryOf"] != id || got.Run["passed"] != "204" || got.Run["readParts"] != "1" || report(id).Run["failed"] != "204" {
		t.Fatal(got.Run)
	}
	canceled := apply(preview(base+"preview", body))
	a.call(t, "POST", "archive-checks/"+canceled+"/cancel", "{}", 200)
	pending := preview("archive-checks/"+canceled+"/retry-preview", `{"Filter":"pending"}`)
	if len(pending.Items) != 205 {
		t.Fatal(len(pending.Items))
	}
	// Simulate revocation exactly when the first batch is persisted.
	last := apply(pending)
	must(t, c.db.Exec(`CREATE TRIGGER revoke_check AFTER UPDATE OF passed ON archive_checks WHEN NEW.passed=100 BEGIN UPDATE accounts SET revision='revoked' WHERE name='boss'; END`))
	run()
	rows, e := c.db.Query("SELECT state,passed,failed FROM archive_checks WHERE id=?", last)
	must(t, e)
	if rows[0][0] != "failed" || rows[0][1] != "100" || rows[0][2] != "0" {
		t.Fatal(rows)
	}
}

func TestArchiveCheckRetryDetails(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	c := f.c
	work := t.TempDir()
	must(t, os.Chmod(work, 0700))
	c.destinations = map[string]backup.Destination{"safe": {Root: t.TempDir(), Work: work, Isolated: true, Allow: []string{"boss"}}}
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	must(t, os.WriteFile(filepath.Join(f.src, "other"), []byte("secret file"), 0600))
	a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := c.runOne(t.Context())
	must(t, err)
	ok, err := c.copyOne(t.Context())
	must(t, err)
	if !ok {
		t.Fatal("no copy")
	}
	base := "archive-points/1/check-"
	var plan checkPreview
	must(t, json.Unmarshal([]byte(a.call(t, "POST", base+"preview", `{"Target":"safe","Paths":["报告"]}`, 200)), &plan))
	id := a.post(t, base+"apply", `{"Token":"`+plan.Token+`"}`)
	report := "archive-checks/" + id
	a.call(t, "POST", report+"/cancel", "{}", 200)
	retry := report + "/retry-preview"
	saved, err := c.db.Query("SELECT items FROM archive_checks WHERE id=?", id)
	must(t, err)
	change := func(items string) {
		t.Helper()
		must(t, c.db.Exec("UPDATE archive_checks SET items=? WHERE id=?", items, id))
	}
	raw := saved[0][0]
	change(strings.Replace(raw, "报告", "other", 1))
	a.call(t, "POST", retry, "{}", 403)
	change(raw)
	var pending checkPreview
	must(t, json.Unmarshal([]byte(a.call(t, "POST", retry, "{}", 200)), &pending))
	if len(pending.Items) != 1 || pending.Items[0].Path != "报告" {
		t.Fatal("wrong selection")
	}
	change(strings.Replace(raw, "pending", "failed", 1))
	a.call(t, "POST", retry, `{"Filter":"failed"}`, 403)
	a.call(t, "POST", base+"apply", `{"Token":"`+pending.Token+`"}`, 403)
	change(raw)
	must(t, c.db.Exec("UPDATE archive_checks SET total=2 WHERE id=?", id))
	a.call(t, "POST", retry, "{}", 403)
	must(t, c.db.Exec("UPDATE archive_checks SET total=1 WHERE id=?", id))
	if data := a.call(t, "GET", report, "", 200); strings.Contains(data, "binding") || strings.Contains(data, "receipt") {
		t.Fatal("internal fields exposed")
	}

	// A later whole-copy verification updates checked, not the approved selection.
	old, err := c.db.Query("SELECT checked FROM copies WHERE id=1")
	must(t, err)
	for stamp(now()) == old[0][0] {
		time.Sleep(20 * time.Millisecond)
	}
	a.call(t, "POST", "copies/1/verify", "{}", 200)
	ok, err = c.copyOne(t.Context())
	must(t, err)
	updated, err := c.db.Query("SELECT checked FROM copies WHERE id=1")
	must(t, err)
	if !ok || updated[0][0] == old[0][0] {
		t.Fatal("verification did not advance")
	}
	a.call(t, "POST", retry, "{}", 200)

	// Reopen a legacy database twice. Its original queue binding can verify
	// the selection, but an upgrade must not bless a changed path.
	must(t, c.db.Exec("UPDATE copies SET checked=? WHERE id=1", old[0][0]))
	must(t, c.db.Exec("ALTER TABLE archive_checks DROP COLUMN receipt"))
	change(strings.Replace(raw, "报告", "other", 1))
	for range 2 {
		db, e := openDB(f.state)
		must(t, e)
		db.Close()
		a.call(t, "POST", retry, "{}", 403)
	}
	change(raw)
	a.call(t, "POST", retry, "{}", 200)
}
