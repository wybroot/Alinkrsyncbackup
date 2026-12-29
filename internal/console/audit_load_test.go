package console

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

func seedAuditEvents(t *testing.T, c *Console, count int) {
	t.Helper()
	const numbers = "WITH RECURSIVE numbers(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM numbers WHERE i<CAST(? AS INTEGER)) "
	must(t, c.db.Exec(numbers+`INSERT INTO activity(at,actor,action,target,outcome)
 SELECT 500+i/10,CASE i%2 WHEN 0 THEN 'ops' ELSE 'other' END,'手动操作','user-'||i,'succeeded' FROM numbers`, strconv.Itoa(count)))
	must(t, c.db.Exec(numbers+`INSERT INTO audit(at,action,version,result)
 SELECT datetime(500+i/10,'unixepoch'),'verify','version-'||i,'private detail' FROM numbers`, strconv.Itoa(count)))
}

func TestAuditMixedPages(t *testing.T) {
	f := setup(t)
	c := f.c
	count, queries := 300, 12
	if os.Getenv("ALINK_MEASURE_AUDIT") == "1" {
		count, queries = 100000, 100
	}
	seedAuditEvents(t, c, count)
	admin := session{Name: "admin", Role: "admin", Scope: "*"}
	q := url.Values{"from": {"500"}, "until": {"999999"}}
	expected := make([]string, 0, queries*25)
	for top := count; top > 0 && len(expected) < queries*25; {
		low := max(1, top/10*10)
		for _, prefix := range []string{"user-", "version-"} {
			for i := top; i >= low; i-- {
				expected = append(expected, prefix+strconv.Itoa(i))
			}
		}
		top = low - 1
	}
	seen := map[string]bool{}
	times := make([]time.Duration, queries)
	for i := range times {
		start := time.Now()
		page, cursor, err := c.auditPage(admin, q, 25)
		must(t, err)
		times[i] = time.Since(start)
		if len(page) != 25 || cursor == "" {
			t.Fatal(i, len(page), cursor)
		}
		for j, row := range page {
			target := row["target"]
			if seen[target] || strings.Contains(fmt.Sprint(row), "private detail") {
				t.Fatal(i, j, row)
			}
			seen[target] = true
			if want := expected[i*25+j]; target != want {
				t.Fatal(i, j, row, want)
			}
		}
		q.Set("before", cursor)
	}
	sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
	t.Logf("rows=%d queries=%d p95=%s max=%s", count*2, queries, times[(queries*95+99)/100-1], times[queries-1])
	q.Del("before")
	ops := session{Name: "ops", Role: "operator", Scope: "web"}
	q.Set("actor", "@worker")
	restricted, _, err := c.auditPage(ops, q, 25)
	must(t, err)
	if len(restricted) > 0 {
		t.Fatal("worker entries exposed")
	}
	q.Set("action", "主池校验")
	q.Set("outcome", "recorded")
	q.Set("target", "version-1")
	worker, _, err := c.auditPage(admin, q, 25)
	must(t, err)
	if len(worker) != 25 {
		t.Fatal(len(worker))
	}
	for _, v := range worker {
		if v["actor"] != "@worker" || v["action"] != "主池校验" || !strings.HasPrefix(v["target"], "version-1") {
			t.Fatal(v)
		}
	}
	q.Del("action")
	q.Del("outcome")
	q.Del("target")
	q.Del("actor")
	a := f.login(t, "loadreader", "auditor", "*")
	r := auditRequest(a, "")
	c.mu.Lock()
	defer c.mu.Unlock()
	reader := c.sessions[a.cookie.Value]
	for _, prefix := range []string{"UsEr-", "VeRsIoN-", "missing-"} {
		q.Set("target", prefix+strconv.Itoa(count))
		start := time.Now()
		page, cursor, err := c.authorizedAudit(r, reader, q, 25, nil)
		must(t, err)
		t.Logf("sparse target=%s matches=%d elapsed=%s", prefix, len(page), time.Since(start))
		if cursor != "" || prefix == "missing-" && len(page) != 0 || prefix != "missing-" && (len(page) != 1 || page[0]["target"] != strings.ToLower(q.Get("target"))) {
			t.Fatal(page, cursor)
		}
	}
	q.Del("target")
	if count >= 100000 {
		if _, err = c.exportAudit(r, reader, q); err == nil {
			t.Fatal("oversize export allowed")
		}
		q.Set("from", "501")
		q.Set("until", "751")
		started := time.Now()
		v, err := c.exportAudit(r, reader, q)
		must(t, err)
		if n := len(v.([]record)); n != 5000 {
			t.Fatal(n)
		}
		t.Logf("export 5000 rows: %s", time.Since(started))
	}
}

