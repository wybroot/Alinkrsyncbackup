package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestArchiveSelectedCrossPart(t *testing.T) {
	s, src := setup(t)
	// A skipped part, a gap and a selected file crossing the next boundary.
	f, err := os.Create(filepath.Join(src, "aa"))
	must(t, err)
	must(t, f.Truncate(2*partSize-3))
	must(t, f.Close())
	must(t, os.WriteFile(filepath.Join(src, "ab"), []byte("across"), 0600))
	must(t, os.WriteFile(filepath.Join(src, "az"), nil, 0600))
	v := save(t, s, src)
	target := Target{Driver: "local", Root: t.TempDir()}
	probe, err := target.Probe(t.Context(), true, s.Pool)
	must(t, err)
	target.ID = probe.ID
	point := ReplicaPoint{Target: target, Job: v.Job, CopyPoint: v.copyPoint()}
	_, err = s.Replicate(t.Context(), target, v.ID, nil)
	must(t, err)
	d := Destination{Root: t.TempDir(), Work: t.TempDir(), Isolated: true}
	must(t, os.Chmod(d.Work, 0700))
	invalid := point
	invalid.DataTime = ""
	rejected := newID()
	_, err = s.RestoreReplica(t.Context(), invalid, d, rejected, nil, nil, func() error {
		t.Fatal("missing data time reached publication")
		return nil
	})
	if !errors.Is(err, ErrReplicaVerify) {
		t.Fatal("invalid restore point accepted", err)
	}
	if _, err := os.Stat(filepath.Join(d.Root, "archive-"+rejected)); !os.IsNotExist(err) {
		t.Fatal("unverified directory published", err)
	}
	run := newID()
	var done int64
	result, err := s.RestoreReplica(t.Context(), point, d, run, []string{"az", "ab"}, func(p CopyProgress) {
		if p.VerifiedBytes > p.Done || p.Count != 2 || p.Total != 6 || p.Done < done || p.Done > 6 {
			t.Fatal(p)
		}
		done = p.Done
	}, func() error { return nil })
	must(t, err)
	if done != 6 || result.VerifiedFiles != 2 || result.VerifiedBytes != 6 {
		t.Fatal(done, result)
	}
	b, err := os.ReadFile(filepath.Join(d.Root, "archive-"+run, "ab"))
	must(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stopped := newID()
	_, err = s.RestoreReplica(ctx, point, d, stopped, []string{"ab"}, func(p CopyProgress) {
		if p.Entries == 1 {
			cancel()
		}
	}, func() error { t.Fatal("publication after cancellation"); return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(d.Root, "archive-"+stopped)); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if string(b) != "across" {
		t.Fatal(string(b))
	}
}

func TestCanceledReplicaBrowse(t *testing.T) {
	s, src := setup(t)
	target := archiveTarget(t, s)
	point := func(name string) ReplicaPoint {
		t.Helper()
		must(t, os.WriteFile(filepath.Join(src, name), []byte(name), 0600))
		v := save(t, s, src)
		_, err := s.Replicate(t.Context(), target, v.ID, nil)
		must(t, err)
		return ReplicaPoint{Target: target, Job: v.Job, CopyPoint: v.copyPoint()}
	}
	base := point("before")
	current := point("after")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if page, err := s.ExploreReplica(ctx, current, "", "", 0); !errors.Is(err, context.Canceled) || len(page.Items) != 0 {
		t.Errorf("canceled browse returned %d results, error %v", len(page.Items), err)
	}
	if page, err := s.CompareReplicas(ctx, base, current, "", "", 0); !errors.Is(err, context.Canceled) || len(page.Items) != 0 {
		t.Errorf("canceled comparison returned %d results, error %v", len(page.Items), err)
	}
	page, err := s.CompareReplicas(t.Context(), base, current, "", "", 0)
	must(t, err)
	if len(page.Items) != 1 || page.Items[0].Path != "after" {
		t.Fatal("fresh comparison after cancellation", page)
	}
}
