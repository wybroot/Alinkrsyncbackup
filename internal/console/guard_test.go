package console

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func guardAction(t *testing.T, a *client, id, op string, days, status int) string {
	t.Helper()
	var page struct{ Versions []record }
	must(t, json.Unmarshal([]byte(a.call(t, "GET", "dashboard?history=1&q="+id, "", 200)), &page))
	if len(page.Versions) != 1 {
		t.Fatal(page)
	}
	v := page.Versions[0]
	b, e := json.Marshal(action{Name: id, Token: v["guardRevision"], Reason: "已核对版本和恢复记录", HoldDays: days})
	must(t, e)
	a.call(t, "POST", "versions/"+id+"/"+op, string(b), status)
	return string(b)
}
func TestGuardReview(t *testing.T) {
	f := setup(t)
	a := f.login(t, "admin", "admin", "")
	op := f.login(t, "ops", "operator", "web")
	job := a.job(t)
	run := func() string {
		a.key = token()
		id := a.post(t, "jobs/"+job+"/runs", "{}")
		more, e := f.c.runOne(t.Context())
		must(t, e)
		if !more {
			t.Fatal("no run")
		}
		return id
	}
	id := run()
	guardAction(t, op, id, "hold", 3, 403)
	guardAction(t, a, id, "hold", 3651, 403)
	earliest := time.Now().Add(7 * 24 * time.Hour)
	guardAction(t, a, id, "hold", 7, 200)
	holds, err := f.c.db.Query("SELECT until_at FROM version_guards WHERE id=?", id)
	must(t, err)
	if len(holds) != 1 {
		t.Fatal("missing hold")
	}
	until, err := strconv.ParseInt(holds[0][0], 10, 64)
	must(t, err)
	if time.Unix(until, 0).Before(earliest) {
		t.Errorf("shortened hold: deadline %v, earliest %s", holds, earliest)
	}
	guardAction(t, a, id, "hold", 3, 403)
	guardAction(t, a, id, "hold", 8, 200)
	path := filepath.Join(f.src, "报告")
	must(t, os.Remove(path))
	run()
	must(t, os.WriteFile(path, []byte("recovered"), 0600))
	run()
	var page struct {
		Versions []record
		Alarms   []record
	}
	must(t, json.Unmarshal([]byte(a.call(t, "GET", "dashboard?history=1&status=warning", "", 200)), &page))
	if len(page.Versions) != 1 || page.Versions[0]["id"] != id || page.Versions[0]["locked"] != "1" || len(page.Alarms) != 1 || page.Alarms[0]["kind"] != "anomaly" {
		t.Fatal(page)
	}
	guardAction(t, op, id, "review", 0, 403)
	guardAction(t, a, id, "unlock", 0, 403)
	stale := guardAction(t, a, id, "review", 0, 200)
	guardAction(t, a, id, "unlock", 0, 403)
	must(t, f.c.db.Exec("UPDATE version_guards SET until_at=unixepoch()-1 WHERE id=?", id))
	a.call(t, "POST", "versions/"+id+"/unlock", stale, 403)
	replay := guardAction(t, a, id, "unlock", 0, 200)
	op.post(t, "versions/"+id+"/lock", "{}")
	a.call(t, "POST", "versions/"+id+"/unlock", replay, 403)
	rows, e := f.c.db.Query("SELECT 1 FROM alarms WHERE kind='anomaly'")
	must(t, e)
	if len(rows) > 0 {
		t.Fatal(rows)
	}
}
