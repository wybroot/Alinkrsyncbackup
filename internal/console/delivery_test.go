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

func TestWebRestoreAuthorizationAndRollback(t *testing.T) {
	f := setup(t)
	owner := f.login(t, "boss", "admin", "")
	job := owner.job(t)
	version := owner.post(t, "jobs/"+job+"/runs", "{}")
	_, err := f.c.runOne(t.Context())
	must(t, err)
	ops := f.login(t, "writer", "restorer", "web")
	work := t.TempDir()
	must(t, os.Chmod(work, 0700))
	d := backup.Destination{Root: f.src, Original: "web", Work: work, Allow: []string{"boss", "writer"}, Replace: []string{"writer"}}
	raw, _ := json.Marshal(map[string]backup.Destination{"original": d})
	path := filepath.Join(t.TempDir(), "destinations.json")
	must(t, os.WriteFile(path, raw, 0600))
	must(t, f.c.ConfigureDestinations(path))
	input := `{"Version":"` + version + `","Path":"报告"}`
	if !strings.Contains(ops.call(t, "POST", "restores/browse", input, 200), "报告") {
		t.Fatal("missing entry")
	}
	checkGrace := func(want string) {
		t.Helper()
		rows, err := f.c.db.Query("SELECT expires FROM protection WHERE id=?", version)
		must(t, err)
		if len(rows) != 1 || rows[0][0] != want {
			t.Fatal(rows)
		}
	}
	must(t, f.c.db.Exec("UPDATE protection SET expires=1 WHERE id=?", version))
	if got := ops.call(t, "POST", "restores/download", input, 200); got != "secret file" {
		t.Fatal(got)
	}
	checkGrace("0")
	must(t, f.c.db.Exec("UPDATE protection SET expires=1 WHERE id=?", version))
	file := filepath.Join(f.src, "报告")
	must(t, os.WriteFile(file, []byte("live"), 0600))
	body := `{"Version":"` + version + `","Target":"original","Policy":"replace"}`
	owner.call(t, "POST", "restores/preview", body, 403)
	checkGrace("1")
	id := func() string {
		var view struct {
			ID     string
			Report backup.DeliveryReport
		}
		must(t, json.Unmarshal([]byte(ops.call(t, "POST", "restores/preview", body, 200)), &view))
		if view.Report.Conflicts != 1 || view.Report.State != "preview" {
			t.Fatal(view)
		}
		return view.ID
	}()
	checkGrace("0")
	view, err := backup.Plan(f.c.db, job, backup.Policy{Zone: "UTC"}, time.Now())
	must(t, err)
	if len(view.Versions) != 1 || !strings.Contains(view.Versions[0].Reason, "恢复预览有效期内") {
		t.Fatal(view)
	}
	confirm := `{"ID":"` + id + `","Confirm":"original"}`
	must(t, f.c.db.Exec("UPDATE deliveries SET request=json_set(request,'$.Expires',unixepoch()) WHERE id=?", id))
	owner.call(t, "POST", "restores/apply", confirm, 403)
	must(t, f.c.db.Exec("CREATE TRIGGER stop_expiry BEFORE INSERT ON activity WHEN NEW.action='恢复 apply 预览已过期' BEGIN SELECT RAISE(ABORT,'stop'); END"))
	ops.call(t, "POST", "restores/apply", confirm, 500)
	must(t, f.c.db.Exec("DROP TRIGGER stop_expiry"))
	expiredReply := ops.call(t, "POST", "restores/apply", confirm, 403)
	if !strings.Contains(expiredReply, "预览已过期") {
		t.Fatal(expiredReply)
	}
	ops.call(t, "POST", "restores/apply", confirm, 403)
	expiredRows, err := f.c.db.Query("SELECT actor,action,outcome FROM activity WHERE target=? AND outcome='failed'", id+" "+version)
	must(t, err)
	if len(expiredRows) != 1 || expiredRows[0][0] != "writer" || expiredRows[0][1] != "恢复 apply 预览已过期" {
		t.Fatal(expiredRows)
	}
	expiredRows, err = f.c.db.Query("SELECT state,phase,result,json_extract(request,'$.Operation') FROM deliveries WHERE id=?", id)
	must(t, err)
	if len(expiredRows) != 1 || expiredRows[0][0] != "failed" || !strings.Contains(expiredRows[0][1], "预览已过期") || expiredRows[0][2] != "" || expiredRows[0][3] != "preview" {
		t.Fatal(expiredRows)
	}
	if _, err := os.Stat(filepath.Join(work, id)); !os.IsNotExist(err) {
		t.Fatal("expired preview reached the receiver", err)
	}
	must(t, f.c.db.Exec("UPDATE deliveries SET request=json_set(request,'$.Expires',unixepoch()+600) WHERE id=?", id))
	must(t, f.c.db.Exec("UPDATE deliveries SET state='interrupted' WHERE id=?", id))
	ops.call(t, "POST", "restores/rollback", confirm, 403)
	must(t, f.c.db.Exec("UPDATE deliveries SET state='preview' WHERE id=?", id))
	owner.call(t, "POST", "restores/apply", confirm, 403)
	ops.call(t, "POST", "restores/apply", `{"ID":"`+id+`"}`, 403)
	ops.call(t, "POST", "restores/apply", confirm, 200)
	ops.call(t, "POST", "restores/apply", confirm, 403)
	check := func(want string) {
		data, err := os.ReadFile(file)
		must(t, err)
		if string(data) != want {
			t.Fatal(string(data))
		}
	}
	check("secret file")
	history := "dashboard"
	checkRollback := func(t *testing.T, want string) {
		t.Helper()
		var dashboard struct{ Deliveries []record }
		must(t, json.Unmarshal([]byte(ops.call(t, "GET", history, "", 200)), &dashboard))
		if want == "" {
			if len(dashboard.Deliveries) != 0 {
				t.Error("history still visible without access")
			}
			return
		}
		if len(dashboard.Deliveries) != 1 || dashboard.Deliveries[0]["id"] != id {
			t.Fatal("lost restore history")
		}
		row := dashboard.Deliveries[0]
		if row["canRollback"] != want || row["config"] != "" || row["request"] != "" || row["before"] != "" {
			t.Errorf("rollback eligibility for %s: got %q, want %q", row["state"], row["canRollback"], want)
		}
	}
	checkRollback(t, "true")
	for _, tc := range []string{"missing", "replace revoked", "changed", "access revoked"} {
		t.Run(tc, func(t *testing.T) {
			updated := d
			want := "false"
			switch tc {
			case "replace revoked":
				updated.Replace = nil
			case "changed":
				updated.Work = t.TempDir()
			case "access revoked":
				updated.Allow = []string{"boss"}
				want = ""
			}
			if tc == "missing" {
				delete(f.c.destinations, "original")
			} else {
				f.c.destinations["original"] = updated
			}
			defer func() { f.c.destinations["original"] = d }()
			checkRollback(t, want)
			ops.call(t, "POST", "restores/rollback", confirm, 403)
			check("secret file")
		})
	}
	// A read-only recovery node has a catalog but no local signing key.
	signing := filepath.Join(f.state, "signing.key")
	must(t, os.Rename(signing, signing+".offline"))
	checkRollback(t, "false")
	must(t, os.Rename(signing+".offline", signing))
	checkRollback(t, "true")
	must(t, os.Rename(file, file+".saved"))
	must(t, os.WriteFile(file, []byte("newer"), 0600))
	ops.call(t, "POST", "restores/rollback", confirm, 409)
	checkRollback(t, "true")
	check("newer")
	must(t, os.Rename(file+".saved", file))
	// A valid rollback must remain reachable beyond the latest 100 previews.
	page := func(path string) ([]record, string) {
		t.Helper()
		var response struct {
			Deliveries   []record
			NextDelivery string
		}
		must(t, json.Unmarshal([]byte(ops.call(t, "GET", path, "", 200)), &response))
		for _, row := range response.Deliveries {
			for _, field := range []string{"cursor", "config", "before", "request"} {
				if _, ok := row[field]; ok {
					t.Fatal("private delivery field", field)
				}
			}
		}
		return response.Deliveries, response.NextDelivery
	}
	must(t, f.c.db.Exec(`WITH RECURSIVE i(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM i WHERE n<99)
 INSERT INTO deliveries(id,origin,actor,host,target,config,request,state)
 SELECT 'preview-'||n,?,'writer','web','original','','{"Operation":"preview"}','preview' FROM i`, version))
	first, next := page("dashboard")
	if len(first) != 100 || first[99]["id"] != id || next != "" {
		t.Fatal("incorrect page boundary", len(first), next)
	}
	must(t, f.c.db.Exec(`INSERT INTO deliveries(id,origin,actor,host,target,config,request,state) VALUES
 ('preview-100',?,'writer','web','original','','{}','preview'),
 ('other-user',?,'boss','web','original','','{}','preview'),
 ('other-scope','other','writer','db','original','','{}','preview'),
 ('other-role',?,'writer','web','original','','{"Role":"admin"}','preview')`, version, version, version))
	first, next = page("dashboard")
	if len(first) != 100 || first[0]["id"] != "preview-100" || first[99]["id"] != "preview-1" || next == "" {
		t.Fatal("older rollback unreachable", len(first), next)
	}
	history = "dashboard?deliveryBefore=" + next
	must(t, f.c.db.Exec(`INSERT INTO deliveries(id,origin,actor,host,target,config,request,state)
 VALUES('newest',?,'writer','web','original','','{}','preview')`, version))
	if older, next := page(history); len(older) != 1 || older[0]["id"] != id || next != "" {
		t.Fatal("insert shifted the second page", len(older), next)
	}
	for _, invalid := range []string{"-1", "0", "01", "9223372036854775808", "bad"} {
		ops.call(t, "GET", "dashboard?deliveryBefore="+invalid, "", 400)
	}
	revoked := d
	revoked.Allow = nil
	f.c.destinations["original"] = revoked
	checkRollback(t, "")
	f.c.destinations["original"] = d
	checkRollback(t, "true")
	var reverted struct{ Report backup.DeliveryReport }
	must(t, json.Unmarshal([]byte(ops.call(t, "POST", "restores/rollback", confirm, 200)), &reverted))
	if reverted.Report.Written != 1 || reverted.Report.State != "reverted" {
		t.Fatal(reverted)
	}
	rows, err := f.c.db.Query("SELECT outcome FROM activity WHERE action LIKE '恢复 rollback %' AND target=? ORDER BY seq", id+" "+version)
	must(t, err)
	if len(rows) != 4 || rows[0][0] != "recorded" || rows[1][0] != "failed" || rows[2][0] != "recorded" || rows[3][0] != "succeeded" {
		t.Fatal(rows)
	}
	check("live")
	checkRollback(t, "false")
	got := ops.call(t, "GET", history, "", 200)
	if !strings.Contains(got, `"operation":"rollback"`) || !strings.Contains(got, "reverted") || !strings.Contains(got, "rollback reverted") {
		t.Fatal(got)
	}
	other := f.login(t, "viewer", "restorer", "db")
	other.call(t, "POST", "restores/download", input, 403)
	other.call(t, "POST", "restores/browse", input, 403)
}

