package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDrillWorkflow(t *testing.T) {
	f := setup(t)
	a := f.login(t, "boss", "admin", "")
	job := a.job(t)
	op := f.login(t, "staff", "operator", "web")
	other := f.login(t, "out", "operator", "db")
	reviewer := f.login(t, "audit", "auditor", "*")
	path := "jobs/" + job + "/drills/"
	plan := `{"Drill":{"Days":7,"Samples":2,"MiB":1}}`
	op.call(t, "POST", path+"plan", plan, 403)
	a.call(t, "POST", path+"plan", `{"Drill":{"Days":7,"Samples":0,"MiB":1}}`, 400)
	other.call(t, "POST", path+"run", "{}", 403)
	reviewer.call(t, "POST", path+"run", "{}", 403)
	a.post(t, path+"plan", plan)
	id := op.post(t, path+"run", "{}")
	if id == "" || a.post(t, path+"run", "{}") != id {
		t.Fatal("duplicate")
	}
	run := func() {
		t.Helper()
		ok, e := f.c.runDrill(t.Context())
		must(t, e)
		if !ok {
			t.Fatal("missing drill")
		}
	}
	run()
	incidents := func(want string) {
		t.Helper()
		rows, err := f.c.db.Query("SELECT count(*) FROM incidents WHERE job=? AND kind='drill' AND closed IS NULL", job)
		must(t, err)
		if rows[0][0] != want {
			t.Fatal(rows)
		}
	}
	incidents("1")
	version := a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := f.c.runOne(t.Context())
	must(t, err)
	must(t, os.RemoveAll(f.src))
	must(t, f.c.schedule(now()+8*86400))
	must(t, f.c.schedule(now()+8*86400))
	run()
	incidents("0")
	view := "dashboard?drills=1"
	var body struct{ Drills, Jobs []record }
	raw := reviewer.call(t, "GET", view, "", 200)
	must(t, json.Unmarshal([]byte(raw), &body))
	if len(body.Drills) != 2 || body.Drills[0]["version"] != version || body.Drills[0]["state"] != "succeeded" || body.Drills[0]["actor"] != "@timer" || body.Jobs[0]["lastDrill"] == "" {
		t.Fatal(body)
	}
	var report backup.DrillResult
	must(t, json.Unmarshal([]byte(body.Drills[0]["report"]), &report))
	if report.Restored != 1 || report.Bytes != 11 || strings.Contains(raw, "secret file") || strings.Contains(raw, f.src) {
		t.Fatal(report)
	}
	if strings.Contains(other.call(t, "GET", view, "", 200), version) {
		t.Fatal("unauthorized version")
	}
	a.post(t, path+"plan", `{"Drill":{"Days":0,"Samples":2,"MiB":1}}`)
	must(t, f.c.schedule(now()+16*86400))
	more, err := f.c.runDrill(t.Context())
	must(t, err)
	if more {
		t.Fatal("disabled plan ran")
	}
	id = op.post(t, path+"run", "{}")
	must(t, f.c.db.Exec("UPDATE drills SET state='running' WHERE id=?", id))
	temp := filepath.Join(f.c.store.Pool, "work", "drill-"+id)
	must(t, os.Mkdir(temp, 0700))
	must(t, os.WriteFile(filepath.Join(temp, "partial"), []byte("test"), 0600))
	must(t, f.c.db.Transaction(f.c.recoverDrills))
	if _, err = os.Stat(temp); !os.IsNotExist(err) {
		t.Fatal("staging not removed")
	}
	incidents("1")
}

func TestDrillIndexChangeDuringRun(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	c := f.c
	replica := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	version := a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := c.runOne(t.Context())
	must(t, err)
	_, err = c.copyOne(t.Context())
	must(t, err)
	must(t, os.Rename(f.src, f.src+".offline"))
	t.Logf("job=%s version=%s replica=%s", job, version, replica)

	for _, tc := range []struct {
		table, path, alarm, change, repair string
		lane                               int
	}{
		{"drills", "jobs/" + job, "drill",
			"UPDATE snapshots SET bytes=bytes+1 WHERE id=NEW.version",
			"UPDATE snapshots SET bytes=bytes-1 WHERE id=?", primaryLane},
		{"replica_drills", "replicas/" + replica, "drill-vault",
			"UPDATE copies SET bytes=bytes+1 WHERE origin=NEW.version",
			"UPDATE copies SET bytes=bytes-1 WHERE origin=?", copyLane},
	} {
		t.Run(tc.table, func(t *testing.T) {
			if tc.lane == copyLane {
				// There is no longer a primary to compare the copy ledger against.
				must(t, c.db.Exec("INSERT INTO removals VALUES(?,1)", version))
				must(t, os.Rename(c.store.Pool, c.store.Pool+".offline"))
			}
			run := func(want, alarms string) {
				t.Helper()
				id := a.post(t, tc.path+"/drills/run", "{}")
				ok, err := c.runDrillLane(t.Context(), tc.lane)
				must(t, err)
				rows, err := c.db.Query(`SELECT d.state,a.outcome,(SELECT count(*) FROM alarms WHERE job=? AND kind=?),
 json_extract(d.report,'$.Restored'),d.phase FROM `+tc.table+` d JOIN activity a ON a.target=d.id
 WHERE d.id=? AND d.version=? AND a.actor='@worker'`, job, tc.alarm, id, version)
				must(t, err)
				if !ok || len(rows) != 1 || rows[0][0] != want || rows[0][1] != want || rows[0][2] != alarms {
					t.Errorf("want %s, alarms=%s, got %v", want, alarms, rows)
				} else if want == "succeeded" && rows[0][3] != "1" {
					t.Error("missing restored sample", rows)
				}
			}
			must(t, backup.Alarm(c.db, job, tc.alarm, "既有演练告警"))
			// Mutate only this fixture, at the transition from verification to sampling.
			must(t, c.db.Exec("CREATE TRIGGER drift AFTER UPDATE OF phase ON "+tc.table+
				" WHEN OLD.state='running' AND NEW.state='running' BEGIN "+tc.change+"; END"))
			run("failed", "1")
			must(t, c.db.Exec("DROP TRIGGER drift"))
			must(t, c.db.Exec(tc.repair, version))
			run("succeeded", "0")
			if tc.lane == copyLane {
				must(t, c.db.Exec(`CREATE TRIGGER warn_during_drill AFTER UPDATE OF phase ON replica_drills
 WHEN OLD.state='running' AND NEW.state='running' BEGIN
 INSERT INTO incidents(job,kind,opened) SELECT r.job,'readback-'||v.id,unixepoch()
 FROM copies v JOIN replicas r ON r.id=v.replica WHERE v.origin=NEW.version; END`))
				run("failed", "1")
				must(t, c.db.Exec("DROP TRIGGER warn_during_drill"))
				must(t, c.db.Exec("UPDATE incidents SET closed=unixepoch() WHERE job=? AND kind LIKE 'readback-%'", job))
				run("succeeded", "0")
			}
		})
	}
}
