package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func scopedReader(t *testing.T, a *client, name, scope string) *client {
	t.Helper()
	a.call(t, "POST", "accounts/create", `{"Name":"`+name+`","Role":"restorer","Scope":"`+scope+`","Current":"test-password","Password":"team-password"}`, 200)
	u := &client{f: a.f, key: token()}
	u.call(t, "POST", "sessions", `{"Name":"`+name+`","Password":"team-password"}`, 200)
	return u
}

func TestRestorePrimaryScope(t *testing.T) {
	f := setupWithPrimary(t, "cold")
	c := f.c
	a := f.login(t, "boss", "admin", "")
	job := a.job(t)
	other := a.post(t, "jobs", strings.Replace(planBody, "文档备份", "第二任务", 1))
	run := func(job string) string {
		a.key = token()
		id := a.post(t, "jobs/"+job+"/runs", "{}")
		_, e := c.runOne(t.Context())
		must(t, e)
		return id
	}
	first, hidden := run(job), run(other)
	opts := backup.PlanOptions{Primary: "cold"}
	raw, e := json.Marshal(action{Token: lifecycleFor(t, a, job).Token, Options: &opts})
	must(t, e)
	a.call(t, "PUT", "jobs/"+job+"/options", string(raw), 200)
	second := run(job)
	reader := scopedReader(t, a, "single", "job:"+job)
	cold := scopedReader(t, a, "coldonly", "primary:"+job+":cold")
	main := scopedReader(t, a, "mainonly", "primary:"+job+":default")
	for _, tc := range []struct {
		u               *client
		allowed, denied string
	}{{reader, first, hidden}, {cold, second, first}, {main, first, second}} {
		view := tc.u.call(t, "GET", "dashboard?history=1", "", 200)
		if strings.Contains(view, hidden) || strings.Contains(view, "第二任务") || strings.Contains(view, tc.denied) || !strings.Contains(view, tc.allowed) {
			t.Fatal("unexpected version scope", view)
		}
		read := func(v string, status int) {
			tc.u.call(t, "POST", "restores/download", `{"Version":"`+v+`","Path":"报告"}`, status)
		}
		read(tc.allowed, 200)
		read(tc.denied, 403)
		read(hidden, 403)
	}
	base := `{"Version":"` + second + `"}`
	if strings.Contains(cold.call(t, "POST", "restores/bases", base, 200), first) {
		t.Fatal("other pool base")
	}
	if !strings.Contains(reader.call(t, "POST", "restores/bases", base, 200), first) {
		t.Fatal("missing same job base")
	}
	cold.call(t, "POST", "restores/explore", `{"Version":"`+second+`","Compare":"`+first+`"}`, 403)
	for _, scope := range []string{"job:missing", "primary:" + job + ":fake", "job:" + job + ":cold", "replica:" + job + ":missing"} {
		if c.validateGrant(roleGrant{"restorer", scope}) == nil {
			t.Fatal(scope)
		}
	}
	must(t, c.validateGrant(roleGrant{"operator", "job:" + job}))
	if c.validateGrant(roleGrant{"operator", "primary:" + job + ":cold"}) == nil {
		t.Fatal("operator accepted pool scope")
	}
}