func TestInterruptedDeliveryAudit(t *testing.T) {
	f := setup(t)
	states := map[string]string{
		"running": "apply", "reverting": "rollback", "previewing": "preview", "downloading": "download",
		"preview": "", "succeeded": "", "interrupted": "",
	}
	for state := range states {
		must(t, f.c.db.Exec("INSERT INTO deliveries(id,origin,actor,host,target,config,request,state) VALUES(?,?,'writer','web','original','','{}',?)", state, "version-"+state, state))
	}
	// Fail after the audit inserts. Neither the events nor any state changes
	// may survive a failed startup transaction.
	must(t, f.c.db.Exec(`CREATE TRIGGER stop_delivery_recovery BEFORE UPDATE OF state ON deliveries
		WHEN NEW.state='interrupted' BEGIN SELECT RAISE(ABORT,'interrupted recovery'); END`))
	if c, err := Open(t.Context(), f.state, f.path, f.c.store); err == nil {
		c.Close()
		t.Fatal("expected startup rollback")
	}
	must(t, f.c.db.Exec("DROP TRIGGER stop_delivery_recovery"))
	rows, err := f.c.db.Query(`SELECT count(*),(SELECT count(*) FROM activity WHERE actor='writer')
		FROM deliveries WHERE state<>id`)
	must(t, err)
	if len(rows) != 1 || rows[0][0] != "0" || rows[0][1] != "0" {
		t.Fatal("partial recovery persisted", rows)
	}
	reopen := func() {
		t.Helper()
		f.c.Close()
		c, err := Open(t.Context(), f.state, f.path, f.c.store)
		must(t, err)
		f.c = c
		f.handler = c.Handler()
	}
	reopen()
	reopen()
	for state, op := range states {
		rows, err := f.c.db.Query("SELECT state FROM deliveries WHERE id=?", state)
		must(t, err)
		want := "interrupted"
		if state == "succeeded" {
			want = state
		}
		if len(rows) != 1 || rows[0][0] != want {
			t.Fatalf("%s after restart: %v", state, rows)
		}
		events, err := f.c.db.Query("SELECT actor,action,outcome FROM activity WHERE target=?", state+" version-"+state)
		must(t, err)
		if op == "" {
			if len(events) != 0 {
				t.Fatalf("unexpected event for %s: %v", state, events)
			}
			continue
		}
		if len(events) != 1 || events[0][0] != "writer" || events[0][1] != "恢复 "+op+" interrupted" || events[0][2] != "failed" {
			t.Fatalf("missing or duplicate event for %s: %v", state, events)
		}
	}
}

