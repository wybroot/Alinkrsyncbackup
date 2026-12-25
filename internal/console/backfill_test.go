package console

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBackfillOfflineRetryAndReadback(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	c := f.c
	id := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault","Cron":"0 2 * * *"}`)
	base := "replicas/" + id + "/"
	a.call(t, "POST", base+"pause", "{}", 200)
	var origins []string
	for _, text := range []string{"first", "second version", "third version"} {
		must(t, os.WriteFile(filepath.Join(f.src, "报告"), []byte(text), 0600))
		a.key = token()
		origins = append(origins, a.post(t, "jobs/"+job+"/runs", "{}"))
		ok, err := c.runOne(t.Context())
		must(t, err)
		if !ok {
			t.Fatal("missing run")
		}
	}
	must(t, os.RemoveAll(f.src))
	op := f.login(t, "ops", "operator", "*")
	other := f.login(t, "another", "admin", "")
	preview := base + "backfills/preview"
	apply := base + "backfills/apply"
	request := func(items []string, immediate bool) string {
		b, e := json.Marshal(action{Origins: items, Immediate: immediate})
		must(t, e)
		return string(b)
	}
	body := request(origins[:2], true)
	op.call(t, "GET", base+"coverage", "", 403)
	op.call(t, "GET", base+"backfills", "", 403)
	op.call(t, "POST", preview, body, 403)
	a.call(t, "POST", preview, body, 403)
	a.call(t, "POST", base+"resume", "{}", 200)
	for _, invalid := range [][]string{nil, {origins[0], origins[0]}, {origins[0], "unknown"}, make([]string, 51)} {
		a.call(t, "POST", preview, request(invalid, false), 403)
	}
	review := func(body, mode string) string {
		var p backfillPreview
		raw := a.call(t, "POST", preview, body, 200)
		must(t, json.Unmarshal([]byte(raw), &p))
		if p.Token == "" || p.Mode != mode || p.Bytes == 0 || strings.Contains(raw, target.Root) || strings.Contains(raw, "digest") {
			t.Fatal(raw)
		}
		return `{"Token":"` + p.Token + `"}`
	}
	key := review(body, "queued")
	op.call(t, "POST", apply, key, 403)
	other.call(t, "POST", apply, key, 403)
	must(t, c.db.Exec("UPDATE snapshots SET status='suspect' WHERE id=?", origins[1]))
	a.call(t, "POST", apply, key, 403)
	must(t, c.db.Exec("UPDATE snapshots SET status='ready' WHERE id=?", origins[1]))
	key = review(body, "queued")
	must(t, c.db.Exec("UPDATE protection SET expires=1 WHERE id IN (?,?)", origins[0], origins[1]))
	a.call(t, "POST", apply, key, 403)
	must(t, c.db.Exec("UPDATE protection SET expires=0 WHERE id IN (?,?)", origins[0], origins[1]))
	key = review(body, "queued")
	must(t, c.db.Exec(`CREATE TRIGGER stop_backfill BEFORE INSERT ON backfill_items WHEN (SELECT count(*) FROM backfill_items)>0 BEGIN SELECT RAISE(ABORT,'rollback'); END`))
	a.call(t, "POST", apply, key, 500)
	count, e := c.db.Query("SELECT (SELECT count(*) FROM copies),(SELECT count(*) FROM backfills)")
	must(t, e)
	if count[0][0] != "0" || count[0][1] != "0" {
		t.Fatal(count)
	}
	must(t, c.db.Exec("DROP TRIGGER stop_backfill"))
	batch := a.post(t, apply, key)
	a.call(t, "POST", apply, key, 403)
	a.call(t, "POST", preview, body, 403)
	path := "backfills/" + batch
	op.call(t, "GET", path, "", 403)
	op.call(t, "POST", path+"/retry", "{}", 403)
	detail := func() backfillStatus {
		var v backfillStatus
		must(t, json.Unmarshal([]byte(a.call(t, "GET", path, "", 200)), &v))
		return v
	}
	if v := detail(); v.Pending != 2 || v.Published != 0 || v.Items[0]["origin"] != origins[0] {
		t.Fatal(v)
	}
	work := func() {
		ok, e := c.copyOne(t.Context())
		must(t, e)
		if !ok {
			t.Fatal("expected copy")
		}
	}
	offline := filepath.Join(t.TempDir(), "offline")
	must(t, os.Rename(target.Root, offline))
	work()
	must(t, os.Rename(offline, target.Root))
	work()
	v := detail()
	if v.Passed != 1 || v.Failed != 1 || v.Retryable != 1 || v.Published != 1 || v.Token == "" {
		t.Fatal(v)
	}
	retry := `{"Token":"` + v.Token + `"}`
	other.call(t, "POST", path+"/retry", retry, 403)
	a.call(t, "POST", path+"/retry", retry, 200)
	a.call(t, "POST", path+"/retry", retry, 403)
	work()
	v = detail()
	if v.Passed != 2 || v.Published != 2 || v.Retryable != 0 || v.Items[0]["attempts"] != "2" || v.Items[1]["attempts"] != "1" {
		t.Fatal(v)
	}
	dest := filepath.Join(t.TempDir(), "restore")
	_, err := target.ReadArchive(t.Context(), filepath.Join(f.state, "config.json"), origins[0], dest, false)
	must(t, err)
	data, err := os.ReadFile(filepath.Join(dest, "报告"))
	must(t, err)
	if string(data) != "first" {
		t.Fatal(string(data))
	}
	history := a.call(t, "GET", base+"backfills", "", 200)
	if !strings.Contains(history, `"published":"2"`) {
		t.Fatal(history)
	}
	key = review(request(origins[2:], false), "waiting")
	delayed := a.post(t, apply, key)
	if d := a.call(t, "GET", "backfills/"+delayed, "", 200); !strings.Contains(d, `"state":"waiting"`) {
		t.Fatal(d)
	}
	must(t, c.db.Exec("UPDATE copies SET state='failed' WHERE origin=?", origins[0]))
	if v = detail(); v.Published != 2 || v.Passed != 1 || v.Retryable != 0 || v.Token != "" {
		t.Fatal(v)
	}
}

