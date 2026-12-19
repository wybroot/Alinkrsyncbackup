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
