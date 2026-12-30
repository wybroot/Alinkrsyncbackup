package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

	// az follows three bytes of ab in the last volume, but has no bytes
	// of its own. Only ab depends on that volume.
	parts, err := filepath.Glob(filepath.Join(target.Root, "*-00000002.bin"))
	must(t, err)
	if len(parts) != 1 {
		t.Fatal("expected a third volume")
	}
	must(t, os.Rename(parts[0], parts[0]+".offline"))
	blocked := newID()
	_, err = s.RestoreReplica(t.Context(), point, d, blocked, []string{"ab"}, nil, func() error {
		t.Fatal("incomplete file reached publication")
		return nil
	})
	if err == nil {
		t.Fatal("missing volume accepted for nonempty file")
	}
	if _, err = os.Stat(filepath.Join(d.Root, "archive-"+blocked)); !os.IsNotExist(err) {
		t.Fatal("incomplete file published")
	}
	empty := newID()
	var last CopyProgress
	result, err = s.RestoreReplica(t.Context(), point, d, empty, []string{"az"}, func(p CopyProgress) {
		last = p
	}, func() error { return nil })
	must(t, err)
	if result.State != "succeeded" || result.VerifiedFiles != 1 || result.VerifiedBytes != 0 ||
		last.Entries != 1 || last.Count != 1 || last.Done != 0 || last.Total != 0 {
		t.Fatal(result, last)
	}
	info, err := os.Stat(filepath.Join(d.Root, "archive-"+empty, "az"))
	must(t, err)
	if !info.Mode().IsRegular() || info.Size() != 0 || info.Mode().Perm() != 0600 {
		t.Fatal(info)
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

func TestRestoreDirectoryWithHiddenName(t *testing.T) {
	s, src := setup(t)
	const dir = "报告"
	const hidden = "原始-\xff"
	const visible = "原始-\ufffd"
	must(t, os.Mkdir(filepath.Join(src, dir), 0750))
	want := map[string]string{hidden: "raw", visible: "visible"}
	for name, data := range want {
		must(t, os.WriteFile(filepath.Join(src, dir, name), []byte(data), 0640))
	}
	ctx := t.Context()
	v := save(t, s, src)
	point := ReplicaPoint{Target: archiveTarget(t, s), Job: v.Job, CopyPoint: v.copyPoint()}
	_, err := s.Replicate(ctx, point.Target, v.ID, nil)
	must(t, err)
	must(t, os.Rename(src, src+".offline"))
	q := Delivery{ID: newID(), Version: v.ID, Job: v.Job, Digest: v.Digest, Policy: "skip", Target: "docs", Operation: "preview", Expires: time.Now().Unix() + 600}
	main, err := s.Explore(ctx, q, nil, dir, 0)
	must(t, err)
	replica, err := s.ExploreReplica(ctx, point, dir, "", 0)
	must(t, err)
	for _, page := range []FilePage{main, replica} {
		if page.Hidden != 1 || len(page.Items) != 1 || page.Items[0].Path != dir+"/"+visible {
			t.Fatal(page)
		}
	}
	d := Destination{Root: t.TempDir(), Work: privateWork(t), Isolated: true}
	q.Paths = []string{dir}
	if _, err = s.Deliver(ctx, d, q, nil); err == nil || !strings.Contains(err.Error(), "非 UTF-8") {
		t.Errorf("expected online preview to explain the hidden path, got %v", err)
	}
	q.Paths = []string{dir + "/" + visible}
	_, err = s.Deliver(ctx, d, q, nil)
	must(t, err)
	files, err := os.ReadDir(d.Root)
	must(t, err)
	if len(files) != 0 {
		t.Fatal("preview wrote files")
	}

	// Neither isolated restore may merge raw bytes with a literal U+FFFD.
	dest := filepath.Join(t.TempDir(), "primary")
	_, err = s.Restore(ctx, v.ID, dir, dest, false)
	must(t, err)
	run := newID()
	_, err = s.RestoreReplica(ctx, point, d, run, []string{dir}, nil, func() error { return nil })
	must(t, err)
	for _, root := range []string{dest, filepath.Join(d.Root, "archive-"+run)} {
		for name, data := range want {
			got, err := os.ReadFile(filepath.Join(root, dir, name))
			must(t, err)
			if string(got) != data {
				t.Errorf("incorrect content for %q", name)
			}
		}
	}
}
