package backup

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSignedIndexFacts(t *testing.T) {
	for _, tc := range []struct {
		name, change string
	}{
		{"run_state", "UPDATE runs SET state='failed'"},
		{"size", "UPDATE snapshots SET bytes=bytes+1"},
		{"count", "UPDATE snapshots SET entries=entries+1"},
		{"export_time", "UPDATE batches SET exported='2020-12-31T23:59:59Z'"},
		{"batch", "UPDATE batches SET batch='different'"},
		{"owner", "UPDATE batches SET job='other'"},
		{"missing", "DELETE FROM batches"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, src := setup(t)
			m := exportManifest{Batch: Batch{ID: "batch1", Database: "postgresql", Tool: "pg_dump 16", Exported: time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)}}
			m.Files = []exportFile{{Name: "keep", Bytes: 4, SHA256: digest([]byte("keep"))}}
			raw, err := json.Marshal(m)
			must(t, err)
			must(t, os.WriteFile(filepath.Join(src, "ready.json"), raw, 0600))
			v, err := s.Backup(t.Context(), "dumps", Source{Local: src, Export: true})
			must(t, err)
			_, _, err = s.Verify(t.Context(), v.ID)
			must(t, err)
			q := Delivery{Version: v.ID, Job: v.Job, Digest: v.Digest, Path: "keep"}
			_, err = s.Lookup(t.Context(), q)
			must(t, err)
			must(t, s.db.Exec("UPDATE protection SET expires=1234"))
			must(t, s.db.Exec(tc.change))
			if _, err := s.Lookup(t.Context(), q); err == nil {
				t.Error("cached entry accepted after index change")
			}
			if file, err := s.Download(t.Context(), q); err == nil {
				file.Close()
				t.Error("download accepted after index change")
			}
			before, err := s.db.Query("SELECT status,expires FROM snapshots JOIN protection USING(id) WHERE id=?", v.ID)
			must(t, err)
			if len(before) != 1 || before[0][0] != "ready" || before[0][1] != "1234" {
				t.Fatal("read changed verification or retention state", before)
			}
			_, _, err = s.Verify(t.Context(), v.ID)
			if err == nil || !strings.Contains(err.Error(), "索引") {
				t.Error("inconsistent index accepted during readback", err)
			}
			rows, err := s.db.Query("SELECT status,expires FROM snapshots JOIN protection USING(id) WHERE id=?", v.ID)
			must(t, err)
			if len(rows) != 1 || rows[0][0] != "suspect" || rows[0][1] != "0" {
				t.Error(rows)
			}
			dir := t.TempDir()
			path, key := filepath.Join(dir, "copy"), filepath.Join(dir, "key")
			b := make([]byte, 32)
			_, err = rand.Read(b)
			must(t, err)
			must(t, os.WriteFile(key, b, 0600))
			must(t, s.SaveControl(path, key, ""))
			s.Close()
			dest := filepath.Join(dir, "new")
			for _, check := range []bool{true, false} {
				_, err = RecoverNode(t.Context(), dest, "", path, key, "", check)
				if err == nil || !strings.Contains(err.Error(), "控制库与签名冲突") {
					t.Fatalf("checkpoint accepted, check=%t: %v", check, err)
				}
				if _, err = os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("state published", err)
				}
			}
		})
	}
}

func TestDeliveryIndexVisibility(t *testing.T) {
	s, src := setup(t)
	v := save(t, s, src)
	q := Delivery{Version: v.ID, Job: v.Job, Digest: v.Digest, Path: "keep"}
	must(t, s.db.Transaction(func() error {
		if err := s.db.Exec("UPDATE snapshots SET status='suspect' WHERE id=?", v.ID); err != nil {
			return err
		}
		// A concurrent reader must still see the committed ready snapshot.
		_, err := s.Lookup(t.Context(), q)
		return err
	}))
	if _, err := s.Lookup(t.Context(), q); err == nil {
		t.Fatal("suspect version visible")
	}
	_, _, err := s.Verify(t.Context(), v.ID)
	must(t, err)
	_, err = s.Lookup(t.Context(), q)
	must(t, err)
	must(t, s.db.Exec("INSERT INTO removals VALUES(?,0)", v.ID))
	if _, err := s.Lookup(t.Context(), q); err == nil {
		t.Fatal("pending removal still visible")
	}
}

