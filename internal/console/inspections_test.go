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

type inspectionDashboard struct {
	InspectionPlans, InspectionIssues, Inspections []record
}

func inspectionsFor(t *testing.T, a *client) inspectionDashboard {
	t.Helper()
	var v inspectionDashboard
	must(t, json.Unmarshal([]byte(a.call(t, "GET", "dashboard?inspections=1", "", 200)), &v))
	return v
}

func TestInspectionCenter(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	c := f.c
	rid := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	id := a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := c.runOne(t.Context())
	must(t, err)
	_, err = c.copyOne(t.Context())
	must(t, err)
	primary := "jobs/" + job + "/inspections/"
	replica := "replicas/" + rid + "/inspections/"
	ops := f.login(t, "ops", "operator", "web")
	other := f.login(t, "other", "operator", "db")
	other.call(t, "POST", primary+"run", "{}", 403)
	if len(inspectionsFor(t, other).InspectionPlans) > 0 {
		t.Fatal("scope leak")
	}
	f.login(t, "reader", "restorer", "web").call(t, "GET", "dashboard?inspections=1", "", 403)
	ops.call(t, "POST", replica+"plan", `{"InspectionDays":1}`, 403)
	a.call(t, "POST", primary+"plan", `{"InspectionDays":0}`, 403)
	a.call(t, "POST", replica+"plan", `{"InspectionDays":366}`, 403)
	v := inspectionsFor(t, a)
	if len(v.InspectionPlans) != 2 || v.InspectionPlans[0]["days"] != "30" || v.InspectionPlans[1]["days"] != "0" {
		t.Fatal(v)
	}
	a.post(t, primary+"plan", `{"InspectionDays":1}`)
	a.post(t, replica+"plan", `{"InspectionDays":2}`)
	must(t, c.db.Exec("UPDATE protection SET checked=unixepoch()-86401"))
	must(t, c.db.Exec("UPDATE copies SET checked=unixepoch()-172801"))
	must(t, c.inspectPrimary(t.Context(), time.Now()))
	if more, e := c.copyOne(t.Context()); !more || e != nil {
		t.Fatal(more, e)
	}
	v = inspectionsFor(t, ops)
	if len(v.Inspections) != 2 || len(v.InspectionIssues) != 0 {
		t.Fatal(v)
	}
	for _, row := range v.Inspections {
		if row["state"] != "succeeded" || row["origin"] != id || row["bytes"] != row["done"] || row["reason"] != "定期" {
			t.Fatal(row)
		}
	}
	if len(inspectionsFor(t, other).Inspections) != 0 {
		t.Fatal("leaked reports")
	}
	for _, path := range []string{primary, replica} {
		for _, want := range []string{"1", "0"} {
			var result record
			must(t, json.Unmarshal([]byte(ops.call(t, "POST", path+"run", "{}", 200)), &result))
			if result["count"] != want {
				t.Fatal(result)
			}
		}
	}
	must(t, os.WriteFile(filepath.Join(c.store.Pool, "snapshots", id, "tree", "报告"), []byte("bad"), 0600))
	must(t, c.inspectPrimary(t.Context(), time.Now()))
	must(t, os.Rename(c.store.Pool, c.store.Pool+"-offline"))
	must(t, os.Rename(f.src, f.src+"-offline"))
	_, err = c.copyOne(t.Context())
	must(t, err)
	v = inspectionsFor(t, a)
	if len(v.InspectionIssues) != 1 || v.Inspections[0]["state"] != "succeeded" || v.Inspections[0]["target"] != "vault" {
		t.Fatal(v)
	}
	parts, err := filepath.Glob(filepath.Join(target.Root, "*.bin"))
	must(t, err)
	if len(parts) == 0 {
		t.Fatal("no archive")
	}
	must(t, os.WriteFile(parts[0], []byte("bad"), 0600))
	a.post(t, replica+"run", "{}")
	_, err = c.copyOne(t.Context())
	must(t, err)
	v = inspectionsFor(t, a)
	if len(v.InspectionIssues) != 2 || v.Inspections[0]["state"] != "failed" {
		t.Fatal(v)
	}
	a.post(t, replica+"plan", `{"InspectionDays":0}`)
	if inspectionsFor(t, a).InspectionPlans[1]["days"] != "0" {
		t.Fatal("not disabled")
	}
}

