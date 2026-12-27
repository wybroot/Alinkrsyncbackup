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

func TestReplicaCleanup(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	rep := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	path := "replicas/" + rep + "/"
	op := f.login(t, "staff", "operator", "web")
	run := func() string {
		a.key = token()
		id := a.post(t, "jobs/"+job+"/runs", "{}")
		_, e := f.c.runOne(t.Context())
		must(t, e)
		_, e = f.c.copyOne(t.Context())
		must(t, e)
		return id
	}
	old, newest := run(), run()
	preview := func(in action) replicaPreview {
		b, e := json.Marshal(in)
		must(t, e)
		var v replicaPreview
		must(t, json.Unmarshal([]byte(a.call(t, "POST", path+"retention", string(b), 200)), &v))
		return v
	}
	p := &replicaPolicy{Enabled: true, Recent: 1}
	proposed := preview(action{ReplicaPolicy: p})
	a.call(t, "POST", path+"retention", `{"ReplicaPolicy":{"Enabled":true,"Recent":1},"Token":"`+proposed.Token+`"}`, 200)
	request := func() {
		v := preview(action{})
		b, _ := json.Marshal(action{Origin: old, Name: old, Token: v.Token, Reason: "验证副本过期"})
		op.call(t, "POST", path+"cleanup", string(b), 403)
		a.call(t, "POST", path+"cleanup", string(b), 200)
		a.call(t, "POST", path+"cleanup", string(b), 403)
	}
	earliest := time.Now().Add(24 * time.Hour)
	request()
	a.call(t, "POST", "copies/1/verify", "{}", 403)
	var result record
	must(t, json.Unmarshal([]byte(a.call(t, "POST", path+"inspections/run", "{}", 200)), &result))
	if result["count"] != "1" || result["skipped"] != "1" {
		t.Fatal(result)
	}
	if more, e := f.c.copyOne(t.Context()); e != nil || !more {
		t.Fatal(more, e)
	}
	view := preview(action{})
	point := view.Versions[1]
	if point.Cleanup != "waiting" || time.Unix(point.Due, 0).Before(earliest) {
		t.Fatal(point)
	}
	if more, e := f.c.cleanupOne(t.Context()); more || e != nil {
		t.Fatal(more, e)
	}
	cancel, _ := json.Marshal(action{Origin: old, Token: point.Ticket})
	a.call(t, "POST", path+"cancel-cleanup", string(cancel), 200)
	request()
	a.call(t, "POST", path+"cancel-cleanup", string(cancel), 403)
	due := func() {
		must(t, f.c.db.Exec("UPDATE replica_cleanup SET due=unixepoch()-1"))
		more, e := f.c.cleanupOne(t.Context())
		must(t, e)
		if !more {
			t.Fatal("cleanup did not run")
		}
	}
	a.post(t, "versions/"+old+"/lock", "{}")
	due()
	if preview(action{}).Versions[1].Cleanup != "blocked" {
		t.Fatal("lock ignored")
	}
	guardAction(t, a, old, "unlock", 0, 200)
	request()
	// Both ledger records agree, but an invalid timestamp after approval
	// must still block deletion and require a new application.
	updateTime := func(value string) {
		t.Helper()
		must(t, f.c.db.Exec("UPDATE protection SET data_time=? WHERE id=?", value, newest))
		must(t, f.c.db.Exec("UPDATE copies SET data_time=? WHERE origin=?", value, newest))
	}
	original := preview(action{}).Versions[0].DataTime
	updateTime("invalid")
	due()
	for _, d := range preview(action{}).Versions {
		if d.Candidate || d.Origin == old && (d.Cleanup != "blocked" || !strings.Contains(d.Detail, "时间异常")) {
			t.Fatal(d)
		}
	}
	if _, e := os.Stat(filepath.Join(target.Root, old+".commit")); e != nil {
		t.Fatal(e)
	}
	updateTime(original)
	// A plausible timestamp can agree in both tables and preserve the
	// apparent order, but still disagree with the signed remote record.
	for _, i := range []int{0, 1} {
		d := preview(action{}).Versions[i]
		request()
		when, e := time.Parse(time.RFC3339Nano, d.DataTime)
		must(t, e)
		change := func(value string) {
			must(t, f.c.db.Exec("UPDATE protection SET data_time=? WHERE id=?", value, d.Origin))
			must(t, f.c.db.Exec("UPDATE copies SET data_time=? WHERE origin=?", value, d.Origin))
		}
		change(when.Add(-time.Nanosecond).Format(time.RFC3339Nano))
		due()
		after := preview(action{})
		if len(after.Versions) != 2 || after.Versions[1].Cleanup != "blocked" || !strings.Contains(after.Versions[1].Detail, "时间") {
			t.Fatal("signed time mismatch accepted", i, after)
		}
		for _, id := range []string{old, newest} {
			_, e = os.Stat(filepath.Join(target.Root, id+".commit"))
			must(t, e)
		}
		change(d.DataTime)
	}
	request()
	keep := filepath.Join(target.Root, newest+".commit")
	must(t, os.Rename(keep, keep+".offline"))
	due()
	if preview(action{}).Versions[1].Cleanup != "blocked" {
		t.Fatal("missing newer copy ignored")
	}
	must(t, os.Rename(keep+".offline", keep))
	request()
	must(t, os.Rename(target.Root, target.Root+".offline"))
	due()
	blocked := preview(action{}).Versions[1]
	if blocked.Cleanup != "blocked" || blocked.Ticket == point.Ticket {
		t.Fatal(blocked)
	}
	must(t, os.Rename(target.Root+".offline", target.Root))
	if more, e := f.c.cleanupOne(t.Context()); more || e != nil {
		t.Fatal("unexpected automatic retry", e)
	}
	if _, e := os.Stat(filepath.Join(target.Root, old+".commit")); e != nil {
		t.Fatal(e)
	}
	risk := func(who *client) bool {
		var view struct{ Health healthView }
		must(t, json.Unmarshal([]byte(who.call(t, "GET", "dashboard?health=1", "", 200)), &view))
		for _, r := range view.Health.Risks {
			if r["area"] == "replica" && r["job"] == job && r["location"] == "vault" && strings.Contains(r["message"], "清理已停止") {
				return true
			}
		}
		return false
	}
	if !risk(a) || risk(op) {
		t.Fatal("unexpected cleanup risk visibility")
	}
	cancelBlocked, _ := json.Marshal(action{Origin: old, Token: blocked.Ticket})
	op.call(t, "POST", path+"cancel-cleanup", string(cancelBlocked), 403)
	a.call(t, "POST", path+"cancel-cleanup", string(cancel), 403)
	a.call(t, "POST", path+"cancel-cleanup", string(cancelBlocked), 200)
	if risk(a) || preview(action{}).Versions[1].Cleanup != "canceled" {
		t.Fatal("blocked cleanup did not clear")
	}
	request()
	if renewed := preview(action{}).Versions[1]; renewed.Due < now()+86380 || renewed.Ticket == blocked.Ticket {
		t.Fatal(renewed)
	}
	a.call(t, "POST", path+"cancel-cleanup", string(cancelBlocked), 403)
	// Fail the final accounting transaction after the files have gone.
	must(t, f.c.db.Exec("CREATE TRIGGER stop_cleanup BEFORE UPDATE OF state ON copies WHEN NEW.state='expired' BEGIN SELECT RAISE(ABORT,'interrupt'); END"))
	must(t, f.c.db.Exec("UPDATE replica_cleanup SET due=unixepoch()-1"))
	if _, e := f.c.cleanupOne(t.Context()); e == nil {
		t.Fatal("missing interruption")
	}
	if _, e := os.Stat(filepath.Join(target.Root, old+".commit")); !os.IsNotExist(e) {
		t.Fatal("old commit survived", e)
	}
	must(t, f.c.db.Exec("DROP TRIGGER stop_cleanup"))
	f.c.Close()
	var e error
	f.c, e = Open(t.Context(), f.state, f.path, f.c.store)
	must(t, e)
	f.c.targets = map[string]backup.Target{"vault": target}
	due()
	rows, e := f.c.db.Query("SELECT c.state,x.state,x.manifest FROM copies c JOIN replica_cleanup x ON x.copy=c.id")
	must(t, e)
	if len(rows) != 1 || rows[0][0] != "expired" || rows[0][1] != "done" || rows[0][2] != "" {
		t.Fatal(rows)
	}
	_, e = target.ReadArchive(t.Context(), filepath.Join(f.state, "config.json"), newest, filepath.Join(t.TempDir(), "restored"), false)
	must(t, e)
	_, _, e = f.c.store.Verify(t.Context(), old)
	must(t, e)
}
