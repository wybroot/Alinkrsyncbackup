package console

import (
	"alinkbackup/internal/backup"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type deadlineRecorder struct {
	*httptest.ResponseRecorder
	deadline time.Time
}

func (w *deadlineRecorder) SetWriteDeadline(at time.Time) error {
	w.deadline = at
	return nil
}

func TestArchiveReadDeadline(t *testing.T) {
	f := setup(t)
	a := f.login(t, "boss", "admin", "")
	for _, tc := range []struct {
		path string
		csrf string
		long bool
	}{
		{"archive-points/1/verify-file", a.csrf, true},
		{"archive-points/1/timeline", a.csrf, true},
		{"archive-points/1/check-preview", a.csrf, true},
		{"archive-checks/1/retry-preview", a.csrf, true},
		{"archive-points/1/verify-file", "", false},
		{"archive-points/1/explore", a.csrf, false},
	} {
		// A missing point exercises dispatch without waiting for a slow store.
		req := httptest.NewRequest("POST", "https://localhost/api/v1/"+tc.path, strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", tc.csrf)
		req.AddCookie(a.cookie)
		w := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		start := time.Now()
		f.handler.ServeHTTP(w, req)
		if tc.long {
			if w.deadline.Before(start.Add(5*time.Minute)) || w.deadline.After(time.Now().Add(310*time.Second)) {
				t.Errorf("%s: unexpected read deadline %v", tc.path, w.deadline)
			}
		} else if !w.deadline.IsZero() {
			t.Errorf("%s: default deadline changed", tc.path)
		}
	}
}

func TestArchivePathHistoryAndRecovery(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	c := f.c
	other := f.login(t, "other", "restorer", "db")
	root, work := t.TempDir(), t.TempDir()
	must(t, os.Chmod(work, 0700))
	c.destinations = map[string]backup.Destination{"safe": {Root: root, Work: work, Isolated: true, Allow: []string{"boss", "other"}}}
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	var ids []string
	save := func() {
		a.key = token()
		ids = append(ids, a.post(t, "jobs/"+job+"/runs", "{}"))
		_, e := c.runOne(t.Context())
		must(t, e)
		ok, e := c.copyOne(t.Context())
		must(t, e)
		if !ok {
			t.Fatal("no replica")
		}
	}
	file := filepath.Join(f.src, "报告")
	must(t, os.WriteFile(filepath.Join(f.src, "empty"), nil, 0600))
	must(t, os.WriteFile(filepath.Join(f.src, "gone"), []byte("gone"), 0600))
	save()
	must(t, os.WriteFile(file, []byte("replacement"), 0600))
	must(t, os.Remove(filepath.Join(f.src, "gone")))
	save()
	must(t, os.Remove(file))
	save()
	must(t, os.Rename(c.store.Pool, c.store.Pool+"-offline"))
	must(t, os.Rename(f.src, f.src+"-offline"))
	base := "archive-points/1/"
	body := `{"Target":"safe","Path":"报告"}`
	for _, op := range []string{"timeline", "verify-file"} {
		other.call(t, "POST", base+op, body, 403)
		a.call(t, "POST", base+op, `{"Target":"safe","Path":"../报告"}`, 403)
	}
	history := func(body string) archiveTimeline {
		var v archiveTimeline
		payload := a.call(t, "POST", base+"timeline", body, 200)
		if strings.Contains(payload, target.Root) || strings.Contains(payload, "secret file") {
			t.Fatal(payload)
		}
		must(t, json.Unmarshal([]byte(payload), &v))
		return v
	}
	v := history(body)
	if len(v.Items) != 3 || v.Items[0].Change != "deleted" || v.Items[1].Change != "content" || v.Items[2].Change != "first" {
		t.Fatal(v)
	}
	if page := history(`{"Target":"safe","Path":"报告","Before":"2"}`); len(page.Items) != 1 || page.Items[0].Origin != ids[0] {
		t.Fatal(page)
	}
	verify := func(path string) {
		var row archivePathRow
		raw := a.call(t, "POST", base+"verify-file", `{"Target":"safe","Path":"`+path+`"}`, 200)
		must(t, json.Unmarshal([]byte(raw), &row))
		if !row.Verified || row.Origin != ids[0] || row.Digest == "" || strings.Contains(raw, "secret file") {
			t.Fatal(raw)
		}
		if path == "报告" && row.Digest != fmt.Sprintf("%x", sha256.Sum256([]byte("secret file"))) {
			t.Fatal(row)
		}
	}
	verify("报告")
	verify("empty")
	a.call(t, "POST", "archive-points/3/verify-file", body, 403)
	path := "archive-points/2/previous"
	for _, p := range []string{`["empty"]`, `["报告","报告"]`, `["unknown"]`} {
		a.call(t, "POST", path, `{"Base":"1","Target":"safe","Paths":`+p+`}`, 403)
	}
	var preview archivePreview
	must(t, json.Unmarshal([]byte(a.call(t, "POST", path, `{"Base":"1","Target":"safe","Paths":["报告","gone"]}`, 200)), &preview))
	if preview.Origin != ids[0] || preview.Scope.ComparedWith != ids[1] || strings.Join(preview.Scope.Changes, ",") != "content,deleted" {
		t.Fatal(preview)
	}
	run := a.post(t, base+"apply", `{"Token":"`+preview.Token+`"}`)
	ok, e := c.restoreArchiveOne(t.Context())
	must(t, e)
	if !ok {
		t.Fatal("no restore")
	}
	b, e := os.ReadFile(filepath.Join(root, "archive-"+run, "报告"))
	must(t, e)
	if string(b) != "secret file" {
		t.Fatal(string(b))
	}
	report := a.call(t, "GET", "archive-restores/"+run, "", 200)
	if !strings.Contains(report, ids[1]) || !strings.Contains(report, `"VerifiedFiles":2`) {
		t.Fatal(report)
	}
	// Signed history is still readable when one data part is corrupt.
	parts, e := filepath.Glob(filepath.Join(target.Root, ids[0]+"-*.bin"))
	must(t, e)
	if len(parts) != 1 {
		t.Fatal(parts)
	}
	must(t, os.WriteFile(parts[0], []byte("bad"), 0600))
	a.call(t, "POST", base+"verify-file", body, 403)
	must(t, os.Remove(filepath.Join(target.Root, ids[1]+".commit")))
	v = history(body)
	if v.Items[0].Change != "unknown" || v.Items[1].Change != "unavailable" || v.Items[2].Item == nil {
		t.Fatal(v)
	}
}
