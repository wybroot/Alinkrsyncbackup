package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type fixture struct {
	c                *Console
	state, path, src string
	handler          http.Handler
}

func setup(t *testing.T) *fixture {
	t.Helper()
	return setupWithPrimary(t, "")
}

func setupWithPrimary(t *testing.T, primary string) *fixture {
	t.Helper()
	dir := t.TempDir()
	f := &fixture{state: filepath.Join(dir, "control"), path: filepath.Join(dir, "sources.json"), src: filepath.Join(dir, "private-source")}
	must(t, os.Mkdir(f.src, 0700))
	must(t, os.WriteFile(filepath.Join(f.src, "报告"), []byte("secret file"), 0600))
	config, _ := json.Marshal(map[string]backup.Source{"web": {Local: f.src}, "db": {Local: f.src}})
	must(t, os.WriteFile(f.path, config, 0600))
	must(t, backup.Init(f.state, filepath.Join(dir, "pool")))
	if primary != "" {
		must(t, backup.AddPrimary(f.state, primary, filepath.Join(dir, "extra")))
	}
	store, err := backup.Open(f.state)
	must(t, err)
	t.Cleanup(store.Close)
	f.c, err = Open(t.Context(), f.state, f.path, store)
	must(t, err)
	t.Cleanup(func() { f.c.Close() })
	f.handler = f.c.Handler()
	return f
}

type client struct {
	f         *fixture
	cookie    *http.Cookie
	csrf, key string
}

