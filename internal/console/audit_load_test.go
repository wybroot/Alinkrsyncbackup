package console

import (
	"fmt"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestAuditMixedPages(t *testing.T) {
	f := setup(t)
	c := f.c
	count, queries := 300, 12
	if os.Getenv("ALINK_MEASURE_AUDIT") == "1" {
		count, queries = 100000, 100
	}
	const numbers = "WITH RECURSIVE numbers(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM numbers WHERE i<CAST(? AS INTEGER)) "
	must(t, c.db.Exec(numbers+`INSERT INTO activity(at,actor,action,target,outcome)
 SELECT 500+i/10,CASE i%2 WHEN 0 THEN 'ops' ELSE 'other' END,'手动操作','user-'||i,'succeeded' FROM numbers`, strconv.Itoa(count)))
	must(t, c.db.Exec(numbers+`INSERT INTO audit(at,action,version,result)
 SELECT datetime(500+i/10,'unixepoch'),'verify','version-'||i,'private detail' FROM numbers`, strconv.Itoa(count)))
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
	if count >= 100000 {
		if _, err = c.exportAudit(admin, q); err == nil {
			t.Fatal("oversize export allowed")
		}
		q.Set("from", "501")
		q.Set("until", "751")
		started := time.Now()
		v, err := c.exportAudit(admin, q)
		must(t, err)
		if n := len(v.([]record)); n != 5000 {
			t.Fatal(n)
		}
		t.Logf("export 5000 rows: %s", time.Since(started))
	}
}