func TestFailedInspectionFinalReadCount(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	c := f.c
	rid := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	// A second volume fails after a complete first volume. The primary
	// separately fails its final manifest comparison after reading all bytes.
	const volume = 16 << 20
	const total = volume + 1
	must(t, os.Truncate(filepath.Join(f.src, "报告"), volume))
	must(t, os.WriteFile(filepath.Join(f.src, "报告2"), []byte{0}, 0600))
	id := a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := c.runOne(t.Context())
	must(t, err)
	_, err = c.copyOne(t.Context())
	must(t, err)
	parts, err := filepath.Glob(filepath.Join(target.Root, "*-00000001.bin"))
	must(t, err)
	if len(parts) != 1 {
		t.Fatal("missing second volume")
	}
	must(t, os.WriteFile(parts[0], []byte{1}, 0600))
	a.post(t, "replicas/"+rid+"/inspections/run", "{}")
	_, err = c.copyOne(t.Context())
	must(t, err)
	attempts := readCopyDetail(t, a, "1").Attempts
	if len(attempts) != 2 || attempts[0]["state"] != "failed" ||
		!strings.Contains(attempts[0]["phase"], "16777216/16777217 B · 1/2 项") {
		t.Errorf("missing final read progress in copy detail: %v", attempts)
	}
	path := filepath.Join(c.store.Pool, "snapshots", id, "tree", "报告")
	must(t, os.Chmod(path, 0640))
	a.post(t, "jobs/"+job+"/inspections/run", "{}")
	must(t, c.inspectPrimary(t.Context(), time.Now()))
	rows := inspectionsFor(t, a).Inspections
	if len(rows) != 2 {
		t.Fatal("unexpected inspection count", len(rows))
	}
	for _, row := range rows {
		want := int64(total)
		if row["replica"] == rid {
			want = volume
		}
		if row["state"] != "failed" || row["done"] != stamp(want) || row["bytes"] != stamp(total) {
			t.Errorf("target %q: got %s %s/%s, want failed %d/%d", row["target"], row["state"], row["done"], row["bytes"], want, total)
		}
	}
}

func TestInspectionKeepsReadBytesDuringLockCheck(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	rid := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	id := token()
	must(t, f.c.startInspection(id, job, token(), rid, "vault", "digest", "4096", "定期"))
	must(t, f.c.inspectionProgress(id, backup.CopyProgress{Phase: "目标读回校验", Done: 4096, Total: 4096}))
	until := time.Now().Add(time.Hour).Unix()
	lock := backup.CopyProgress{Phase: "Object Lock 已核验至 " + time.Unix(until, 0).UTC().Format(time.RFC3339), ProtectedUntil: until, LockedThrough: until}
	must(t, f.c.inspectionProgress(id, lock))
	check := func(state, phase string) {
		t.Helper()
		rows := inspectionsFor(t, a).Inspections
		if len(rows) != 1 || rows[0]["state"] != state || rows[0]["phase"] != phase || rows[0]["done"] != "4096" {
			t.Errorf("lost inspection progress in %s: %v", state, rows)
		}
	}
	check("running", lock.Phase)
	must(t, f.c.finishInspection(id, "failed", "目标标识不一致", 0))
	check("failed", "目标标识不一致")
}

func TestInterruptedInspection(t *testing.T) {
	f := setup(t)
	a := f.login(t, "owner", "admin", "")
	job := a.job(t)
	id, origin := token(), token()
	must(t, f.c.startInspection(id, job, origin, "", "", "digest", "2", "定期"))
	for range 2 {
		f.c.Close()
		var err error
		f.c, err = Open(t.Context(), f.state, f.path, f.c.store)
		must(t, err)
	}
	checkAuditCount(t, f.c, "@worker", id, origin, "failed", 1)
	f.handler = f.c.Handler()
	a = f.login(t, "owner", "admin", "")
	v := inspectionsFor(t, a)
	if len(v.Inspections) != 1 || v.Inspections[0]["state"] != "interrupted" {
		t.Fatal(v)
	}
}

