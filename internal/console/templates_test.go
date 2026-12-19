package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"strings"
	"testing"
)

func templateRequest(t *testing.T, a *client, op string, in templateInput, status int) string {
	t.Helper()
	body, err := json.Marshal(in)
	must(t, err)
	return a.call(t, "POST", "templates/"+op, string(body), status)
}
func batchFor(t *testing.T, a *client, in templateInput) batchPreview {
	t.Helper()
	var v batchPreview
	must(t, json.Unmarshal([]byte(templateRequest(t, a, "preview", in, 200)), &v))
	if v.Ticket == "" || len(v.Rows) != len(in.Items) {
		t.Fatal(v)
	}
	return v
}

func TestBatchTemplateTransaction(t *testing.T) {
	f, a, _, target := replicaSetup(t)
	a.post(t, "hosts", `{"Host":"db","Name":"第二台"}`)
	ops := f.login(t, "ops", "operator", "web")
	ops.call(t, "GET", "dashboard?templates=1", "", 403)
	in := templateInput{Name: "日备", Rules: &policyTemplate{Cron: "0 2 * * *", Zone: "Asia/Shanghai", Enabled: true, Policy: backup.Policy{Recent: 8, Enabled: true}, Target: "vault", Pool: target.ID, CopyCron: "0 4 * * *", Recheck: true, Routes: []string{}}}
	templateRequest(t, ops, "save", in, 403)
	var ref record
	must(t, json.Unmarshal([]byte(templateRequest(t, a, "save", in, 200)), &ref))
	input := templateInput{Mode: "create", ID: ref["id"], Revision: ref["revision"], Items: []batchItem{{"web", "日备一"}, {"db", "日备二"}}}
	dup := input
	dup.Items = []batchItem{{"web", "A"}, {"web", "B"}}
	templateRequest(t, a, "preview", dup, 409)
	v := batchFor(t, a, input)
	if v.Rows[0].Next == "" || v.Rules.Policy.Recent != 8 || v.Rules.Routes == nil {
		t.Fatal(v)
	}
	apply := templateInput{Ticket: v.Ticket}
	second := f.login(t, "second", "admin", "")
	templateRequest(t, second, "apply", apply, 409)
	f.c.probeTimes["vault"] -= 901
	templateRequest(t, a, "apply", apply, 409)
	a.post(t, "targets/vault/probe", "{}")
	apply.Ticket = batchFor(t, a, input).Ticket
	count := func(n int) {
		rows, e := f.c.db.Query("SELECT name FROM plans")
		must(t, e)
		if len(rows) != n {
			t.Fatal(rows)
		}
	}
	count(1)
	must(t, f.c.db.Exec("CREATE TRIGGER reject_second BEFORE INSERT ON plans WHEN NEW.host='db' BEGIN SELECT RAISE(ABORT,'injected second row failure'); END"))
	templateRequest(t, a, "apply", apply, 500)
	count(1)
	for _, table := range []string{"retention", "job_routes", "replicas"} {
		rows, e := f.c.db.Query("SELECT * FROM " + table)
		must(t, e)
		if len(rows) > 0 {
			t.Fatal(table, rows)
		}
	}
	must(t, f.c.db.Exec("DROP TRIGGER reject_second"))
	var result struct{ IDs []string }
	must(t, json.Unmarshal([]byte(templateRequest(t, a, "apply", apply, 200)), &result))
	count(3)
	if len(result.IDs) != 2 {
		t.Fatal(result)
	}
	templateRequest(t, a, "apply", apply, 409)
	var selected []batchItem
	for _, id := range result.IDs {
		selected = append(selected, batchItem{ID: id})
		cfg, e := f.c.planConfig(id)
		must(t, e)
		if !cfg.Enabled || cfg.Routes == nil || !cfg.Policy.Enabled || cfg.Policy.Recent != 8 {
			t.Fatal(cfg)
		}
		rows, e := f.c.db.Query("SELECT cron,recheck FROM replicas WHERE job=?", id)
		must(t, e)
		if len(rows) != 1 || rows[0][0] != in.Rules.CopyCron || rows[0][1] != "1" {
			t.Fatal(rows)
		}
	}
	pause := templateInput{Mode: "pause", Items: selected}
	apply.Ticket = batchFor(t, a, pause).Ticket
	a.call(t, "PUT", "jobs/"+result.IDs[1]+"/notifications", `{"Setup":{}}`, 200)
	templateRequest(t, a, "apply", apply, 409)
	if !lifecycleFor(t, a, result.IDs[0]).Config.Enabled {
		t.Fatal("partially paused")
	}
	apply.Ticket = batchFor(t, a, pause).Ticket
	templateRequest(t, a, "apply", apply, 200)
	pause.Mode = "resume"
	apply.Ticket = batchFor(t, a, pause).Ticket
	templateRequest(t, a, "apply", apply, 200)
	for _, id := range result.IDs {
		if !lifecycleFor(t, a, id).Config.Enabled {
			t.Fatal(id)
		}
	}
}

func TestTemplateRevisionsAndExpiry(t *testing.T) {
	f := setup(t)
	a := f.login(t, "a", "admin", "")
	a.post(t, "hosts", `{"Host":"web","Name":"web"}`)
	in := templateInput{Name: "模板", Rules: &policyTemplate{Cron: "0 3 * * *", Zone: "UTC"}}
	var ref record
	must(t, json.Unmarshal([]byte(templateRequest(t, a, "save", in, 200)), &ref))
	in.ID, in.Revision = ref["id"], ref["revision"]
	batch := templateInput{Mode: "create", ID: in.ID, Revision: in.Revision, Items: []batchItem{{"web", "new"}}}
	apply := templateInput{Ticket: batchFor(t, a, batch).Ticket}
	in.Rules.Cron = "0 5 * * *"
	must(t, json.Unmarshal([]byte(templateRequest(t, a, "save", in, 200)), &ref))
	templateRequest(t, a, "apply", apply, 409)
	templateRequest(t, a, "save", in, 409)
	batch.Revision = ref["revision"]
	apply.Ticket = batchFor(t, a, batch).Ticket
	for k, v := range f.c.batches {
		v.Expires = now() - 1
		f.c.batches[k] = v
	}
	templateRequest(t, a, "apply", apply, 409)
	f.c.Close()
	var err error
	f.c, err = Open(t.Context(), f.state, f.path, f.c.store)
	must(t, err)
	f.handler = f.c.Handler()
	a = f.login(t, "a", "admin", "")
	if !strings.Contains(a.call(t, "GET", "dashboard?templates=1", "", 200), "模板") {
		t.Fatal("missing template")
	}
	in.Revision = ref["revision"]
	templateRequest(t, a, "delete", in, 200)
	templateRequest(t, a, "preview", batch, 409)
}
