package backup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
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
			due := at.Truncate(time.Second).Add(26 * time.Hour)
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

func TestRetentionChecksSignedDataTime(t *testing.T) {
	s, src := setup(t)
	old := save(t, s, src)
	must(t, os.WriteFile(filepath.Join(src, "keep"), []byte("newest"), 0600))
	current := save(t, s, src)
	// A plausible but incorrect index date reverses the retention order.
	// An age-only check or re-reading file contents cannot catch this.
	at := time.Now().Truncate(time.Second).Add(time.Second)
	must(t, s.db.Exec("UPDATE protection SET data_time=? WHERE id=?", at.Add(-24*time.Hour).Format(time.RFC3339Nano), current.ID))
	view := enable(t, s, at)
	must(t, s.Maintain(t.Context(), at.Add(25*time.Hour)))
	for _, v := range []Version{old, current} {
		if removed, err := s.removed(v.ID); err != nil || removed {
			t.Fatalf("lost version %s after index date changed: %v", v.ID, err)
		}
	}
	for _, d := range view.Versions {
		if d.Candidate || !strings.Contains(d.Reason, "清理冻结") {
			t.Fatal(d)
		}
	}
	if _, _, err := s.Verify(t.Context(), current.ID); err == nil {
		t.Fatal("accepted unsigned date change")
	}
	must(t, s.db.Exec("UPDATE protection SET data_time=? WHERE id=?", current.Started, current.ID))
	for _, v := range []Version{old, current} {
		_, _, err := s.Verify(t.Context(), v.ID)
		must(t, err)
	}
	restart := at.Add(26 * time.Hour)
	must(t, s.Maintain(t.Context(), restart))
	must(t, s.Maintain(t.Context(), restart.Add(24*time.Hour-time.Second)))
	_, _, err := s.Verify(t.Context(), old.ID)
	must(t, err)
	must(t, s.Maintain(t.Context(), restart.Add(24*time.Hour)))
	if removed, err := s.removed(old.ID); err != nil || !removed {
		t.Fatal("old version did not expire", err)
	}
	_, _, err = s.Verify(t.Context(), current.ID)
	must(t, err)
}

func TestRetentionEqualInstantsAtBoundaries(t *testing.T) {
	s, _ := setup(t)
	for _, at := range []string{
		"2025-12-31T15:59:59.999999998Z",
		"2025-12-31T15:59:59.999999999Z", "2025-12-31T23:59:59.999999999+08:00",
		"2026-01-01T00:00:00+08:00", "2025-12-31T16:00:00Z",
	} {
		v := Version{Job: "documents", ID: newID(), Repo: s.Repo, Started: at}
		must(t, s.begin(v, "fixture"))
		must(t, s.finish(v))
	}
	now := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	for _, p := range []Policy{{}, {Recent: 3}, {Days: 2}, {Months: 2}, {Years: 2}} {
		p.Zone = "Asia/Shanghai"
		plan, err := Plan(s.db, "documents", p, now)
		must(t, err)
		keep := 4
		if p.Recent+p.Days+p.Months+p.Years == 0 {
			keep = 2
		}
		if len(plan.Versions) != 5 {
			t.Fatal(plan)
		}
		for i, d := range plan.Versions {
			if d.Candidate != (i >= keep) {
				t.Fatalf("policy %+v, position %d: %+v", p, i, d)
			}
		}
	}
}

func TestRetentionMissingOrInvalidIndexResetsGrace(t *testing.T) {
	s, src := setup(t)
	old := save(t, s, src)
	current := save(t, s, src)
	at := time.Now().Truncate(time.Second).Add(time.Second)
	for _, query := range []string{
		"UPDATE protection SET data_time='invalid' WHERE id=?",
		"DELETE FROM protection WHERE id=?",
	} {
		view := enable(t, s, at)
		must(t, s.db.Exec(query, current.ID))
		due := at.Add(25 * time.Hour)
		must(t, s.Maintain(t.Context(), due))
		view, err := Plan(s.db, "documents", view.Policy, due)
		must(t, err)
		if len(view.Versions) != 2 {
			t.Fatal(view)
		}
		for _, d := range view.Versions {
			if d.Candidate || d.Expires != 0 || !strings.Contains(d.Reason, "清理冻结") ||
				(d.ID == current.ID && !strings.Contains(d.Reason, "数据时间异常")) {
				t.Fatal(d)
			}
		}
		_, _, err = s.Verify(t.Context(), old.ID)
		must(t, err)
		must(t, s.db.Exec("INSERT OR REPLACE INTO protection(id,data_time) VALUES(?,?)", current.ID, current.Started))
	}
}