func TestReplicaCoveragePaginationAndExclusions(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	c := f.c
	id := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	path := "replicas/" + id + "/coverage"
	a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := c.runOne(t.Context())
	must(t, err)
	must(t, c.db.Transaction(func() error {
		for i := 0; i < 56; i++ {
			origin := fmt.Sprintf("version-%d", i)
			if e := c.db.Exec("INSERT INTO runs(id,job,started,state) VALUES(?,?,'2026-01-01T00:00:00Z','succeeded')", origin, job); e != nil {
				return e
			}
			if e := c.db.Exec("INSERT INTO snapshots VALUES(?,'digest',1,100,'ready')", origin); e != nil {
				return e
			}
			if e := c.db.Exec("INSERT INTO protection(id,data_time) VALUES(?,'2026-01-01T00:00:00Z')", origin); e != nil {
				return e
			}
		}
		return nil
	}))
	must(t, c.db.Exec("UPDATE protection SET requested=1 WHERE id='version-1'"))
	must(t, c.db.Exec("UPDATE protection SET expires=100 WHERE id='version-2'"))
	must(t, c.db.Exec("UPDATE snapshots SET status='suspect' WHERE id='version-3'"))
	for _, r := range []struct{ origin, state string }{{"version-4", "abandoned"}, {"version-5", "expired"}} {
		must(t, c.db.Exec("INSERT INTO copies(replica,origin,data_time,digest,bytes,state) VALUES(?,?,'2026-01-01T00:00:00Z','digest',100,?)", id, r.origin, r.state))
	}
	get := func(q string) coverageReport {
		var v coverageReport
		must(t, json.Unmarshal([]byte(a.call(t, "GET", path+"?filter=missing"+q, "", 200)), &v))
		return v
	}
	first := get("")
	if len(first.Items) != 50 || first.Counts["total"] != 57 || first.Counts["missing"] != 51 || first.Counts["blocked"] != 3 || first.Next == "" {
		t.Fatal(first.Counts, len(first.Items))
	}
	last := get("&before=" + first.Next)
	if len(last.Items) != 1 || last.Items[0]["origin"] != "version-0" || last.Next != "" {
		t.Fatal(last)
	}
	a.call(t, "GET", path+"?before=bad", "", 403)
	a.call(t, "GET", path+"?filter=bad", "", 403)
	base := "replicas/" + id + "/backfills/"
	for i := 1; i <= 5; i++ {
		a.call(t, "POST", base+"preview", fmt.Sprintf(`{"Origins":["version-%d"]}`, i), 403)
	}
	var p backfillPreview
	must(t, json.Unmarshal([]byte(a.call(t, "POST", base+"preview", `{"Origins":["version-0"]}`, 200)), &p))
	if p.Mode != "queued" {
		t.Fatal(p)
	}
	target.Root = t.TempDir()
	c.targets["vault"] = target
	a.call(t, "POST", base+"apply", `{"Token":"`+p.Token+`"}`, 403)
	if get("").Blocked == "" {
		t.Fatal("configuration change ignored")
	}
}
