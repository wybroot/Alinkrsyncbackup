package backup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRetentionReferencesAndPreviewBoundary(t *testing.T) {
	s, src := setup(t)
	old := save(t, s, src)
	latest := save(t, s, src)
	at := time.Now().Truncate(time.Second).Add(time.Second)
	policy := Policy{Enabled: true, Zone: "UTC"}
	plan := func(when time.Time) Decision {
		t.Helper()
		view, err := Plan(s.db, "documents", policy, when)
		must(t, err)
		if len(view.Versions) != 2 || view.Versions[0].ID != latest.ID || view.Versions[0].Candidate || !strings.Contains(view.Versions[0].Reason, "最新健康版本") {
			t.Fatal(view)
		}
		return view.Versions[1]
	}
	initial, err := Plan(s.db, "documents", policy, at)
	must(t, err)
	if !plan(at).Candidate {
		t.Fatal("old version unavailable")
	}
	expires := at.Add(10 * time.Minute)
	request, err := json.Marshal(Delivery{Version: old.ID, Expires: expires.Unix()})
	must(t, err)
	must(t, s.db.Exec("INSERT INTO deliveries(id,origin,actor,host,target,config,request,state) VALUES('read',?,'ops','web','safe','',?,'preview')", old.ID, string(request)))
	if err = Apply(s.db, "documents", policy, initial.Token, at); err != ErrPolicy {
		t.Fatal("stale policy preview accepted", err)
	}
	if plan(expires.Add(-time.Second)).Candidate || !plan(expires).Candidate {
		t.Fatal("preview expiry boundary")
	}
	must(t, s.db.Exec("INSERT INTO copies(origin,data_time,digest,bytes,state) VALUES(?,?,?,0,'waiting')", old.ID, old.Started, old.Digest))
	for _, state := range []string{"waiting", "queued", "running", "failed"} {
		must(t, s.db.Exec("UPDATE copies SET state=?", state))
		if got := plan(at); got.Candidate || !strings.Contains(got.Reason, "待复制保护") || !strings.Contains(got.Reason, "恢复预览有效期内") {
			t.Fatal(state, got)
		}
	}
	must(t, s.db.Exec("UPDATE copies SET state='succeeded'"))
	for _, state := range []string{"previewing", "downloading", "running"} {
		must(t, s.db.Exec("UPDATE deliveries SET state=?", state))
		if got := plan(expires); got.Candidate || !strings.Contains(got.Reason, "恢复读取保护") {
			t.Fatal(state, got)
		}
	}
	must(t, s.db.Exec("UPDATE deliveries SET state='succeeded'"))
	must(t, s.db.Exec("UPDATE protection SET requested=1 WHERE id=?", old.ID))
	if got := plan(expires); got.Candidate || !strings.Contains(got.Reason, "待校验") {
		t.Fatal(got)
	}
	must(t, s.db.Exec("UPDATE protection SET requested=0 WHERE id=?", old.ID))
	if !plan(expires).Candidate {
		t.Fatal("reference leaked")
	}
}

func TestRetentionAcrossPrimaryOutage(t *testing.T) {
	root := t.TempDir()
	path := func(name string) string { return filepath.Join(root, name) }
	state, cold, src := path("state"), path("cold"), path("src")
	must(t, Init(state, path("default")))
	must(t, AddPrimary(state, "cold", cold))
	must(t, os.Mkdir(src, 0700))
	must(t, os.WriteFile(filepath.Join(src, "keep"), []byte("old"), 0600))
	s, err := Open(state)
	must(t, err)
	defer s.Close()
	old := save(t, s, src)
	must(t, os.WriteFile(filepath.Join(src, "keep"), []byte("new"), 0600))
	latest, err := s.BackupOptions(t.Context(), "documents", Source{Local: src}, PlanOptions{Primary: "cold"})
	must(t, err)
	at := time.Now()
	enable(t, s, at)
	due := at.Add(25 * time.Hour)
	must(t, os.Rename(cold, path("offline")))
	if s.Maintain(t.Context(), due) == nil {
		t.Fatal("cleanup allowed with latest pool offline")
	}
	_, _, err = s.Verify(t.Context(), old.ID)
	must(t, err)
	must(t, os.Rename(path("offline"), cold))
	// A download acquired between the policy preview and the cleanup pass
	// must restart grace, even if another version is ready on the other pool.
	must(t, s.db.Exec("INSERT INTO deliveries(id,origin,actor,host,target,config,request,state) VALUES('read',?,'ops','web','','','{}','downloading')", old.ID))
	must(t, s.Maintain(t.Context(), due))
	must(t, s.db.Exec("UPDATE deliveries SET state='succeeded'"))
	must(t, s.Maintain(t.Context(), due.Add(time.Minute)))
	must(t, s.Maintain(t.Context(), due.Add(24*time.Hour)))
	_, _, err = s.Verify(t.Context(), old.ID)
	must(t, err)
	must(t, s.Maintain(t.Context(), due.Add(25*time.Hour)))
	deleted, err := s.removed(old.ID)
	must(t, err)
	if !deleted {
		t.Fatal("old version was not retired")
	}
	_, _, err = s.Verify(t.Context(), latest.ID)
	must(t, err)
}

func TestRetentionRestartsGraceAfterOutage(t *testing.T) {
	for _, off := range []string{"main", "cold"} {
		t.Run(off, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			path := func(name string) string { return filepath.Join(root, name) }
			must(t, Init(path("state"), path("main")))
			must(t, AddPrimary(path("state"), "cold", path("cold")))
			must(t, os.Mkdir(path("src"), 0700))
			must(t, os.WriteFile(path("src/keep"), []byte("x"), 0600))
			s, err := Open(path("state"))
			must(t, err)
			defer s.Close()
			old := save(t, s, path("src"))
			latest, err := s.BackupOptions(ctx, "documents", Source{Local: path("src")}, PlanOptions{Primary: "cold"})
			must(t, err)
			at := time.Now()
			enable(t, s, at)
			healthy := PlanOptions{}
			if off == "main" {
				healthy.Primary = "cold"
			}
			unrelated, err := s.BackupOptions(ctx, "other", Source{Local: path("src")}, healthy)
			must(t, err)
			_, err = s.BackupOptions(ctx, "other", Source{Local: path("src")}, healthy)
			must(t, err)
			must(t, s.db.Exec("UPDATE protection SET expires=123 WHERE id=?", unrelated.ID))
			must(t, os.Rename(path(off), path("away")))
			due := at.Add(26 * time.Hour)
			if s.Maintain(ctx, due) == nil {
				t.Fatal("offline pool accepted")
			}
			rows, err := s.db.Query("SELECT expires FROM protection WHERE id=?", old.ID)
			must(t, err)
			if rows[0][0] != "0" {
				t.Fatal("deadline survived outage", rows)
			}
			rows, err = s.db.Query("SELECT expires FROM protection WHERE id=?", unrelated.ID)
			must(t, err)
			if rows[0][0] != "123" {
				t.Fatal("unrelated deadline changed")
			}
			must(t, os.Rename(path("away"), path(off)))
			must(t, s.Maintain(ctx, due))
			must(t, s.Maintain(ctx, due.Add(24*time.Hour-time.Second)))
			_, _, err = s.Verify(ctx, old.ID)
			must(t, err)
			must(t, s.Maintain(ctx, due.Add(24*time.Hour)))
			removed, err := s.removed(old.ID)
			must(t, err)
			if !removed {
				t.Fatal("grace did not expire")
			}
			_, _, err = s.Verify(ctx, latest.ID)
			must(t, err)
		})
	}
}