func TestRestoreRechecksIndexBeforePublication(t *testing.T) {
	s, src := setup(t)
	first := save(t, s, src)
	must(t, os.WriteFile(filepath.Join(src, "keep"), []byte("next"), 0600))
	next := save(t, s, src)
	must(t, os.Rename(src, src+"-offline"))
	out := t.TempDir()
	_, err := s.Restore(t.Context(), first.ID, "", filepath.Join(out, "first"), false)
	must(t, err)
	checkProtection := func(want string) {
		t.Helper()
		rows, err := s.db.Query("SELECT id FROM protection WHERE drill=1")
		must(t, err)
		if len(rows) != 1 || rows[0][0] != want {
			t.Errorf("last full restore changed: %v, want %s", rows, want)
		}
	}
	checkProtection(first.ID)
	for _, tc := range []struct{ name, selection, change string }{
		{"size", "", "UPDATE snapshots SET bytes=bytes+1 WHERE id=?"},
		{"status", "keep", "UPDATE snapshots SET status='suspect' WHERE id=?"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.Progress = func(stage string) {
				if stage == "复制并读回恢复文件" {
					must(t, s.db.Exec(tc.change, next.ID))
				}
			}
			dest := filepath.Join(out, tc.name)
			result, err := s.Restore(t.Context(), next.ID, tc.selection, dest, false)
			if err == nil || result.State != "failed" {
				t.Errorf("changed version accepted: %s, %v", result.State, err)
			}
			if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
				t.Error("published despite changed version")
			}
			checkProtection(first.ID)
			rows, err := s.db.Query("SELECT result FROM audit WHERE action='restore' AND version=? ORDER BY seq DESC LIMIT 1", next.ID)
			must(t, err)
			if len(rows) != 1 || rows[0][0] != "failed" {
				t.Errorf("restore audit: %v", rows)
			}
			must(t, s.db.Exec("UPDATE snapshots SET bytes=? WHERE id=?", strconv.FormatInt(next.Bytes, 10), next.ID))
		})
	}
	s.Progress = func(string) {}
	// A catalog write can still fail after the directory has been published.
	must(t, s.db.Exec(`CREATE TRIGGER stop_protection BEFORE UPDATE OF drill ON protection
 WHEN NEW.drill=1 BEGIN SELECT RAISE(ABORT,'test protection update'); END`))
	result, err := s.Restore(t.Context(), next.ID, "", filepath.Join(out, "published"), false)
	if err == nil || !strings.Contains(err.Error(), "恢复目录已生成") || result.State != "succeeded" {
		t.Fatal("missing publication notice", result.State, err)
	}
	checkProtection(first.ID)
	must(t, s.db.Exec("DROP TRIGGER stop_protection"))
	dest := filepath.Join(out, "recovered")
	_, err = s.Restore(t.Context(), next.ID, "", dest, false)
	must(t, err)
	checkProtection(next.ID)
	for name, want := range map[string]string{"first": "keep", "published": "next", "recovered": "next"} {
		got, err := os.ReadFile(filepath.Join(out, name, "keep"))
		must(t, err)
		if string(got) != want {
			t.Errorf("%s: unexpected file contents", name)
		}
	}
}

func TestSignedIndexChangeDuringReadback(t *testing.T) {
	s, src := setup(t)
	v := save(t, s, src)
	changed := false
	_, _, err := s.VerifyWithProgress(t.Context(), v.ID, func(CopyProgress) {
		if !changed {
			must(t, s.db.Exec("UPDATE protection SET data_time='2001-01-01T00:00:00Z' WHERE id=?", v.ID))
			changed = true
		}
	})
	if !changed || err == nil || !strings.Contains(err.Error(), "索引") {
		t.Fatal("time drift after starting readback", changed, err)
	}
	must(t, s.db.Exec("UPDATE protection SET data_time=? WHERE id=?", v.Started, v.ID))
	_, _, err = s.Verify(t.Context(), v.ID)
	must(t, err)
	// An ordinary file version must not acquire a fabricated batch.
	must(t, s.db.Exec("INSERT INTO batches VALUES(?,'unrelated',?,?)", v.Job, v.Started, v.ID))
	if _, _, err = s.Verify(t.Context(), v.ID); err == nil {
		t.Fatal("unexpected batch accepted")
	}
	must(t, s.db.Exec("DELETE FROM batches WHERE version=?", v.ID))
	dest := filepath.Join(t.TempDir(), "out")
	_, err = s.Restore(t.Context(), v.ID, "", dest, false)
	must(t, err)
	data, err := os.ReadFile(filepath.Join(dest, "keep"))
	must(t, err)
	if string(data) != "keep" {
		t.Fatal("incorrect file after repair")
	}
}
