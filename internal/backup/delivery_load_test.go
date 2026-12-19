package backup

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

func TestIsolatedDelivery(t *testing.T) {
	s, src := setup(t)
	must(t, os.Mkdir(filepath.Join(src, "docs"), 0755))
	must(t, os.WriteFile(filepath.Join(src, "docs", "invoice"), []byte("old"), 0640))
	v := save(t, s, src)
	d := Destination{Root: t.TempDir(), Work: privateWork(t), Isolated: true}
	must(t, os.WriteFile(filepath.Join(d.Root, "docs"), []byte("live"), 0600))
	q := Delivery{ID: newID(), Target: "sandbox", Job: v.Job, Version: v.ID, Digest: v.Digest, Operation: "preview", Path: "docs/invoice", Policy: "skip", Expires: time.Now().Unix() + 600}
	r, err := s.Deliver(t.Context(), d, q, nil)
	must(t, err)
	q.Operation = "apply"
	q.Before = r.Before
	r, err = s.Deliver(t.Context(), d, q, nil)
	must(t, err)
	if r.State != "succeeded" || r.Conflicts != 0 {
		t.Fatal(r)
	}
	b, err := os.ReadFile(filepath.Join(d.Root, q.ID, q.Path))
	must(t, err)
	if string(b) != "old" {
		t.Fatal(string(b))
	}
	if _, err = os.Stat(filepath.Join(d.Root, q.ID, "keep")); !os.IsNotExist(err) {
		t.Fatal("selection expanded")
	}
	if _, err = s.Deliver(t.Context(), d, q, nil); err == nil {
		t.Fatal("duplicate recovery")
	}
}

func TestBrowseSignedPages(t *testing.T) {
	count := 300
	measured := os.Getenv("ALINK_MEASURE_BROWSE") == "1"
	if measured {
		count = 100000
	}
	s, _ := setup(t)
	v := Version{ID: newID(), Job: "docs", Repo: s.Repo}
	dir := s.version(v.ID)
	must(t, os.Mkdir(dir, 0700))
	entries := make([]Entry, count)
	for n := range entries {
		entries[n] = Entry{Path: []byte(fmt.Sprintf("合同/%06d.txt", n)), Mode: 0100640, SHA256: digest(nil)}
	}
	v, err := s.seal(dir, v, entries)
	must(t, err)
	q := Delivery{Version: v.ID, Digest: v.Digest, Job: v.Job, Path: "合同"}
	page, err := s.Browse(q, 0)
	must(t, err)
	if page.Next != 100 || len(page.Names) != 100 {
		t.Fatal(page.Next, len(page.Names))
	}
	page, err = s.Browse(q, page.Next)
	must(t, err)
	if page.Next != 200 || page.Names[0] != "合同/000100.txt" {
		t.Fatal(page)
	}
	if measured {
		latencies := make([]time.Duration, 100)
		for n := range latencies {
			start := time.Now()
			offset := n * 1000
			page, err = s.Browse(q, offset)
			must(t, err)
			if len(page.Names) != 100 || page.Names[0] != string(entries[offset].Path) {
				t.Fatal("incorrect page", n)
			}
			latencies[n] = time.Since(start)
		}
		sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
		t.Logf("100000 entries, 100 queries, 100 per page, p95=%s max=%s", latencies[94], latencies[99])
	}
	must(t, os.WriteFile(filepath.Join(dir, "manifest.jsonl"), []byte("corrupt"), 0600))
	if _, err = s.Browse(q, 0); err == nil {
		t.Fatal("cached names hid corrupted manifest")
	}
}