func TestRestoreReplicaScope(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	c := f.c
	other := a.post(t, "jobs", strings.Replace(planBody, "文档备份", "第二任务", 1))
	vault := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	origin := a.post(t, "jobs/"+job+"/runs", "{}")
	_, e := c.runOne(t.Context())
	must(t, e)
	_, e = c.copyOne(t.Context())
	must(t, e)
	second := backup.Target{Driver: "local", Root: t.TempDir()}
	p, e := second.Probe(t.Context(), true, c.store.Pool)
	must(t, e)
	second.ID = p.ID
	c.targets["mirror"] = second
	a.post(t, "targets/mirror/probe", "{}")
	mirror := a.post(t, "jobs/"+job+"/replicas", `{"Target":"mirror"}`)
	_, e = c.copyOne(t.Context())
	must(t, e)
	work := t.TempDir()
	must(t, os.Chmod(work, 0700))
	c.destinations = map[string]backup.Destination{"safe": {Root: t.TempDir(), Work: work, Isolated: true, Allow: []string{"vaultuser", "whole", "mainonly"}}}
	if c.validateGrant(roleGrant{"restorer", "replica:" + other + ":" + vault}) == nil {
		t.Fatal("cross-job grant")
	}
	u := scopedReader(t, a, "vaultuser", "replica:"+job+":"+vault)
	whole := scopedReader(t, a, "whole", "job:"+job)
	main := scopedReader(t, a, "mainonly", "primary:"+job+":default")
	if strings.Contains(u.call(t, "GET", "dashboard", "", 200), origin) {
		t.Fatal("primary visible")
	}
	u.call(t, "POST", "restores/download", `{"Version":"`+origin+`","Path":"报告"}`, 403)
	for _, tc := range []struct {
		u     *client
		count int
	}{{u, 1}, {whole, 2}, {main, 0}} {
		var items struct{ Items []record }
		must(t, json.Unmarshal([]byte(tc.u.call(t, "GET", "archive-points", "", 200)), &items))
		if len(items.Items) != tc.count || tc.count == 1 && items.Items[0]["pool"] != "vault" {
			t.Fatal(items)
		}
	}
	u.call(t, "GET", "archive-points/2/alternatives", "", 403)
	if strings.Contains(u.call(t, "GET", "archive-points/1/alternatives", "", 200), "mirror") {
		t.Fatal("hidden alternative")
	}
	u.call(t, "POST", "archive-points/2/preview", `{"Target":"safe"}`, 403)
	var preview archivePreview
	must(t, json.Unmarshal([]byte(u.call(t, "POST", "archive-points/1/preview", `{"Target":"safe"}`, 200)), &preview))
	id := u.post(t, "archive-points/1/apply", `{"Token":"`+preview.Token+`"}`)
	u.call(t, "GET", "archive-restores/"+id, "", 200)
	rows, e := c.db.Query("SELECT revision FROM accounts WHERE name='vaultuser'")
	must(t, e)
	a.call(t, "POST", "accounts/access", `{"Name":"vaultuser","Role":"restorer","Scope":"replica:`+job+`:`+mirror+`","Revision":"`+rows[0][0]+`","Current":"test-password"}`, 200)
	u.call(t, "GET", "me", "", 401)
	_, e = c.restoreArchiveOne(t.Context())
	must(t, e)
	rows, e = c.db.Query("SELECT state FROM replica_restores WHERE id=?", id)
	must(t, e)
	if rows[0][0] != "failed" {
		t.Fatal(rows)
	}
	u.call(t, "POST", "sessions", `{"Name":"vaultuser","Password":"team-password"}`, 200)
	u.call(t, "GET", "archive-restores/"+id, "", 403)
	if strings.Contains(u.call(t, "GET", "archive-restores", "", 200), id) {
		t.Fatal("old pool history visible")
	}
}

func TestCLIResourceGrants(t *testing.T) {
	f, admin, job, _ := replicaSetup(t)
	other := admin.post(t, "jobs", strings.Replace(planBody, "文档备份", "第二任务", 1))
	replica := admin.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	grant := "replica:" + job + ":" + replica
	options, e := RestoreScopes(t.Context(), f.state)
	must(t, e)
	want := map[string]string{"job:" + job: "", "primary:" + job + ":default": "default", grant: "vault", "job:" + other: "", "primary:" + other + ":default": "default"}
	for _, v := range options {
		if target, ok := want[v.Scope]; !ok || target != v.Target || v.Host != "web" {
			t.Fatal(v)
		}
		delete(want, v.Scope)
	}
	if len(want) > 0 {
		t.Fatal(want)
	}
	admin.call(t, "POST", "accounts/create", `{"Name":"cli","Role":"operator","Scope":"web","Additional":[{"Role":"restorer","Scope":"web"}],"Current":"test-password","Password":"initial-password"}`, 200)
	u := &client{f: f, key: token()}
	u.call(t, "POST", "sessions", `{"Name":"cli","Password":"initial-password","Role":"restorer"}`, 200)
	for _, bad := range []string{"replica:" + other + ":" + replica, "primary:" + job + ":absent", "job:missing", "job:" + job + ":extra"} {
		if Account(f.state, "cli", "restorer", bad, "updated-password") == nil {
			t.Fatal(bad)
		}
		u.call(t, "GET", "me", "", 200)
	}
	if e = Account(f.state, "cli", "admin", "primary:bad", "updated-password"); e == nil {
		t.Fatal("malformed grant broadened to admin")
	}
	u.call(t, "GET", "me", "", 200)
	must(t, Account(f.state, "cli", "restorer", grant, "updated-password"))
	u.call(t, "GET", "me", "", 401)
	u.call(t, "POST", "sessions", `{"Name":"cli","Password":"initial-password"}`, 401)
	u.call(t, "POST", "sessions", `{"Name":"cli","Password":"updated-password","Role":"operator"}`, 401)
	u.call(t, "POST", "sessions", `{"Name":"cli","Password":"updated-password"}`, 200)
	if s := f.c.sessions[u.cookie.Value]; s.Scope != grant || s.Role != "restorer" {
		t.Fatal("wrong scope")
	}
	rows, e := f.c.db.Query("SELECT role FROM account_grants WHERE name='cli'")
	must(t, e)
	if len(rows) != 0 {
		t.Fatal("old grant remained")
	}
}
