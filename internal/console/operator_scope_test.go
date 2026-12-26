package console

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestOperatorJobScope(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	other := a.post(t, "jobs", strings.Replace(planBody, "文档备份", "第二任务", 1))
	replicas := map[string]string{}
	for _, id := range []string{job, other} {
		replicas[id] = a.post(t, "jobs/"+id+"/replicas", `{"Target":"vault"}`)
	}
	u := f.login(t, "oncall", "operator", "job:"+job)
	if Account(f.state, "oncall", "operator", "replica:"+job+":"+replicas[job], "changed-password") == nil {
		t.Fatal("accepted a replica grant")
	}
	u.call(t, "POST", "jobs", planBody, 403)
	u.call(t, "POST", "jobs/preview", planBody, 200)
	u.call(t, "POST", "jobs/preview", strings.Replace(planBody, "web", "db", 1), 403)
	u.call(t, "PUT", "jobs/"+job, planBody, 200)
	u.call(t, "PUT", "jobs/"+other, planBody, 403)
	transition(t, u, job, "pause", "", lifecycleFor(t, u, job), 200)
	transition(t, u, job, "resume", "", lifecycleFor(t, u, job), 200)
	u.call(t, "GET", "jobs/"+other+"/lifecycle", "", 403)
	for _, suffix := range []string{"/runs", "/retention", "/inspections/run", "/drills/run"} {
		u.call(t, "POST", "jobs/"+other+suffix, "{}", 403)
	}
	hidden := a.post(t, "jobs/"+other+"/runs", "{}")
	u.call(t, "POST", "runs/"+hidden+"/cancel", "{}", 403)
	_, err := f.c.runOne(t.Context())
	must(t, err)
	run := u.post(t, "jobs/"+job+"/runs", "{}")
	_, err = f.c.runOne(t.Context())
	must(t, err)
	for i := 0; i < 2; i++ {
		_, err = f.c.copyOne(t.Context())
		must(t, err)
	}
	view := u.call(t, "GET", "dashboard?reports=1&drills=1&operations=1&inspections=1&health=1&events=1", "", 200)
	for _, v := range []string{other, "第二任务", hidden, replicas[other]} {
		if strings.Contains(view, v) {
			t.Fatalf("unrelated task data %q", v)
		}
	}
	for _, v := range []string{job, run, replicas[job]} {
		if !strings.Contains(view, v) {
			t.Fatalf("missing task data %q", v)
		}
	}
	u.call(t, "GET", "runs/"+run, "", 200)
	u.call(t, "GET", "runs/"+hidden, "", 403)
	if strings.TrimSpace(u.call(t, "GET", "runs/"+hidden+"/events", "", 200)) != "[]" {
		t.Fatal("other logs")
	}
	u.call(t, "POST", "restores/download", `{"Version":"`+run+`","Path":"报告"}`, 403)
	u.call(t, "POST", "jobs/"+job+"/retention", "{}", 200)
	u.call(t, "POST", "versions/"+hidden+"/verify", "{}", 403)
	u.call(t, "POST", "versions/"+run+"/verify", "{}", 200)
	for _, op := range []string{"drills", "inspections"} {
		u.call(t, "POST", "replicas/"+replicas[other]+"/"+op+"/run", "{}", 403)
		u.call(t, "POST", "replicas/"+replicas[job]+"/"+op+"/run", "{}", 200)
	}
	u.key = token()
	pending := u.post(t, "jobs/"+job+"/runs", "{}")
	u.call(t, "POST", "runs/"+pending+"/cancel", "{}", 200)
}

func TestOperatorJobChain(t *testing.T) {
	f := setup(t)
	a := f.login(t, "boss", "admin", "")
	before := a.job(t)
	job := a.post(t, "jobs", strings.Replace(planBody, "文档备份", "第二任务", 1))
	writeFlow(t, a, job, flowRule{Before: before}, 200)
	a.call(t, "POST", "accounts/create", `{"Name":"limited","Role":"operator","Scope":"job:`+job+`","Current":"test-password","Password":"test-password"}`, 200)
	u := &client{f: f, key: token()}
	u.call(t, "POST", "sessions", `{"Name":"limited","Password":"test-password"}`, 200)
	u.call(t, "POST", "jobs/"+job+"/runs", "{}", 403)
	u.call(t, "PUT", "jobs/"+job, planBody, 403)
	transition(t, u, job, "resume", "", lifecycleFor(t, u, job), 403)
	rows, e := f.c.db.Query("SELECT job FROM queue")
	must(t, e)
	if len(rows) != 0 {
		t.Fatal("started prerequisite", rows)
	}
	view := u.call(t, "GET", "dashboard", "", 200)
	if strings.Contains(view, before) || !strings.Contains(view, "restricted") {
		t.Fatal("unmasked dependency")
	}
	run := a.post(t, "jobs/"+job+"/runs", "{}")
	rows, e = f.c.db.Query("SELECT previous FROM run_flows WHERE run=?", run)
	must(t, e)
	prev := rows[0][0]
	for _, path := range []string{"dashboard?events=1", "runs/" + run, "runs/" + run + "/events"} {
		if !strings.Contains(a.call(t, "GET", path, "", 200), prev) {
			t.Fatal("missing administrator context", path)
		}
		if strings.Contains(u.call(t, "GET", path, "", 200), prev) {
			t.Fatal("exposed prerequisite run", path)
		}
	}
	for _, field := range []string{"runs", "events"} {
		var page map[string]json.RawMessage
		must(t, json.Unmarshal([]byte(u.call(t, "GET", "dashboard?"+field+"=1&q="+prev, "", 200)), &page))
		if string(page[field]) != "[]" {
			t.Fatal("matched hidden prerequisite", field)
		}
	}
}
