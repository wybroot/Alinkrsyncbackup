package backup

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func enable(t *testing.T, s *Store, at time.Time) Preview {
	t.Helper()
	p := Policy{Recent: 1, Zone: "Asia/Shanghai", Enabled: true}
	view, err := Plan(s.db, "documents", p, at)
	must(t, err)
	must(t, s.db.Transaction(func() error { return Apply(s.db, "documents", p, view.Token, at) }))
	return view
}

func TestCalendarAndStalePreview(t *testing.T) {
	s, _ := setup(t)
	for _, date := range []string{"2024-12-01", "2025-12-01", "2025-12-27", "2025-12-28", "2025-12-30", "2025-12-31", "2026-01-01", "2026-01-02"} {
		v := Version{Job: "documents", ID: newID(), Repo: s.Repo, Started: date + "T03:00:00Z"}
		must(t, s.begin(v, "fixture"))
		must(t, s.finish(v))
	}
	at := time.Date(2026, 1, 2, 4, 0, 0, 0, time.UTC)
	p := Policy{Recent: 1, Days: 2, Weeks: 2, Months: 2, Years: 3, Zone: "Asia/Shanghai", Enabled: true}
	view, err := Plan(s.db, "documents", p, at)
	must(t, err)
	var candidates []string
	for _, v := range view.Versions {
		if v.Candidate {
			candidates = append(candidates, v.Time[:10])
		}
	}
	if strings.Join(candidates, ",") != "2025-12-30,2025-12-27,2025-12-01" {
		t.Fatal(view)
	}
	must(t, s.db.Exec("UPDATE protection SET locked=1 WHERE id=?", view.Versions[3].ID))
	if err = Apply(s.db, "documents", p, view.Token, at); !errors.Is(err, ErrPolicy) {
		t.Fatal("accepted obsolete preview", err)
	}
}

func TestRetainRestoreLockAndFreeze(t *testing.T) {
	s, src := setup(t)
	old := save(t, s, src)
	locked := save(t, s, src)
	candidate := save(t, s, src)
	latest := save(t, s, src)
	_, err := s.Restore(t.Context(), old.ID, "", filepath.Join(t.TempDir(), "full"), false)
	must(t, err)
	must(t, s.db.Exec("UPDATE protection SET locked=1 WHERE id=?", locked.ID))
	at := time.Now()
	view := enable(t, s, at)
	if view.LogicalBytes != candidate.Bytes {
		t.Fatal(view)
	}
	must(t, s.Maintain(t.Context(), at.Add(23*time.Hour)))
	_, _, err = s.Verify(t.Context(), candidate.ID)
	must(t, err)
	must(t, os.Remove(filepath.Join(src, "keep")))
	if _, err := s.Backup(t.Context(), "documents", Source{Local: src}); err == nil {
		t.Fatal("empty source accepted")
	}
	must(t, s.Maintain(t.Context(), at.Add(25*time.Hour)))
	_, _, err = s.Verify(t.Context(), candidate.ID)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(src, "keep"), []byte("different"), 0600))
	save(t, s, src)
	must(t, s.Maintain(t.Context(), at.Add(26*time.Hour)))
	must(t, s.Maintain(t.Context(), at.Add(51*time.Hour)))
	// Publication clears the backup error, but the separate anomaly must
	// remain open until review. Even unrelated candidates stay frozen.
	for _, id := range []string{candidate.ID, latest.ID} {
		_, _, err = s.Verify(t.Context(), id)
		must(t, err)
	}
	rows, err := s.db.Query("SELECT id FROM protection JOIN version_guards USING(id) WHERE locked=1 AND warning<>'' AND expires=0")
	must(t, err)
	if len(rows) != 1 || rows[0][0] != latest.ID {
		t.Fatal(rows)
	}
	// Simulate the review performed by the console and restart the grace period.
	must(t, s.db.Exec("UPDATE version_guards SET warning='' WHERE id=?", latest.ID))
	must(t, Alarm(s.db, "documents", "anomaly", ""))
	must(t, s.Maintain(t.Context(), at.Add(52*time.Hour)))
	must(t, s.Maintain(t.Context(), at.Add(75*time.Hour)))
	_, _, err = s.Verify(t.Context(), candidate.ID)
	must(t, err)
	must(t, s.Maintain(t.Context(), at.Add(77*time.Hour)))
	_, _, err = s.Verify(t.Context(), latest.ID)
	must(t, err)
	must(t, s.db.Exec("UPDATE protection SET locked=0 WHERE id=?", latest.ID))
	must(t, s.Maintain(t.Context(), at.Add(78*time.Hour)))
	must(t, s.Maintain(t.Context(), at.Add(103*time.Hour)))
	for _, id := range []string{old.ID, locked.ID} {
		_, _, err = s.Verify(t.Context(), id)
		must(t, err)
	}
	for _, id := range []string{candidate.ID, latest.ID} {
		if _, err = os.Lstat(s.version(id)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("expired version still present", err)
		}
		yes, err := s.removed(id)
		must(t, err)
		if !yes {
			t.Fatal("no tombstone")
		}
	}
}

