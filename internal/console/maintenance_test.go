package console

import (
	"alinkbackup/internal/backup"
	"alinkbackup/internal/catalog"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRetentionPermissionAndRefresh(t *testing.T) {
	f := setup(t)
	a := f.login(t, "boss", "admin", "")
	op := f.login(t, "ops", "operator", "web")
	job := a.job(t)
	first := a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := f.c.runOne(t.Context())
	must(t, err)
	a.key = token()
	a.post(t, "jobs/"+job+"/runs", "{}")
	_, err = f.c.runOne(t.Context())
	must(t, err)
	path := "jobs/" + job + "/retention"
	preview := func() string {
		var p backup.Preview
		must(t, json.Unmarshal([]byte(op.call(t, "POST", path, `{"Policy":{"Recent":1,"Enabled":true}}`, 200)), &p))
		data, err := json.Marshal(map[string]any{"Policy": p.Policy, "Token": p.Token})
		must(t, err)
		return string(data)
	}
	proposed := preview()
	op.call(t, "POST", path, proposed, 403)
	op.post(t, "versions/"+first+"/lock", "{}")
	a.call(t, "POST", path, proposed, 409)
	op.call(t, "POST", "versions/"+first+"/unlock", "{}", 403)
	a.call(t, "POST", "versions/"+first+"/unlock", "{}", 403)
	guardAction(t, a, first, "unlock", 0, 200)
	a.call(t, "POST", path, preview(), 200)
	rows, err := f.c.db.Query("SELECT expires FROM protection WHERE id=?", first)
	must(t, err)
	if rows[0][0] == "0" {
		t.Fatal("not scheduled")
	}
	op.post(t, "versions/"+first+"/lock", "{}")
	rows, err = f.c.db.Query("SELECT expires FROM protection WHERE id=?", first)
	must(t, err)
	if rows[0][0] != "0" {
		t.Fatal("grace period not withdrawn")
	}
	op.post(t, "versions/"+first+"/verify", "{}")
	must(t, os.WriteFile(filepath.Join(f.c.store.Pool, "snapshots", first, "tree", "报告"), []byte("changed"), 0600))
	must(t, f.c.maintenance(t.Context(), time.Now()))
	must(t, f.c.maintenance(t.Context(), time.Now()))
	view := a.call(t, "GET", "dashboard", "", 200)
	if strings.Count(view, `"status":"suspect"`) != 2 || strings.Contains(view, `"requested":"1"`) {
		t.Fatal("failed readback not reported")
	}
}

func TestDailyRestoreSuspendsWebOperations(t *testing.T) {
	f := setup(t)
	a := f.login(t, "boss", "admin", "")
	job := a.job(t)
	a.call(t, "PUT", "jobs/"+job, planBody, 200)
	a.post(t, "jobs/"+job+"/runs", "{}")
	// Include both phases of an old cleanup in the encrypted control backup.
	must(t, f.c.db.Exec("INSERT INTO replicas(id,job,target,pool,config) VALUES('rep',?,'vault','pool','config')", job))
	for _, state := range []string{"waiting", "deleting"} {
		copyState := "succeeded"
		if state == "deleting" {
			copyState = "retiring"
		}
		must(t, f.c.db.Exec("INSERT INTO copies(replica,origin,data_time,digest,bytes,state,checked) VALUES('rep',?,'2026-01-01T00:00:00Z','sample',100,?,unixepoch())", state, copyState))
		must(t, f.c.db.Exec("INSERT INTO replica_cleanup(copy,ticket,state,due,manifest) SELECT id,origin,origin,unixepoch()-1,'old' FROM copies WHERE origin=?", state))
	}
	for _, q := range []string{
		`INSERT INTO drill_plans SELECT id,30,10,100,1 FROM plans`,
		`INSERT INTO replica_drill_plans VALUES('rep',30,10,100,1)`,
		`INSERT INTO drills(id,job,actor,created,samples,mib,state,phase) SELECT 'primary',id,'boss',1,10,100,'running','' FROM plans`,
		`INSERT INTO replica_drills(id,replica,actor,created,samples,mib,state,phase) VALUES('replica','rep','boss',1,10,100,'queued','')`,
		`INSERT INTO inspections(id,job,origin,replica,target,digest,bytes,reason,started) SELECT 'pending',id,'old','','','digest',1,'test',1 FROM plans`,
		`INSERT INTO account_grants VALUES('boss','restorer','web')`,
		`INSERT INTO diagnostic_policy VALUES(1,'old','{"LocalMinutes":35,"ConnectionMinutes":20,"Failures":2,"KeepDays":7}',1)`,
		`INSERT INTO diagnostic_groups VALUES('week','old','工作日',30,1,0,0)`,
		`INSERT INTO diagnostic_members VALUES('host-web','week')`,
		`INSERT INTO archive_checks(id,copy,actor,revision,destination,binding,created,state,phase,items,total) SELECT 'pending',id,'boss','old','dest','binding',1,'queued','','[]',1 FROM copies WHERE origin='waiting'`,
		`INSERT INTO replica_restores(id,copy,actor,revision,destination,binding,created,state,phase) SELECT 'restore',id,'boss','old','dest','binding',1,'queued','' FROM copies WHERE origin='waiting'`,
		`INSERT INTO replica_restores(id,copy,actor,revision,destination,binding,created,state,phase) SELECT 'published',id,'boss','old','dest','binding',1,'succeeded','' FROM copies WHERE origin='waiting'`,
		`INSERT INTO restore_reviews(id,run,revision,state,created,phase) VALUES('finished','published','old','partial',1,''),('review','published','old','canceling',2,'')`,
		`INSERT INTO restore_review_issues VALUES('finished',1,'known','[]',1),('review',1,'unconfirmed','[]',1)`,
		`INSERT INTO copy_attempts(copy,attempt,kind,started,rate,hours,state,phase) SELECT id,1,'copy',1,0,1,'running','test' FROM copies WHERE origin='waiting'`,
		`INSERT INTO outbox(id,route,event,fingerprint,created,state) VALUES('test','hook','test','fp',1,'sending')`,
		`INSERT INTO outbox(id,route,event,fingerprint,created,state) VALUES('paused','hook','raised','fp',1,'paused')`,
		`INSERT INTO notice_attempts(notice,attempt,started,state) VALUES('test',1,1,'sending')`,
		`INSERT INTO deliveries(id,origin,actor,host,target,config,request,state) VALUES('preview','old','boss','web','safe','','{}','preview')`,
	} {
		must(t, f.c.db.Exec(q))
	}
	dir := t.TempDir()
	key := filepath.Join(t.TempDir(), "key")
	seed := make([]byte, 32)
	rand.Read(seed)
	must(t, os.WriteFile(key, seed, 0600))
	must(t, f.c.ConfigureControl(dir, key, f.path))
	at := time.Now()
	must(t, f.c.daily(at))
	must(t, f.c.daily(at))
	files, err := os.ReadDir(dir)
	must(t, err)
	if len(files) != 1 {
		t.Fatal(files)
	}
	archive := filepath.Join(dir, files[0].Name())
	_, err = f.c.runOne(t.Context())
	must(t, err)
	f.c.store.Close()
	dest := filepath.Join(t.TempDir(), "new")
	preview, err := backup.RecoverNode(t.Context(), dest, "", archive, key, "", true)
	must(t, err)
	want := backup.RecoveryImpact{DrillSchedules: 2, DrillRuns: 2, Inspections: 1, BackupSchedules: 1, BackupRuns: 1, ReplicaSchedules: 1, ReplicaCleanups: 2, ArchiveChecks: 1, ReplicaRestores: 1, RestoreReviews: 1, Deliveries: 1, Notices: 2, ConnectionSchedules: 2, Accounts: 1, AdditionalGrants: 1}
	if preview.Impact != want {
		t.Fatalf("preview %+v want %+v", preview.Impact, want)
	}
	if _, e := os.Stat(dest); !os.IsNotExist(e) {
		t.Fatal("preview installed node")
	}
	original, err := f.c.db.Query("SELECT count(*) FROM restore_review_issues")
	must(t, err)
	if original[0][0] != "2" {
		t.Fatal("preview changed original review details", original)
	}
	report, err := backup.Recover(t.Context(), dest, "", archive, key)
	must(t, err)
	if report.Added != 1 || report.Impact != preview.Impact {
		t.Fatal(report)
	}
	db, err := catalog.Open(filepath.Join(dest, "catalog.db"), false)
	must(t, err)
	defer db.Close()
	for _, q := range []string{"SELECT 1 FROM drill_plans WHERE days>0 OR due>0", "SELECT 1 FROM replica_drill_plans WHERE days>0 OR due>0", "SELECT 1 FROM replica_cleanup WHERE state IN ('waiting','deleting')", "SELECT 1 FROM copies WHERE state='retiring'", "SELECT 1 FROM plans WHERE due>0", "SELECT 1 FROM queue WHERE state='queued'", "SELECT 1 FROM accounts WHERE role!='disabled' OR scope!='' OR salt!='' OR hash!='' OR revision=''", "SELECT 1 FROM account_grants", "SELECT 1 FROM protection WHERE locked=0 OR expires!=0"} {
		rows, err := db.Query(q)
		must(t, err)
		if len(rows) > 0 {
			t.Fatal(q)
		}
	}
	for _, table := range []string{"drills", "replica_drills", "inspections", "archive_checks", "replica_restores", "restore_reviews", "copy_attempts", "notice_attempts", "deliveries"} {
		query := "SELECT state FROM " + table
		if table == "replica_restores" || table == "restore_reviews" {
			query += " WHERE id IN ('restore','review')"
		}
		rows, e := db.Query(query)
		must(t, e)
		if len(rows) != 1 || rows[0][0] != "interrupted" {
			t.Fatal(table, rows)
		}
	}
	details, err := db.Query(`SELECT v.id,v.state,r.state,i.path FROM restore_reviews v
		JOIN replica_restores r ON r.id=v.run LEFT JOIN restore_review_issues i ON i.review=v.id ORDER BY v.id`)
	must(t, err)
	if len(details) != 2 || strings.Join(details[0], ",") != "finished,partial,succeeded,known" || strings.Join(details[1], ",") != "review,interrupted,succeeded," {
		t.Fatal("unexpected recovered review details", details)
	}
	rows, err := db.Query("SELECT state FROM outbox WHERE id='paused'")
	must(t, err)
	if len(rows) != 1 || rows[0][0] != "retired" {
		t.Fatal(rows)
	}
	recovered := &Console{db: db}
	schedule, e := recovered.diagnosticPlan()
	must(t, e)
	if schedule.Policy != (diagnosticPolicy{LocalMinutes: 35, Failures: 2, KeepDays: 7}) || schedule.NextConnections != 0 || schedule.Token == "old" {
		t.Fatal(schedule)
	}
	groups, e := recovered.diagnosticGroups()
	must(t, e)
	if len(groups) != 1 || groups[0].Minutes != 0 || groups[0].Due != 0 || groups[0].Token == "old" || len(groups[0].Members) != 1 {
		t.Fatal(groups)
	}
	slots, e := recovered.reserveDiagnostics(schedule, now()+86400)
	must(t, e)
	if len(slots) > 0 {
		t.Fatal(slots)
	}
	_, err = loadSources(filepath.Join(dest, "sources.json"))
	must(t, err)
}

func TestControlReadbackAndRepair(t *testing.T) {
	f := setup(t)
	c := f.c
	dir := t.TempDir()
	key := filepath.Join(t.TempDir(), "key")
	raw := make([]byte, 32)
	rand.Read(raw)
	must(t, os.WriteFile(key, raw, 0600))
	must(t, c.ConfigureControl(dir, key, f.path))
	at := time.Date(2026, 12, 2, 2, 0, 0, 0, time.UTC)
	must(t, c.daily(at))
	path := filepath.Join(dir, "control-"+c.store.Repo+"-2026-12-02.alink")
	original, e := os.ReadFile(path)
	must(t, e)
	must(t, c.daily(at.Add(time.Minute)))
	broken := append([]byte(nil), original...)
	broken[len(broken)-1] ^= 1
	must(t, os.WriteFile(path, broken, 0600))
	admin := f.login(t, "boss", "admin", "")
	check := func(when time.Time, want int) {
		t.Helper()
		must(t, c.daily(when))
		rows, e := c.db.Query("SELECT message FROM alarms WHERE job='@system' AND kind='control'")
		must(t, e)
		if len(rows) != want {
			t.Fatal(rows)
		}
		var view struct {
			Operations  struct{ ControlBackup []record }
			Diagnostics diagnosticReport
		}
		raw := admin.call(t, "GET", "dashboard?operations=1&diagnostics=1", "", 200)
		must(t, json.Unmarshal([]byte(raw), &view))
		history := view.Operations.ControlBackup
		if strings.Contains(raw, dir) || strings.Contains(raw, key) || len(history) != 1 || (history[0]["checked"] != "") != when.Before(at.Add(3*time.Hour)) {
			t.Fatal(history)
		}
		state := "ok"
		if want != 0 {
			state = "failed"
		}
		for _, row := range view.Diagnostics.Checks {
			if row["name"] == "控制库备份" && row["state"] == state {
				return
			}
		}
		t.Fatal(view.Diagnostics.Checks)
	}
	check(at.Add(2*time.Hour), 1)
	check(at.Add(2*time.Hour+time.Second), 1)
	rows, e := c.db.Query("SELECT outcome FROM activity WHERE action='控制备份复核失败'")
	must(t, e)
	if len(rows) != 1 || rows[0][0] != "failed" {
		t.Fatal(rows)
	}
	got, e := os.ReadFile(path)
	must(t, e)
	if !bytes.Equal(broken, got) {
		t.Fatal("damaged backup overwritten")
	}
	must(t, os.WriteFile(path, original, 0600))
	check(at.Add(2*time.Hour+time.Minute), 0)
	must(t, os.Rename(path, path+".old"))
	check(at.Add(3*time.Hour), 0)
	must(t, c.store.VerifyControl(path, key, ""))
}

func TestControlPublicationIdentity(t *testing.T) {
	f := setup(t)
	c := f.c
	dir := t.TempDir()
	key := filepath.Join(t.TempDir(), "key")
	secret := make([]byte, 32)
	rand.Read(secret)
	must(t, os.WriteFile(key, secret, 0600))
	must(t, c.ConfigureControl(dir, key, f.path))
	at := time.Date(2026, 12, 1, 23, 55, 0, 0, time.UTC)
	name := func(at time.Time) string {
		return filepath.Join(dir, "control-"+c.store.Repo+"-"+at.UTC().Format(time.DateOnly)+".alink")
	}
	read := func(path string) []byte { t.Helper(); b, e := os.ReadFile(path); must(t, e); return b }
	check := func(failed bool) {
		t.Helper()
		must(t, c.daily(at))
		rows, e := c.db.Query("SELECT message FROM alarms WHERE job='@system' AND kind='control'")
		must(t, e)
		if (len(rows) > 0) != failed {
			t.Fatalf("at %s expected alarm %v got %v", at, failed, rows)
		}
		at = at.Add(time.Minute)
	}
	check(false)
	yesterday := read(name(at))
	at = at.Add(10 * time.Minute)
	path := name(at)
	check(false)
	initial := read(path)
	// A valid file with the same key and repository must match this publication.
	must(t, os.WriteFile(path, yesterday, 0600))
	must(t, c.store.VerifyControl(path, key, ""))
	check(true)
	must(t, os.WriteFile(path, initial, 0600))
	check(false)
	must(t, os.Rename(path, path+".old"))
	check(false)
	current := read(path)
	must(t, os.WriteFile(path, initial, 0600))
	check(true)
	must(t, os.WriteFile(path, current, 0600))
	check(false)
	// Simulate restarting with a different key, then fixing the key file.
	must(t, c.ConfigureControl(dir, key, f.path))
	must(t, os.WriteFile(key, make([]byte, 32), 0600))
	check(true)
	must(t, os.WriteFile(key, secret, 0600))
	check(false)
	must(t, os.Truncate(path, 0))
	check(true)
	if b := read(path); len(b) != 0 {
		t.Fatal("empty file overwritten")
	}
	must(t, os.Remove(path))
	must(t, os.Symlink(path+".old", path))
	check(true)
	if _, e := os.Readlink(path); e != nil {
		t.Fatal(e)
	}
	must(t, os.Remove(path))
	must(t, os.WriteFile(path, current, 0600))
	check(false)

	// Before publication fingerprints were introduced, only the worker's
	// completion record was available. Never learn a digest from disk.
	must(t, c.db.Exec("DELETE FROM control_publications"))
	must(t, c.ConfigureControl(dir, key, f.path))
	check(false)
	rows, e := c.db.Query("SELECT name FROM control_publications")
	must(t, e)
	if len(rows) != 0 {
		t.Fatal(rows)
	}
	at = at.Add(24 * time.Hour)
	must(t, os.WriteFile(name(at), current, 0600))
	check(true)
}

func recoveryTestKey(t *testing.T) string {
	t.Helper()
	key := filepath.Join(t.TempDir(), "key")
	seed := make([]byte, 32)
	_, err := rand.Read(seed)
	must(t, err)
	must(t, os.WriteFile(key, seed, 0600))
	return key
}

func TestRecoveredScheduledCopy(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	origin := a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := f.c.runOne(t.Context())
	must(t, err)
	replica := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault","Cron":"0 1 * * *"}`)
	must(t, f.c.db.Exec("INSERT INTO notice_routes VALUES('old','old')"))
	root := t.TempDir()
	archive, key, dest := filepath.Join(root, "control"), recoveryTestKey(t), filepath.Join(root, "node")
	must(t, f.c.store.SaveControl(archive, key, f.path))
	// The control backup predates the operator's decision to abandon.
	a.call(t, "POST", "copies/1/abandon", `{"Origin":"`+origin+`"}`, 200)
	f.c.store.Close()
	preview, err := backup.RecoverNode(t.Context(), dest, "", archive, key, "", true)
	must(t, err)
	report, err := backup.Recover(t.Context(), dest, "", archive, key)
	must(t, err)
	if report.Impact != preview.Impact || report.Impact.ReplicaRuns != 1 || report.Verified != 1 {
		t.Fatal(preview, report)
	}
	db, err := catalog.Open(filepath.Join(dest, "catalog.db"), false)
	must(t, err)
	defer db.Close()
	c := &Console{db: db, targets: map[string]backup.Target{"vault": target}}
	stale, err := db.Query("SELECT 1 FROM outbox WHERE route='old'")
	must(t, err)
	if len(stale) != 0 {
		t.Fatal("copy interruption generated a notice for an old route")
	}
	admin := session{Name: "boss", Role: "admin", Scope: "*"}
	must(t, c.replicaAction(admin, replica, "resume"))
	must(t, c.releaseCopies(time.Now().Add(48*time.Hour)))
	rows, err := db.Query("SELECT origin,state,phase FROM copies")
	must(t, err)
	if len(rows) != 1 || rows[0][0] != origin || rows[0][1] != "failed" || !strings.Contains(rows[0][2], "控制库重建") {
		t.Fatal("old scheduled copy should require manual review", rows)
	}
	must(t, c.copyAction(admin, "1", "retry", action{}))
	rows, err = db.Query("SELECT state FROM copies WHERE origin=?", origin)
	must(t, err)
	if len(rows) != 1 || rows[0][0] != "queued" {
		t.Fatal("manual retry did not queue the original version", rows)
	}
}

func TestRecoveryIntegrityIncidents(t *testing.T) {
	f := setup(t)
	a := f.login(t, "boss", "admin", "")
	job := a.job(t)
	save := func() string {
		t.Helper()
		a.key = token()
		id := a.post(t, "jobs/"+job+"/runs", "{}")
		_, err := f.c.runOne(t.Context())
		must(t, err)
		return id
	}
	first, second := save(), save()
	root := t.TempDir()
	healthy, flagged, key := filepath.Join(root, "healthy"), filepath.Join(root, "flagged"), recoveryTestKey(t)
	must(t, f.c.store.SaveControl(healthy, key, f.path))
	must(t, f.c.db.Exec("UPDATE snapshots SET status='suspect' WHERE id=?", first))
	must(t, f.c.store.SaveControl(flagged, key, f.path))
	pool := f.c.store.Pool
	f.c.store.Close()
	check := func(archive, total, active, suspect string) {
		t.Helper()
		dest := filepath.Join(t.TempDir(), "node")
		report, err := backup.Recover(t.Context(), dest, "", archive, key)
		must(t, err)
		if report.Verified+len(report.Quarantined) != 2 || strings.Join(report.Quarantined, ",") != suspect {
			t.Fatal(report)
		}
		db, err := catalog.Open(filepath.Join(dest, "catalog.db"), false)
		must(t, err)
		defer db.Close()
		rows, err := db.Query(`SELECT count(*),count(*) FILTER (WHERE closed IS NULL),
			(SELECT group_concat(id) FROM snapshots WHERE status='suspect')
			FROM incidents WHERE job=? AND kind='integrity'`, job)
		must(t, err)
		if len(rows) != 1 || rows[0][0] != total || rows[0][1] != active || rows[0][2] != suspect {
			t.Errorf("unexpected integrity history %v, want total=%s open=%s suspect=%s", rows, total, active, suspect)
		}
	}
	check(healthy, "0", "0", "")
	check(flagged, "1", "0", "")
	// A newly missing snapshot must keep an existing job incident open,
	// even if the originally suspect snapshot now verifies.
	must(t, os.Rename(filepath.Join(pool, "snapshots", second), filepath.Join(root, "offline")))
	check(healthy, "1", "1", second)
	check(flagged, "1", "1", second)
}

func TestRecoveryDeletedSuspect(t *testing.T) {
	f := setup(t)
	a := f.login(t, "boss", "admin", "")
	job := a.job(t)
	save := func() string {
		t.Helper()
		a.key = token()
		id := a.post(t, "jobs/"+job+"/runs", "{}")
		_, err := f.c.runOne(t.Context())
		must(t, err)
		return id
	}
	old, keep, latest := save(), save(), save()
	root := t.TempDir()
	archive, key := filepath.Join(root, "archive"), recoveryTestKey(t)
	s := f.c.store
	// Save a control backup with an open incident. The original node later
	// verifies the snapshot and expires it through normal retention.
	must(t, f.c.db.Exec("UPDATE snapshots SET status='suspect' WHERE id=?", old))
	must(t, s.SaveControl(archive, key, f.path))
	_, _, err := s.Verify(t.Context(), old)
	must(t, err)
	at := time.Now()
	policy := backup.Policy{Recent: 2, Zone: "UTC", Enabled: true}
	view, err := backup.Plan(f.c.db, job, policy, at)
	must(t, err)
	must(t, f.c.db.Transaction(func() error { return backup.Apply(f.c.db, job, policy, view.Token, at) }))
	must(t, s.Maintain(t.Context(), at.Add(25*time.Hour)))
	for _, id := range []string{keep, latest} {
		_, _, err = s.Verify(t.Context(), id)
		must(t, err)
	}
	pool := s.Pool
	s.Close()
	check := func(missing bool) {
		t.Helper()
		dest := filepath.Join(t.TempDir(), "rebuilt")
		report, err := backup.Recover(t.Context(), dest, "", archive, key)
		must(t, err)
		wantSuspect := ""
		if missing {
			wantSuspect = keep
		}
		if report.Excluded != 1 || report.Verified+len(report.Quarantined) != 2 || strings.Join(report.Quarantined, ",") != wantSuspect {
			t.Fatal(report)
		}
		db, err := catalog.Open(filepath.Join(dest, "catalog.db"), false)
		must(t, err)
		defer db.Close()
		c := &Console{db: db}
		must(t, c.ConfigureChannels(routeFile(t)))
		rows, err := db.Query(`SELECT closed IS NULL,(SELECT count(*) FROM outbox WHERE incident=i.id AND state='queued')
			FROM incidents i WHERE job=? AND kind='integrity'`, job)
		must(t, err)
		want := "0"
		if missing {
			want = "1"
		}
		if len(rows) != 1 || rows[0][0] != want || rows[0][1] != want {
			t.Errorf("missing=%t: unexpected recovered alert or pending delivery %v", missing, rows)
		}
	}
	check(false)
	must(t, os.Rename(filepath.Join(pool, "snapshots", keep), filepath.Join(root, "offline")))
	check(true)
}

func TestSourceAlarmForPausedExport(t *testing.T) {
	f := setup(t)
	c := f.c
	src := backup.Source{Local: f.src, Export: true}
	c.sources["web"] = src
	a := f.login(t, "boss", "admin", "")
	job := a.job(t)
	must(t, c.db.Exec("UPDATE plans SET due=0 WHERE id=?", job))
	at := time.Now().UTC().Add(-time.Minute)
	check := func(now time.Time, want string) {
		t.Helper()
		must(t, c.monitorSources(now))
		rows, err := c.db.Query("SELECT message FROM alarms WHERE job=? AND kind='source'", job)
		must(t, err)
		if want == "" && len(rows) == 0 {
			return
		}
		if want == "" || len(rows) != 1 || !strings.Contains(rows[0][0], want) {
			t.Errorf("source alarms %v, want %q", rows, want)
		}
	}
	check(at, "") // No published batch yet.
	data, err := os.ReadFile(filepath.Join(f.src, "报告"))
	must(t, err)
	ready, err := json.Marshal(map[string]any{"ID": "sample", "Database": "test", "Tool": "fixture", "Exported": at,
		"Files": []any{map[string]any{"Name": "报告", "Bytes": len(data), "SHA256": fmt.Sprintf("%x", sha256.Sum256(data))}}})
	must(t, err)
	must(t, os.WriteFile(filepath.Join(f.src, "ready.json"), ready, 0600))
	v, err := c.store.Backup(t.Context(), job, src)
	must(t, err)
	check(at.Add(26*time.Hour+time.Nanosecond), "超过 26 小时")
	check(at.Add(-time.Nanosecond), "晚于当前时间")
	check(at, "")
	must(t, c.db.Exec("UPDATE protection SET expires=? WHERE id=?", stamp(backup.CleanupDeadline(at)), v.ID))
	check(at.Add(-time.Minute), "晚于当前时间")
	rows, err := c.db.Query("SELECT expires FROM protection WHERE id=?", v.ID)
	must(t, err)
	if len(rows) != 1 || rows[0][0] != "0" {
		t.Fatalf("cleanup deadline not reset: %v", rows)
	}
	check(at.Add(26*time.Hour), "")
	for _, invalid := range []string{"2026-01-01T00:00:00+00:60", ""} {
		must(t, c.db.Exec("UPDATE batches SET exported=? WHERE version=?", invalid, v.ID))
		check(at, "时间格式无效")
	}
	must(t, c.db.Exec("UPDATE batches SET exported=? WHERE version=?", v.Export.Exported, v.ID))
	check(at, "")
}

func TestRetentionZoneAfterScheduleEdit(t *testing.T) {
	f := setup(t)
	admin := f.login(t, "boss", "admin", "")
	operator := f.login(t, "ops", "operator", "web")
	job := admin.job(t)
	path := "jobs/" + job + "/retention"
	// Two signed exports fall on different UTC days but the same Shanghai day.
	midnight := time.Now().UTC().Add(-time.Minute).Truncate(24 * time.Hour)
	save := func(batch string, at time.Time) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(f.src, "报告"))
		must(t, err)
		ready, err := json.Marshal(map[string]any{"ID": batch, "Database": "test", "Tool": "fixture", "Exported": at,
			"Files": []any{map[string]any{"Name": "报告", "Bytes": len(data), "SHA256": fmt.Sprintf("%x", sha256.Sum256(data))}}})
		must(t, err)
		must(t, os.WriteFile(filepath.Join(f.src, "ready.json"), ready, 0600))
		v, err := f.c.store.Backup(t.Context(), job, backup.Source{Local: f.src, Export: true})
		must(t, err)
		return v.ID
	}
	old := save("early", midnight.Add(-30*time.Second))
	latest := save("late", midnight.Add(30*time.Second))
	preview := func(body string) backup.Preview {
		t.Helper()
		var p backup.Preview
		must(t, json.Unmarshal([]byte(operator.call(t, "POST", path, body, 200)), &p))
		if len(p.Versions) != 2 || p.Versions[1].ID != old || p.Versions[0].ID != latest {
			t.Fatal(p.Versions)
		}
		return p
	}
	apply := func(p backup.Preview, status int) {
		t.Helper()
		body, err := json.Marshal(map[string]any{"Policy": p.Policy, "Token": p.Token})
		must(t, err)
		admin.call(t, "POST", path, string(body), status)
	}
	const rule = `{"Policy":{"Days":4,"Enabled":true}}`
	apply(preview(rule), 200)
	saved := preview("{}")
	if !saved.Versions[1].Candidate || saved.Versions[1].Expires == 0 {
		t.Fatal(saved)
	}
	operator.call(t, "PUT", "jobs/"+job, strings.Replace(planBody, "Asia/Shanghai", "UTC", 1), 200)
	var zones struct{ ScheduleZone string }
	must(t, json.Unmarshal([]byte(operator.call(t, "POST", path, "{}", 200)), &zones))
	if zones.ScheduleZone != "UTC" {
		t.Fatal("missing schedule zone", zones)
	}
	current := preview("{}")
	if current.Policy != saved.Policy || current.Versions[1] != saved.Versions[1] {
		t.Errorf("schedule changed the visible cleanup decision: saved %s %+v, current %s %+v", saved.Policy.Zone, saved.Versions[1], current.Policy.Zone, current.Versions[1])
	}
	apply(saved, 409)
	proposed := preview(`{"Policy":{"Days":4,"Enabled":true,"Zone":"Asia/Shanghai"}}`)
	if proposed.Policy.Zone != "UTC" || proposed.Versions[1].Candidate {
		t.Fatal(proposed)
	}
	apply(proposed, 200)
	current = preview("{}")
	if current.Policy != proposed.Policy || current.Versions[1].Expires != 0 {
		t.Fatal(current)
	}
	must(t, f.c.store.Maintain(t.Context(), time.Now().Add(25*time.Hour)))
	for _, id := range []string{old, latest} {
		_, _, err := f.c.store.Verify(t.Context(), id)
		must(t, err)
	}
}
