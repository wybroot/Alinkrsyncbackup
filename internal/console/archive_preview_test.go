package console

import (
	"alinkbackup/internal/backup"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Start another request at the target's bandwidth lookup. This gives
// deterministic overlap while the first request has released c.mu.
type overlappingPreview struct {
	context.Context
	once  sync.Once
	start func()
}

func (p *overlappingPreview) Value(key any) any {
	p.once.Do(p.start)
	return p.Context.Value(key)
}

func TestArchivePreviewOrder(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	c := f.c
	work := t.TempDir()
	must(t, os.Chmod(work, 0700))
	c.destinations = map[string]backup.Destination{"safe": {Root: t.TempDir(), Work: work, Isolated: true, Allow: []string{"boss"}}}
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	must(t, os.WriteFile(filepath.Join(f.src, "later"), []byte("new selection"), 0600))
	a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := c.runOne(t.Context())
	must(t, err)
	ok, err := c.copyOne(t.Context())
	must(t, err)
	if !ok {
		t.Fatal("no copy")
	}
	var restore, readback string
	for _, op := range []string{"selection", "check-preview"} {
		endpoint := "archive-points/1/" + op
		var newer struct{ Token string }
		ctx := &overlappingPreview{Context: context.Background(), start: func() {
			if !c.mu.TryLock() {
				t.Fatal("preview has not released the console lock")
			}
			c.mu.Unlock()
			raw := a.call(t, "POST", endpoint, `{"Target":"safe","Paths":["later"]}`, 200)
			must(t, json.Unmarshal([]byte(raw), &newer))
		}}
		req := httptest.NewRequestWithContext(ctx, "POST", "https://localhost/api/v1/"+endpoint, strings.NewReader(`{"Target":"safe","Paths":["报告"]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", a.csrf)
		req.AddCookie(a.cookie)
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, req)
		if newer.Token == "" {
			t.Fatal("missing nested preview")
		}
		if w.Code != 403 {
			t.Errorf("%s: superseded request returned %d", op, w.Code)
		}
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		retry := httptest.NewRequestWithContext(canceled, "POST", "https://localhost/api/v1/"+endpoint, strings.NewReader(`{"Target":"safe","Paths":["报告"]}`))
		retry.Header = req.Header.Clone()
		response := httptest.NewRecorder()
		f.handler.ServeHTTP(response, retry)
		if response.Code != 403 || !strings.Contains(response.Body.String(), "已取消") {
			t.Errorf("%s: canceled read did not report cancellation", op)
		}
		if op == "selection" {
			restore = newer.Token
			p := c.archivePreviews[a.csrf]
			if p.Token != newer.Token || p.Scope == nil || strings.Join(p.Scope.Paths, ",") != "later" {
				t.Error("slow restore preview replaced the new selection")
			}
		} else {
			readback = newer.Token
			p := c.checkPreviews[a.csrf]
			if p.Token != newer.Token || len(p.Items) != 1 || p.Items[0].Path != "later" {
				t.Error("slow readback preview replaced the new selection")
			}
		}
	}
	if len(c.previewReads) != 0 {
		t.Fatal("completed requests still tracked")
	}
	// Both new approvals must be usable independently.
	id := a.post(t, "archive-points/1/apply", `{"Token":"`+restore+`"}`)
	a.call(t, "POST", "archive-restores/"+id+"/cancel", "{}", 200)
	id = a.post(t, "archive-points/1/check-apply", `{"Token":"`+readback+`"}`)
	a.call(t, "POST", "archive-checks/"+id+"/cancel", "{}", 200)
}