func TestExpiryRechecksHealth(t *testing.T) {
	s, src := setup(t)
	first := save(t, s, src)
	must(t, os.WriteFile(filepath.Join(src, "keep"), []byte("new"), 0600))
	last := save(t, s, src)
	at := time.Now()
	enable(t, s, at)
	must(t, os.WriteFile(filepath.Join(s.version(last.ID), "tree", "keep"), []byte("bad"), 0600))
	must(t, s.Maintain(t.Context(), at.Add(25*time.Hour)))
	_, _, err := s.Verify(t.Context(), first.ID)
	must(t, err)
	items, err := s.List("documents")
	must(t, err)
	if items[0].State != "suspect" {
		t.Fatal(items)
	}
}

func TestExportBatch(t *testing.T) {
	s, src := setup(t)
	source := Source{Local: src, Export: true}
	writeAt := func(batch, exported, sum string) {
		m := map[string]any{"ID": batch, "Database": "postgresql", "Tool": "pg_dump 16", "Exported": exported,
			"Files": []any{map[string]any{"Name": "keep", "Bytes": 4, "SHA256": sum}}}
		b, err := json.Marshal(m)
		must(t, err)
		must(t, os.WriteFile(filepath.Join(src, "ready.json"), b, 0600))
	}
	write := func(batch string, age time.Duration, sum string) {
		writeAt(batch, time.Now().Add(-age).UTC().Format(time.RFC3339Nano), sum)
	}
	try := func(want error) Version {
		t.Helper()
		v, err := s.Backup(t.Context(), "dumps", source)
		if !errors.Is(err, want) {
			t.Fatalf("want %v, got %v", want, err)
		}
		return v
	}
	sum := digest([]byte("keep"))
	try(ErrIncomplete)
	write("batch1", 27*time.Hour, sum)
	try(ErrExpired)
	write("batch1", time.Hour, "00")
	try(ErrMismatch)
	write("batch1", time.Hour, sum)
	v := try(nil)
	target := archiveTarget(t, s)
	point := v.copyPoint()
	point.DataTime = v.Started
	if _, err := s.CopyPinned(t.Context(), target, v.Job, point, nil); !errors.Is(err, ErrCopyTime) {
		t.Fatal("backup start time accepted as export time", err)
	}
	point.DataTime = v.Export.Exported
	_, e := s.CopyPinned(t.Context(), target, v.Job, point, nil)
	must(t, e)
	must(t, target.Recheck(t.Context(), s.Config, v.Job, point, nil))
	replica := ReplicaPoint{Target: target, Job: v.Job, CopyPoint: point}
	if _, err := s.ReplicaTotals(t.Context(), replica); err != nil {
		t.Fatal("signed export time rejected", err)
	}
	replica.DataTime = v.Started
	if _, err := s.ReplicaTotals(t.Context(), replica); !errors.Is(err, ErrReplicaVerify) {
		t.Fatal("restore preview accepted backup start time as export time", err)
	}
	try(ErrDuplicate)
	write("batch1", time.Minute, sum)
	try(ErrDuplicate)
	rows, err := s.db.Query("SELECT data_time FROM protection")
	must(t, err)
	if len(rows) != 1 || rows[0][0] != v.Export.Exported {
		t.Fatal(rows)
	}
	rows, err = s.db.Query("SELECT message FROM alarms")
	must(t, err)
	if len(rows) != 1 || rows[0][0] != ErrDuplicate.Error() {
		t.Fatal(rows)
	}
	dest := filepath.Join(t.TempDir(), "restored")
	_, err = s.Restore(t.Context(), v.ID, "", dest, false)
	must(t, err)
	b, err := os.ReadFile(filepath.Join(dest, "keep"))
	must(t, err)
	if digest(b) != sum {
		t.Fatal("restored batch mismatch")
	}
	// These invalid offsets would normalize to a plausible, newer time.
	base := time.Now().UTC().Add(-time.Minute).Truncate(time.Second).Add(123456789 * time.Nanosecond)
	wall := func(offset time.Duration) string {
		return base.Add(offset).Format("2006-01-02T15:04:05.000000000")
	}
	for _, invalid := range []string{wall(time.Hour) + "+00:60", wall(24*time.Hour) + "+24:00",
		wall(-time.Hour) + "-00:60", strings.Replace(wall(0), ".", ",", 1) + "Z"} {
		writeAt("batch2", invalid, sum)
		try(ErrIncomplete)
	}
	rows, err = s.db.Query("SELECT data_time FROM protection")
	must(t, err)
	if len(rows) != 1 || rows[0][0] != v.Export.Exported {
		t.Fatal("invalid export refreshed data time", rows)
	}
	rows, err = s.db.Query("SELECT message FROM alarms")
	must(t, err)
	if len(rows) != 1 || rows[0][0] != ErrIncomplete.Error() {
		t.Fatal(rows)
	}
	writeAt("batch2", wall(time.Hour)+"+01:00", sum)
	latest := try(nil)
	if latest.Export.Exported != base.Format(time.RFC3339Nano) {
		t.Fatal("unexpected normalized export time", latest.Export.Exported)
	}
	rows, err = s.db.Query("SELECT message FROM alarms")
	must(t, err)
	if len(rows) != 0 {
		t.Fatal(rows)
	}
	// If both indexes drift together, only the signed export can tell us
	// that the version about to expire is actually the newest one.
	at := time.Now()
	policy := Policy{Zone: "UTC", Enabled: true}
	view, err := Plan(s.db, "dumps", policy, at)
	must(t, err)
	if len(view.Versions) != 2 || view.Versions[0].ID != latest.ID || view.Versions[0].Reason != "最新健康版本" || view.Versions[1].Reason != "最近完整恢复" {
		t.Fatal(view)
	}
	wrong := at.Add(-2 * time.Hour).Format(time.RFC3339Nano)
	must(t, s.db.Exec("UPDATE protection SET data_time=? WHERE id=?", wrong, latest.ID))
	must(t, s.db.Exec("UPDATE batches SET exported=? WHERE version=?", wrong, latest.ID))
	view, err = Plan(s.db, "dumps", policy, at)
	must(t, err)
	if len(view.Versions) != 2 || view.Versions[1].ID != latest.ID || !view.Versions[1].Candidate {
		t.Fatal(view)
	}
	must(t, s.db.Transaction(func() error { return Apply(s.db, "dumps", policy, view.Token, at) }))
	must(t, s.Maintain(t.Context(), at.Add(25*time.Hour)))
	rows, err = s.db.Query("SELECT status,expires FROM snapshots JOIN protection USING(id) WHERE id=?", latest.ID)
	must(t, err)
	if len(rows) != 1 || rows[0][0] != "suspect" || rows[0][1] != "0" {
		t.Fatal(rows)
	}
	_, _, err = s.Verify(t.Context(), v.ID)
	must(t, err)
}