// Simulate the controller losing its final commit after the receiver has
// exchanged files. Only receiver state tells us whether a retry must write.
func TestRestoreRestartAfterExchange(t *testing.T) {
	testLostDeliveryResult(t, true)
}

func TestDeliveryResultFailureWithoutRestart(t *testing.T) {
	testLostDeliveryResult(t, false)
}

func testLostDeliveryResult(t *testing.T, restart bool) {
	t.Helper()
	f := setup(t)
	a := f.login(t, "writer", "admin", "")
	job := a.job(t)
	version := a.post(t, "jobs/"+job+"/runs", "{}")
	ran, err := f.c.runOne(t.Context())
	must(t, err)
	if !ran {
		t.Fatal("missing source backup")
	}
	work := t.TempDir()
	must(t, os.Chmod(work, 0700))
	dest := backup.Destination{Root: f.src, Original: "web", Work: work, Allow: []string{"writer"}, Replace: []string{"writer"}}
	cfg := filepath.Join(t.TempDir(), "destinations.json")
	raw, err := json.Marshal(map[string]backup.Destination{"original": dest})
	must(t, err)
	must(t, os.WriteFile(cfg, raw, 0600))
	must(t, f.c.ConfigureDestinations(cfg))
	file := filepath.Join(f.src, "报告")
	must(t, os.WriteFile(file, []byte("business"), 0600))
	initial, err := os.Stat(file)
	must(t, err)
	var preview struct{ ID string }
	must(t, json.Unmarshal([]byte(a.call(t, "POST", "restores/preview", `{"Version":"`+version+`","Target":"original","Policy":"replace"}`, 200)), &preview))
	id := preview.ID
	confirm := `{"ID":"` + id + `","Confirm":"original"}`
	loseCommit := func(op, want string) {
		t.Helper()
		must(t, f.c.db.Exec(`CREATE TRIGGER reject_delivery_result BEFORE INSERT ON activity
			WHEN NEW.action IN ('恢复 apply succeeded','恢复 rollback reverted')
			BEGIN SELECT RAISE(ABORT,'lost result'); END`))
		if restart {
			// Even the short transaction recording the interruption fails.
			must(t, f.c.db.Exec(`CREATE TRIGGER reject_interruption BEFORE INSERT ON activity
				WHEN NEW.action LIKE '恢复 % interrupted'
				BEGIN SELECT RAISE(ABORT,'lost interruption'); END`))
		}
		reply := a.call(t, "POST", "restores/"+op, confirm, 500)
		must(t, f.c.db.Exec("DROP TRIGGER reject_delivery_result"))
		if !strings.Contains(reply, "核对恢复目标") || strings.Contains(reply, "lost result") {
			t.Errorf("missing operator guidance: %s", reply)
		}
		data, err := os.ReadFile(file)
		must(t, err)
		if string(data) != want {
			t.Fatalf("%s: receiver has %q", op, data)
		}
		if restart {
			must(t, f.c.db.Exec("DROP TRIGGER reject_interruption"))
			rows, err := f.c.db.Query("SELECT state FROM deliveries WHERE id=?", id)
			must(t, err)
			if len(rows) != 1 || rows[0][0] != map[string]string{"apply": "running", "rollback": "reverting"}[op] {
				t.Fatal("partial interruption persisted", rows)
			}
			f.c.Close()
			c, err := Open(t.Context(), f.state, f.path, f.c.store)
			must(t, err)
			f.c = c
			f.handler = c.Handler()
			must(t, c.ConfigureDestinations(cfg))
			a.call(t, "POST", "sessions", `{"Name":"writer","Password":"test-password"}`, 200)
		}
		a.call(t, "POST", "restores/apply", confirm, 403)
		var dashboard struct{ Deliveries, Audit []record }
		must(t, json.Unmarshal([]byte(a.call(t, "GET", "dashboard?audit=1&target="+id+"&outcome=failed", "", 200)), &dashboard))
		if len(dashboard.Deliveries) != 1 || dashboard.Deliveries[0]["state"] != "interrupted" || dashboard.Deliveries[0]["operation"] != op ||
			dashboard.Deliveries[0]["canRollback"] != "true" || !strings.Contains(dashboard.Deliveries[0]["phase"], "核对恢复目标") ||
			len(dashboard.Audit) == 0 || dashboard.Audit[0]["action"] != "恢复 "+op+" interrupted" {
			t.Fatalf("lost %s result: %+v", op, dashboard)
		}
		rows, err := f.c.db.Query("SELECT count(*) FROM activity WHERE action=? AND target=?", "恢复 "+op+" interrupted", id+" "+version)
		must(t, err)
		if rows[0][0] != "1" {
			t.Errorf("%s interruption count %v", op, rows)
		}
	}
	loseCommit("apply", "secret file")
	extra := filepath.Join(f.src, "new")
	must(t, os.WriteFile(extra, []byte("keep"), 0600))
	loseCommit("rollback", "business")
	var result struct{ Report backup.DeliveryReport }
	must(t, json.Unmarshal([]byte(a.call(t, "POST", "restores/rollback", confirm, 200)), &result))
	if result.Report.State != "reverted" || result.Report.Written != 0 || result.Report.Unchanged != 1 {
		t.Fatal(result.Report)
	}
	current, err := os.Stat(file)
	must(t, err)
	data, err := os.ReadFile(extra)
	must(t, err)
	if !os.SameFile(initial, current) || string(data) != "keep" {
		t.Fatal("business files changed on retry")
	}
}

