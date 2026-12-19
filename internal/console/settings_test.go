package console

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRuntimeSettings(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	c := f.c
	initial := c.settings
	if initial.ID != 1 || initial.Values != (runtimeSettings{Concurrency: 2, BackupHours: 6, CopyHours: 12}) {
		t.Fatal(initial)
	}
	user := f.login(t, "staff", "operator", "web")
	user.call(t, "GET", "dashboard?settings=1", "", 403)
	user.call(t, "POST", "settings/apply", "{}", 403)
	anon := &client{f: f}
	anon.call(t, "POST", "settings/preview", "{}", 401)
	bad := *a
	bad.csrf = ""
	bad.call(t, "POST", "settings/preview", "{}", 403)
	a.call(t, "POST", "settings/preview", `{"Base":1,"Values":{"Concurrency":1}}`, 400)
	a.call(t, "POST", "settings/preview", `{"Base":1,"Origin":999}`, 400)
	req := func(op string, in settingsRequest, status int) string {
		t.Helper()
		raw, err := json.Marshal(in)
		must(t, err)
		return a.call(t, "POST", "settings/"+op, string(raw), status)
	}
	v := runtimeSettings{Concurrency: 1, BackupHours: 4, CopyHours: 5, EventDays: 7, RsyncKiB: 1024, CopyKiB: 2048}
	in := settingsRequest{Base: 1, Values: &v}
	for _, invalid := range []runtimeSettings{{Concurrency: 3, BackupHours: 1, CopyHours: 1}, {Concurrency: 1, BackupHours: 1, CopyHours: 1, EventDays: -1}, {Concurrency: 1, BackupHours: 1, CopyHours: 1, CopyKiB: 1048577}, {Concurrency: 1, BackupHours: 169, CopyHours: 1}} {
		req("preview", settingsRequest{Base: 1, Values: &invalid}, 400)
	}
	old := stamp(now() - 9*86400)
	must(t, c.db.Exec("INSERT INTO queue(id,job,actor,created,ended,state) VALUES('past',?,'owner',?,?,'failed')", job, old, old))
	must(t, c.db.Exec("INSERT INTO events(run,at,message) VALUES('past',?,'old')", old))
	run := a.post(t, "jobs/"+job+"/runs", "{}")
	if out := req("preview", in, 200); !strings.Contains(out, `"eligible":"1"`) || c.settings != initial {
		t.Fatal(out)
	}
	req("apply", in, 403)
	in.Current = "test-password"
	req("apply", in, 200)
	req("apply", in, 409)
	if c.settings.Values != v || c.settings.ID != 2 {
		t.Fatal(c.settings)
	}
	checkEvents := func(n string) {
		t.Helper()
		rows, err := c.db.Query("SELECT count(*) FROM events WHERE run='past'")
		must(t, err)
		if rows[0][0] != n {
			t.Fatal(rows)
		}
	}
	must(t, c.trimEvents(c.settings.At+3599))
	checkEvents("1")
	must(t, c.trimEvents(c.settings.At+3601))
	checkEvents("0")
	rows, err := c.db.Query("SELECT count(*) FROM events WHERE run=?", run)
	must(t, err)
	if rows[0][0] == "0" {
		t.Fatal("active events removed")
	}
	c.transfers.active[copyLane] = true
	ran, err := c.runOne(t.Context())
	must(t, err)
	if ran {
		t.Fatal("started primary during copy")
	}
	c.releaseTransfer(copyLane)
	ran, err = c.runOne(t.Context())
	must(t, err)
	if !ran {
		t.Fatal("queued primary not released")
	}
	c.transfers.active[primaryLane] = true
	ran, err = c.copyOne(t.Context())
	must(t, err)
	if ran {
		t.Fatal("copy raced primary")
	}
	c.releaseTransfer(primaryLane)
	ran, err = c.copyOne(t.Context())
	must(t, err)
	if !ran {
		t.Fatal("copy not released")
	}
	rows, err = c.db.Query("SELECT state FROM copies WHERE origin=?", run)
	must(t, err)
	if len(rows) != 1 || rows[0][0] != "succeeded" {
		t.Fatal(rows)
	}
	store := c.store
	c.Close()
	reopened, err := Open(t.Context(), f.state, f.path, store)
	must(t, err)
	f.c = reopened
	f.handler = reopened.Handler()
	if reopened.settings.Values != v {
		t.Fatal("settings lost")
	}
	a.call(t, "POST", "sessions", `{"Name":"boss","Password":"test-password"}`, 200)
	undo := settingsRequest{Base: 2, Origin: 1, Current: "test-password"}
	req("preview", undo, 200)
	req("apply", undo, 200)
	if reopened.settings.ID != 3 || reopened.settings.Values != initial.Values {
		t.Fatal(reopened.settings)
	}
	raw := a.call(t, "GET", "dashboard?settings=1", "", 200)
	if !strings.Contains(raw, "回退运行配置") || strings.Contains(raw, "test-password") {
		t.Fatal("audit mismatch")
	}
}
func TestTransferGate(t *testing.T) {
	g := transferGate{}
	if !g.claim(primaryLane, 2) || !g.claim(copyLane, 2) || g.claim(copyLane, 2) {
		t.Fatal(g)
	}
	g = transferGate{}
	if !g.claim(primaryLane, 1) || g.claim(copyLane, 1) {
		t.Fatal(g)
	}
	g.active[primaryLane] = false
	if g.claim(primaryLane, 1) {
		t.Fatal("bypassed waiting copy")
	}
}