func TestControlRecoveryAndTombstones(t *testing.T) {
	s, src := setup(t)
	dir := t.TempDir()
	key := filepath.Join(dir, "key")
	random := make([]byte, 32)
	rand.Read(random)
	must(t, os.WriteFile(key, random, 0600))
	copyPath := filepath.Join(dir, "control.alink")
	old := save(t, s, src)
	stale := filepath.Join(dir, "stale")
	must(t, exec.CommandContext(t.Context(), "cp", "-a", s.version(old.ID), stale).Run())
	keep := save(t, s, src)
	must(t, s.SaveControl(copyPath, key, ""))
	archive, err := os.ReadFile(copyPath)
	must(t, err)
	if bytes.Contains(archive, []byte(s.Repo)) || bytes.Contains(archive, []byte("SQLite format")) {
		t.Fatal("unencrypted data")
	}
	at := time.Now()
	enable(t, s, at)
	// Interrupt finalization after the signed tombstone and directory removal.
	must(t, s.db.Exec("CREATE TRIGGER crash BEFORE DELETE ON snapshots BEGIN SELECT RAISE(ABORT,'crash'); END"))
	if err := s.Maintain(t.Context(), at.Add(25*time.Hour)); err == nil {
		t.Fatal("expected interruption")
	}
	must(t, s.db.Exec("DROP TRIGGER crash"))
	must(t, s.Reconcile(t.Context()))
	must(t, s.Reconcile(t.Context()))
	newest := save(t, s, src)
	// A restored disk image may still contain a valid tree for a deleted ID.
	// Both recovery paths must honor the signed deletion even after remapping.
	must(t, os.Rename(stale, s.version(old.ID)))
	_, _, err = s.verifyTree(t.Context(), s.version(old.ID), old.ID)
	must(t, err)
	pool := filepath.Join(dir, "remapped")
	trust := filepath.Join(s.state, "config.json")
	s.Close()
	must(t, os.Rename(s.Pool, pool))
	for _, tc := range []struct {
		file, key string
		added     int
	}{{copyPath, key, 1}, {trust, "", 2}} {
		dest := filepath.Join(t.TempDir(), "recovered")
		report, err := Recover(t.Context(), dest, pool, tc.file, tc.key)
		must(t, err)
		if report.Added != tc.added || report.Excluded != 1 || report.Verified != 2 || len(report.Quarantined) != 0 {
			t.Fatal(report)
		}
		recovered, err := Open(dest)
		must(t, err)
		if _, _, err := recovered.Verify(t.Context(), old.ID); err == nil {
			t.Fatal("deleted version resurrected")
		}
		for _, v := range []Version{keep, newest} {
			_, err = recovered.Restore(t.Context(), v.ID, "", filepath.Join(t.TempDir(), "out"), false)
			must(t, err)
		}
		if _, err = os.Stat(filepath.Join(dest, "signing.key")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("seed copied")
		}
		recovered.Close()
	}
	// An unreadable deletion decision must stop recovery before publication.
	marker := filepath.Join(pool, "tombstones", old.ID)
	signature, err := os.ReadFile(marker)
	must(t, err)
	if len(signature) == 0 {
		t.Fatal("empty deletion record")
	}
	must(t, os.WriteFile(marker, signature[:len(signature)-1], 0600))
	for _, preview := range []bool{true, false} {
		dest := filepath.Join(t.TempDir(), "invalid-marker")
		_, err := RecoverNode(t.Context(), dest, pool, trust, "", "", preview)
		if err == nil || !strings.Contains(err.Error(), "不可验证的删除记录") {
			t.Fatal(err)
		}
		if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("recovered with a damaged deletion record")
		}
	}
	must(t, os.WriteFile(marker, signature, 0600))
	archive[len(archive)-1] ^= 1
	must(t, os.WriteFile(copyPath, archive, 0600))
	dest := filepath.Join(dir, "invalid")
	if _, err := Recover(t.Context(), dest, pool, copyPath, key); err == nil {
		t.Fatal("tampered backup accepted")
	}
	if _, err = os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("invalid output published")
	}
}