func TestRetentionConflictingProtectionResetsGrace(t *testing.T) {
	s, src := setup(t)
	old := save(t, s, src)
	latest := save(t, s, src)
	at := time.Now().Truncate(time.Second).Add(time.Second)
	enable(t, s, at)
	due := at.Add(25 * time.Hour)
	// The lock bit was lost, but the minimum hold still exists. The
	// signed files themselves are intact, so readback cannot detect this.
	must(t, s.db.Exec("INSERT INTO version_guards(id,until_at,revision) VALUES(?,?,'test')", old.ID, strconv.FormatInt(due.Add(time.Hour).Unix(), 10)))
	check := func() {
		t.Helper()
		must(t, s.Maintain(t.Context(), due))
		view, err := Plan(s.db, old.Job, Policy{Zone: "UTC", Enabled: true, Recent: 1}, due)
		must(t, err)
		if len(view.Versions) != 2 || view.Versions[1].ID != old.ID {
			t.Fatal("protected version missing")
		}
		d := view.Versions[1]
		if d.Candidate || d.Expires != 0 || !strings.Contains(d.Reason, "保护记录异常") {
			t.Fatal(d)
		}
	}
	check()
	must(t, s.db.Exec("UPDATE version_guards SET until_at=0,warning='review' WHERE id=?", old.ID))
	check()
	must(t, s.db.Exec("UPDATE version_guards SET warning='' WHERE id=?", old.ID))
	for _, change := range []string{"locked=NULL", "drill=2", "requested=-1"} {
		must(t, s.db.Exec("UPDATE protection SET "+change+" WHERE id=?", old.ID))
		check()
		must(t, s.db.Exec("UPDATE protection SET locked=0,drill=0,requested=0 WHERE id=?", old.ID))
	}
	must(t, s.Maintain(t.Context(), due))
	must(t, s.Maintain(t.Context(), due.Add(24*time.Hour-time.Second)))
	_, _, err := s.Verify(t.Context(), old.ID)
	must(t, err)
	must(t, s.Maintain(t.Context(), due.Add(24*time.Hour)))
	if removed, err := s.removed(old.ID); err != nil || !removed {
		t.Fatal("normal expiration did not resume", err)
	}
	_, _, err = s.Verify(t.Context(), latest.ID)
	must(t, err)
}

func TestProtectionDeadline(t *testing.T) {
	start := time.Unix(1800000000, 0)
	for _, days := range []int{1, 7, 3650} {
		want := start.Unix() + int64(days)*86400
		if ProtectionDeadline(start, days) != want ||
			ProtectionDeadline(start.Add(time.Nanosecond), days) != want+1 ||
			ProtectionDeadline(start.Add(time.Second-time.Nanosecond), days) != want+1 {
			t.Fatalf("incorrect deadline for %d days", days)
		}
	}
}

func TestRetentionGraceAfterSlowMaintenance(t *testing.T) {
	s, _ := setup(t)
	start := time.Now().Add(-2 * time.Hour)
	old := newID()
	for i, id := range []string{old, newID()} {
		v := Version{ID: id, Job: "documents", Repo: s.Repo, Started: start.Add(time.Duration(i-2) * time.Hour).UTC().Format(time.RFC3339Nano)}
		must(t, s.begin(v, "fixture"))
		must(t, s.finish(v))
	}
	must(t, s.db.Exec("UPDATE protection SET locked=1 WHERE id=?", old))
	enable(t, s, start)
	// The lock is released while the worker is verifying another job.
	must(t, s.db.Exec("UPDATE protection SET locked=0 WHERE id=?", old))
	earliest := CleanupDeadline(time.Now())
	must(t, s.Maintain(t.Context(), start))
	deadline := func() int64 {
		t.Helper()
		rows, err := s.db.Query("SELECT expires FROM protection WHERE id=?", old)
		must(t, err)
		at, err := strconv.ParseInt(rows[0][0], 10, 64)
		must(t, err)
		return at
	}
	got := deadline()
	if got < earliest {
		t.Fatalf("new candidate expires at %d, want at least %d", got, earliest)
	}
	must(t, s.Maintain(t.Context(), time.Now().Add(time.Hour)))
	if deadline() != got {
		t.Fatal("later pass extended existing grace")
	}
}

func TestRetentionGraceNeverRoundsDown(t *testing.T) {
	s, src := setup(t)
	old := save(t, s, src)
	save(t, s, src)
	at := time.Now().Truncate(time.Second).Add(1500 * time.Millisecond)
	enable(t, s, at)
	deadline := at.Add(24 * time.Hour)
	must(t, s.Maintain(t.Context(), deadline.Add(-time.Nanosecond)))
	_, _, err := s.Verify(t.Context(), old.ID)
	must(t, err)
	must(t, s.Maintain(t.Context(), deadline.Add(500*time.Millisecond)))
	if removed, err := s.removed(old.ID); err != nil || !removed {
		t.Fatal("deadline not honored", err)
	}
}
