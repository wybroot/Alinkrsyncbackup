package console

import (
	"alinkbackup/internal/backup"
	"alinkbackup/internal/catalog"
	"crypto/rand"
	"encoding/json"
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
	report, err := backup.Recover(t.Context(), dest, "", archive, key)
	must(t, err)
	if report.Added != 1 {
		t.Fatal(report)
	}
	db, err := catalog.Open(filepath.Join(dest, "catalog.db"), false)
	must(t, err)
	defer db.Close()
	for _, q := range []string{"SELECT 1 FROM replica_cleanup WHERE state IN ('waiting','deleting')", "SELECT 1 FROM copies WHERE state='retiring'", "SELECT 1 FROM plans WHERE due>0", "SELECT 1 FROM queue WHERE state='queued'", "SELECT 1 FROM accounts WHERE role!='disabled'", "SELECT 1 FROM protection WHERE locked=0 OR expires!=0"} {
		rows, err := db.Query(q)
		must(t, err)
		if len(rows) > 0 {
			t.Fatal(q)
		}
	}
	_, err = loadSources(filepath.Join(dest, "sources.json"))
	must(t, err)
}