func TestPrimaryDeliveryIndexDrift(t *testing.T) {
	f := setup(t)
	a := f.login(t, "owner", "admin", "")
	job := a.job(t)
	work, root := t.TempDir(), t.TempDir()
	must(t, os.Chmod(work, 0700))
	f.c.destinations = map[string]backup.Destination{"sandbox": {Root: root, Work: work, Isolated: true, Allow: []string{"owner"}}}
	save := func() string {
		a.key = token()
		id := a.post(t, "jobs/"+job+"/runs", "{}")
		_, err := f.c.runOne(t.Context())
		must(t, err)
		return id
	}
	old := save()
	must(t, os.WriteFile(filepath.Join(f.src, "报告"), []byte("new content"), 0600))
	current := save()
	must(t, os.Rename(f.src, f.src+".offline"))
	t.Logf("job=%s old=%s current=%s", job, old, current)
	file := `{"Version":"` + old + `","Path":"报告"}`
	view := `{"Version":"` + old + `","Target":"sandbox"}`
	compare := `{"Version":"` + current + `","Compare":"` + old + `"}`
	a.call(t, "POST", "restores/explore", compare, 200)
	preview := func() string {
		t.Helper()
		var result struct{ ID string }
		must(t, json.Unmarshal([]byte(a.call(t, "POST", "restores/preview", view, 200)), &result))
		if result.ID == "" {
			t.Fatal("missing preview ID")
		}
		return result.ID
	}
	id := preview()
	rows, err := f.c.db.Query("SELECT data_time FROM protection WHERE id=?", old)
	must(t, err)
	at, err := time.Parse(time.RFC3339Nano, rows[0][0])
	must(t, err)
	setTime := func(value time.Time) {
		must(t, f.c.db.Exec("UPDATE protection SET data_time=? WHERE id=?", value.Format(time.RFC3339Nano), old))
	}
	setTime(at.Add(time.Nanosecond))
	for _, tc := range []struct{ op, body string }{
		{"browse", file},
		{"explore", compare},
		{"download", file},
		{"preview", view},
		{"apply", `{"ID":"` + id + `"}`},
	} {
		t.Run(tc.op, func(t *testing.T) {
			a.call(t, "POST", "restores/"+tc.op, tc.body, 409)
		})
	}
	if items, err := os.ReadDir(root); err != nil || len(items) != 0 {
		t.Fatal("an inconsistent version reached the destination", err)
	}
	failures, err := f.c.db.Query(`SELECT a.action FROM deliveries d JOIN activity a
 ON a.target=d.id||' '||d.origin AND a.actor=d.actor
 WHERE d.origin=? AND d.actor='owner' AND d.state='failed' AND a.outcome='failed'
 ORDER BY a.seq`, old)
	must(t, err)
	if len(failures) != 3 || failures[0][0] != "恢复 download failed" ||
		failures[1][0] != "恢复 preview failed" || failures[2][0] != "恢复 apply failed" {
		t.Fatal("missing delivery failure audit", failures)
	}
	if got := a.call(t, "POST", "restores/download", `{"Version":"`+current+`","Path":"报告"}`, 200); got != "new content" {
		t.Fatal("unrelated version unavailable")
	}
	setTime(at.In(time.FixedZone("UTC+8", 8*3600)))
	a.call(t, "POST", "restores/apply", `{"ID":"`+id+`"}`, 403)
	a.call(t, "POST", "restores/explore", compare, 200)
	id = preview()
	a.call(t, "POST", "restores/apply", `{"ID":"`+id+`"}`, 200)
	data, err := os.ReadFile(filepath.Join(root, id, "报告"))
	must(t, err)
	if string(data) != "secret file" {
		t.Fatal("wrong version after restoring the original data time")
	}
}