func TestControlReadbackValidation(t *testing.T) {
	s, _ := setup(t)
	dir := t.TempDir()
	key, path := filepath.Join(dir, "key"), filepath.Join(dir, "control")
	secret := make([]byte, 32)
	rand.Read(secret)
	must(t, os.WriteFile(key, secret, 0600))
	sum, err := s.PublishControl(path, key, "")
	must(t, err)
	body, err := os.ReadFile(path)
	must(t, err)
	if digest(body) != sum {
		t.Fatal("published digest mismatch")
	}
	must(t, s.VerifyControl(path, key, sum))
	if s.VerifyControl(path, "", sum) == nil {
		t.Fatal("missing key accepted")
	}
	other, _ := setup(t)
	if other.VerifyControl(path, key, sum) == nil {
		t.Fatal("different repository accepted")
	}
	if err := verifyControlBytes(path, body[:len(body)-1]); err == nil {
		t.Fatal("extra data ignored")
	}
	body[len(body)-1] ^= 1
	if err := verifyControlBytes(path, body); err == nil {
		t.Fatal("content mismatch ignored")
	}
	must(t, os.WriteFile(path, body, 0600))
	if s.VerifyControl(path, key, digest(body)) == nil {
		t.Fatal("digest bypassed authentication")
	}
}

