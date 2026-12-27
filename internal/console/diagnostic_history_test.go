package console

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestDiagnosticHistoryAndRecovery(t *testing.T) {
	f, a, _, target := replicaSetup(t)
	c := f.c
	op := f.login(t, "wide", "operator", "*")
	must(t, c.db.Exec("INSERT INTO notice_routes VALUES('route','digest')"))
	must(t, c.schedule(now()))
	scan := func(mode string) diagnosticReport {
		t.Helper()
		a.call(t, "POST", "diagnostics/"+mode, "{}", 200)
		c.runDiagnostics(t.Context(), <-c.diagnostics.requests == "connections")
		raw := a.call(t, "GET", "dashboard?diagnostics=1", "", 200)
		var d struct{ Diagnostics diagnosticReport }
		must(t, json.Unmarshal([]byte(raw), &d))
		if d.Diagnostics.Progress.Error != "" || len(d.Diagnostics.History) == 0 {
			t.Fatal(raw)
		}
		return d.Diagnostics
	}
	counts := func(open, raised, cleared string) {
		t.Helper()
		rows, e := c.db.Query(`SELECT (SELECT count(*) FROM alarms WHERE kind LIKE 'diagnostic-%'),
    count(*) FILTER(WHERE event='raised'),count(*) FILTER(WHERE event='resolved')
    FROM outbox JOIN incidents i ON incident=i.id WHERE i.kind LIKE 'diagnostic-%'`)
		must(t, e)
		if strings.Join(rows[0], ",") != open+","+raised+","+cleared {
			t.Fatal(rows)
		}
	}
	first := scan("connections").History[0]
	if first["actor"] != "boss" || first["changed"] != "0" || first["total"] != "9" {
		t.Fatal(first)
	}
	must(t, os.Rename(f.src, f.src+".off"))
	must(t, os.Rename(target.Root, target.Root+".off"))
	bad := scan("connections").History[0]
	if bad["failed"] != "2" || bad["changed"] != "2" {
		t.Fatal(bad)
	}
	counts("2", "2", "0")
	path := "diagnostics/" + bad["id"]
	details := a.call(t, "GET", path, "", 200)
	if !strings.Contains(details, "源目录不可用") || strings.Count(details, `"previous":"ok"`) < 2 || strings.Contains(details, f.src) || strings.Contains(details, target.Root) {
		t.Fatal(details)
	}
	op.call(t, "GET", path, "", 403)
	if raw := op.call(t, "GET", "dashboard?diagnostics=1", "", 200); strings.Contains(raw, "diagnostic-") || strings.Contains(raw, `"History"`) {
		t.Fatal(raw)
	}
	if scan("connections").History[0]["changed"] != "0" {
		t.Fatal("duplicate change")
	}
	counts("2", "2", "0")
	local := scan("local").History[0]
	if local["total"] != "7" || local["failed"] != "0" {
		t.Fatal(local)
	}
	counts("2", "2", "0")
	must(t, os.Rename(f.src+".off", f.src))
	if scan("connections").History[0]["recovered"] != "1" {
		t.Fatal("source did not recover")
	}
	counts("1", "2", "1")
	must(t, os.Rename(target.Root+".off", target.Root))
	if scan("connections").History[0]["recovered"] != "1" {
		t.Fatal("pool did not recover")
	}
	counts("0", "2", "2")
	// A new console process can still query the failed run by ID.
	reopened, e := Open(t.Context(), f.state, f.path, c.store)
	must(t, e)
	defer reopened.Close()
	rows, e := reopened.diagnosticDetail(session{Role: "admin"}, bad["id"])
	must(t, e)
	if len(rows) != 9 || rows[0]["state"] != "failed" || rows[1]["state"] != "failed" {
		t.Fatal(rows)
	}
}

func TestDiagnosticHistoryPaginationAndRollback(t *testing.T) {
	f := setup(t)
	c := f.c
	a := f.login(t, "owner", "admin", "")
	a.call(t, "GET", "dashboard?diagnostics=1&before=-1", "", 400)
	a.call(t, "GET", "diagnostics/01", "", 400)
	a.call(t, "GET", "diagnostics/1", "", 403)
	p := diagnosticProgress{Mode: "auto", Actor: "@system", Started: now(), Ended: now()}
	r := record{"group": "system", "name": "rsync", "checked": stamp(now()), "state": "failed", "message": "依赖不可用"}
	if c.saveDiagnostics(p, []record{r, r}) == nil {
		t.Fatal("duplicated subject accepted")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c.runDiagnostics(ctx, false)
	rows, e := c.db.Query("SELECT (SELECT count(*) FROM diagnostic_runs),(SELECT count(*) FROM incidents)")
	must(t, e)
	if strings.Join(rows[0], ",") != "0,0" {
		t.Fatal(rows)
	}
	for i := 0; i < 12; i++ {
		if i == 1 {
			r["state"] = "unknown"
		}
		must(t, c.saveDiagnostics(p, []record{r, {"group": "capacity", "name": "主池", "state": "failed", "checked": "0", "message": "容量异常"}}))
	}
	rows, e = c.db.Query("SELECT kind FROM alarms")
	must(t, e)
	if len(rows) != 1 || rows[0][0] != diagnosticKind("system", "rsync") {
		t.Fatal(rows)
	}
	var v diagnosticReport
	must(t, c.diagnosticHistory(&v, ""))
	if v.Next != "3" || len(v.History) != 10 || v.History[0]["id"] != "12" {
		t.Fatal(v)
	}
	var next struct{ Diagnostics diagnosticReport }
	must(t, json.Unmarshal([]byte(a.call(t, "GET", "dashboard?diagnostics=1&before="+v.Next, "", 200)), &next))
	if next.Diagnostics.Next != "" || len(next.Diagnostics.History) != 2 || next.Diagnostics.History[0]["id"] != "2" {
		t.Fatal(next)
	}
}
