package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDestinationRoleBinding(t *testing.T) {
	f := setup(t)
	boss := f.login(t, "owner", "admin", "")
	job := boss.job(t)
	origin := boss.post(t, "jobs/"+job+"/runs", "{}")
	_, err := f.c.runOne(t.Context())
	must(t, err)
	boss.call(t, "POST", "accounts/create", `{"Name":"team","Current":"test-password","Password":"team-password","Role":"admin","Scope":"*","Additional":[{"Role":"restorer","Scope":"web"}]}`, 200)
	login := func(role string) *client {
		a := &client{f: f, key: token()}
		a.call(t, "POST", "sessions", `{"Name":"team","Password":"team-password","Role":"`+role+`"}`, 200)
		return a
	}
	admin, restorer := login("admin"), login("restorer")
	work := t.TempDir()
	must(t, os.Chmod(work, 0700))
	d := backup.Destination{Root: t.TempDir(), Work: work, Isolated: true, Allow: []string{"team:restorer"}}
	path := filepath.Join(t.TempDir(), "destinations.json")
	configure := func(d backup.Destination) error {
		raw, e := json.Marshal(map[string]backup.Destination{"private": d})
		must(t, e)
		must(t, os.WriteFile(path, raw, 0600))
		return f.c.ConfigureDestinations(path)
	}
	for _, invalid := range []string{"team:operator", "team:", "team:admin:restorer", "*", "team:auditor"} {
		bad := d
		bad.Allow = []string{invalid}
		if configure(bad) == nil {
			t.Fatal(invalid)
		}
	}
	must(t, configure(d))
	if got := admin.call(t, "GET", "dashboard", "", 200); !strings.Contains(got, `"destinations":[]`) {
		t.Fatal("restricted destination shown")
	}
	restorer.call(t, "GET", "archive-points", "", 200)
	admin.call(t, "GET", "archive-points", "", 403)
	read := `{"Version":"` + origin + `","Path":"报告"}`
	admin.call(t, "POST", "restores/download", read, 403)
	restorer.call(t, "POST", "restores/download", read, 200)
	input := `{"Version":"` + origin + `","Target":"private","Path":"报告"}`
	admin.call(t, "POST", "restores/preview", input, 403)
	// A shared target does not permit switching roles between preview and apply.
	d.Allow = []string{"team"}
	d.Isolated = false
	d.Replace = []string{"team:restorer"}
	must(t, configure(d))
	replace := strings.TrimSuffix(input, "}") + `,"Policy":"replace"}`
	admin.call(t, "POST", "restores/preview", replace, 403)
	restorer.call(t, "POST", "restores/preview", replace, 200)
	preview := func() string {
		var result struct{ ID string }
		must(t, json.Unmarshal([]byte(restorer.call(t, "POST", "restores/preview", input, 200)), &result))
		return result.ID
	}
	id := preview()
	confirm := `{"ID":"` + id + `"}`
	admin.call(t, "POST", "restores/apply", confirm, 403)
	var view struct{ Deliveries []record }
	must(t, json.Unmarshal([]byte(admin.call(t, "GET", "dashboard", "", 200)), &view))
	if len(view.Deliveries) > 0 {
		t.Fatal("other role preview disclosed")
	}
	restorer.call(t, "POST", "restores/apply", confirm, 200)
	d.Allow = []string{"team:admin"}
	f.c.destinations["private"] = d
	must(t, json.Unmarshal([]byte(restorer.call(t, "GET", "dashboard", "", 200)), &view))
	if len(view.Deliveries) > 0 {
		t.Fatal("revoked target history disclosed")
	}
	d.Allow = []string{"team"}
	must(t, configure(d))
	must(t, os.Rename(filepath.Join(d.Root, "报告"), filepath.Join(d.Root, "已恢复")))
	id = preview()
	req := httptest.NewRequest("POST", "https://localhost/api/v1/restores/apply", strings.NewReader(`{"ID":"`+id+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", restorer.csrf)
	req.AddCookie(restorer.cookie)
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(&revokingRecorder{ResponseWriter: rec, before: func() {
		f.c.mu.Lock()
		defer f.c.mu.Unlock()
		delete(f.c.sessions, restorer.cookie.Value)
	}}, req)
	if rec.Code != 403 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	if _, e := os.Stat(filepath.Join(d.Root, "报告")); !os.IsNotExist(e) {
		t.Fatal("write after revocation", e)
	}
	restorer = login("restorer")
	id = preview()
	must(t, f.c.db.Exec("UPDATE accounts SET revision=? WHERE name='team'", token()))
	login("restorer").call(t, "POST", "restores/apply", `{"ID":"`+id+`"}`, 403)
}
