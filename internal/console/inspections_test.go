package console

import (
	"encoding/json"
	"os"
	"path/filepath"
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

func TestInterruptedInspection(t *testing.T) {
	f := setup(t)
	a := f.login(t, "owner", "admin", "")
	job := a.job(t)
	must(t, f.c.startInspection(token(), job, token(), "", "", "digest", "2", "定期"))
	f.c.Close()
	var err error
	f.c, err = Open(t.Context(), f.state, f.path, f.c.store)
	must(t, err)
	f.handler = f.c.Handler()
	a = f.login(t, "owner", "admin", "")
	v := inspectionsFor(t, a)
	if len(v.Inspections) != 1 || v.Inspections[0]["state"] != "interrupted" {
		t.Fatal(v)
	}
}
