package console

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	_, e := target.ReadArchive(t.Context(), filepath.Join(f.state, "config.json"), first, filepath.Join(t.TempDir(), "restored"), false)
	must(t, e)
}
