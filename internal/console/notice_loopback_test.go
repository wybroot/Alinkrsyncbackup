package console

import (
	"alinkbackup/internal/backup"
	"bufio"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Isolate the process-wide certificate cache. Both receivers bind only to
// loopback, and the real dispatcher must validate their TLS certificates.
func TestNoticeLoopback(t *testing.T) {
	if os.Getenv("ALINK_LOCAL_NOTICE_CHILD") != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestNoticeLoopback$", "-test.timeout=60s")
		cmd.Env = append(os.Environ(), "ALINK_LOCAL_NOTICE_CHILD=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	const secret = "local-test-only-0123456789abcdef"
	hooks := make(chan notification, 6)
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		var n notification
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(raw)
		if err != nil || json.Unmarshal(raw, &n) != nil || n.ID == "" || r.Header.Get("Idempotency-Key") != n.ID || r.Header.Get("X-Alink-Signature") != fmt.Sprintf("sha256=%x", mac.Sum(nil)) {
			t.Error("invalid signed webhook")
			w.WriteHeader(400)
			return
		}
		hooks <- n
		if len(hooks) == 1 {
			http.Error(w, "private response", 429)
			return
		}
		w.WriteHeader(202)
	}))
	defer receiver.Close()
	dir := t.TempDir()
	cert := filepath.Join(dir, "trusted.pem")
	must(t, os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: receiver.Certificate().Raw}), 0600))
	t.Setenv("SSL_CERT_FILE", cert)
	// Keep system trust directories out of this isolated TLS test.
	t.Setenv("SSL_CERT_DIR", t.TempDir())
	smtp, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: receiver.TLS.Certificates, MinVersion: tls.VersionTLS12})
	must(t, err)
	defer smtp.Close()
	messages := make(chan notification, 3)
	done := make(chan error, 1)
	go func() {
		for i := range 3 {
			conn, e := smtp.Accept()
			if e != nil {
				done <- e
				return
			}
			n, e := receiveTestMessage(conn, secret, i == 0)
			conn.Close()
			if e != nil {
				done <- e
				return
			}
			messages <- n
		}
		done <- nil
	}()
	key := filepath.Join(dir, "key")
	must(t, os.WriteFile(key, []byte(secret), 0600))
	cfg := filepath.Join(dir, "channels")
	raw, err := json.Marshal(map[string]channel{
		"hook":  {Type: "webhook", URL: receiver.URL + "/private", SecretFile: key},
		"email": {Type: "email", Server: smtp.Addr().String(), From: "ops@example.invalid", To: "alerts@example.invalid", User: "sender", SecretFile: key},
	})
	must(t, err)
	must(t, os.WriteFile(cfg, raw, 0600))
	f := setup(t)
	c := f.c
	must(t, c.ConfigureChannels(cfg))
	admin := f.login(t, "boss", "admin", "")
	job := admin.job(t)
	for _, body := range []string{"private alarm", "private alarm", ""} {
		must(t, backup.Alarm(c.db, job, "backup", body))
	}
	at := now()
	for step, sec := range []int64{0, 0, 59, 60, 60, 60, 60, 61} {
		ok, e := c.sendOne(t.Context(), at+sec, deliver)
		must(t, e)
		if ok != (sec != 59 && sec != 61) {
			rows, err := c.db.Query(`SELECT o.route,o.event,a.attempt,a.state,a.detail,a.ended-a.started
 FROM notice_attempts a JOIN outbox o ON o.id=a.notice ORDER BY a.rowid`)
			must(t, err)
			select {
			case err := <-done:
				t.Logf("SMTP receiver finished: %v", err)
			default:
			}
			t.Fatalf("dispatch step %d at +%ds returned %t, webhook count %d, SMTP count %d, attempts %v", step, sec, ok, len(hooks), len(messages), rows)
		}
	}
	select {
	case err := <-done:
		must(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("missing SMTP transactions")
	}
	for route, ch := range map[string]chan notification{"hook": hooks, "email": messages} {
		if len(ch) != 3 {
			t.Fatal(route, len(ch))
		}
		first, second, last := <-ch, <-ch, <-ch
		if first != second || first.Event != "raised" || last.Event != "resolved" || last.ID == first.ID || first.Job != job || last.Job != job {
			t.Fatal(route, first, second, last)
		}
		raw := admin.call(t, "GET", "notices/"+first.ID, "", 200)
		var view struct {
			Notice   record
			Attempts []record
		}
		must(t, json.Unmarshal([]byte(raw), &view))
		failed, ok := "HTTP 429", "HTTP 202"
		if route == "email" {
			failed, ok = "SMTP 451", "SMTP 已接受"
		}
		if strings.Contains(raw, "private") || strings.Contains(raw, secret) || view.Notice["state"] != "succeeded" || len(view.Attempts) != 2 || view.Attempts[0]["detail"] != ok || view.Attempts[1]["detail"] != failed || view.Attempts[1]["due"] != stamp(at+60) {
			t.Fatalf("unexpected %s delivery history", route)
		}
	}
}

func receiveTestMessage(conn net.Conn, secret string, reject bool) (notification, error) {
	var n notification
	// Give the real dispatcher's 12-second timeout precedence even when
	// the first TLS handshake is slow under the race detector.
	if err := conn.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
		return n, err
	}
	r := textproto.NewReader(bufio.NewReader(conn))
	auth := base64.StdEncoding.EncodeToString([]byte("\x00sender\x00" + secret))
	for i, s := range [][2]string{
		{"220 local", "EHLO "}, {"250-local\r\n250 AUTH PLAIN", "AUTH PLAIN " + auth}, {"235 ok", "MAIL FROM:<ops@example.invalid>"}, {"250 ok", "RCPT TO:<alerts@example.invalid>"}, {"250 ok", "DATA"},
	} {
		if _, e := fmt.Fprint(conn, s[0]+"\r\n"); e != nil {
			return n, e
		}
		line, e := r.ReadLine()
		if e != nil || !strings.HasPrefix(line, s[1]) {
			return n, fmt.Errorf("unexpected SMTP command at step %d", i)
		}
	}
	if _, e := fmt.Fprint(conn, "354 continue\r\n"); e != nil {
		return n, e
	}
	body, e := r.ReadDotBytes()
	if e != nil {
		return n, e
	}
	msg, e := mail.ReadMessage(strings.NewReader(string(body)))
	if e != nil {
		return n, e
	}
	if json.NewDecoder(msg.Body).Decode(&n) != nil || msg.Header.Get("Message-ID") != "<"+n.ID+"@alinkbackup.local>" || strings.Contains(string(body), secret) {
		return n, fmt.Errorf("invalid SMTP body")
	}
	if reject {
		_, e = fmt.Fprint(conn, "451 private response\r\n")
	} else {
		// Close immediately after accepting DATA. A missing QUIT reply must not cause a duplicate.
		_, e = fmt.Fprint(conn, "250 accepted\r\n")
	}
	return n, e
}