func checkBusyReplica(t *testing.T, a *client, rep string) {
	t.Helper()
	var result record
	must(t, json.Unmarshal([]byte(a.call(t, "POST", "replicas/"+rep+"/inspections/run", "{}", 200)), &result))
	if result["count"] != "0" || result["skipped"] != "1" {
		t.Fatal(result)
	}
	rows, e := a.f.c.db.Query("SELECT state FROM copies WHERE replica=? AND id=1", rep)
	must(t, e)
	if len(rows) != 1 || rows[0][0] != "succeeded" {
		t.Fatal(rows)
	}
	a.call(t, "POST", "copies/1/verify", "{}", 403)
	var view struct{ Copies []record }
	must(t, json.Unmarshal([]byte(a.call(t, "GET", "dashboard?copyState=verified", "", 200)), &view))
	if len(view.Copies) != 1 || view.Copies[0]["busy"] != "1" {
		t.Fatal(view)
	}
}

func TestInspectionSkipsBusyReplicaOnly(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	rep := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault","Recheck":true}`)
	c := f.c
	for range 2 {
		a.key = token()
		a.post(t, "jobs/"+job+"/runs", "{}")
		_, e := c.runOne(t.Context())
		must(t, e)
		_, e = c.copyOne(t.Context())
		must(t, e)
	}
	must(t, c.db.Exec(`INSERT INTO replica_restores(id,copy,actor,revision,destination,binding,created,state,phase) VALUES('restore',1,'boss','revision','dest','binding',1,'succeeded','finished')`))
	must(t, c.db.Exec(`INSERT INTO restore_reviews(id,run,revision,state,created,phase) VALUES('review','restore','revision','queued',1,'waiting')`))
	run := func(want bool) {
		t.Helper()
		more, e := c.copyOne(t.Context())
		must(t, e)
		if more != want {
			t.Fatalf("ran=%v expected %v", more, want)
		}
	}
	preview := func() replicaPreview {
		x, e := c.replicaRetention(session{Role: "admin"}, rep, action{ReplicaPolicy: &replicaPolicy{Enabled: true, Recent: 1}})
		must(t, e)
		return x.(replicaPreview)
	}
	if v := preview(); v.Candidates != 0 {
		t.Fatal(v)
	}
	// Verify the review pin above while both check times are still valid.
	// Backdate one check only to make the scheduled inspection due.
	must(t, c.db.Exec("UPDATE copies SET checked=unixepoch()-86400*31 WHERE id=1"))
	run(false)
	var result record
	must(t, json.Unmarshal([]byte(a.call(t, "POST", "replicas/"+rep+"/inspections/run", "{}", 200)), &result))
	if result["count"] != "1" || result["skipped"] != "1" {
		t.Fatal(result)
	}
	run(true)
	for _, state := range []string{"running", "canceling"} {
		must(t, c.db.Exec("UPDATE restore_reviews SET state=?", state))
		run(false)
	}
	must(t, c.db.Exec("UPDATE restore_reviews SET state='canceled'"))
	if v := preview(); v.Candidates != 0 || !strings.Contains(v.Versions[1].Reason, "校验时间") {
		t.Fatal("backdated check counted before reinspection", v.Versions)
	}
	run(true)
	if v := preview(); v.Candidates != 1 || !v.Versions[1].Candidate {
		t.Fatal("successful reinspection did not restore eligibility", v.Versions)
	}
	run(false)
	rows, e := c.db.Query("SELECT attempts FROM copies ORDER BY id")
	must(t, e)
	if len(rows) != 2 || rows[0][0] != "2" || rows[1][0] != "2" {
		t.Fatal(rows)
	}
}

