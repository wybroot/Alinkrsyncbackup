package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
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
	// A lock can be acquired and released entirely between worker ticks.
	// The original application must not revive after an explicit unlock.
	op.post(t, "versions/"+old+"/lock", "{}")
	if d := preview(action{}).Versions[1]; d.Cleanup != "blocked" || !strings.Contains(d.Detail, "锁定") {
		t.Errorf("waiting application survived lock: %s %s", d.Cleanup, d.Detail)
	}
	guardAction(t, a, old, "unlock", 0, 200)
	checkAuditCount(t, f.c, "@replica", "清理已停止", old, "recorded", 1)
	must(t, f.c.db.Exec("UPDATE replica_cleanup SET due=unixepoch()-1"))
	if more, err := f.c.cleanupOne(t.Context()); more || err != nil {
		t.Fatalf("old application ran after unlock: ran=%t err=%v", more, err)
	}
	for _, id := range []string{old, newest} {
		_, err := os.Stat(filepath.Join(target.Root, id+".commit"))
		must(t, err)
	}
	earliest = time.Now().Add(24 * time.Hour)
	request()
	if d := preview(action{}).Versions[1]; d.Cleanup != "waiting" || time.Unix(d.Due, 0).Before(earliest) {
		t.Fatal("new application did not restart the waiting period", d)
	}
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
	checkAuditCount(t, f.c, "@replica", "清理已停止", old, "failed", 1)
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
	// A successful copy cannot have been checked before its data existed.
	// An already waiting application must stop even when both receipts exist.
	request()
	keeper := preview(action{}).Versions[0]
	when, err := time.Parse(time.RFC3339Nano, keeper.DataTime)
	must(t, err)
	must(t, f.c.db.Exec("UPDATE copies SET checked=? WHERE origin=?", stamp(when.Unix()-1), newest))
	due()
	blockedClock := preview(action{})
	if blockedClock.Versions[1].Cleanup != "blocked" || !strings.Contains(blockedClock.Versions[0].Reason, "校验时间") {
		t.Fatal("invalid keeper check time allowed removal", blockedClock.Versions)
	}
	for _, id := range []string{old, newest} {
		_, err = os.Stat(filepath.Join(target.Root, id+".commit"))
		must(t, err)
	}
	must(t, f.c.db.Exec("UPDATE copies SET checked=? WHERE origin=?", stamp(keeper.Checked), newest))
	// A later successful verification cannot make an impossible publication
	// time valid. Do not use the affected copy as a keeper at the deadline.
	request()
	setPublication := func(at int64) {
		t.Helper()
		must(t, f.c.db.Exec("UPDATE replica_copy_facts SET published=? WHERE copy=(SELECT id FROM copies WHERE origin=?)", stamp(at), newest))
	}
	setPublication(when.Unix() - 1)
	due()
	if got := preview(action{}); got.Versions[1].Cleanup != "blocked" || !strings.Contains(got.Versions[0].Reason, "发布时间异常") {
		t.Fatal("invalid publication allowed removal", got.Versions)
	}
	for _, id := range []string{old, newest} {
		_, err = os.Stat(filepath.Join(target.Root, id+".commit"))
		must(t, err)
	}
	setPublication(keeper.Published)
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
	checkAuditCount(t, f.c, "boss", "撤销副本清理", old, "canceled", 2)
	checkAuditCount(t, f.c, "@replica", "副本清理完成", old, "succeeded", 1)
	_, e = target.ReadArchive(t.Context(), filepath.Join(f.state, "config.json"), newest, filepath.Join(t.TempDir(), "restored"), false)
	must(t, e)
	_, _, e = f.c.store.Verify(t.Context(), old)
	must(t, e)
}

