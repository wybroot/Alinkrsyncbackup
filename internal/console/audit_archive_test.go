package console

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func auditRequest(a *client, path string) *http.Request {
	r := httptest.NewRequest("POST", "https://localhost/api/v1/audit/archive?"+path, strings.NewReader("{}"))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-CSRF-Token", a.csrf)
	r.AddCookie(a.cookie)
	return r
}

func TestAuditArchive(t *testing.T) {
	f := setup(t)
	a := f.login(t, "reader", "auditor", "*")
	ops := f.login(t, "ops", "operator", "web")
	db := f.c.db
	count := 3003
	if os.Getenv("ALINK_MEASURE_AUDIT") == "1" {
		count = 100000
	}
	const seed = "WITH RECURSIVE numbers(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM numbers WHERE i<CAST(? AS INTEGER)) "
	must(t, db.Exec(seed+`INSERT INTO activity(at,actor,action,target) SELECT 500+i/10,'ops','手工','ui-'||i FROM numbers`, strconv.Itoa(count)))
	must(t, db.Exec(seed+`INSERT INTO audit(at,action,version,result) SELECT datetime(500+i/10,'unixepoch'),'verify','job-'||i,'sensitive' FROM numbers`, strconv.Itoa(count)))
	const filter = "from=500&until=20000"
	check := func(a *client, q string, want int, after func()) {
		t.Helper()
		rec := httptest.NewRecorder()
		start := time.Now()
		f.handler.ServeHTTP(&revokingRecorder{ResponseWriter: rec, after: after}, auditRequest(a, q))
		t.Logf("archive %d rows, %d bytes, %s", want, rec.Body.Len(), time.Since(start))
		if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/zip" {
			t.Fatal(rec.Code, rec.Body.String())
		}
		data := rec.Body.Bytes()
		z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		must(t, err)
		read := func(name string) []byte {
			r, err := z.Open(name)
			must(t, err)
			defer r.Close()
			b, err := io.ReadAll(r)
			must(t, err)
			return b
		}
		var m auditManifest
		must(t, json.Unmarshal(read("manifest.json"), &m))
		if m.Rows != want || m.Filters["from"] != "500" || m.Format != "alink-audit-v1" || len(m.Parts) != (want+999)/1000 || len(z.File) != len(m.Parts)+1 || !strings.Contains(rec.Header().Get("Content-Disposition"), m.ID) {
			t.Fatal(m)
		}
		seen := map[string]bool{}
		for i, p := range m.Parts {
			raw := read(p.File)
			if fmt.Sprintf("%x", sha256.Sum256(raw)) != p.SHA256 || p.Rows != min(1000, want-1000*i) || bytes.Contains(raw, []byte("sensitive")) {
				t.Fatal(p)
			}
			lines := bytes.Split(bytes.TrimSpace(raw), []byte("\n"))
			if len(lines) != p.Rows {
				t.Fatal(p)
			}
			for _, line := range lines {
				var row record
				must(t, json.Unmarshal(line, &row))
				target := row["target"]
				if seen[target] || strings.Contains(target, "late") || a == ops && row["actor"] != "ops" || len(row) != 5 {
					t.Fatal(row)
				}
				seen[target] = true
			}
		}
		hash := fmt.Sprintf("%x", sha256.Sum256(data))
		logs, err := db.Query("SELECT target FROM activity WHERE action='归档操作审计' AND outcome='succeeded' AND target LIKE ?", m.ID+"%")
		must(t, err)
		if len(logs) != 1 || !strings.Contains(logs[0][0], hash) {
			t.Fatal(logs)
		}
	}
	check(a, filter, 2*count, func() {
		must(t, db.Exec("INSERT INTO activity(at,actor,action,target) VALUES(500,'other','补入','late-user')"))
		must(t, db.Exec("INSERT INTO audit(at,action,version,result) VALUES(datetime(500,'unixepoch'),'verify','late-worker','sensitive')"))
	})
	check(ops, filter, count, nil)
	check(ops, filter+"&actor=other", 0, nil)
	for _, bad := range []string{"before=500.1.1", "actor=a&actor=b", "from=999&until=9", "outcome=unknown", "noSuchField=true"} {
		a.call(t, "POST", "audit/archive?"+bad, "{}", 400)
	}
	a.call(t, "POST", "audit/archive", `{"bad":1}`, 400)
	req := auditRequest(a, filter)
	req.Header.Del("X-CSRF-Token")
	denied := httptest.NewRecorder()
	f.handler.ServeHTTP(denied, req)
	if denied.Code != 403 {
		t.Fatal(denied.Code)
	}
}

func TestAuditArchiveRevoked(t *testing.T) {
	f := setup(t)
	a := f.login(t, "reader", "auditor", "*")
	must(t, f.c.db.Exec(`WITH RECURSIVE numbers(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM numbers WHERE i<3200)
 INSERT INTO activity(at,actor,action,target) SELECT 500,'ops','手工',hex(randomblob(32)) FROM numbers`))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.handler.ServeHTTP(&revokingRecorder{ResponseWriter: w, after: func() {
			f.c.mu.Lock()
			defer f.c.mu.Unlock()
			delete(f.c.sessions, a.cookie.Value)
		}}, r)
	}))
	defer server.Close()
	req := auditRequest(a, "")
	req.RequestURI = ""
	req.URL.Scheme = "http"
	req.URL.Host = strings.TrimPrefix(server.URL, "http://")
	resp, err := server.Client().Do(req)
	if err == nil {
		defer resp.Body.Close()
		partial, readErr := io.ReadAll(resp.Body)
		if readErr == nil {
			t.Fatal("interrupted response reported success")
		}
		if _, e := zip.NewReader(bytes.NewReader(partial), int64(len(partial))); e == nil {
			t.Fatal("interrupted zip accepted")
		}
	}
	f.c.mu.Lock()
	defer f.c.mu.Unlock()
	logs, e := f.c.db.Query("SELECT outcome FROM activity WHERE action='归档操作审计'")
	must(t, e)
	if len(logs) != 1 || logs[0][0] != "failed" {
		t.Fatal(logs)
	}
}
