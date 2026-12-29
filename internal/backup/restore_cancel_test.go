package backup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Cancel as soon as the staged file contains data. No race with the
// scheduler or assumptions about the speed of the backing filesystem.
type cancelOnStagedData struct {
	context.Context
	cancel context.CancelFunc
	parent string
	size   int64
}

func (c *cancelOnStagedData) Err() error {
	if c.size == 0 {
		files, _ := filepath.Glob(filepath.Join(c.parent, ".alink-restore-*", "large"))
		if len(files) == 1 {
			if info, err := os.Stat(files[0]); err == nil && info.Size() > 0 {
				c.size = info.Size()
				c.cancel()
			}
		}
	}
	return c.Context.Err()
}

func TestRestoreCancelInFile(t *testing.T) {
	s, src := setup(t)
	data := bytes.Repeat([]byte("A"), 9<<20)
	must(t, os.WriteFile(filepath.Join(src, "large"), data, 0640))
	v := save(t, s, src)
	must(t, os.Rename(src, src+"-offline"))
	parent := t.TempDir()
	dest := filepath.Join(parent, "result")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	probe := &cancelOnStagedData{Context: ctx, cancel: cancel, parent: parent}
	r, err := s.Restore(probe, v.ID, "", dest, false)
	if !errors.Is(err, context.Canceled) || r.State != "failed" || probe.size == 0 || probe.size >= int64(len(data)) {
		t.Errorf("cancellation detected after %d/%d bytes: %+v, %v", probe.size, len(data), r, err)
	}
	files, err := os.ReadDir(parent)
	must(t, err)
	if len(files) != 0 {
		t.Fatalf("unexpected restore output %v", files)
	}
	rows, err := s.db.Query("SELECT status,drill FROM snapshots JOIN protection USING(id) WHERE id=?", v.ID)
	must(t, err)
	if len(rows) != 1 || rows[0][0] != "ready" || rows[0][1] != "0" {
		t.Fatal(rows)
	}
	r, err = s.Restore(t.Context(), v.ID, "", dest, false)
	must(t, err)
	got, err := os.ReadFile(filepath.Join(dest, "large"))
	must(t, err)
	if r.State != "succeeded" || !bytes.Equal(got, data) {
		t.Fatal(r)
	}
}

func TestDeliveryCancelPreview(t *testing.T) {
	s, src := setup(t)
	v := save(t, s, src)
	d := Destination{Root: t.TempDir(), Work: privateWork(t)}
	live := filepath.Join(d.Root, "keep")
	must(t, os.WriteFile(live, []byte("live"), 0600))
	q := Delivery{ID: newID(), Target: "local", Version: v.ID, Job: v.Job, Digest: v.Digest, Policy: "skip", Actor: "boss", Expires: time.Now().Unix() + 600, Operation: "preview"}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, err := s.Deliver(ctx, d, q, func(stage string) {
		if stage == "核对恢复目标" {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) || r.State == "preview" || r.Before != "" {
		t.Fatalf("cancelled preview returned state %q, error %v", r.State, err)
	}
	got, err := os.ReadFile(live)
	must(t, err)
	if string(got) != "live" {
		t.Fatal("live file changed")
	}
	r, err = s.Deliver(t.Context(), d, q, nil)
	must(t, err)
	if r.State != "preview" || r.Skipped != 1 || r.Before == "" {
		t.Fatal(r)
	}
}

type cancelAfterRead struct {
	cancel    context.CancelFunc
	remaining int
}

func (r *cancelAfterRead) Read(p []byte) (int, error) {
	n := min(len(p), 4096, r.remaining)
	clear(p[:n])
	r.remaining -= n
	r.cancel()
	return n, nil
}

func TestDeliveryCancelStaging(t *testing.T) {
	for _, action := range []string{"skip", "replace"} {
		t.Run(action, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			work := privateWork(t)
			data := make([]byte, 1<<20)
			m := move{Action: action, Name: "keep", Entry: Entry{Mode: 0100600, Size: int64(len(data)), SHA256: digest(data), Path: []byte("keep")}}
			op := installation{AgentPolicy: AgentPolicy{Work: work}, dir: filepath.Join(work, newID()), moves: []move{m}, result: &DeliveryReport{}}
			in := &cancelAfterRead{cancel: cancel, remaining: len(data)}
			err := op.apply(ctx, in)
			if !errors.Is(err, context.Canceled) || in.remaining != len(data)-4096 || op.result.Written != 0 {
				t.Errorf("read %d bytes, written %d, error %v", len(data)-in.remaining, op.result.Written, err)
			}
			if _, err = os.Stat(filepath.Join(op.dir, "journal.json")); !os.IsNotExist(err) {
				t.Error("unexpected install journal", err)
			}
		})
	}
}

// The receiver may spend most of rollback hashing an old file. Cancellation
// there must leave both sides of the exchange usable for a later retry.
func TestDeliveryCancelRollbackRead(t *testing.T) {
	s, src := setup(t)
	v := save(t, s, src)
	d := Destination{Root: t.TempDir(), Work: privateWork(t), Replace: []string{"boss"}}
	live := filepath.Join(d.Root, "keep")
	original := bytes.Repeat([]byte("Z"), 1<<20)
	must(t, os.WriteFile(live, original, 0600))
	q := Delivery{ID: newID(), Target: "local", Version: v.ID, Job: v.Job, Digest: v.Digest, Policy: "replace", Actor: "boss", Expires: time.Now().Unix() + 600, Operation: "preview"}
	r, err := s.Deliver(t.Context(), d, q, nil)
	must(t, err)
	q.Before, q.Operation = r.Before, "apply"
	r, err = s.Deliver(t.Context(), d, q, nil)
	must(t, err)
	if r.Written != 1 {
		t.Fatal(r)
	}
	saved := filepath.Join(d.Work, q.ID, "0")
	q.Operation = "rollback"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, err = s.Deliver(cancelDuringHash{ctx, cancel, saved, int64(len(original))}, d, q, nil)
	if !errors.Is(err, context.Canceled) || r.Written != 0 {
		t.Fatalf("canceled rollback wrote %d: %v", r.Written, err)
	}
	check := func(path string, want []byte) {
		t.Helper()
		got, err := os.ReadFile(path)
		must(t, err)
		if !bytes.Equal(got, want) {
			t.Fatal("unexpected file content", filepath.Base(path))
		}
	}
	check(live, []byte("keep"))
	check(saved, original)
	r, err = s.Deliver(t.Context(), d, q, nil)
	must(t, err)
	if r.Written != 1 || r.State != "succeeded" {
		t.Fatal(r)
	}
	check(live, original)
	check(saved, []byte("keep"))
}