// A read-only mount can leave a durable intent with the original commit
// still published. Retrying that intent must not remove the last good copy.
func TestReplicaCleanupRetryBeforeUnlink(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	rep := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	run := func() backup.CopyPoint {
		t.Helper()
		a.key = token()
		id := a.post(t, "jobs/"+job+"/runs", "{}")
		_, e := f.c.runOne(t.Context())
		must(t, e)
		_, e = f.c.copyOne(t.Context())
		must(t, e)
		rows, e := f.c.db.Query("SELECT digest,data_time,bytes FROM copies WHERE origin=?", id)
		must(t, e)
		if len(rows) != 1 {
			t.Fatal(rows)
		}
		size, e := strconv.ParseInt(rows[0][2], 10, 64)
		must(t, e)
		return backup.CopyPoint{ID: id, Digest: rows[0][0], DataTime: rows[0][1], Bytes: size}
	}
	old, keep := run(), run()
	manifest, e := target.PrepareRemoval(t.Context(), f.c.store.Config, job, old, keep)
	must(t, e)
	must(t, f.c.db.Exec("INSERT INTO replica_cleanup(copy,ticket,state,due,manifest) VALUES(1,?,'deleting',0,?)", token(), manifest))
	must(t, f.c.db.Exec("UPDATE copies SET state='retiring' WHERE id=1"))
	must(t, f.c.db.Exec("UPDATE replica_cleanup SET detail=? WHERE copy=1", cleanupStarted))
	op := f.login(t, "staff", "operator", "web")
	checkRetry := func(want bool) {
		t.Helper()
		for _, who := range []*client{a, op} {
			var view struct{ Health healthView }
			must(t, json.Unmarshal([]byte(who.call(t, "GET", "dashboard?health=1", "", 200)), &view))
			found := false
			for _, r := range view.Health.Risks {
				if r["area"] == "replica" && r["job"] == job && r["location"] == "vault" && strings.Contains(r["message"], "清理未完成") {
					if !strings.Contains(r["message"], "自动重试") || strings.Contains(r["message"], "撤销") {
						t.Fatal(r)
					}
					found = true
				}
			}
			if found != (want && who == a) {
				t.Fatal("unexpected retry visibility", view.Health.Risks)
			}
		}
		var preview replicaPreview
		must(t, json.Unmarshal([]byte(a.call(t, "POST", "replicas/"+rep+"/retention", "{}", 200)), &preview))
		retrying := false
		for _, point := range preview.Versions {
			if point.Retrying {
				if point.Origin != old.ID || point.Due <= now() || point.Cleanup != "deleting" {
					t.Fatal(point)
				}
				retrying = true
			}
		}
		if retrying != want {
			t.Fatal("unexpected retry status", preview.Versions)
		}
	}
	checkRetry(false)
	retry := func() {
		t.Helper()
		must(t, f.c.db.Exec("UPDATE replica_cleanup SET due=0 WHERE copy=1"))
		more, e := f.c.cleanupOne(t.Context())
		must(t, e)
		if !more {
			t.Fatal("no retry")
		}
	}
	protected := func() {
		t.Helper()
		retry()
		rows, e := f.c.db.Query("SELECT x.state,x.manifest,x.due>unixepoch(),c.state FROM replica_cleanup x JOIN copies c ON x.copy=c.id WHERE x.copy=1")
		must(t, e)
		if len(rows) != 1 || rows[0][0] != "deleting" || rows[0][1] != manifest || rows[0][2] != "1" || rows[0][3] != "retiring" {
			t.Fatal("unsafe retry", rows)
		}
		_, e = target.ReadArchive(t.Context(), filepath.Join(f.state, "config.json"), old.ID, filepath.Join(t.TempDir(), "restored"), false)
		must(t, e)
	}
	commit := filepath.Join(target.Root, keep.ID+".commit")
	must(t, os.Rename(commit, commit+".offline"))
	protected()
	checkRetry(true)
	checkAuditCount(t, f.c, "@replica", "清理未完成", old.ID, "recorded", 1)
	checkAuditCount(t, f.c, "@replica", "副本清理完成", old.ID, "succeeded", 0)
	// The original RC2 release used a different retry message.
	must(t, f.c.db.Exec("UPDATE replica_cleanup SET detail='清理未完成，请核对目标和对象，5 分钟后重试' WHERE copy=1"))
	checkRetry(true)
	must(t, os.Rename(commit+".offline", commit))
	// Until the original commit is removed, a retry can still preserve
	// both copies when the primary's lock and hold disagree.
	must(t, f.c.db.Exec("INSERT INTO version_guards(id,until_at,revision) VALUES(?,unixepoch()+3600,'test')", old.ID))
	protected()
	must(t, f.c.db.Exec("DELETE FROM version_guards WHERE id=?", old.ID))
	parts, e := filepath.Glob(filepath.Join(target.Root, keep.ID+"-*.bin"))
	must(t, e)
	if len(parts) != 1 {
		t.Fatal(parts)
	}
	data, e := os.ReadFile(parts[0])
	must(t, e)
	data[0] ^= 1
	must(t, os.WriteFile(parts[0], data, 0600))
	protected()
	data[0] ^= 1
	must(t, os.WriteFile(parts[0], data, 0600))
	must(t, f.c.db.Exec("INSERT INTO replica_cleanup(copy,ticket,state,due) VALUES(2,?,'waiting',unixepoch()+86400)", token()))
	protected()
	must(t, f.c.db.Exec("DELETE FROM replica_cleanup WHERE copy=2"))
	must(t, f.c.db.Exec("UPDATE copies SET data_time=? WHERE id=2", old.DataTime))
	protected()
	must(t, f.c.db.Exec("UPDATE copies SET data_time=? WHERE id=2", keep.DataTime))
	// A valid receipt must never authorize a journal with a different
	// part list, even if the receipt digest itself still matches.
	original := manifest
	var altered map[string]json.RawMessage
	must(t, json.Unmarshal([]byte(manifest), &altered))
	altered["Parts"] = json.RawMessage("[]")
	raw, e := json.Marshal(altered)
	must(t, e)
	manifest = string(raw)
	must(t, f.c.db.Exec("UPDATE replica_cleanup SET manifest=? WHERE copy=1", manifest))
	protected()
	manifest = original
	must(t, f.c.db.Exec("UPDATE replica_cleanup SET manifest=? WHERE copy=1", manifest))
	// A newer verified replacement can keep the retry from stalling forever.
	replacement := run()
	must(t, os.Rename(commit, commit+".offline"))
	retry()
	rows, e := f.c.db.Query("SELECT origin FROM copies WHERE replica=? AND state='expired'", rep)
	must(t, e)
	if len(rows) != 1 || rows[0][0] != old.ID {
		t.Fatal(rows)
	}
	checkRetry(false)
	must(t, target.Recheck(t.Context(), f.c.store.Config, job, replacement, nil))
}

