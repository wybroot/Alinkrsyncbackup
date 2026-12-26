package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrimaryPlanOptions(t *testing.T) {
	f := setupWithPrimary(t, "cold")
	a := f.login(t, "boss", "admin", "")
	job := a.job(t)
	ops := f.login(t, "ops", "operator", "web")
	must(t, os.WriteFile(filepath.Join(f.src, "草稿.tmp"), []byte("x"), 0600))
	path := "jobs/" + job
	opts := backup.PlanOptions{Primary: "cold", RsyncKiB: 1024, BackupHours: 3, Exclude: []string{"*.tmp"}}
	encode := func(x any) string { b, e := json.Marshal(x); must(t, e); return string(b) }
	payload := func(o backup.PlanOptions) string {
		return encode(action{Token: lifecycleFor(t, a, job).Token, Options: &o})
	}
	body := payload(opts)
	sample := encode(action{Host: "web", Options: &opts})
	ops.call(t, "POST", "jobs/sample", sample, 403)
	ops.call(t, "PUT", path+"/options", body, 403)
	raw := a.call(t, "POST", "jobs/sample", sample, 200)
	if !strings.Contains(raw, `"Included":["报告"]`) || !strings.Contains(raw, `"Excluded":["草稿.tmp"]`) {
		t.Fatal(raw)
	}
	for _, bad := range []backup.PlanOptions{{Primary: "fake"}, {Exclude: []string{"../bad"}}, {RsyncKiB: -1}, {BackupHours: 169}} {
		a.call(t, "PUT", path+"/options", payload(bad), 403)
	}
	a.call(t, "PUT", path+"/options", body, 200)
	a.call(t, "PUT", path+"/options", body, 403)
	id := a.post(t, path+"/runs", "{}")
	a.call(t, "PUT", path+"/options", payload(backup.PlanOptions{}), 403)
	pinned, e := f.c.readOptions("SELECT body FROM run_options WHERE run=?", id)
	must(t, e)
	if encode(pinned) != encode(opts) {
		t.Fatal(pinned)
	}
	ok, e := f.c.runOne(t.Context())
	must(t, e)
	if !ok {
		t.Fatal("not run")
	}
	var results struct{ Runs []record }
	must(t, json.Unmarshal([]byte(a.call(t, "GET", "dashboard", "", 200)), &results))
	if len(results.Runs) != 1 {
		t.Fatal(results)
	}
	metrics := results.Runs[0]
	for k, want := range map[string]string{"entries": "1", "bytes": "11", "rate": "1024", "hours": "3", "primary": "cold", "estimateExit": "0", "transferExit": "0"} {
		if metrics[k] != want {
			t.Fatal(k, metrics)
		}
	}
	v, _, e := f.c.store.Verify(t.Context(), id)
	must(t, e)
	if v.Primary != "cold" || v.Entries != 1 {
		t.Fatal(v)
	}
	if raw := a.call(t, "GET", "dashboard?history=1", "", 200); !strings.Contains(raw, `"primary":"cold"`) || strings.Contains(raw, filepath.Dir(f.src)) {
		t.Fatal("wrong primary or leaked root")
	}
	a.call(t, "PUT", path+"/options", payload(backup.PlanOptions{}), 200)
	a.key = token()
	id2 := a.post(t, path+"/runs", "{}")
	_, e = f.c.runOne(t.Context())
	must(t, e)
	v, _, e = f.c.store.Verify(t.Context(), id2)
	must(t, e)
	if v.Primary != "" || v.Entries != 2 {
		t.Fatal(v)
	}
	_, _, e = f.c.store.Verify(t.Context(), id)
	must(t, e)
	wizard := action{Name: "secondary", Host: "web", Cron: "0 2 * * *", Zone: "UTC", Setup: &jobSetup{Options: &opts}}
	ops.call(t, "POST", "jobs/preview", encode(wizard), 403)
	a.call(t, "POST", "jobs/preview", encode(wizard), 200)
	newjob := a.post(t, "jobs", encode(wizard))
	if got := lifecycleFor(t, a, newjob).Config.Options; encode(got) != encode(opts) {
		t.Fatal(got)
	}
}

func TestPlanSettingsPriority(t *testing.T) {
	for _, tc := range []struct{ global, job, hours, rate, wantHours int }{
		{0, 0, 0, 0, 6}, {1024, 0, 1, 1024, 1}, {0, 2048, 7, 2048, 7}, {1024, 4096, 0, 1024, 6}, {1024, 512, 3, 512, 3},
	} {
		settings := runtimeSettings{RsyncKiB: tc.global, BackupHours: 6, CopyKiB: 123}
		got := effectivePlanSettings(settings, backup.PlanOptions{RsyncKiB: tc.job, BackupHours: tc.hours})
		if got.RsyncKiB != tc.rate || got.BackupHours != tc.wantHours || got.CopyKiB != 123 {
			t.Fatal(tc, got)
		}
	}
}

func TestOfflineBackupReasons(t *testing.T) {
	f := setupWithPrimary(t, "cold")
	c := f.c
	a := f.login(t, "boss", "admin", "")
	job := a.job(t)
	run := func(reason string) {
		t.Helper()
		a.key = token()
		id := a.post(t, "jobs/"+job+"/runs", "{}")
		ok, e := c.runOne(t.Context())
		must(t, e)
		if !ok {
			t.Fatal("not run")
		}
		result := a.call(t, "GET", "runs/"+id, "", 200)
		if !strings.Contains(result, reason) || strings.Contains(result, filepath.Dir(f.src)) {
			t.Fatal(result)
		}
		if reason != "succeeded" {
			rows, e := c.db.Query("SELECT message FROM alarms WHERE job=? AND kind='backup'", job)
			must(t, e)
			if len(rows) != 1 || !strings.Contains(rows[0][0], reason) || strings.Contains(rows[0][0], filepath.Dir(f.src)) {
				t.Fatal(rows)
			}
		}
	}
	run("succeeded")
	root := c.store.Pool
	must(t, os.Rename(root, root+".offline"))
	run("备份目标主池不可用")
	raw, e := json.Marshal(action{Token: lifecycleFor(t, a, job).Token, Options: &backup.PlanOptions{Primary: "cold"}})
	must(t, e)
	a.call(t, "PUT", "jobs/"+job+"/options", string(raw), 200)
	run("上一份可用版本所在主池不可用")
	must(t, os.Rename(root+".offline", root))
	run("succeeded")
	rows, e := c.db.Query("SELECT message FROM alarms WHERE job=? AND kind='backup'", job)
	must(t, e)
	if len(rows) != 0 {
		t.Fatal(rows)
	}
}
