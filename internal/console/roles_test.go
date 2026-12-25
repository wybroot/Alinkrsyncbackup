package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestMultipleRoles(t *testing.T) {
	f := setup(t)
	admin := f.login(t, "boss", "admin", "")
	admin.job(t)
	admin.call(t, "POST", "hosts", `{"Name":"db","Host":"db"}`, 200)
	in := accountInput{Name: "team", Role: "operator", Scope: "web", Current: "test-password", Password: "team-password"}
	save := func(op string, status int) {
		t.Helper()
		raw, err := json.Marshal(in)
		must(t, err)
		admin.call(t, "POST", "accounts/"+op, string(raw), status)
	}
	in.Additional = []roleGrant{{"operator", "db"}}
	save("create", 400)
	in.Additional = []roleGrant{{"admin", "web"}}
	save("create", 400)
	in.Additional = []roleGrant{{"restorer", "db"}, {"auditor", "*"}}
	save("create", 200)
	login := func(role string, status int) *client {
		t.Helper()
		a := &client{f: f, key: token()}
		a.call(t, "POST", "sessions", `{"Name":"team","Password":"team-password","Role":"`+role+`"}`, status)
		return a
	}
	login("admin", 401)
	ops := login("", 200)
	restore := login("restorer", 200)
	audit := login("auditor", 200)
	for client, want := range map[*client]string{ops: "operator", restore: "restorer", audit: "auditor"} {
		raw := client.call(t, "GET", "dashboard?accounts=1", "", 200)
		if strings.Contains(raw, "accountGrants") || !strings.Contains(raw, `"Role":"`+want+`"`) {
			t.Fatal(want)
		}
	}
	restore.call(t, "POST", "jobs", planBody, 403)
	audit.call(t, "GET", "dashboard?operations=1", "", 403)
	rows, e := f.c.db.Query("SELECT revision FROM accounts WHERE name='team'")
	must(t, e)
	in.Revision = rows[0][0]
	active := f.c.sessions[restore.cookie.Value]
	if active.Scope != "db" || active.canRun() || active.allowed("web") {
		t.Fatal("mixed permissions")
	}
	binding := active.workRevision()
	queued, e := f.c.workSession("team", binding)
	must(t, e)
	if queued.Role != "restorer" || queued.Scope != "db" {
		t.Fatal("lost active role")
	}
	in.Additional = nil
	save("access", 400)
	in.Additional = []roleGrant{}
	// Explicit empty slice is required to remove all secondary grants.
	save("access", 200)
	for _, client := range []*client{ops, restore, audit} {
		client.call(t, "GET", "me", "", 401)
	}
	if _, e = f.c.workSession("team", binding); e == nil {
		t.Fatal("revoked grant survived")
	}
	login("restorer", 401)
	login("", 200)
}

func TestAdditionalRoleQueue(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	c := f.c
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := c.runOne(t.Context())
	must(t, err)
	_, err = c.copyOne(t.Context())
	must(t, err)
	root, work := t.TempDir(), t.TempDir()
	must(t, os.Chmod(work, 0700))
	c.destinations = map[string]backup.Destination{"safe": {Root: root, Work: work, Isolated: true, Allow: []string{"team:restorer"}}}
	a.call(t, "POST", "accounts/create", `{"Name":"team","Current":"test-password","Password":"team-password","Role":"auditor","Scope":"*","Additional":[{"Role":"restorer","Scope":"web"}]}`, 200)
	member := &client{f: f, key: token()}
	member.call(t, "POST", "sessions", `{"Name":"team","Password":"team-password","Role":"restorer"}`, 200)
	path := "archive-points/1/"
	const body = `{"Target":"safe","Paths":["报告"]}`
	check := func() string {
		var p checkPreview
		must(t, json.Unmarshal([]byte(member.call(t, "POST", path+"check-preview", body, 200)), &p))
		return member.post(t, path+"check-apply", `{"Token":"`+p.Token+`"}`)
	}
	state := func(table, id, want string) {
		t.Helper()
		rows, e := c.db.Query("SELECT state FROM "+table+" WHERE id=?", id)
		must(t, e)
		if len(rows) != 1 || rows[0][0] != want {
			t.Fatal(table, rows)
		}
	}
	id := check()
	_, err = c.checkArchiveOne(t.Context())
	must(t, err)
	state("archive_checks", id, "succeeded")
	var p archivePreview
	must(t, json.Unmarshal([]byte(member.call(t, "POST", path+"selection", body, 200)), &p))
	restored := member.post(t, path+"apply", `{"Token":"`+p.Token+`"}`)
	_, err = c.restoreArchiveOne(t.Context())
	must(t, err)
	state("replica_restores", restored, "succeeded")
	review := member.post(t, "archive-restores/"+restored+"/reviews", "{}")
	_, err = c.reviewOne(t.Context())
	must(t, err)
	state("restore_reviews", review, "succeeded")
	pending := check()
	must(t, c.db.Exec("DELETE FROM account_grants WHERE name='team'"))
	member.call(t, "GET", "me", "", 401)
	_, err = c.checkArchiveOne(t.Context())
	must(t, err)
	state("archive_checks", pending, "failed")
}