func TestReplicaCleanupProtectionDrift(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	c := f.c
	rep := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	save := func() string {
		t.Helper()
		a.key = token()
		id := a.post(t, "jobs/"+job+"/runs", "{}")
		_, err := c.runOne(t.Context())
		must(t, err)
		ok, err := c.copyOne(t.Context())
		must(t, err)
		if !ok {
			t.Fatal("copy not run")
		}
		return id
	}
	old := save()
	must(t, os.WriteFile(filepath.Join(f.src, "报告"), []byte("new version"), 0600))
	keep := save()
	must(t, os.Rename(f.src, f.src+".offline"))
	admin := session{Role: "admin", Name: "boss"}
	policy := &replicaPolicy{Enabled: true, Recent: 1}
	preview := func() replicaPreview {
		t.Helper()
		v, err := c.replicaRetention(admin, rep, action{ReplicaPolicy: policy})
		must(t, err)
		return v.(replicaPreview)
	}
	_, err := c.replicaRetention(admin, rep, action{ReplicaPolicy: policy, Token: preview().Token})
	must(t, err)
	request := func(token string) error {
		return c.cleanupAction(admin, rep, "cleanup", action{Origin: old, Name: old, Token: token, Reason: "保留最新版本"})
	}
	must(t, request(preview().Token))
	checkFrozen := func() {
		t.Helper()
		v := preview()
		if v.Candidates != 0 || v.CandidateBytes != 0 || !strings.Contains(v.Versions[1].Reason, "保护记录异常") {
			t.Errorf("unexpected preview: candidates=%d, reason=%s", v.Candidates, v.Versions[1].Reason)
		}
	}
	// The active hold survives loss of the lock bit. Even a healthy
	// replacement does not authorize removing the older held copy.
	must(t, c.db.Exec("INSERT INTO version_guards(id,until_at,revision) VALUES(?,unixepoch()+3600,'test')", old))
	checkFrozen()
	must(t, c.db.Exec("UPDATE replica_cleanup SET due=unixepoch()-1 WHERE state='waiting'"))
	more, err := c.cleanupOne(t.Context())
	must(t, err)
	rows, err := c.db.Query("SELECT state,detail FROM replica_cleanup")
	must(t, err)
	if !more || len(rows) != 1 || rows[0][0] != "blocked" || !strings.Contains(rows[0][1], "保护记录异常") {
		t.Fatalf("cleanup not blocked: %v", rows)
	}
	rows, err = c.db.Query("SELECT action FROM activity WHERE target=? AND actor='@replica' AND action LIKE '清理已停止%'", old)
	must(t, err)
	if len(rows) != 1 || !strings.Contains(rows[0][0], "保护记录异常") {
		t.Fatal("missing cleanup audit", rows)
	}
	must(t, c.db.Exec("UPDATE version_guards SET until_at=0,warning='review' WHERE id=?", old))
	checkFrozen()
	must(t, c.db.Exec("UPDATE version_guards SET warning='' WHERE id=?", old))
	for _, change := range []string{"locked=NULL", "requested=2", "drill=-1"} {
		must(t, c.db.Exec("UPDATE protection SET "+change+" WHERE id=?", keep))
		checkFrozen()
		if request(preview().Token) == nil {
			t.Fatal("cleanup accepted with invalid keeper protection")
		}
		must(t, c.db.Exec("UPDATE protection SET locked=0,requested=0,drill=0 WHERE id=?", keep))
	}
	tokenBefore := preview().Token
	must(t, c.db.Exec("DELETE FROM protection WHERE id=?", old))
	checkFrozen()
	if request(tokenBefore) == nil {
		t.Fatal("stale preview accepted")
	}
	// Missing protection for a live primary is different from a normal
	// cascade after retention removes that primary.
	must(t, c.db.Exec("INSERT INTO protection(id,data_time) SELECT id,started FROM runs WHERE id=?", old))
	at := time.Now().Truncate(time.Second).Add(time.Second)
	p := backup.Policy{Enabled: true, Zone: "UTC", Recent: 1}
	plan, err := backup.Plan(c.db, job, p, at)
	must(t, err)
	must(t, c.db.Transaction(func() error { return backup.Apply(c.db, job, p, plan.Token, at) }))
	must(t, c.store.Maintain(t.Context(), at.Add(24*time.Hour)))
	rows, err = c.db.Query("SELECT 1 FROM removals WHERE id=? AND deleted>0", old)
	must(t, err)
	if len(rows) != 1 {
		t.Fatal("primary did not expire")
	}
	dest := filepath.Join(t.TempDir(), "restored")
	_, err = target.ReadArchive(t.Context(), filepath.Join(f.state, "config.json"), old, dest, false)
	must(t, err)
	got, err := os.ReadFile(filepath.Join(dest, "报告"))
	must(t, err)
	if string(got) != "secret file" {
		t.Fatal("wrong restored contents")
	}
	v := preview()
	if k, ok := cleanupCandidate(v, old); !ok || k != keep {
		t.Fatal("expired primary froze independent copy")
	}
	earliest := time.Now().Add(24 * time.Hour)
	must(t, request(v.Token))
	if d := preview().Versions[1]; d.Cleanup != "waiting" || time.Unix(d.Due, 0).Before(earliest) {
		t.Fatal(d)
	}
}

