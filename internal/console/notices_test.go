package console

import (
	"alinkbackup/internal/backup"
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func routeFile(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "routes")
	secret := filepath.Join(dir, "secret")
	must(t, os.WriteFile(secret, []byte(strings.Repeat("z", 32)), 0600))
	raw, _ := json.Marshal(map[string]channel{"hook": {Type: "webhook", URL: "https://example.invalid/test", SecretFile: secret}})
	must(t, os.WriteFile(cfg, raw, 0600))
	return cfg
}

func TestNoticeOutbox(t *testing.T) {
	f := setup(t)
	c := f.c
	cfg := routeFile(t)
	must(t, c.ConfigureChannels(cfg))
	admin := f.login(t, "admin", "admin", "")
	operator := f.login(t, "ops", "operator", "web")
	job := admin.job(t)
	must(t, backup.Alarm(c.db, job, "backup", "故障"))
	must(t, backup.Alarm(c.db, job, "backup", "故障"))
	must(t, backup.Alarm(c.db, job, "backup", "故障变化"))
	operator.call(t, "POST", "notices/1/ack", "{}", 403)
	admin.call(t, "POST", "notices/1/ack", "{}", 200)
	admin.call(t, "POST", "notices/1/ack", "{}", 403)
	dashboard := admin.call(t, "GET", "dashboard", "", 200)
	if strings.Contains(dashboard, "example.invalid") || strings.Contains(dashboard, strings.Repeat("z", 32)) || !strings.Contains(dashboard, `"ack":"admin"`) {
		t.Fatal(dashboard)
	}
	if strings.Contains(operator.call(t, "GET", "dashboard", "", 200), `"outbox"`) {
		t.Fatal("operator access")
	}
	must(t, backup.Alarm(c.db, job, "backup", ""))
	docs := []notification{}
	send := func(ctx context.Context, r channel, n notification) receipt {
		if !c.mu.TryLock() {
			t.Fatal("network holds console lock")
		}
		c.mu.Unlock()
		docs = append(docs, n)
		if len(docs) < 3 {
			return temporary
		}
		return receipt{true, false, "HTTP 200"}
	}
	for _, at := range []int64{10, 69, 70, 369, 370, 371, 372} {
		_, err := c.sendOne(t.Context(), at, send)
		must(t, err)
	}
	if len(docs) != 4 || docs[0].Event != "raised" || docs[0] != docs[1] || docs[0] != docs[2] || docs[3].Event != "resolved" || docs[0].ID == docs[3].ID {
		t.Fatal(docs)
	}
	operator.call(t, "POST", "notices/hook/test", "{}", 403)
	admin.call(t, "POST", "notices/hook/test", "{}", 200)
	p, err := c.claimNotice(400)
	must(t, err)
	if p.Event != "test" {
		t.Fatal(p)
	}
	must(t, c.ConfigureChannels(cfg))
	_, err = c.sendOne(t.Context(), 410, func(_ context.Context, _ channel, n notification) receipt {
		if n.ID != p.ID {
			t.Fatal(n)
		}
		return receipt{false, false, "HTTP 400"}
	})
	must(t, err)
	route := "notices/" + p.ID
	operator.call(t, "GET", route, "", 403)
	admin.call(t, "GET", "notices/unknown", "", 403)
	admin.call(t, "POST", "notices/"+p.ID+"/retry", "{}", 200)
	admin.call(t, "POST", "notices/"+p.ID+"/retry", "{}", 403)
	_, err = c.sendOne(t.Context(), 420, send)
	must(t, err)
	raw := admin.call(t, "GET", route, "", 200)
	var view struct {
		Notice   record
		Attempts []record
	}
	must(t, json.Unmarshal([]byte(raw), &view))
	if strings.Contains(raw, "example.invalid") || strings.Contains(raw, "fingerprint") || strings.Contains(raw, strings.Repeat("z", 32)) || view.Notice["attempts"] != "3" || len(view.Attempts) != 3 {
		t.Fatal("invalid notice detail")
	}
	if view.Attempts[2]["state"] != "interrupted" || view.Attempts[2]["ended"] != "" || view.Attempts[1]["detail"] != "HTTP 400" || view.Attempts[0]["state"] != "succeeded" || view.Attempts[0]["attempt"] != "3" {
		t.Fatal(view.Attempts)
	}
	rows, err := c.db.Query("SELECT count(*) FROM queue")
	must(t, err)
	if rows[0][0] != "0" {
		t.Fatal("notification scheduled backup")
	}
	must(t, backup.Alarm(c.db, job, "backup", "新故障"))
	must(t, c.ConfigureChannels(""))
	if pending, err := c.claimNotice(500); err != nil || pending.ID != "" {
		t.Fatal(pending, err)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestNotificationTransport(t *testing.T) {
	path := routeFile(t)
	rs, err := loadChannels(path)
	must(t, err)
	hook := rs["hook"]
	n := notification{ID: token(), Event: "raised", At: now(), Job: "docs", Kind: "backup"}
	for _, code := range []int{202, 302, 400, 429, 500} {
		rt := roundTrip(func(req *http.Request) (*http.Response, error) {
			raw, err := io.ReadAll(req.Body)
			must(t, err)
			var data notification
			must(t, json.Unmarshal(raw, &data))
			m := hmac.New(sha256.New, []byte(hook.secret))
			m.Write(raw)
			if data != n || req.Method != "POST" || req.Header.Get("Idempotency-Key") != n.ID || req.Header.Get("X-Alink-Signature") != fmt.Sprintf("sha256=%x", m.Sum(nil)) {
				t.Fatal("webhook mismatch")
			}
			return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("private"))}, nil
		})
		rc := postHook(t.Context(), rt, hook, n)
		if rc.ok != (code == 202) || rc.retry != (code == 429 || code == 500) || strings.Contains(rc.detail, "private") {
			t.Fatal(rc)
		}
	}
	must(t, os.Chmod(hook.SecretFile, 0644))
	if CheckChannels(path) == nil {
		t.Fatal("accepted public secret")
	}

	client, server := net.Pipe()
	defer server.Close()
	defer client.Close()
	must(t, client.SetDeadline(time.Now().Add(5*time.Second)))
	done := make(chan error, 1)
	go func() {
		done <- sendMail(client, "localhost", channel{From: "ops@example.invalid", To: "backups@example.invalid", User: "sender", secret: "test-only"}, n)
	}()
	r := bufio.NewReader(server)
	must(t, server.SetDeadline(time.Now().Add(5*time.Second)))
	line := func() string { v, err := r.ReadString('\n'); must(t, err); return v }
	for _, step := range [][2]string{{"220 local", "EHLO"}, {"250-AUTH PLAIN\r\n250 ok", "AUTH PLAIN"}, {"235 ok", "MAIL FROM:"}, {"250 ok", "RCPT TO:"}, {"250 ok", "DATA"}} {
		fmt.Fprint(server, step[0]+"\r\n")
		if !strings.HasPrefix(line(), step[1]) {
			t.Fatal(step)
		}
	}
	fmt.Fprint(server, "354 continue\r\n")
	var body strings.Builder
	for l := line(); l != ".\r\n"; l = line() {
		body.WriteString(l)
	}
	if !strings.Contains(body.String(), n.ID) || strings.Contains(body.String(), "test-only") {
		t.Fatal("bad email payload")
	}
	fmt.Fprint(server, "250 accepted\r\n")
	if line() != "QUIT\r\n" {
		t.Fatal("no quit")
	}
	fmt.Fprint(server, "221 bye\r\n")
	must(t, <-done)
}