func TestDeliveryWithoutReplacement(t *testing.T) {
	f := setup(t)
	admin := f.login(t, "boss", "admin", "")
	job := admin.job(t)
	must(t, os.Symlink("报告", filepath.Join(f.src, "link")))
	version := admin.post(t, "jobs/"+job+"/runs", "{}")
	_, err := f.c.runOne(t.Context())
	must(t, err)
	dest := backup.Destination{Root: t.TempDir(), Work: t.TempDir(), Allow: []string{"boss"}, Replace: []string{"boss"}}
	must(t, os.Chmod(dest.Work, 0700))
	f.c.destinations = map[string]backup.Destination{"new": dest}
	must(t, os.WriteFile(filepath.Join(dest.Root, "link"), []byte("other"), 0600))
	var result struct {
		ID     string
		Report backup.DeliveryReport
	}
	body := `{"Target":"new","Version":"` + version + `","Policy":"replace"}`
	must(t, json.Unmarshal([]byte(admin.call(t, "POST", "restores/preview", body, 200)), &result))
	confirm := `{"ID":"` + result.ID + `","Confirm":"new"}`
	must(t, json.Unmarshal([]byte(admin.call(t, "POST", "restores/apply", confirm, 200)), &result))
	if result.Report.State != "partial" || result.Report.Conflicts != 1 || result.Report.Written != 1 {
		t.Fatal(result.Report)
	}
	var view struct{ Deliveries []record }
	must(t, json.Unmarshal([]byte(admin.call(t, "GET", "dashboard", "", 200)), &view))
	if len(view.Deliveries) != 1 || view.Deliveries[0]["canRollback"] != "false" {
		t.Error("offered rollback without a replaced file")
	}
	admin.call(t, "POST", "restores/rollback", confirm, 403)
	rows, err := f.c.db.Query("SELECT state FROM deliveries WHERE id=?", result.ID)
	must(t, err)
	if len(rows) != 1 || rows[0][0] != "partial" {
		t.Fatal(rows)
	}
}