// Old control databases can contain locks acquired before pending replica
// cleanup was withdrawn automatically. Don't disturb any committed intent.
func TestReplicaCleanupLockUpgrade(t *testing.T) {
	f := setup(t)
	a := f.login(t, "boss", "admin", "")
	job := a.job(t)
	id := a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := f.c.runOne(t.Context())
	must(t, err)
	db := f.c.db
	for _, name := range []string{"one", "two", "committed", "other"} {
		origin, state, manifest, copyState := id, "waiting", "", "succeeded"
		if name == "other" {
			origin = "independent"
		}
		if name == "committed" {
			state, manifest, copyState = "deleting", "journal", "retiring"
		}
		must(t, db.Exec("INSERT INTO replicas(id,job,target,pool,config) VALUES(?,?,?,?,'config')", name, job, name, name))
		must(t, db.Exec("INSERT INTO copies(replica,origin,data_time,digest,bytes,state) VALUES(?,?,'2026-01-02T00:00:00Z','sample',1,?)", name, origin, copyState))
		must(t, db.Exec("INSERT INTO replica_cleanup(copy,ticket,state,due,manifest) SELECT id,replica,?,12345,? FROM copies WHERE replica=?", state, manifest, name))
	}
	// A failed audit must not leave a partial lock or a lost application.
	must(t, db.Exec(`CREATE TRIGGER fail_lock_audit BEFORE INSERT ON activity WHEN NEW.actor='@replica'
 BEGIN SELECT RAISE(ABORT,'audit unavailable'); END`))
	if err := db.Exec("UPDATE protection SET locked=1 WHERE id=?", id); err == nil {
		t.Fatal("lock succeeded without audit")
	}
	must(t, db.Exec("DROP TRIGGER fail_lock_audit"))
	rows, err := db.Query("SELECT locked,(SELECT count(*) FROM replica_cleanup WHERE state='waiting') FROM protection WHERE id=?", id)
	must(t, err)
	if len(rows) != 1 || rows[0][0] != "0" || rows[0][1] != "3" {
		t.Fatal("incomplete rollback", rows)
	}
	must(t, db.Exec("DROP TRIGGER stop_cleanup_on_lock"))
	must(t, db.Exec("UPDATE protection SET locked=1 WHERE id=?", id))
	for range 2 {
		store := f.c.store
		f.c.Close()
		f.c, err = Open(t.Context(), f.state, f.path, store)
		must(t, err)
		rows, err = f.c.db.Query("SELECT ticket,state,manifest,due FROM replica_cleanup ORDER BY ticket")
		must(t, err)
		if len(rows) != 4 || rows[0][1] != "deleting" || rows[0][2] != "journal" || rows[0][3] != "12345" || rows[1][1] != "blocked" || rows[2][1] != "waiting" || rows[3][1] != "blocked" {
			t.Fatal("wrong applications blocked", rows)
		}
		rows, err = f.c.db.Query("SELECT action FROM activity WHERE actor='@replica' AND target=? AND action LIKE '清理已停止%' ORDER BY action", id)
		must(t, err)
		if len(rows) != 2 || !strings.Contains(rows[0][0], "one") || !strings.Contains(rows[1][0], "two") {
			t.Fatal("missing or duplicated stop audit", rows)
		}
	}
}
