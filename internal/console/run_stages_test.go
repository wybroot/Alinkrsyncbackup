package console

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestRunStageTimeline(t *testing.T) {
	f := setup(t)
	a := f.login(t, "boss", "admin", "")
	job := a.job(t)
	run := func() string {
		t.Helper()
		a.key = token()
		id := a.post(t, "jobs/"+job+"/runs", "{}")
		_, err := f.c.runOne(t.Context())
		must(t, err)
		return id
	}
	first := run()
	op := f.login(t, "ops", "operator", "job:"+job)
	type detail struct {
		Run, Latest record
		Stages      []record
	}
	get := func(id string) detail {
		t.Helper()
		var v detail
		must(t, json.Unmarshal([]byte(op.call(t, "GET", "runs/"+id, "", 200)), &v))
		return v
	}
	v := get(first)
	if v.Latest != nil || len(v.Stages) != 6 || v.Stages[0]["stage"] != "预检" || v.Stages[5]["stage"] != "发布" || !strings.Contains(v.Stages[4]["detail"], "100%") {
		t.Fatal(v)
	}
	must(t, os.Remove(f.src+"/报告"))
	failed := run()
	must(t, f.c.db.Exec("DELETE FROM events WHERE run=?", failed))
	v = get(failed)
	if v.Run["state"] != "failed" || v.Latest["id"] != first || len(v.Stages) == 0 || v.Stages[len(v.Stages)-1]["stage"] != "生成清单" {
		t.Fatal(v)
	}
	f.login(t, "reader", "restorer", "job:"+job).call(t, "GET", "runs/"+failed, "", 403)
	must(t, f.c.db.Exec("UPDATE snapshots SET status='suspect' WHERE id=?", first))
	if get(failed).Latest != nil {
		t.Fatal("suspect version suggested for recovery")
	}
}