func TestDeliveryRollbackEvidence(t *testing.T) {
	for _, tc := range []struct {
		op, state, result string
		eligible          bool
	}{
		{"apply", "succeeded", `{"Conflicts":0}`, false},
		{"apply", "partial", `{"Conflicts":1,"Replacements":0}`, false},
		{"apply", "succeeded", `{"Conflicts":1}`, true},
		{"apply", "succeeded", `{"Conflicts":1,"Replacements":1}`, true},
		{"apply", "interrupted", "", true},
		{"apply", "failed", `{"Conflicts":0}`, true},
		{"rollback", "failed", `{"Conflicts":0}`, true},
		{"preview", "interrupted", "", false},
		{"rollback", "reverted", `{"Conflicts":1}`, false},
	} {
		if rollbackCandidate(tc.op, "replace", tc.state, "signed", tc.result) != tc.eligible {
			t.Error(tc)
		}
	}
}

func TestDeliveryReadResultFailure(t *testing.T) {
	f := setup(t)
	a := f.login(t, "owner", "admin", "")
	job := a.job(t)
	version := a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := f.c.runOne(t.Context())
	must(t, err)
	work := t.TempDir()
	must(t, os.Chmod(work, 0700))
	f.c.destinations = map[string]backup.Destination{"safe": {Root: t.TempDir(), Work: work, Isolated: true, Allow: []string{"owner"}}}
	// Neither unrelated running work nor a completed result may be invalidated.
	for _, state := range []string{"running", "succeeded"} {
		must(t, f.c.db.Exec("INSERT INTO deliveries(id,origin,actor,host,target,config,request,state) VALUES(?,?,'owner','web','safe','','{}',?)", state, version, state))
	}
	must(t, f.c.db.Exec(`CREATE TRIGGER reject_read_result BEFORE INSERT ON activity
		WHEN NEW.action IN ('恢复 preview preview','恢复 download succeeded')
		BEGIN SELECT RAISE(ABORT,'read result failure'); END`))
	body := `{"Version":"` + version + `","Target":"safe","Policy":"skip"}`
	if reply := a.call(t, "POST", "restores/preview", body, 500); !strings.Contains(reply, "重新预览") {
		t.Fatal(reply)
	}
	if got := a.call(t, "POST", "restores/download", `{"Version":"`+version+`","Path":"报告"}`, 200); got != "secret file" {
		t.Fatal("download body changed by the result error")
	}
	for op, phase := range map[string]string{"download": "核对下载文件", "preview": "重新预览"} {
		rows, err := f.c.db.Query("SELECT id,state,phase FROM deliveries WHERE json_extract(request,'$.Operation')=?", op)
		must(t, err)
		if len(rows) != 1 || rows[0][1] != "interrupted" || !strings.Contains(rows[0][2], phase) {
			t.Fatal(op, rows)
		}
		id := rows[0][0]
		_, err = f.c.interruptDelivery(backup.Delivery{ID: id, Version: version, Operation: op}, "owner")
		must(t, err)
		events, err := f.c.db.Query("SELECT action FROM activity WHERE target=? AND outcome='failed'", id+" "+version)
		must(t, err)
		if len(events) != 1 || events[0][0] != "恢复 "+op+" interrupted" {
			t.Fatal(events)
		}
	}
	_, err = f.c.interruptDelivery(backup.Delivery{ID: "succeeded", Version: version, Operation: "apply"}, "owner")
	must(t, err)
	rows, err := f.c.db.Query("SELECT count(*) FROM deliveries WHERE state=id")
	must(t, err)
	if rows[0][0] != "2" {
		t.Fatal("other operations changed", rows)
	}
}
