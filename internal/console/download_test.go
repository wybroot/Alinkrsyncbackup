package console

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The recorder revokes a session at deterministic boundaries, without
// introducing sleeps or relying on the filesystem verification duration.
type revokingRecorder struct {
	http.ResponseWriter
	before, after func()
}

func (w *revokingRecorder) SetWriteDeadline(time.Time) error {
	if w.before != nil {
		w.before()
	}
	return nil
}
func (w *revokingRecorder) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	if w.after != nil {
		w.after()
		w.after = nil
	}
	return n, err
}

func TestDownloadRevocation(t *testing.T) {
	f := setup(t)
	owner := f.login(t, "boss", "admin", "")
	job := owner.job(t)
	content := bytes.Repeat([]byte("a"), 2*downloadChunk+7)
	must(t, os.WriteFile(filepath.Join(f.src, "secret"), content, 0600))
	must(t, os.WriteFile(filepath.Join(f.src, "empty"), nil, 0600))
	version := owner.post(t, "jobs/"+job+"/runs", "{}")
	_, err := f.c.runOne(t.Context())
	must(t, err)
	perform := func(op, stage, path string) *httptest.ResponseRecorder {
		t.Helper()
		a := f.login(t, "reader", "restorer", "web")
		req := httptest.NewRequest("POST", "https://localhost/api/v1/restores/"+op, strings.NewReader(`{"Version":"`+version+`","Path":"`+path+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", a.csrf)
		req.AddCookie(a.cookie)
		rec := httptest.NewRecorder()
		w := &revokingRecorder{ResponseWriter: rec}
		revoke := func() {
			f.c.mu.Lock()
			defer f.c.mu.Unlock()
			delete(f.c.sessions, a.cookie.Value)
		}
		if stage == "before" {
			w.before = revoke
		}
		if stage == "after" {
			w.after = func() {
				f.c.mu.Lock()
				defer f.c.mu.Unlock()
				must(t, f.c.db.Exec("UPDATE accounts SET revision=? WHERE name='reader'", token()))
			}
		}
		f.handler.ServeHTTP(w, req)
		return rec
	}
	for _, op := range []string{"explore", "browse", "bases", "download"} {
		w := perform(op, "before", "secret")
		if w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), "secret") || w.Header().Get("Content-Disposition") != "" {
			t.Fatal(op, w.Code, w.Body.Len())
		}
	}
	interrupted := perform("download", "after", "secret")
	if interrupted.Body.Len() != downloadChunk || interrupted.Header().Get("Content-Length") != fmt.Sprint(len(content)) {
		t.Fatal(interrupted.Body.Len(), interrupted.Header())
	}
	rows, err := f.c.db.Query("SELECT state FROM deliveries WHERE actor='reader' AND state='failed'")
	must(t, err)
	if len(rows) != 2 {
		t.Fatal(rows)
	}
	complete := perform("download", "", "secret")
	if complete.Code != 200 || !bytes.Equal(complete.Body.Bytes(), content) {
		t.Fatal(complete.Code, complete.Body.Len())
	}
	a := f.login(t, "reader", "restorer", "web")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.handler.ServeHTTP(&revokingRecorder{ResponseWriter: w, after: func() {
			f.c.mu.Lock()
			defer f.c.mu.Unlock()
			delete(f.c.sessions, a.cookie.Value)
		}}, r)
	}))
	defer server.Close()
	req, err := http.NewRequestWithContext(t.Context(), "POST", server.URL+"/api/v1/restores/download", strings.NewReader(`{"Version":"`+version+`","Path":"secret"}`))
	must(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", a.csrf)
	req.AddCookie(a.cookie)
	resp, err := server.Client().Do(req)
	must(t, err)
	defer resp.Body.Close()
	payload, err := io.ReadAll(resp.Body)
	if !errors.Is(err, io.ErrUnexpectedEOF) || len(payload) != downloadChunk || resp.ContentLength != int64(len(content)) {
		t.Fatal(resp.Status, len(payload), resp.ContentLength, err)
	}
	empty := perform("download", "", "empty")
	if empty.Code != 200 || empty.Body.Len() != 0 || empty.Header().Get("Content-Length") != "0" {
		t.Fatal(empty.Code, empty.Body.Len())
	}
}
