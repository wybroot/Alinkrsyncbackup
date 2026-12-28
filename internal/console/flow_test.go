package console

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func writeFlow(t *testing.T, a *client, job string, f flowRule, status int) {
	t.Helper()
	payload, e := json.Marshal(action{Flow: &f, Token: lifecycleFor(t, a, job).Token})
	must(t, e)
	a.call(t, "PUT", "jobs/"+job+"/flow", string(payload), status)
}

func TestFlowChain(t *testing.T) {
	f := setup(t)
	a := f.login(t, "admin", "admin", "")
	first := a.job(t)
	a.post(t, "hosts", `{"Name":"DB","Host":"db"}`)
	second := a.post(t, "jobs", `{"Name":"DB","Host":"db","Cron":"0 1 * * *","Zone":"UTC"}`)
	last := a.post(t, "jobs", `{"Name":"Last","Host":"web","Cron":"0 1 * * *","Zone":"UTC"}`)
	writeFlow(t, a, second, flowRule{Before: first, Retries: 1}, 200)
	writeFlow(t, a, last, flowRule{Before: second, Retries: 0}, 200)
	writeFlow(t, a, first, flowRule{Before: last}, 403)
	writeFlow(t, a, first, flowRule{Before: first}, 403)
	v := lifecycleFor(t, a, first)
	if v.Config.Flow.Before != "" || v.Config.Flow.Retries != 2 {
		t.Fatal(v)
	}
	transition(t, a, first, "archive", v.Config.Name, v, 403)
	ops := f.login(t, "ops", "operator", "web")
	writeFlow(t, ops, last, flowRule{}, 403)
	ops.call(t, "POST", "jobs/"+last+"/runs", "{}", 403)
	run := a.post(t, "jobs/"+last+"/runs", "{}")
	if a.post(t, "jobs/"+last+"/runs", "{}") != run {
		t.Fatal("duplicate trigger")
	}
	writeFlow(t, a, last, flowRule{}, 403)
	rows, e := f.c.db.Query("SELECT id FROM queue")
	must(t, e)
	if len(rows) != 3 {
		t.Fatal(rows)
	}
	// A service restart must retain all three attempts and their binding.
	f.c.Close()
	f.c, e = Open(t.Context(), f.state, f.path, f.c.store)
	must(t, e)
	for _, job := range []string{first, second, last} {
		next, err := f.c.readyRun(time.Now())
		must(t, err)
		if len(next) == 0 || next[1] != job {
			t.Fatalf("wanted %s, got %v", job, next)
		}
		more, err := f.c.runOne(t.Context())
		must(t, err)
		result, err := f.c.db.Query("SELECT state,phase FROM queue WHERE id=?", next[0])
		must(t, err)
		if !more || result[0][0] != "succeeded" {
			t.Fatal(result)
		}
	}
}

func TestFlowRetryAndWindow(t *testing.T) {
	f := setup(t)
	c := f.c
	a := f.login(t, "admin", "admin", "")
	first := a.job(t)
	last := a.post(t, "jobs", `{"Name":"Last","Host":"web","Cron":"0 1 * * *","Zone":"Asia/Shanghai"}`)
	other := a.post(t, "jobs", `{"Name":"Other","Host":"web","Cron":"0 2 * * *","Zone":"UTC"}`)
	writeFlow(t, a, first, flowRule{Retries: 1}, 200)
	rule := flowRule{Before: first, Start: "22:00", End: "02:00", Retries: 0}
	writeFlow(t, a, last, rule, 200)
	must(t, c.db.Exec("UPDATE plans SET due=unixepoch()-1 WHERE id=?", last))
	must(t, c.schedule(now()))
	parent := a.post(t, "jobs/"+first+"/runs", "{}")
	child := a.post(t, "jobs/"+last+"/runs", "{}")
	must(t, c.finish(parent, "failed", "timeout"))
	must(t, c.retryBackup(parent, first, "transfer"))
	// The original attempt failed but this child still follows its retry.
	otherID := a.post(t, "jobs/"+other+"/runs", "{}")
	r, e := c.readyRun(time.Now())
	must(t, e)
	if len(r) == 0 || r[0] != otherID {
		t.Fatal(r)
	}
	must(t, c.finish(otherID, "succeeded", "done"))
	rows, e := c.db.Query("SELECT previous FROM run_flows WHERE run=?", child)
	must(t, e)
	if len(rows) != 1 || rows[0][0] == parent {
		t.Fatal(rows)
	}
	retry := rows[0][0]
	must(t, c.finish(retry, "succeeded", "ok"))
	for _, x := range []struct {
		h, m  int
		ready bool
	}{{13, 59, false}, {14, 0, true}, {17, 59, true}, {18, 0, false}} {
		r, e = c.readyRun(time.Date(2026, 1, 5, x.h, x.m, 0, 0, time.UTC))
		must(t, e)
		if (len(r) > 0) != x.ready || len(r) > 0 && r[0] != child {
			t.Fatal(x, r)
		}
	}
	must(t, c.finish(child, "failed", "timeout"))
	must(t, c.retryBackup(child, last, "transfer"))
	rows, e = c.db.Query("SELECT id FROM queue WHERE state='queued'")
	must(t, e)
	if len(rows) != 0 {
		t.Fatal(rows)
	}
	a.key = token()
	child = a.post(t, "jobs/"+last+"/runs", "{}")
	parent = a.post(t, "jobs/"+first+"/runs", "{}")
	a.post(t, "runs/"+parent+"/cancel", "{}")
	r, e = c.readyRun(time.Now())
	must(t, e)
	if r != nil {
		t.Fatal(r)
	}
	rows, e = c.db.Query("SELECT state,phase FROM queue WHERE id=?", child)
	must(t, e)
	if rows[0][0] != "failed" || !strings.Contains(rows[0][1], "前置") {
		t.Fatal(rows)
	}
}

func TestFlowValidation(t *testing.T) {
	for _, rule := range []flowRule{{Retries: -1}, {Retries: 3}, {Start: "02:00"}, {End: "11:00"}, {Start: "08:00", End: "08:00"}, {Start: "24:00", End: "12:00"}} {
		if rule.validate() == nil {
			t.Fatal(rule)
		}
	}
	f := flowRule{Start: "01:00", End: "08:00"}
	if f.validate() != nil || !f.allows(time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)) || f.allows(time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)) {
		t.Fatal(f)
	}
}
