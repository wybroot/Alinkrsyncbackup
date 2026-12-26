package console

import (
	"alinkbackup/internal/backup"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Damage a complete, uncommitted part on the target during the bandwidth
// delay, before the worker reads it back. Keep the size unchanged.
func TestCopyReadbackDamageAndRetry(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	work := t.TempDir()
	must(t, os.Chmod(work, 0700))
	cfg, err := json.Marshal(map[string]backup.Destination{"safe": {Root: t.TempDir(), Work: work, Isolated: true, Allow: []string{"boss"}}})
	must(t, err)
	path := filepath.Join(t.TempDir(), "destinations.json")
	must(t, os.WriteFile(path, cfg, 0600))
	must(t, f.c.ConfigureDestinations(path))
	payload := bytes.Repeat([]byte("test"), 128<<10)
	must(t, os.WriteFile(filepath.Join(f.src, "payload"), payload, 0600))
	origin := a.post(t, "jobs/"+job+"/runs", "{}")
	_, err = f.c.runOne(t.Context())
	must(t, err)
	rows, err := f.c.db.Query("SELECT id FROM copies WHERE origin=?", origin)
	must(t, err)
	id := rows[0][0]
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	f.c.settings.Values.CopyKiB = 256
	done := make(chan struct{})
	var transferErr error
	go func() { defer close(done); _, transferErr = f.c.copyOne(ctx) }()
	defer func() { cancel(); <-done }()
	var damaged string
	for {
		parts, e := filepath.Glob(filepath.Join(target.Root, origin+"-*.bin"))
		must(t, e)
		if len(parts) == 1 {
			damaged = parts[0]
			b, e := os.ReadFile(damaged)
			must(t, e)
			b[0] ^= 1
			must(t, os.WriteFile(damaged, b, 0600))
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-done:
			t.Fatal("missing part", transferErr)
		case <-time.After(10 * time.Millisecond):
		}
	}
	<-done
	must(t, transferErr)
	d := readCopyDetail(t, a, id)
	if d.Copy["state"] != "failed" || d.Copy["checked"] != "0" || len(d.Attempts) != 1 || !strings.Contains(d.Attempts[0]["phase"], "目标读回校验") || !strings.Contains(d.Attempts[0]["result"], "分卷 1") {
		t.Fatal(d)
	}
	if _, e := os.Stat(filepath.Join(target.Root, origin+".commit")); !os.IsNotExist(e) {
		t.Fatal("invalid replica published", e)
	}
	if strings.Contains(a.call(t, "GET", "archive-points", "", 200), origin) {
		t.Fatal("invalid recovery point")
	}
	f.c.settings.Values.CopyKiB = 0
	must(t, os.RemoveAll(f.src))
	a.call(t, "POST", "copies/"+id+"/retry", "{}", 200)
	_, err = f.c.copyOne(ctx)
	must(t, err)
	d = readCopyDetail(t, a, id)
	if d.Copy["state"] != "succeeded" || d.Copy["checked"] == "0" || len(d.Attempts) != 2 || d.Attempts[1]["state"] != "failed" || d.Attempts[0]["state"] != "succeeded" {
		t.Fatal(d)
	}
	if !strings.Contains(a.call(t, "GET", "archive-points", "", 200), origin) {
		t.Fatal("missing recovery point")
	}
	if _, e := os.Stat(damaged); e != nil {
		t.Fatal("damaged original was removed", e)
	}
	dest := filepath.Join(t.TempDir(), "out")
	_, err = target.ReadArchive(ctx, filepath.Join(f.state, "config.json"), origin, dest, false)
	must(t, err)
	got, err := os.ReadFile(filepath.Join(dest, "payload"))
	must(t, err)
	if !bytes.Equal(got, payload) {
		t.Fatal("unexpected content after retry")
	}
}
