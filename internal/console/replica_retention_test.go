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

func TestReplicaRetention(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	c := f.c
	rep := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	path := "replicas/" + rep + "/retention"
	op := f.login(t, "staff", "operator", "web")
	op.call(t, "POST", path, "{}", 403)
	a.call(t, "POST", path, `{"ReplicaPolicy":{"Enabled":true,"Recent":0}}`, 403)
	query := func(p *replicaPolicy) replicaPreview {
		b, e := json.Marshal(action{ReplicaPolicy: p})
		must(t, e)
		var view replicaPreview
		must(t, json.Unmarshal([]byte(a.call(t, "POST", path, string(b), 200)), &view))
		return view
	}
	apply := func(v replicaPreview, status int) {
		b, e := json.Marshal(action{ReplicaPolicy: &v.Policy, Token: v.Token})
		must(t, e)
		a.call(t, "POST", path, string(b), status)
	}
	if v := query(nil); v.Policy.Enabled || len(v.Versions) != 0 {
		t.Fatal(v)
	}
	p := replicaPolicy{Enabled: true, Recent: 1, WarnMiB: 1}
	v := query(&p)
	apply(v, 200)
	apply(v, 403)
	run := func() string {
		a.key = token()
		id := a.post(t, "jobs/"+job+"/runs", "{}")
		more, e := c.runOne(t.Context())
		must(t, e)
		if !more {
			t.Fatal("no run")
		}
		more, e = c.copyOne(t.Context())
		must(t, e)
		if !more {
			t.Fatal("no copy")
		}
		return id
	}
	must(t, os.WriteFile(filepath.Join(f.src, "large"), make([]byte, 1<<20), 0600))
	first := run()
	run()
	v = query(nil)
	if v.Policy != p || v.Candidates != 1 || v.CandidateBytes < 1<<20 || v.Used != v.CandidateBytes*2 || v.Versions[1].Origin != first {
		t.Fatal(v)
	}
	budget := func(n int) {
		rows, e := c.db.Query("SELECT 1 FROM incidents WHERE kind=? AND closed IS NULL", "replica-budget-"+rep)
		must(t, e)
		if len(rows) != n {
			t.Fatal(rows)
		}
	}
	budget(1)
	// A damaged size must not cancel the alert for the other full copy.
	must(t, c.db.Exec("UPDATE copies SET bytes=-1048576 WHERE origin=?", first))
	must(t, c.replicaBudget(rep))
	budget(1)
	must(t, c.db.Exec("UPDATE copies SET bytes=? WHERE origin=?", stamp(v.CandidateBytes), first))
	must(t, c.db.Exec("UPDATE replica_copy_facts SET locked_through=unixepoch()+3600"))
	apply(v, 403)
	v = query(nil)
	if v.Candidates != 0 || !strings.Contains(v.Versions[1].Reason, "对象锁") {
		t.Fatal(v)
	}
	must(t, c.db.Exec("UPDATE replica_copy_facts SET locked_through=0"))
	p.Days = 1
	p.WarnMiB = 0
	v = query(&p)
	if v.Candidates != 0 {
		t.Fatal(v)
	}
	apply(v, 200)
	budget(0)
	// A stale publication timestamp must not consume the retention days
	// of a newly verified copy, even if its latest check time is correct.
	original := v.Versions[1].Published
	setPublished := func(value int64) {
		t.Helper()
		must(t, c.db.Exec("UPDATE replica_copy_facts SET published=? WHERE copy=(SELECT id FROM copies WHERE origin=?)", stamp(value), first))
	}
	for _, value := range []int64{original - 2*86400, 0, v.Versions[1].Checked + 1} {
		setPublished(value)
		if got := query(nil); got.Candidates != 0 || !strings.Contains(got.Versions[1].Reason, "发布时间异常") {
			t.Fatal("invalid publication consumed retention", got.Versions[1])
		}
	}
	setPublished(original)
	p.Days = 0
	a.post(t, "versions/"+first+"/lock", "{}")
	if v = query(&p); v.Candidates != 0 || !strings.Contains(v.Versions[1].Reason, "主池保护") {
		t.Fatal(v)
	}
	guardAction(t, a, first, "unlock", 0, 200)
	// Simulate a legacy copy without structured lock evidence.
	locked := target
	locked.Driver = "s3"
	locked.ObjectLockMode = "GOVERNANCE"
	locked.ObjectLockDays = 30
	c.targets["vault"] = locked
	must(t, c.db.Exec("UPDATE replicas SET config=? WHERE id=?", locked.Fingerprint(), rep))
	if v = query(&p); v.Candidates != 0 || !strings.Contains(v.Versions[1].Reason, "期限未知") {
		t.Fatal(v)
	}
	// The historical maximum of a legacy copy is not a guarantee for all objects.
	latest := time.Now().Unix() + 7200
	must(t, c.db.Exec("UPDATE replica_copy_facts SET locked_through=?", stamp(latest)))
	if v = query(&p); v.Candidates != 0 || v.Versions[1].ProtectedUntil != 0 || v.Versions[1].LockedThrough != latest || !strings.Contains(v.Versions[1].Reason, "期限未知") {
		t.Fatal(v)
	}
	must(t, c.db.Exec("INSERT INTO replica_lock_checks SELECT id,checked,? FROM copies", stamp(latest-3600)))
	apply(v, 403)
	if v = query(&p); v.Candidates != 0 || v.Versions[1].ProtectedUntil != latest-3600 || !strings.Contains(v.Versions[1].Reason, "对象锁保护期内") {
		t.Fatal(v)
	}
	must(t, c.db.Exec("UPDATE copies SET state='failed' WHERE origin=?", first))
	if v = query(&p); v.Candidates != 0 || v.Versions[1].ProtectedUntil != latest-3600 || !strings.Contains(v.Versions[1].Reason, "当前保护待复核") || strings.Contains(v.Versions[1].Reason, "对象锁保护期内") {
		t.Fatal(v)
	}
	must(t, c.db.Exec("UPDATE copies SET state='succeeded' WHERE origin=?", first))
	must(t, c.db.Exec("UPDATE replica_lock_checks SET protected_until=unixepoch()-1"))
	if v = query(&p); v.Candidates != 0 || !strings.Contains(v.Versions[1].Reason, "部分对象") || strings.Contains(v.Versions[1].Reason, "对象锁保护期内") {
		t.Fatal(v)
	}
	// A verification on a downgraded application may have replaced checked.
	must(t, c.db.Exec("UPDATE replica_lock_checks SET checked=checked-1"))
	if v = query(&p); v.Candidates != 0 || v.Versions[1].ProtectedUntil != 0 || !strings.Contains(v.Versions[1].Reason, "期限未知") {
		t.Fatal(v)
	}
	_, e := target.ReadArchive(t.Context(), filepath.Join(f.state, "config.json"), first, filepath.Join(t.TempDir(), "restored"), false)
	must(t, e)
}

