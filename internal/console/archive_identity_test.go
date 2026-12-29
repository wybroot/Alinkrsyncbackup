package console

import (
	"alinkbackup/internal/backup"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOfflineReplicaIdentity(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	c := f.c
	root, work := t.TempDir(), t.TempDir()
	must(t, os.Chmod(work, 0700))
	c.destinations = map[string]backup.Destination{"safe": {Root: root, Work: work, Isolated: true, Allow: []string{"boss"}}}
	replica := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	origin := a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := c.runOne(t.Context())
	must(t, err)
	_, err = c.copyOne(t.Context())
	must(t, err)
	rows, err := c.db.Query("SELECT id,data_time FROM copies WHERE origin=? AND state='succeeded'", origin)
	must(t, err)
	if len(rows) != 1 {
		t.Fatal("missing copy")
	}
	id := rows[0][0]
	t.Logf("job=%s version=%s copy=%s", job, origin, id)
	at, err := time.Parse(time.RFC3339Nano, rows[0][1])
	must(t, err)
	// An expired primary can no longer corroborate the copy ledger.
	must(t, c.db.Exec("INSERT INTO removals(id,deleted) VALUES(?,1)", origin))
	must(t, os.Rename(c.store.Pool, c.store.Pool+"-offline"))
	must(t, os.Rename(f.src, f.src+"-offline"))
	base := "archive-points/" + id + "/"
	drill := func(want string) {
		t.Helper()
		run := a.post(t, "replicas/"+replica+"/drills/run", "{}")
		_, err := c.runDrillLane(t.Context(), copyLane)
		must(t, err)
		rows, err := c.db.Query("SELECT state FROM replica_drills WHERE id=? AND version=?", run, origin)
		must(t, err)
		if len(rows) != 1 || rows[0][0] != want {
			t.Errorf("drill want %s, got %v", want, rows)
		}
	}
	input := `{"Target":"safe"}`
	file := `{"Target":"safe","Path":"报告"}`
	must(t, c.db.Exec("UPDATE copies SET data_time=? WHERE id=?", at.Add(-time.Nanosecond).Format(time.RFC3339Nano), id))
	drill("failed")
	for _, tc := range []struct{ op, body string }{
		{"verify-file", file},
		{"check-preview", `{"Target":"safe","Paths":["报告"]}`},
		{"explore", input},
		{"preview", input},
	} {
		t.Run(tc.op, func(t *testing.T) {
			a.call(t, "POST", base+tc.op, tc.body, 403)
		})
	}
	// Equivalent offsets are valid. A size mismatch must still stop the drill.
	equivalent := at.In(time.FixedZone("UTC+8", 8*3600)).Format(time.RFC3339Nano)
	must(t, c.db.Exec("UPDATE copies SET data_time=?,bytes=bytes+1 WHERE id=?", equivalent, id))
	drill("failed")
	must(t, c.db.Exec("UPDATE copies SET bytes=bytes-1 WHERE id=?", id))
	drill("succeeded")
	// Interrupt authenticated reads without making the test wait five minutes.
	handler := f.handler
	for _, timeout := range []bool{false, true} {
		f.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			deadline := time.Now().Add(time.Hour)
			if timeout {
				deadline = time.Now().Add(-time.Second)
			}
			ctx, cancel := context.WithDeadline(r.Context(), deadline)
			cancel()
			handler.ServeHTTP(w, r.WithContext(ctx))
		})
		a.call(t, "POST", base+"verify-file", file, 403)
	}
	f.handler = handler
	var point archivePathRow
	must(t, json.Unmarshal([]byte(a.call(t, "POST", base+"verify-file", file, 200)), &point))
	if !point.Verified || point.Origin != origin || point.WarningSince != "" {
		t.Fatal("unexpected verification result")
	}
	for outcome, want := range map[string]int{"succeeded": 1, "failed": 2, "canceled": 1, "recorded": 0} {
		var events []record
		query := "audit/export?actor=boss&action=副本单文件&target=" + origin + "&outcome=" + outcome
		raw := a.call(t, "POST", query, "{}", 200)
		must(t, json.Unmarshal([]byte(raw), &events))
		if len(events) != want || strings.Contains(raw, "报告") || strings.Contains(raw, point.Digest) {
			t.Errorf("unexpected audit for %s, count=%d", outcome, len(events))
		}
	}
	var preview archivePreview
	must(t, json.Unmarshal([]byte(a.call(t, "POST", base+"preview", input, 200)), &preview))
	run := a.post(t, base+"apply", `{"Token":"`+preview.Token+`"}`)
	_, err = c.restoreArchiveOne(t.Context())
	must(t, err)
	got, err := os.ReadFile(filepath.Join(root, "archive-"+run, "报告"))
	must(t, err)
	if string(got) != "secret file" {
		t.Fatal("unexpected restored content")
	}
}
