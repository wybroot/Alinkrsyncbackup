package backup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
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
	v = sealBrowseVersion(t, s, dir, v, entries)
	q := Delivery{Version: v.ID, Digest: v.Digest, Job: v.Job, Path: "合同"}
	page, err := s.Browse(t.Context(), q, 0)
	must(t, err)
	if page.Next != 100 || len(page.Names) != 100 {
		t.Fatal(page.Next, len(page.Names))
	}
	page, err = s.Browse(t.Context(), q, page.Next)
	must(t, err)
	if page.Next != 200 || page.Names[0] != "合同/000100.txt" {
		t.Fatal(page)
	}
	if measured {
		latencies := make([]time.Duration, 100)
		for n := range latencies {
			start := time.Now()
			offset := n * 1000
			page, err = s.Browse(t.Context(), q, offset)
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
	if _, err = s.Browse(t.Context(), q, 0); err == nil {
		t.Fatal("cached names hid corrupted manifest")
	}
}

func TestCompareSignedPages(t *testing.T) {
	count, samples := 600, 3
	if os.Getenv("ALINK_MEASURE_BROWSE") == "1" {
		count, samples = 100000, 100
	}
	s, _ := setup(t)
	build := func(changed bool) Delivery {
		v := Version{ID: newID(), Job: "docs", Repo: s.Repo}
		dir := s.version(v.ID)
		must(t, os.Mkdir(dir, 0700))
		entries := make([]Entry, count)
		original, updated := digest([]byte("A")), digest([]byte("B"))
		for i := range entries {
			e := Entry{Path: []byte(fmt.Sprintf("合同/%06d.txt", i)), Mode: 0100640, Size: 1, SHA256: original}
			if changed {
				if i%2 == 0 {
					e.SHA256 = updated
				} else {
					e.Mode = 0100600
				}
			}
			entries[i] = e
		}
		v = sealBrowseVersion(t, s, dir, v, entries)
		return Delivery{Version: v.ID, Digest: v.Digest, Job: v.Job, Path: "合同"}
	}
	base, current := build(false), build(true)
	check := func(offset int) time.Duration {
		t.Helper()
		start := time.Now()
		page, err := s.ExploreFiltered(t.Context(), current, &base, "", "content", offset)
		must(t, err)
		if len(page.Items) != 100 || page.Items[0].Path != fmt.Sprintf("合同/%06d.txt", 2*offset) || page.Counts["content"] != count/2 || page.Counts["metadata"] != count/2 {
			t.Fatal(offset, page.Counts)
		}
		return time.Since(start)
	}
	cold := check(0)
	times := make([]time.Duration, samples)
	for i := range times {
		times[i] = check(i * (count/2 - 100) / (samples - 1))
	}
	sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
	t.Logf("entries=%d per manifest, queries=%d cold=%s p95=%s max=%s", count, samples, cold, times[(samples*95+99)/100-1], times[samples-1])
}

func TestConcurrentComparisonEviction(t *testing.T) {
	clients := maxCachedManifests + 2
	count, rounds := 210, 4
	if os.Getenv("ALINK_MEASURE_BROWSE") == "1" {
		clients, count, rounds = 4, 10000, 25
	}
	s, _ := setup(t)
	versions := make([]Delivery, clients)
	for i := range versions {
		v := Version{ID: newID(), Job: "docs", Repo: s.Repo}
		dir := s.version(v.ID)
		must(t, os.Mkdir(dir, 0700))
		entries := make([]Entry, count)
		for j := range entries {
			entries[j] = Entry{Path: []byte(fmt.Sprintf("dir/%06d", j)), Mode: 0100600, UID: uint32(i + 1), SHA256: digest(nil)}
		}
		v = sealBrowseVersion(t, s, dir, v, entries)
		versions[i] = Delivery{Version: v.ID, Digest: v.Digest, Job: v.Job}
	}
	type sample struct {
		latency time.Duration
		err     error
	}
	results := make(chan sample, clients*rounds)
	start := make(chan struct{})
	for i := range versions {
		go func() {
			<-start
			for j := 0; j < rounds; j++ {
				prev := (i + 1 + j%(clients-1)) % clients
				offset := (count - 100) * j / (rounds - 1)
				begin := time.Now()
				page, err := s.ExploreFiltered(t.Context(), versions[i], &versions[prev], "", "metadata", offset)
				if err == nil && (len(page.Items) != 100 || page.Counts["metadata"] != count || page.Items[0].Previous == nil || page.Items[0].Previous.UID != uint32(prev+1) || page.Items[0].Attributes.UID != uint32(i+1) || page.Items[0].Path != fmt.Sprintf("dir/%06d", offset)) {
					err = fmt.Errorf("wrong page for %d vs %d at %d", i, prev, offset)
				}
				results <- sample{time.Since(begin), err}
			}
		}()
	}
	close(start)
	latencies := make([]time.Duration, clients*rounds)
	for i := range latencies {
		r := <-results
		if r.err != nil {
			t.Error(r.err)
		}
		latencies[i] = r.latency
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	t.Logf("clients=%d manifests=%d entries=%d queries=%d p95=%s max=%s", clients, len(versions), count, len(latencies), latencies[(len(latencies)*95+99)/100-1], latencies[len(latencies)-1])
}

func TestDeliveryWarningPriority(t *testing.T) {
	report := &DeliveryReport{}
	op := installation{result: report, Delivery: Delivery{Policy: "skip"}}
	root, err := os.Open(t.TempDir())
	must(t, err)
	defer root.Close()
	op.root = int(root.Fd())
	var entries []Entry
	for n := range 105 {
		name := fmt.Sprintf("report-%03d", n)
		must(t, os.WriteFile(filepath.Join(root.Name(), name), []byte("live"), 0600))
		entries = append(entries, Entry{Path: []byte(name), Mode: 0100600})
	}
	must(t, op.plan(t.Context(), entries))
	if report.Conflicts != 105 || report.Skipped != 105 || len(report.Details) != 100 || !strings.Contains(report.Details[0], "report-000") {
		t.Fatal(report)
	}
	for n := range 103 {
		name := fmt.Sprintf("资料-%03d", n)
		op.warn(name, errors.New("属主不符"))
		if n < 100 && !strings.Contains(report.Details[n], name) {
			t.Fatalf("missing attribute warning for %s", name)
		}
		if n == 0 && !strings.Contains(report.Details[1], "report-000") {
			t.Fatal("lost first conflict")
		}
	}
	if report.Conflicts != 105 || report.Skipped != 208 || len(report.Details) != 100 || !strings.Contains(report.Details[99], "资料-099") {
		t.Fatal(report)
	}
}