func TestAuditWaitingReader(t *testing.T) {
	f := setup(t)
	c := f.c
	a := f.login(t, "reader", "auditor", "*")
	for i := 0; i < cap(c.catalogReaders); i++ {
		c.catalogReaders <- struct{}{}
	}
	for _, revoke := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		r := auditRequest(a, "").WithContext(ctx)
		done := make(chan error, 1)
		start := make(chan struct{})
		go func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			close(start)
			_, err := c.exportAudit(r, c.sessions[a.cookie.Value], nil)
			done <- err
		}()
		<-start
		deadline := time.Now().Add(3 * time.Second)
		for !c.mu.TryLock() {
			if time.Now().After(deadline) {
				cancel()
				t.Fatal("reader blocked controller")
			}
			time.Sleep(time.Millisecond)
		}
		expected := error(context.Canceled)
		if revoke {
			delete(c.sessions, a.cookie.Value)
			expected = errReadRevoked
			<-c.catalogReaders
		} else {
			cancel()
		}
		c.mu.Unlock()
		err := <-done
		cancel()
		if !errors.Is(err, expected) {
			t.Fatal(err)
		}
	}
	rows, err := c.db.Query("SELECT 1 FROM activity WHERE action='导出操作审计'")
	must(t, err)
	if len(rows) > 0 {
		t.Fatal("unsent export recorded as success")
	}
}

func TestConcurrentAuditGrowth(t *testing.T) {
	f := setup(t)
	c := f.c
	reader := f.login(t, "reader", "auditor", "*")
	ops := f.login(t, "ops", "operator", "web")
	other := f.login(t, "other", "operator", "web")
	count := 2003
	if os.Getenv("ALINK_MEASURE_AUDIT") == "1" {
		count = 100000
	}
	seedAuditEvents(t, c, count)
	views := []struct {
		client                *client
		actor                 string
		users, versions, step int
	}{
		{reader, "", count, count, 1},
		{reader, "@worker", 0, count, 1},
		{ops, "", count / 2 * 2, 0, 2},
		{other, "", (count-1)/2*2 + 1, 0, 2},
	}
	// Start every export before appending backdated entries. Each reader
	// must traverse the original sequence even across ties at a page break.
	type result struct {
		elapsed []time.Duration
		err     error
	}
	results := make(chan result, len(views))
	var readers []func()
	n := 0
	for i, v := range views {
		r := auditRequest(v.client, "")
		q := url.Values{"from": {"500"}, "until": {"20000"}}
		if v.actor != "" {
			q.Set("actor", v.actor)
		}
		s, end, _, err := c.beginAuditArchive(r, q)
		must(t, err)
		readers = append(readers, func() {
			var times []time.Duration
			scan := func() error {
				users, versions := v.users, v.versions
				for {
					begin := time.Now()
					page, next, err := c.archivePage(r, s, q, end)
					times = append(times, time.Since(begin))
					if err != nil {
						return err
					}
					for _, row := range page {
						var target, actor, action string
						if users > 0 && (versions == 0 || users/10 >= versions/10) {
							target = "user-" + strconv.Itoa(users)
							actor = []string{"ops", "other"}[users%2]
							action = "手动操作"
							users -= v.step
						} else if versions > 0 {
							target = "version-" + strconv.Itoa(versions)
							actor = "@worker"
							action = "主池校验"
							versions--
							if row["outcome"] != "recorded" {
								return fmt.Errorf("worker outcome: %v", row)
							}
						} else {
							return fmt.Errorf("extra event: %v", row)
						}
						if row["target"] != target || row["actor"] != actor || len(row) != 5 || row["action"] != action {
							return fmt.Errorf("expected %s/%s, got %v", actor, target, row)
						}
					}
					if next == "" {
						break
					}
					if len(page) != auditBatch {
						return fmt.Errorf("short page: %d", len(page))
					}
					q.Set("before", next)
					if i == 0 {
						n++
						if err := appendLateAudit(c, n); err != nil {
							return err
						}
					}
				}
				if users > 0 || versions > 0 {
					return fmt.Errorf("incomplete export: user=%d worker=%d", users, versions)
				}
				return nil
			}
			err := scan()
			results <- result{times, err}
		})
	}
	for _, read := range readers {
		go read()
	}

	var times []time.Duration
	for range views {
		res := <-results
		if res.err != nil {
			t.Error(res.err)
		}
		times = append(times, res.elapsed...)
	}
	sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
	t.Logf("seed=%d readers=%d pages=%d p95=%s max=%s appended=%d", 2*count, len(views), len(times), times[(len(times)*95+99)/100-1], times[len(times)-1], 2*n)
	q := url.Values{"target": {"late-"}}
	fresh, next, err := c.auditPage(session{Role: "auditor"}, q, auditBatch)
	must(t, err)
	if n != (2*count-1)/auditBatch || len(fresh) != 2*n || next != "" {
		t.Fatal(n, len(fresh), next)
	}
}

func appendLateAudit(c *Console, n int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.db.Transaction(func() error {
		if err := c.db.Exec("INSERT INTO activity(at,actor,action,target) VALUES(500,'ops','手动操作',?)", "late-ui-"+strconv.Itoa(n)); err != nil {
			return err
		}
		return c.db.Exec("INSERT INTO audit(at,action,version,result) VALUES(datetime(500,'unixepoch'),'verify',?,'private detail')", "late-job-"+strconv.Itoa(n))
	})
}