func TestReplicaRetentionAfterPrimaryExpiry(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	c := f.c
	rep := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	admin := session{Role: "admin", Name: "boss"}
	policy := &replicaPolicy{Enabled: true, Recent: 2}
	var ids []string
	for range 3 {
		a.key = token()
		ids = append(ids, a.post(t, "jobs/"+job+"/runs", "{}"))
		_, err := c.runOne(t.Context())
		must(t, err)
		_, err = c.copyOne(t.Context())
		must(t, err)
	}
	preview := func() replicaPreview {
		t.Helper()
		v, err := c.replicaRetention(admin, rep, action{ReplicaPolicy: policy})
		must(t, err)
		return v.(replicaPreview)
	}
	v := preview()
	if keeper, ok := cleanupCandidate(v, ids[0]); !ok || keeper != ids[2] {
		t.Fatal("expected a candidate with two healthy replacements")
	}
	must(t, c.db.Exec("UPDATE replicas SET pool='different' WHERE id=?", rep))
	if _, err := c.replicaRetention(admin, rep, action{}); err == nil {
		t.Fatal("preview accepted a different pool")
	}
	must(t, c.db.Exec("UPDATE replicas SET pool=? WHERE id=?", target.ID, rep))
	_, err := c.replicaRetention(admin, rep, action{ReplicaPolicy: policy, Token: v.Token})
	must(t, err)
	must(t, c.cleanupAction(admin, rep, "cleanup", action{Origin: ids[0], Name: ids[0], Token: preview().Token, Reason: "保留最近两份"}))
	// The middle copy no longer has a primary against which to compare
	// its ledger. Cleanup reads the oldest and newest copies only.
	must(t, c.db.Exec("INSERT INTO removals(id,deleted) VALUES(?,1)", ids[1]))
	must(t, c.db.Exec("UPDATE copies SET origin='invalid' WHERE origin=?", ids[1]))
	if got := preview(); got.Candidates != 0 {
		t.Fatal("invalid version ID counted toward recent copies")
	}
	must(t, c.db.Exec("UPDATE copies SET origin=? WHERE origin='invalid'", ids[1]))
	for _, invalid := range []string{"-1", "1.5", "unknown"} {
		must(t, c.db.Exec("UPDATE copies SET bytes=? WHERE origin=?", invalid, ids[1]))
		got := preview()
		if got.Candidates != 0 || got.Used != v.Used-v.Versions[1].Bytes || !strings.Contains(got.Versions[1].Reason, "字节数异常") {
			t.Errorf("invalid size %q counted toward retention: %+v", invalid, got)
		}
	}
	must(t, c.db.Exec("UPDATE copies SET bytes=?,digest=? WHERE origin=?", stamp(v.Versions[1].Bytes), strings.Repeat("z", 64), ids[1]))
	if got := preview(); got.Candidates != 0 {
		t.Fatal("invalid digest counted toward recent copies")
	}
	must(t, c.db.Exec("UPDATE replica_cleanup SET due=0 WHERE state='waiting'"))
	ran, err := c.cleanupOne(t.Context())
	must(t, err)
	if !ran || preview().Versions[2].Cleanup != "blocked" {
		t.Fatal("pending cleanup should be blocked")
	}
	dest := filepath.Join(t.TempDir(), "restored")
	_, err = target.ReadArchive(t.Context(), filepath.Join(f.state, "config.json"), ids[0], dest, false)
	must(t, err)
	got, err := os.ReadFile(filepath.Join(dest, "报告"))
	must(t, err)
	if string(got) != "secret file" {
		t.Fatal("unexpected restored content")
	}
}