func TestNoticeRiskPages(t *testing.T) {
	f := setup(t)
	c := f.c
	a := f.login(t, "boss", "admin", "")
	must(t, c.ConfigureChannels(routeFile(t)))
	job := a.job(t)
	must(t, backup.Alarm(c.db, job, "source", "故障"))
	must(t, backup.Alarm(c.db, job, "source", ""))
	must(t, c.db.Exec("UPDATE outbox SET state='failed' WHERE event='raised'"))
	must(t, c.db.Transaction(func() error {
		for i := range 26 {
			if err := c.db.Exec("INSERT INTO outbox(id,route,fingerprint,event,created,state) SELECT ?,id,fingerprint,'test',unixepoch(),'failed' FROM notice_routes", stamp(int64(100+i))); err != nil {
				return err
			}
		}
		return nil
	}))
	const path = "dashboard?noticeState="
	f.login(t, "aud", "auditor", "").call(t, "GET", path+"failed", "", 403)
	a.call(t, "GET", path+"unknown", "", 400)
	a.call(t, "GET", path+"failed&noticeBefore=-1", "", 400)
	var v struct {
		Outbox     []record
		NextNotice string
		Health     healthView
	}
	read := func(q string, n int) {
		t.Helper()
		must(t, json.Unmarshal([]byte(a.call(t, "GET", path+q+"&health=1", "", 200)), &v))
		if len(v.Outbox) != n {
			t.Fatal(q, len(v.Outbox))
		}
	}
	read("failed", 25)
	next := v.NextNotice
	if next == "" || v.Outbox[0]["id"] != "125" {
		t.Fatal(next)
	}
	found := false
	for _, risk := range v.Health.Risks {
		if risk["area"] == "delivery" && strings.HasPrefix(risk["message"], "26 条") {
			found = true
		}
	}
	if !found {
		t.Fatal(v.Health.Risks)
	}
	a.call(t, "POST", "notices/125/retry", "{}", 200)
	read("failed&noticeBefore="+next, 1)
	if v.Outbox[0]["id"] != "100" || v.NextNotice != "" {
		t.Fatal(v.Outbox)
	}
	read("pending", 2)
	read("all", 25)
	read("all&noticeBefore="+v.NextNotice, 3)
	if v.Outbox[2]["event"] != "raised" {
		t.Fatal(v.Outbox)
	}
}