func TestRecoveryChecksSignedDataTime(t *testing.T) {
	s, src := setup(t)
	v := save(t, s, src)
	dir := t.TempDir()
	key := filepath.Join(dir, "key")
	material := make([]byte, 32)
	_, err := rand.Read(material)
	must(t, err)
	must(t, os.WriteFile(key, material, 0600))
	at, err := time.Parse(time.RFC3339Nano, v.Started)
	must(t, err)
	for _, tc := range []struct{ name, value string }{
		{"equivalent", at.In(time.FixedZone("UTC+8", 8*3600)).Format(time.RFC3339Nano)},
		{"drift", at.Add(-time.Nanosecond).Format(time.RFC3339Nano)},
		{"missing", ""},
	} {
		if tc.value == "" {
			must(t, s.db.Exec("DELETE FROM protection WHERE id=?", v.ID))
		} else {
			must(t, s.db.Exec("UPDATE protection SET data_time=? WHERE id=?", tc.value, v.ID))
		}
		must(t, s.SaveControl(filepath.Join(dir, tc.name), key, ""))
	}
	s.Close()
	for _, name := range []string{"equivalent", "drift", "missing"} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(dir, name)
			dest := filepath.Join(t.TempDir(), "new")
			for _, preview := range []bool{true, false} {
				result, err := RecoverNode(t.Context(), dest, "", file, key, "", preview)
				if name == "equivalent" {
					must(t, err)
					if result.Verified != 1 || result.Added != 0 {
						t.Fatal(result)
					}
				} else if err == nil || !strings.Contains(err.Error(), "控制库与签名冲突") {
					t.Fatalf("preview %t accepted inconsistent checkpoint: %+v %v", preview, result, err)
				}
				if preview || name != "equivalent" {
					if _, e := os.Lstat(dest); !errors.Is(e, os.ErrNotExist) {
						t.Fatal("unexpected published state", e)
					}
				}
			}
			if name == "equivalent" {
				recovered, e := Open(dest)
				must(t, e)
				defer recovered.Close()
				_, _, e = recovered.Verify(t.Context(), v.ID)
				must(t, e)
			}
		})
	}
}