func (a *client) call(t *testing.T, method, path, body string, status int) string {
	t.Helper()
	req := httptest.NewRequest(method, "https://localhost/api/v1/"+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", a.csrf)
	req.Header.Set("Idempotency-Key", a.key)
	if a.cookie != nil {
		req.AddCookie(a.cookie)
	}
	w := httptest.NewRecorder()
	a.f.handler.ServeHTTP(w, req)
	if w.Code != status {
		t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
	}
	if path == "sessions" && status == 200 {
		a.cookie = w.Result().Cookies()[0]
		if !a.cookie.Secure || !a.cookie.HttpOnly || a.cookie.SameSite != http.SameSiteStrictMode {
			t.Fatal("unsafe cookie")
		}
		var s session
		must(t, json.Unmarshal(w.Body.Bytes(), &s))
		a.csrf = s.CSRF
	}
	return w.Body.String()
}
func (f *fixture) login(t *testing.T, name, role, scope string) *client {
	t.Helper()
	must(t, Account(f.state, name, role, scope, "test-password"))
	a := &client{f: f, key: token()}
	a.call(t, "POST", "sessions", `{"Name":"`+name+`","Password":"test-password"}`, 200)
	return a
}
func (a *client) post(t *testing.T, path, body string) string {
	t.Helper()
	var out record
	must(t, json.Unmarshal([]byte(a.call(t, "POST", path, body, 200)), &out))
	return out["id"]
}

const planBody = `{"Name":"文档备份","Host":"web","Cron":"*/5 * * * *","Zone":"Asia/Shanghai","Enabled":true}`

func (a *client) job(t *testing.T) string {
	a.post(t, "hosts", `{"Name":"文件主机","Host":"web"}`)
	return a.post(t, "jobs", planBody)
}

func TestConsoleBackupRestore(t *testing.T) {
	f := setup(t)
	for _, path := range []string{"/", "/app.js", "/app.css"} {
		rec := httptest.NewRecorder()
		f.handler.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != 200 || rec.Body.Len() == 0 || rec.Header().Get("Content-Security-Policy") == "" {
			t.Fatal(path)
		}
	}
	a := f.login(t, "admin", "admin", "")
	job := a.job(t)
	if got := a.call(t, "POST", "hosts/web/probe", "{}", 200); !strings.Contains(got, "连接正常") {
		t.Fatal(got)
	}
	if got := a.call(t, "GET", "dashboard", "", 200); !strings.Contains(got, `"due":"0"`) {
		t.Fatal(got)
	}
	a.call(t, "PUT", "jobs/"+job, planBody, 200)
	path := "jobs/" + job + "/runs"
	id := a.post(t, path, "{}")
	key := a.key
	a.key = token()
	if a.post(t, path, "{}") != id {
		t.Fatal("duplicate run")
	}
	at := time.Now().Truncate(5 * time.Minute).Unix()
	must(t, f.c.db.Exec("UPDATE plans SET due=?", stamp(at-600)))
	must(t, f.c.schedule(at))
	_, err := f.c.runOne(t.Context())
	must(t, err)
	a.key = key
	if a.post(t, path, "{}") != id {
		t.Fatal("idempotency after completion")
	}
	if more, err := f.c.runOne(t.Context()); more || err != nil {
		t.Fatal("unexpected run", err)
	}
	events := a.call(t, "GET", "runs/"+id+"/events", "", 200)
	for _, word := range []string{"合并 3 个到期时段", "读回校验", "版本已发布"} {
		if !strings.Contains(events, word) {
			t.Fatal(events)
		}
	}
	got := a.call(t, "GET", "dashboard", "", 200)
	if !strings.Contains(got, `"status":"ready"`) || strings.Contains(got, "private-source") || strings.Contains(got, "secret file") {
		t.Fatal(got)
	}
	dest := filepath.Join(t.TempDir(), "restore")
	_, err = f.c.store.Restore(t.Context(), id, "", dest, false)
	must(t, err)
	data, err := os.ReadFile(filepath.Join(dest, "报告"))
	must(t, err)
	if string(data) != "secret file" {
		t.Fatal("restore mismatch")
	}
	must(t, os.Remove(filepath.Join(f.src, "报告")))
	a.key = token()
	second := a.post(t, path, "{}")
	_, err = f.c.runOne(t.Context())
	must(t, err)
	if !strings.Contains(a.call(t, "GET", "runs/"+second+"/events", "", 200), "源目录为空") {
		t.Fatal("expected empty source failure")
	}
	versions, err := f.c.store.List(job)
	must(t, err)
	if len(versions) != 2 || versions[0].State != "failed" || versions[1].State != "ready" {
		t.Fatal(versions)
	}
}

func TestRolesAndRevocation(t *testing.T) {
	f := setup(t)
	anon := &client{f: f}
	anon.call(t, "GET", "dashboard", "", 401)
	a := f.login(t, "root", "admin", "")
	job := a.job(t)
	path := "jobs/" + job + "/runs"
	id := a.post(t, path, "{}")
	op := f.login(t, "ops", "operator", "db")
	if strings.Contains(op.call(t, "GET", "dashboard", "", 200), job) {
		t.Fatal("wrong scope")
	}
	op.call(t, "POST", path, "{}", 403)
	op.call(t, "POST", "runs/"+id+"/cancel", "{}", 403)
	if strings.TrimSpace(op.call(t, "GET", "runs/"+id+"/events", "", 200)) != "[]" {
		t.Fatal("log leaked")
	}
	auditor := f.login(t, "observer", "auditor", "")
	auditor.call(t, "POST", path, "{}", 403)
	auditor.call(t, "GET", "runs/"+id+"/events", "", 403)
	auditor.call(t, "DELETE", "sessions/current", "", 200)
	auditor.call(t, "GET", "dashboard", "", 401)
	csrf := a.csrf
	a.csrf = ""
	a.call(t, "POST", "runs/"+id+"/cancel", "{}", 403)
	a.csrf = csrf
	a.call(t, "POST", "runs/"+id+"/cancel", "{}", 200)
	if more, err := f.c.runOne(t.Context()); more || err != nil {
		t.Fatal("canceled task ran", err)
	}
	must(t, Account(f.state, "root", "disabled", "", ""))
	a.call(t, "GET", "dashboard", "", 401)
}

func TestReopenQueueAfterPublish(t *testing.T) {
	f := setup(t)
	a := f.login(t, "owner", "admin", "")
	job := a.job(t)
	id := a.post(t, "jobs/"+job+"/runs", "{}")
	must(t, f.c.db.Exec("UPDATE queue SET state='running' WHERE id=?", id))
	_, err := f.c.store.BackupWithID(t.Context(), job, backup.Source{Local: f.src}, id)
	must(t, err)
	f.c.Close()
	c, err := Open(t.Context(), f.state, f.path, f.c.store)
	must(t, err)
	f.c = c
	rows, err := c.db.Query("SELECT state FROM queue WHERE id=?", id)
	must(t, err)
	if rows[0][0] != "succeeded" {
		t.Fatal(rows)
	}
}

func TestCancelActiveTransfer(t *testing.T) {
	f := setup(t)
	a := f.login(t, "root", "admin", "")
	job := a.job(t)
	id := a.post(t, "jobs/"+job+"/runs", "{}")
	must(t, os.Truncate(filepath.Join(f.src, "报告"), 128<<20))
	done := make(chan error, 1)
	go func() {
		_, err := f.c.runOne(t.Context())
		done <- err
	}()
	defer func() { must(t, <-done) }()
	limit := time.Now().Add(10 * time.Second)
	for {
		f.c.mu.Lock()
		rows, err := f.c.db.Query("SELECT state,phase FROM queue WHERE id=?", id)
		f.c.mu.Unlock()
		must(t, err)
		if strings.HasPrefix(rows[0][1], "传输") {
			break
		}
		if rows[0][0] == "failed" || rows[0][0] == "succeeded" || time.Now().After(limit) {
			t.Fatal(rows)
		}
		time.Sleep(time.Millisecond)
	}
	a.call(t, "POST", "runs/"+id+"/cancel", "{}", 200)
	for {
		view := a.call(t, "GET", "dashboard", "", 200)
		if strings.Contains(view, `"state":"canceled"`) && strings.Contains(view, `"versions":[]`) {
			break
		}
		if time.Now().After(limit) {
			t.Fatal(view)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestPlanTransitions(t *testing.T) {
	for _, tc := range []struct{ expr, after, want string }{
		{"30 1 * * *", "2025-11-02T05:30:00Z", "2025-11-03T06:30:00Z"},
		{"30 2 * * *", "2025-03-09T05:00:00Z", "2025-03-10T06:30:00Z"},
		{"0,30 8-18 * * 1-5", "2025-03-07T23:30:00Z", "2025-03-10T12:00:00Z"},
	} {
		p, err := parsePlan(tc.expr, "America/New_York")
		must(t, err)
		start, err := time.Parse(time.RFC3339, tc.after)
		must(t, err)
		got, err := p.next(start)
		must(t, err)
		if time.Unix(got, 0).UTC().Format(time.RFC3339) != tc.want {
			t.Fatal(tc, time.Unix(got, 0).UTC())
		}
	}
	for _, expr := range []string{"* * * *", "0 25 * * *", "*/0 * * * *", "1 2 3 4 5-1"} {
		if _, err := parsePlan(expr, "UTC"); err == nil {
			t.Fatal(expr)
		}
	}
}
