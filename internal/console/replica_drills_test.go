package console

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReplicaDrillOffline(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	rid := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	path := "replicas/" + rid + "/drills/"
	plan := `{"Drill":{"Days":1,"Samples":4,"MiB":2}}`
	other := f.login(t, "elsewhere", "operator", "db")
	other.call(t, "POST", path+"run", "{}", 403)
	staff := f.login(t, "staff", "operator", "web")
	staff.call(t, "POST", path+"plan", plan, 403)
	a.post(t, path+"plan", plan)
	c := f.c
	run := func(want string) {
		t.Helper()
		more, err := c.runDrillLane(t.Context(), copyLane)
		must(t, err)
		if !more {
			t.Fatal("missing replica drill")
		}
		rows, err := c.db.Query("SELECT state,phase FROM replica_drills ORDER BY rowid DESC LIMIT 1")
		must(t, err)
		if rows[0][0] != want {
			t.Fatal(rows)
		}
		leftover, err := filepath.Glob(filepath.Join(f.state, "replica-drill-*"))
		must(t, err)
		if len(leftover) != 0 {
			t.Fatal(leftover)
		}
	}
	staff.post(t, path+"run", "{}")
	run("failed")
	must(t, os.WriteFile(filepath.Join(f.src, "file2"), []byte("keep"), 0600))
	version := a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := c.runOne(t.Context())
	must(t, err)
	_, err = c.copyOne(t.Context())
	must(t, err)
	must(t, os.Rename(c.store.Pool, c.store.Pool+"-offline"))
	must(t, os.Rename(f.src, f.src+"-offline"))
	must(t, c.db.Exec("UPDATE drill_plans SET due=0"))
	must(t, c.db.Exec("UPDATE replica_drill_plans SET due=unixepoch()-1"))
	must(t, c.schedule(now()))
	first := staff.post(t, path+"run", "{}")
	if first == "" || first != a.post(t, path+"run", "{}") {
		t.Fatal("queue duplicate")
	}
	primary := a.post(t, "jobs/"+job+"/drills/run", "{}")
	if primary == first {
		t.Fatal("merged distinct locations")
	}
	run("succeeded")
	var data struct{ Drills, DrillPlans, Jobs []record }
	raw := staff.call(t, "GET", "dashboard?drills=1", "", 200)
	must(t, json.Unmarshal([]byte(raw), &data))
	if len(data.DrillPlans) != 2 || data.Jobs[0]["lastDrill"] != "" || data.DrillPlans[1]["lastDrill"] == "" {
		t.Fatal(data.DrillPlans)
	}
	found := false
	for _, r := range data.Drills {
		if r["id"] == first && r["actor"] == "@timer" && r["target"] == "vault" && r["version"] == version && strings.Contains(r["report"], `"Restored":2`) {
			found = true
		}
	}
	if !found || strings.Contains(other.call(t, "GET", "dashboard?drills=1", "", 200), rid) {
		t.Fatal("report mismatch")
	}
	parts, err := filepath.Glob(filepath.Join(target.Root, "*.bin"))
	must(t, err)
	if len(parts) != 1 {
		t.Fatal(parts)
	}
	original, err := os.ReadFile(parts[0])
	must(t, err)
	must(t, os.WriteFile(parts[0], make([]byte, len(original)), 0600))
	a.post(t, path+"run", "{}")
	run("failed")
	check := func(want string) {
		t.Helper()
		rows, err := c.db.Query("SELECT count(*) FROM alarms WHERE job=? AND kind='drill-vault'", job)
		must(t, err)
		if rows[0][0] != want {
			t.Fatal("wrong alarm count", rows)
		}
	}
	check("1")
	must(t, os.WriteFile(parts[0], original, 0600))
	a.post(t, path+"run", "{}")
	run("succeeded")
	check("0")
}