func TestReplicaChronologyAndDrillSelection(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	c := f.c
	rep := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	var ids []string
	for range 3 {
		a.key = token()
		id := a.post(t, "jobs/"+job+"/runs", "{}")
		ids = append(ids, id)
		_, e := c.runOne(t.Context())
		must(t, e)
		ran, e := c.copyOne(t.Context())
		must(t, e)
		if !ran {
			t.Fatal("missing copy")
		}
	}
	setTime := func(i int, value string) {
		t.Helper()
		must(t, c.db.Exec("UPDATE protection SET data_time=? WHERE id=?", value, ids[i]))
		must(t, c.db.Exec("UPDATE copies SET data_time=? WHERE origin=?", value, ids[i]))
	}
	// A backfill arrives last. The newest two points are one nanosecond
	// apart across different UTC offsets. Neither row order nor text order works.
	const newest = "2020-05-01T00:00:00.999999999Z"
	setTime(0, newest)
	setTime(1, "2020-05-01T08:00:00.999999998+08:00")
	setTime(2, "2020-04-30T17:00:00-07:00")
	admin := session{Role: "admin", Name: "boss", Scope: "*"}
	preview := func() replicaPreview {
		t.Helper()
		v, e := c.replicaRetention(admin, rep, action{ReplicaPolicy: &replicaPolicy{Enabled: true, Recent: 1}})
		must(t, e)
		return v.(replicaPreview)
	}
	v := preview()
	if v.Candidates != 2 || v.Versions[0].Origin != ids[0] || v.Versions[0].Candidate || v.Versions[1].Origin != ids[1] {
		t.Fatal(v)
	}
	if keeper, ok := cleanupCandidate(v, ids[1]); !ok || keeper != ids[0] {
		t.Fatal(keeper, ok)
	}
	rows, e := c.replicaOverview("*", rep, now())
	must(t, e)
	if len(rows) != 1 || rows[0]["sourceOrigin"] != ids[0] || rows[0]["latestOrigin"] != ids[0] {
		t.Fatal(rows)
	}
	c.destinations = map[string]backup.Destination{"safe": {Root: t.TempDir(), Work: t.TempDir(), Isolated: true, Allow: []string{"boss"}}}
	point, e := c.archivePlan(admin, "1", "safe")
	must(t, e)
	points, e := c.pathPoints(admin, point, "1")
	must(t, e)
	if len(points) != 2 || points[0].Origin != ids[1] || points[1].Origin != ids[2] {
		t.Fatal(points)
	}
	for _, bad := range []string{"bad", time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)} {
		setTime(2, bad)
		if got := preview(); got.Candidates != 0 || !strings.Contains(got.Versions[0].Reason, "时间异常") {
			t.Fatal(got)
		}
	}
	setTime(2, "2020-05-01T00:00:00.999999998Z")
	tied, e := c.replicaRetention(admin, rep, action{ReplicaPolicy: &replicaPolicy{Enabled: true, Recent: 2}})
	must(t, e)
	if got := tied.(replicaPreview); got.Candidates != 0 || got.Versions[2].Reason != "最近份数" {
		t.Fatal("split equal times at cutoff", got)
	}
	setTime(2, "2020-05-01T00:00:00Z")
	setTime(1, "2020-05-01T08:00:00.999999999+08:00")
	if got := preview(); got.Candidates != 1 || got.Versions[1].Candidate || got.Versions[2].Keeper == "" {
		t.Fatal(got)
	}
	setTime(1, "2020-05-01T08:00:00.999999998+08:00")
	must(t, c.db.Exec("INSERT INTO incidents(job,kind,opened) VALUES(?,'readback-1',unixepoch())", job))
	if got := preview(); got.Candidates != 1 || got.Versions[2].Keeper != ids[1] {
		t.Fatal(got)
	}
	must(t, c.db.Exec("UPDATE incidents SET closed=unixepoch() WHERE kind='readback-1'"))
	drill := func(want, state string) {
		t.Helper()
		id := a.post(t, "replicas/"+rep+"/drills/run", "{}")
		ran, e := c.runDrillLane(t.Context(), copyLane)
		must(t, e)
		rows, e := c.db.Query("SELECT version,state,phase FROM replica_drills WHERE id=?", id)
		must(t, e)
		if !ran || len(rows) != 1 || rows[0][0] != want || rows[0][1] != state {
			t.Fatal(rows)
		}
	}
	// The synthetic chronology tests selection only. Both catalog rows agree,
	// but a drill must fail until the ordinary file backup's signed time is restored.
	checkSelected := func(i int) {
		t.Helper()
		drill(ids[i], "failed")
		rows, err := c.db.Query("SELECT started FROM runs WHERE id=?", ids[i])
		must(t, err)
		setTime(i, rows[0][0])
		drill(ids[i], "succeeded")
	}
	checkSelected(0)
	must(t, c.db.Exec("INSERT INTO incidents(job,kind,opened) VALUES(?,'readback-1',unixepoch())", job))
	checkSelected(1)
	must(t, c.db.Exec("UPDATE copies SET digest='mismatch' WHERE id=2"))
	checkSelected(2)
}