// An entire copy inspection can fit between two primary maintenance
// passes. The old deadline must still be revoked by the operation itself.
func TestReplicaInspectionRestartsPrimaryGrace(t *testing.T) {
	for _, mode := range []string{"single", "batch", "scheduled"} {
		t.Run(mode, func(t *testing.T) {
			f, a, job, _ := replicaSetup(t)
			c := f.c
			rep := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
			copyOne := func() {
				t.Helper()
				ok, e := c.copyOne(t.Context())
				must(t, e)
				if !ok {
					t.Fatal("no copy")
				}
			}
			run := func() string {
				t.Helper()
				a.key = token()
				v := a.post(t, "jobs/"+job+"/runs", "{}")
				_, e := c.runOne(t.Context())
				must(t, e)
				copyOne()
				return v
			}
			old, latest := run(), run()
			at := time.Now().Truncate(time.Second).Add(time.Second)
			policy := backup.Policy{Enabled: true, Zone: "UTC", Recent: 1}
			plan, e := backup.Plan(c.db, job, policy, at)
			must(t, e)
			must(t, c.db.Transaction(func() error { return backup.Apply(c.db, job, policy, plan.Token, at) }))
			due := at.Add(24 * time.Hour)
			check := func(want int64) {
				t.Helper()
				rows, e := c.db.Query("SELECT expires FROM protection WHERE id=?", old)
				must(t, e)
				if len(rows) != 1 || rows[0][0] != stamp(want) {
					t.Fatalf("old deadline %v, want %d", rows, want)
				}
			}
			check(due.Unix())
			path := "replicas/" + rep + "/inspections/"
			switch mode {
			case "single":
				must(t, c.db.Exec(`CREATE TRIGGER fail_audit BEFORE INSERT ON activity
 BEGIN SELECT RAISE(ABORT,'audit unavailable'); END`))
				a.call(t, "POST", "copies/1/verify", "{}", 500)
				check(due.Unix())
				must(t, c.db.Exec("DROP TRIGGER fail_audit"))
				a.call(t, "POST", "copies/1/verify", "{}", 200)
				check(0)
			case "batch":
				a.call(t, "POST", path+"run", "{}", 200)
				check(0)
				copyOne()
			case "scheduled":
				a.post(t, path+"plan", `{"InspectionDays":1}`)
				must(t, c.db.Exec("UPDATE copies SET checked=unixepoch()-86401 WHERE origin=?", old))
			}
			copyOne()
			rows, e := c.db.Query("SELECT state FROM copies WHERE origin=?", old)
			must(t, e)
			if len(rows) != 1 || rows[0][0] != "succeeded" {
				t.Fatal(rows)
			}
			check(0)
			must(t, c.store.Maintain(t.Context(), due))
			check(due.Add(24 * time.Hour).Unix())
			must(t, c.store.Maintain(t.Context(), due.Add(24*time.Hour-time.Second)))
			_, _, e = c.store.Verify(t.Context(), old)
			must(t, e)
			must(t, c.store.Maintain(t.Context(), due.Add(24*time.Hour)))
			rows, e = c.db.Query("SELECT id FROM snapshots")
			must(t, e)
			if len(rows) != 1 || rows[0][0] != latest {
				t.Fatal(rows)
			}
			_, _, e = c.store.Verify(t.Context(), latest)
			must(t, e)
		})
	}
}

func TestUpgradeClearsOnlyPinnedDeadlines(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	rep := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	var versions []string
	for range 3 {
		a.key = token()
		id := a.post(t, "jobs/"+job+"/runs", "{}")
		versions = append(versions, id)
		_, e := f.c.runOne(t.Context())
		must(t, e)
		_, e = f.c.copyOne(t.Context())
		must(t, e)
	}
	must(t, f.c.db.Exec("UPDATE protection SET expires=12345 WHERE id IN (?,?)", versions[0], versions[1]))
	// Simulate upgrading with a pending inspection and one independent
	// primary deadline. Both had already entered grace before the upgrade.
	must(t, f.c.db.Exec("DROP TRIGGER copy_pin_update"))
	must(t, f.c.db.Exec("DROP TRIGGER copy_pin_insert"))
	must(t, f.c.db.Exec("UPDATE copies SET state='queued' WHERE origin=?", versions[0]))
	check := func(first, second string) {
		t.Helper()
		rows, e := f.c.db.Query("SELECT a.expires,b.expires FROM protection a, protection b WHERE a.id=? AND b.id=?", versions[0], versions[1])
		must(t, e)
		if len(rows) != 1 || rows[0][0] != first || rows[0][1] != second {
			t.Fatal(rows)
		}
	}
	check("12345", "12345")
	for range 2 {
		store := f.c.store
		f.c.Close()
		var e error
		f.c, e = Open(t.Context(), f.state, f.path, store)
		must(t, e)
		check("0", "12345")
	}
	must(t, f.c.db.Exec("UPDATE copies SET state='failed' WHERE replica=? AND origin=?", rep, versions[1]))
	check("0", "0")
	// An insertion must protect the primary before a copy worker runs.
	must(t, f.c.db.Exec("UPDATE protection SET expires=12345 WHERE id=?", versions[0]))
	must(t, f.c.db.Exec("INSERT INTO copies(origin,data_time,digest,bytes,state) SELECT origin,data_time,digest,bytes,'waiting' FROM copies WHERE origin=?", versions[0]))
	check("0", "0")
}
