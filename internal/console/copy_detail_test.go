package console

import (
	"alinkbackup/internal/backup"
	"context"
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type copyDetailResponse struct {
	Copy     record
	Attempts []record
}

func readCopyDetail(t *testing.T, a *client, id string) copyDetailResponse {
	t.Helper()
	var d copyDetailResponse
	must(t, json.Unmarshal([]byte(a.call(t, "GET", "copies/"+id, "", 200)), &d))
	return d
}

func TestCopyAttempts(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	rep := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	origin := a.post(t, "jobs/"+job+"/runs", "{}")
	_, e := f.c.runOne(t.Context())
	must(t, e)
	rows, e := f.c.db.Query("SELECT id FROM copies")
	must(t, e)
	id := rows[0][0]
	path := "copies/" + id
	other := a.post(t, "jobs", strings.Replace(planBody, "文档备份", "第二任务", 1))
	f.login(t, "other", "operator", "job:"+other).call(t, "GET", path, "", 403)
	f.login(t, "reader", "restorer", "job:"+job).call(t, "GET", path, "", 403)
	op := f.login(t, "limited", "operator", "job:"+job)
	d := readCopyDetail(t, op, id)
	if len(d.Attempts) != 0 || d.Copy["origin"] != origin {
		t.Fatal(d)
	}
	offline := filepath.Join(t.TempDir(), "offline")
	must(t, os.Rename(target.Root, offline))
	run := func() {
		t.Helper()
		more, e := f.c.copyOne(t.Context())
		must(t, e)
		if !more {
			t.Fatal("no copy attempt")
		}
	}
	run()
	must(t, os.Rename(offline, target.Root))
	op.call(t, "POST", path+"/retry", "{}", 200)
	run()
	op.call(t, "POST", path+"/verify", "{}", 200)
	run()
	audit := f.login(t, "auditor", "auditor", "*")
	d = readCopyDetail(t, audit, id)
	if d.Copy["state"] != "succeeded" || len(d.Attempts) != 3 || d.Attempts[0]["kind"] != "verify" || d.Attempts[1]["kind"] != "copy" || d.Attempts[1]["state"] != "succeeded" || d.Attempts[2]["state"] != "failed" {
		t.Fatal(d)
	}
	for _, r := range d.Attempts {
		if r["started"] == "" || r["ended"] == "" || r["phase"] == "" || r["result"] == "" || strings.Contains(r["result"], target.Root) {
			t.Fatal(r)
		}
	}
	// Simulate interruption between committing the start and recording a result.
	must(t, f.c.startInspection(token(), job, origin, rep, "vault", "digest", "2", "定期"))
	must(t, f.c.db.Exec("UPDATE copies SET state='running',attempts=4,phase='读回 50%' WHERE id=?", id))
	must(t, f.c.db.Exec(`INSERT INTO copy_attempts(copy,attempt,kind,started,rate,hours,state,phase) VALUES(?,4,'verify',unixepoch(),128,5,'running','预检')`, id))
	f.c.Close()
	f.c, e = Open(t.Context(), f.state, f.path, f.c.store)
	must(t, e)
	f.handler = f.c.Handler()
	d = readCopyDetail(t, f.login(t, "boss", "admin", ""), id)
	r := d.Attempts[0]
	if r["state"] != "interrupted" || r["ended"] != "" || r["phase"] != "读回 50%" || d.Copy["state"] != "queued" {
		t.Fatal(d)
	}
	checkAuditCount(t, f.c, "@replica", "中断", origin, "failed", 1)
	checkAuditCount(t, f.c, "@replica", "复核", origin, "failed", 1)
	f.c.targets = map[string]backup.Target{"vault": target}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	more, err := f.c.copyOne(ctx)
	must(t, err)
	if !more {
		t.Fatal("missing requeued verification")
	}
	checkAuditCount(t, f.c, "@replica", "服务停止", origin, "failed", 1)
}

func TestParallelBackupCancelKeepsCopy(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	payload := make([]byte, 512<<10)
	_, e := rand.Read(payload)
	must(t, e)
	must(t, os.WriteFile(filepath.Join(f.src, "payload"), payload, 0600))
	origin := a.post(t, "jobs/"+job+"/runs", "{}")
	_, e = f.c.runOne(t.Context())
	must(t, e)
	rows, e := f.c.db.Query("SELECT id FROM copies WHERE origin=?", origin)
	must(t, e)
	id := rows[0][0]
	must(t, os.WriteFile(filepath.Join(f.src, "added"), payload, 0600))
	a.key = token()
	run := a.post(t, "jobs/"+job+"/runs", "{}")
	apply := func(base int64, rate, hours int) {
		t.Helper()
		v := runtimeSettings{Concurrency: 2, RsyncKiB: 32, BackupHours: 1, CopyKiB: rate, CopyHours: hours}
		body, e := json.Marshal(settingsRequest{Base: base, Values: &v, Current: "test-password"})
		must(t, e)
		a.call(t, "POST", "settings/apply", string(body), 200)
	}
	apply(1, 128, 3)
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	primary, copyDone := make(chan struct{}), make(chan struct{})
	var primaryErr, copyErr error
	go func() { defer close(primary); _, primaryErr = f.c.runOne(ctx) }()
	go func() { defer close(copyDone); _, copyErr = f.c.copyOne(ctx) }()
	defer func() { cancel(); <-primary; <-copyDone }()
	for {
		d := readCopyDetail(t, a, id)
		var detail struct{ Run record }
		must(t, json.Unmarshal([]byte(a.call(t, "GET", "runs/"+run, "", 200)), &detail))
		if d.Copy["state"] == "running" && strings.HasPrefix(detail.Run["phase"], "传输") {
			if len(d.Attempts) != 1 || d.Attempts[0]["phase"] != d.Copy["phase"] {
				t.Fatal(d)
			}
			break
		}
		select {
		case <-primary:
			t.Fatal("primary ended early", primaryErr, detail)
		case <-copyDone:
			t.Fatal("copy ended early", copyErr, d)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(30 * time.Millisecond):
		}
	}
	a.call(t, "POST", "runs/"+run+"/cancel", "{}", 200)
	<-primary
	must(t, primaryErr)
	apply(2, 0, 7)
	d := readCopyDetail(t, a, id)
	if d.Copy["state"] != "running" || d.Attempts[0]["rate"] != "128" || d.Attempts[0]["hours"] != "3" {
		t.Fatal(d)
	}
	<-copyDone
	must(t, copyErr)
	rows, e = f.c.db.Query("SELECT state,(SELECT count(*) FROM copies) FROM queue WHERE id=?", run)
	must(t, e)
	if rows[0][0] != "canceled" || rows[0][1] != "1" {
		t.Fatal(rows)
	}
	d = readCopyDetail(t, a, id)
	if d.Copy["state"] != "succeeded" || d.Copy["origin"] != origin || d.Copy["checked"] == "0" {
		t.Fatal(d)
	}
	dest := filepath.Join(t.TempDir(), "restore")
	_, e = target.ReadArchive(t.Context(), filepath.Join(f.state, "config.json"), origin, dest, false)
	must(t, e)
	got, e := os.ReadFile(filepath.Join(dest, "payload"))
	must(t, e)
	if string(got) != string(payload) {
		t.Fatal("wrong replica payload")
	}
	if _, e = os.Stat(filepath.Join(dest, "added")); !os.IsNotExist(e) {
		t.Fatal("unpublished file restored")
	}
	a.call(t, "POST", "copies/"+id+"/verify", "{}", 200)
	_, e = f.c.copyOne(ctx)
	must(t, e)
	d = readCopyDetail(t, a, id)
	if len(d.Attempts) != 2 || d.Attempts[0]["state"] != "succeeded" || d.Attempts[0]["rate"] != "0" || d.Attempts[0]["hours"] != "7" || d.Attempts[1]["rate"] != "128" {
		t.Fatal(d)
	}
}

func TestCopyRestartAfterTargetPublication(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	origin := a.post(t, "jobs/"+job+"/runs", "{}")
	_, e := f.c.runOne(t.Context())
	must(t, e)
	// Fail the final catalog transaction after storage has confirmed the receipt.
	must(t, f.c.db.Exec(`CREATE TRIGGER lost_result BEFORE UPDATE OF state ON copies
	WHEN NEW.state='succeeded' BEGIN SELECT RAISE(ABORT,'lost result'); END`))
	if _, e = f.c.copyOne(t.Context()); e == nil || !strings.Contains(e.Error(), "lost result") {
		t.Fatal(e)
	}
	must(t, f.c.db.Exec("DROP TRIGGER lost_result"))
	receipt := filepath.Join(target.Root, origin+".commit")
	info, e := os.Stat(receipt)
	must(t, e)
	store := f.c.store
	for range 2 {
		f.c.Close()
		f.c, e = Open(t.Context(), f.state, f.path, store)
		must(t, e)
	}
	f.c.targets = map[string]backup.Target{"vault": target}
	f.handler = f.c.Handler()
	checkAuditCount(t, f.c, "@replica", "复制中断", origin, "failed", 1)
	root := store.Pool
	offline := filepath.Join(t.TempDir(), "offline")
	must(t, os.Rename(root, offline))
	defer func() { must(t, os.Rename(offline, root)) }()
	must(t, os.Remove(filepath.Join(f.src, "报告")))
	run := func(want bool) {
		t.Helper()
		more, err := f.c.copyOne(t.Context())
		must(t, err)
		if more != want {
			t.Fatalf("work %v expected %v", more, want)
		}
	}
	// A missing part cannot be mistaken for an absent receipt.
	parts, e := filepath.Glob(filepath.Join(target.Root, origin+"-*.bin"))
	must(t, e)
	if len(parts) != 1 {
		t.Fatal(parts)
	}
	must(t, os.Rename(parts[0], parts[0]+".saved"))
	run(true)
	rows, e := f.c.db.Query("SELECT id,state,phase,checked FROM copies WHERE origin=?", origin)
	must(t, e)
	if len(rows) != 1 || rows[0][1] != "failed" || !strings.Contains(rows[0][2], "分卷") || rows[0][3] != "0" {
		t.Fatal(rows)
	}
	id := rows[0][0]
	must(t, os.Rename(parts[0]+".saved", parts[0]))
	admin := f.login(t, "owner", "admin", "")
	admin.call(t, "POST", "copies/"+id+"/retry", "{}", 200)
	run(true)
	run(false)
	d := readCopyDetail(t, admin, id)
	if d.Copy["state"] != "succeeded" || d.Copy["checked"] == "0" || len(d.Attempts) != 3 || d.Attempts[2]["state"] != "interrupted" || d.Attempts[1]["state"] != "failed" || !strings.Contains(d.Attempts[0]["result"], "已补记成功") {
		t.Fatal(d)
	}
	after, e := os.Stat(receipt)
	must(t, e)
	if !os.SameFile(info, after) || !info.ModTime().Equal(after.ModTime()) {
		t.Fatal("receipt rewritten")
	}
	rows, e = f.c.db.Query("SELECT count(*) FROM replica_copy_facts WHERE copy=?", id)
	must(t, e)
	if rows[0][0] != "1" {
		t.Fatal(rows)
	}
	dest := filepath.Join(t.TempDir(), "recovered")
	_, e = target.ReadArchive(t.Context(), filepath.Join(f.state, "config.json"), origin, dest, false)
	must(t, e)
	data, e := os.ReadFile(filepath.Join(dest, "报告"))
	must(t, e)
	if string(data) != "secret file" {
		t.Fatal(string(data))
	}
}

// Two agreeing indexes are not independent evidence of the backup time.
// Test initial publication, recovery after a lost receipt and offline recheck.
func TestCopySignedTime(t *testing.T) {
	for _, mode := range []string{"publish", "reconcile", "recheck"} {
		t.Run(mode, func(t *testing.T) {
			f, a, job, target := replicaSetup(t)
			a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
			origin := a.post(t, "jobs/"+job+"/runs", "{}")
			_, e := f.c.runOne(t.Context())
			must(t, e)
			rows, e := f.c.db.Query("SELECT id,data_time FROM copies WHERE origin=?", origin)
			must(t, e)
			id, original := rows[0][0], rows[0][1]
			at, e := time.Parse(time.RFC3339Nano, original)
			must(t, e)
			setTime := func(value string) {
				t.Helper()
				must(t, f.c.db.Exec("UPDATE copies SET data_time=? WHERE id=?", value, id))
				must(t, f.c.db.Exec("UPDATE protection SET data_time=? WHERE id=?", value, origin))
			}
			run := func() {
				t.Helper()
				ok, e := f.c.copyOne(t.Context())
				must(t, e)
				if !ok {
					t.Fatal("not dispatched")
				}
			}
			path := "copies/" + id + "/"
			receipt := filepath.Join(target.Root, origin+".commit")
			var previous os.FileInfo
			switch mode {
			case "reconcile":
				must(t, f.c.db.Exec(`CREATE TRIGGER lose_ack BEFORE UPDATE OF state ON copies WHEN NEW.state='succeeded' BEGIN SELECT RAISE(ABORT,'lost receipt'); END`))
				if _, e = f.c.copyOne(t.Context()); e == nil || !strings.Contains(e.Error(), "lost receipt") {
					t.Fatal(e)
				}
				must(t, f.c.db.Exec("DROP TRIGGER lose_ack"))
				store := f.c.store
				f.c.Close()
				f.c, e = Open(t.Context(), f.state, f.path, store)
				must(t, e)
				f.c.targets = map[string]backup.Target{"vault": target}
				f.handler = f.c.Handler()
				a = f.login(t, "owner", "admin", "")
			case "recheck":
				run()
				a.call(t, "POST", path+"verify", "{}", 200)
			}
			if mode != "publish" {
				previous, e = os.Stat(receipt)
				must(t, e)
				pool := f.c.store.Pool
				must(t, os.Rename(pool, pool+".offline"))
				defer func() { must(t, os.Rename(pool+".offline", pool)) }()
			}
			must(t, os.Rename(f.src, f.src+".offline"))
			setTime(at.Add(-time.Nanosecond).Format(time.RFC3339Nano))
			run()
			d := readCopyDetail(t, a, id)
			if d.Copy["state"] != "failed" || !strings.Contains(d.Copy["phase"], "时间") || d.Attempts[0]["state"] != "failed" {
				t.Fatalf("time mismatch accepted: %s %s", d.Copy["state"], d.Copy["phase"])
			}
			if mode == "publish" {
				if _, e := os.Stat(receipt); !os.IsNotExist(e) {
					t.Fatal("misdated receipt published", e)
				}
			}
			setTime(at.In(time.FixedZone("UTC+8", 8*3600)).Format(time.RFC3339Nano))
			a.call(t, "POST", path+"retry", "{}", 200)
			run()
			d = readCopyDetail(t, a, id)
			if d.Copy["state"] != "succeeded" || d.Attempts[0]["state"] != "succeeded" {
				t.Fatal(d.Copy["phase"])
			}
			after, e := os.Stat(receipt)
			must(t, e)
			if previous != nil && (!os.SameFile(previous, after) || !previous.ModTime().Equal(after.ModTime())) {
				t.Fatal("existing receipt replaced")
			}
		})
	}
}

func TestCopyChangedDuringTransfer(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	origin := a.post(t, "jobs/"+job+"/runs", "{}")
	_, e := f.c.runOne(t.Context())
	must(t, e)
	// Change both records after the worker has already read the pinned
	// point. The remote receipt is valid, the altered local record is not.
	must(t, f.c.db.Exec(`CREATE TRIGGER drift AFTER UPDATE OF state ON copies
	WHEN NEW.state='running' BEGIN
	 UPDATE copies SET bytes=bytes+1 WHERE id=NEW.id;
	 UPDATE snapshots SET bytes=bytes+1 WHERE id=NEW.origin;
	END`))
	_, e = f.c.copyOne(t.Context())
	must(t, e)
	must(t, f.c.db.Exec("DROP TRIGGER drift"))
	info, e := os.Stat(filepath.Join(target.Root, origin+".commit"))
	must(t, e)
	rows, e := f.c.db.Query("SELECT id,state,checked,(SELECT count(*) FROM replica_copy_facts) FROM copies")
	must(t, e)
	if len(rows) != 1 || strings.Join(rows[0][1:], ",") != "failed,0,0" {
		t.Fatal(rows)
	}
	id := rows[0][0]
	retry := func() copyDetailResponse {
		t.Helper()
		a.call(t, "POST", "copies/"+id+"/retry", "{}", 200)
		_, err := f.c.copyOne(t.Context())
		must(t, err)
		return readCopyDetail(t, a, id)
	}
	if d := retry(); d.Copy["state"] != "failed" || !strings.Contains(d.Copy["phase"], "字节数") {
		t.Fatal(d.Copy["state"], d.Copy["phase"])
	}
	must(t, f.c.db.Exec("UPDATE copies SET bytes=bytes-1 WHERE id=?", id))
	must(t, f.c.db.Exec("UPDATE snapshots SET bytes=bytes-1 WHERE id=?", origin))
	if d := retry(); d.Copy["state"] != "succeeded" || len(d.Attempts) != 3 {
		t.Fatal(d.Copy["state"], len(d.Attempts))
	}
	after, e := os.Stat(filepath.Join(target.Root, origin+".commit"))
	must(t, e)
	if !os.SameFile(info, after) || !info.ModTime().Equal(after.ModTime()) {
		t.Fatal("retry overwrote published archive")
	}
}
