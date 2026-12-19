package console

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestHistoryPages(t *testing.T) {
	f := setup(t)
	a := f.login(t, "boss", "admin", "")
	job := a.job(t)
	db := f.c.db
	must(t, db.Transaction(func() error {
		must(t, db.Exec("INSERT INTO jobs VALUES(?,?)", job, f.src))
		for i := 0; i < 253; i++ {
			id := fmt.Sprintf("%032x", i+1)
			stamp := time.Date(2026, 1, 1, 0, i, 0, 0, time.UTC).Format(time.RFC3339)
			must(t, db.Exec("INSERT INTO runs(id,job,started,state) VALUES(?,?,?,'succeeded')", id, job, stamp))
			must(t, db.Exec("INSERT INTO snapshots VALUES(?,'test',1,2,'ready')", id))
			must(t, db.Exec("INSERT INTO protection(id,data_time) VALUES(?,?)", id, stamp))
			if i == 0 {
				must(t, db.Exec("INSERT INTO batches VALUES(?,'rare-01',?,?)", job, stamp, id))
			}
		}
		return nil
	}))
	type response struct {
		Versions    []record
		NextVersion string
	}
	page := func(who *client, q string) response {
		var v response
		must(t, json.Unmarshal([]byte(who.call(t, "GET", "dashboard?history=1"+q, "", 200)), &v))
		return v
	}
	cursor := ""
	seen := map[string]bool{}
	for {
		p := page(a, "&before="+cursor)
		if len(p.Versions) > 25 {
			t.Fatal("page limit")
		}
		for _, v := range p.Versions {
			if seen[v["id"]] {
				t.Fatal("duplicate")
			}
			seen[v["id"]] = true
		}
		if cursor = p.NextVersion; cursor == "" {
			break
		}
	}
	if len(seen) != 253 || len(page(a, "&q=RARE-01").Versions) != 1 || len(page(a, "&q="+url.QueryEscape("文档")).Versions) != 25 {
		t.Fatal(len(seen))
	}
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	if len(page(a, fmt.Sprintf("&from=%d&until=%d", from, from+60)).Versions) != 1 {
		t.Fatal("time boundary")
	}
	if len(page(a, "&status=locked").Versions) != 0 {
		t.Fatal("wrong lock filter")
	}
	other := f.login(t, "ops", "operator", "db")
	if len(page(other, "&job="+job).Versions) != 0 {
		t.Fatal("scope bypass")
	}
	for _, bad := range []string{"before=-1", "status=invalid", "from=12&until=1"} {
		a.call(t, "GET", "dashboard?history=1&"+bad, "", 400)
	}
}
func TestSchedulePreview(t *testing.T) {
	f := setup(t)
	a := f.login(t, "boss", "admin", "")
	a.post(t, "hosts", `{"Name":"主机","Host":"web"}`)
	got := a.call(t, "POST", "jobs/preview", planBody, 200)
	if strings.Count(got, "+08:00") != 3 {
		t.Fatal(got)
	}
	a.call(t, "POST", "jobs/preview", strings.Replace(planBody, "Asia/Shanghai", "bad", 1), 400)
	f.login(t, "ops", "operator", "db").call(t, "POST", "jobs/preview", planBody, 403)
	rows, err := f.c.db.Query("SELECT * FROM plans")
	must(t, err)
	if len(rows) > 0 {
		t.Fatal("preview changed plans")
	}
}
