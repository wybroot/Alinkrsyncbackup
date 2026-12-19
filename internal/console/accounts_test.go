package console

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestWebAccountLifecycle(t *testing.T) {
	f := setup(t)
	admin := f.login(t, "boss", "admin", "")
	admin.job(t)
	const p = "temporary-password"
	const newer = "new-temporary-password"
	post := func(a *client, op string, in accountInput, status int) {
		t.Helper()
		b, e := json.Marshal(in)
		must(t, e)
		a.call(t, "POST", "accounts/"+op, string(b), status)
	}
	login := func(pass string, status int) *client {
		t.Helper()
		u := &client{f: f, key: token()}
		u.call(t, "POST", "sessions", `{"Name":"ops","Password":"`+pass+`"}`, status)
		return u
	}
	type view struct {
		Accounts []record
		Sessions []accountSession
	}
	read := func(a *client) view {
		t.Helper()
		raw := a.call(t, "GET", "dashboard?accounts=1", "", 200)
		var v view
		must(t, json.Unmarshal([]byte(raw), &v))
		if strings.Contains(raw, admin.cookie.Value) || strings.Contains(raw, a.cookie.Value) || strings.Contains(raw, p) || strings.Contains(raw, `"hash"`) || strings.Contains(raw, `"salt"`) {
			t.Fatal("sensitive response")
		}
		return v
	}
	rev := func() string {
		for _, r := range read(admin).Accounts {
			if r["name"] == "ops" {
				return r["revision"]
			}
		}
		t.Fatal("account absent")
		return ""
	}
	in := accountInput{Name: "ops", Role: "operator", Scope: "web", Current: "test-password", Password: p}
	(&client{f: f}).call(t, "POST", "accounts/create", "{}", 401)
	noCSRF := *admin
	noCSRF.csrf = ""
	post(&noCSRF, "create", in, 403)
	post(admin, "disable", accountInput{Name: "boss"}, 403)
	in.Scope = "db"
	post(admin, "create", in, 400)
	in.Scope = "web"
	post(admin, "create", in, 200)
	post(admin, "create", in, 400)
	u := login(p, 200)
	u2 := login(p, 200)
	own := read(u)
	if len(own.Accounts) != 0 || len(own.Sessions) != 2 || !own.Sessions[0].Current || own.Sessions[1].Current {
		t.Fatal("session visibility")
	}
	all := read(admin)
	if len(all.Sessions) != 3 || len(all.Accounts) != 2 {
		t.Fatal("admin view")
	}
	post(u, "access", accountInput{Name: "boss"}, 403)
	post(u, "revoke", accountInput{Name: "boss", Ref: all.Sessions[0].Ref}, 403)
	post(u, "revoke", accountInput{Name: "ops", Ref: own.Sessions[0].Ref}, 409)
	post(u, "revoke", accountInput{Name: "ops", Ref: own.Sessions[1].Ref}, 200)
	u2.call(t, "GET", "me", "", 401)
	u.call(t, "GET", "me", "", 200)
	in.Password = ""
	in.Role = "restorer"
	in.Revision = rev()
	post(admin, "access", in, 200)
	u.call(t, "GET", "me", "", 401)
	post(admin, "disable", in, 409)
	u = login(p, 200)
	post(u, "password", accountInput{Name: "ops", Current: "wrong", Password: newer}, 403)
	post(u, "password", accountInput{Name: "ops", Current: p, Password: newer}, 200)
	u.call(t, "GET", "me", "", 401)
	login(p, 401)
	u = login(newer, 200)
	in.Revision = rev()
	in.Password = p
	post(admin, "reset", in, 200)
	u.call(t, "GET", "me", "", 401)
	u = login(p, 200)
	in.Revision = rev()
	post(admin, "disable", in, 200)
	u.call(t, "GET", "me", "", 401)
	login(p, 401)
	in.Revision = rev()
	in.Password = newer
	in.Role = "auditor"
	in.Scope = "*"
	post(admin, "enable", in, 200)
	u = login(newer, 200)
	if !strings.Contains(u.call(t, "GET", "me", "", 200), "auditor") {
		t.Fatal("wrong role")
	}
	post(admin, "revoke", accountInput{Name: "ops", Ref: read(u).Sessions[0].Ref}, 200)
	u.call(t, "GET", "me", "", 401)
	logs, err := f.c.db.Query("SELECT actor,action,target FROM activity")
	must(t, err)
	b, _ := json.Marshal(logs)
	if strings.Contains(string(b), p) || strings.Contains(string(b), "test-password") || !strings.Contains(string(b), "调整权限 restorer web") {
		t.Fatal("audit mismatch")
	}
}
