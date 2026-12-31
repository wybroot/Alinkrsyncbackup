package console

import (
	"alinkbackup/internal/backup"
	"bytes"
	"context"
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
		if stage == "cancel" {
			ctx, cancel := context.WithCancel(req.Context())
			defer cancel()
			req = req.WithContext(ctx)
			w.before = cancel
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
	for _, op := range []string{"explore", "browse", "bases"} {
		w := perform(op, "cancel", "secret")
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "已取消") || strings.Contains(w.Body.String(), "secret") {
			t.Errorf("%s did not report cancellation (status %d)", op, w.Code)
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
	canceled := perform("download", "cancel", "secret")
	if canceled.Code != http.StatusConflict || !strings.Contains(canceled.Body.String(), "已取消") || canceled.Header().Get("Content-Disposition") != "" {
		t.Error("canceled download reported a verification failure or started sending data")
	}
	last, err := f.c.db.Query("SELECT state,phase FROM deliveries WHERE actor='reader' ORDER BY rowid DESC LIMIT 1")
	must(t, err)
	if len(last) != 1 || last[0][0] != "failed" || !strings.Contains(last[0][1], "已取消") {
		t.Error("missing download cancellation in history", last)
	}
	complete := perform("download", "", "secret")
	if complete.Code != 200 || complete.Header().Get("Content-Type") != "application/octet-stream" || !bytes.Equal(complete.Body.Bytes(), content) {
		t.Fatal(complete.Code, complete.Body.Len())
	}
	a := f.login(t, "reader", "restorer", "web")
	checkInterruptedDownload(t, a, version, "secret", content, func() {
		f.c.mu.Lock()
		defer f.c.mu.Unlock()
		delete(f.c.sessions, a.cookie.Value)
	})
	empty := perform("download", "", "empty")
	if empty.Code != 200 || empty.Header().Get("Content-Type") != "application/octet-stream" || empty.Body.Len() != 0 || empty.Header().Get("Content-Length") != "0" {
		t.Fatal(empty.Code, empty.Body.Len())
	}
}

func checkInterruptedDownload(t *testing.T, a *client, version, name string, content []byte, after func()) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.f.handler.ServeHTTP(&revokingRecorder{ResponseWriter: w, after: after}, r)
	}))
	defer server.Close()
	body := fmt.Sprintf(`{"Version":%q,"Path":%q}`, version, name)
	req, err := http.NewRequestWithContext(t.Context(), "POST", server.URL+"/api/v1/restores/download", strings.NewReader(body))
	must(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", a.csrf)
	req.AddCookie(a.cookie)
	resp, err := server.Client().Do(req)
	must(t, err)
	defer resp.Body.Close()
	payload, err := io.ReadAll(resp.Body)
	if !errors.Is(err, io.ErrUnexpectedEOF) || !bytes.Equal(payload, content[:downloadChunk]) || resp.ContentLength != int64(len(content)) {
		t.Errorf("received %d/%d bytes, error %v", len(payload), resp.ContentLength, err)
	}
}

// Change the synthetic snapshot only after verification and the first HTTP
// write. A client must not receive a complete response for mixed contents.
func TestDownloadChangedDuringTransfer(t *testing.T) {
	for _, mode := range []string{"same-size", "growth", "truncated"} {
		t.Run(mode, func(t *testing.T) {
			f := setup(t)
			owner := f.login(t, "boss", "admin", "")
			job := owner.job(t)
			content := bytes.Repeat([]byte("a"), downloadChunk+7)
			must(t, os.WriteFile(filepath.Join(f.src, "sample"), content, 0600))
			version := owner.post(t, "jobs/"+job+"/runs", "{}")
			_, err := f.c.runOne(t.Context())
			must(t, err)
			must(t, os.Rename(f.src, f.src+".offline"))
			path := filepath.Join(f.c.store.Pool, "snapshots", version, "tree", "sample")
			st, err := os.Stat(path)
			must(t, err)
			updated := bytes.Clone(content)
			switch mode {
			case "same-size":
				updated[downloadChunk] = 'b'
			case "growth":
				updated = append(updated, 'c')
			case "truncated":
				updated = updated[:downloadChunk]
			}
			a := f.login(t, "reader", "restorer", "web")
			checkInterruptedDownload(t, a, version, "sample", content, func() {
				if err := os.WriteFile(path, updated, 0600); err != nil {
					t.Error(err)
				}
				if err := os.Chtimes(path, st.ModTime(), st.ModTime()); err != nil {
					t.Error(err)
				}
			})
			rows, err := f.c.db.Query(`SELECT d.state,d.phase,a.outcome FROM deliveries d JOIN activity a
 ON a.target=d.id||' '||d.origin AND a.actor=d.actor
 WHERE d.actor='reader' AND d.origin=? AND a.action='恢复 download failed'`, version)
			must(t, err)
			if len(rows) != 1 || rows[0][0] != "failed" || !strings.Contains(rows[0][1], "下载") || rows[0][2] != "failed" {
				t.Fatalf("download result and audit: %v", rows)
			}
			must(t, os.WriteFile(path, content, 0600))
			must(t, os.Chtimes(path, st.ModTime(), st.ModTime()))
			got := a.call(t, "POST", "restores/download", `{"Version":"`+version+`","Path":"sample"}`, 200)
			if !bytes.Equal([]byte(got), content) {
				t.Fatal("download after repair differs from original")
			}
		})
	}
}

func TestPrimaryPreviewReadCancellation(t *testing.T) {
	f := setup(t)
	a := f.login(t, "owner", "admin", "")
	job := a.job(t)
	work, root := t.TempDir(), t.TempDir()
	must(t, os.Chmod(work, 0700))
	f.c.destinations = map[string]backup.Destination{"sandbox": {Root: root, Work: work, Isolated: true, Allow: []string{"owner"}}}
	id := a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := f.c.runOne(t.Context())
	must(t, err)
	body := `{"Version":"` + id + `","Target":"sandbox"}`
	for _, tc := range []struct {
		msg     string
		timeout bool
	}{{"已取消", false}, {"超时", true}} {
		ctx, cancel := context.WithCancel(t.Context())
		if tc.timeout {
			cancel()
			ctx, cancel = context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		}
		req := httptest.NewRequestWithContext(ctx, "POST", "https://localhost/api/v1/restores/preview", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", a.csrf)
		req.AddCookie(a.cookie)
		out := httptest.NewRecorder()
		f.handler.ServeHTTP(&revokingRecorder{ResponseWriter: out, before: cancel}, req)
		cancel()
		rows, e := f.c.db.Query("SELECT state,phase FROM deliveries WHERE origin=? ORDER BY rowid DESC LIMIT 1", id)
		must(t, e)
		if out.Code != http.StatusConflict || !strings.Contains(out.Body.String(), tc.msg) || len(rows) != 1 || rows[0][0] != "failed" || !strings.Contains(rows[0][1], tc.msg) {
			t.Error("preview read did not record", tc.msg, out.Code, rows)
		}
	}
	a.call(t, "POST", "restores/preview", body, 200)
}
