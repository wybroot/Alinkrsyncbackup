package console

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestStaggerPreviewAndApply(t *testing.T) {
	f := setup(t)
	c := f.c
	a := f.login(t, "admin", "admin", "")
	op := f.login(t, "ops", "operator", "*")
	job := a.job(t)
	other := a.post(t, "jobs", `{"Name":"second","Host":"web","Cron":"30 * * * *","Zone":"UTC"}`)
	// Choose a trigger safely separated from the time the test starts.
	at := time.Now().UTC().Add(6 * time.Hour).Truncate(time.Hour)
	expr := "0 " + at.Format("15") + " * * *"
	must(t, c.db.Exec("UPDATE plans SET cron=?,zone='UTC',due=?", expr, stamp(at.Unix())))
	path := "jobs/" + job + "/stagger/"
	op.call(t, "POST", path+"preview", "{}", 403)
	preview := func() staggerPreview {
		t.Helper()
		var v staggerPreview
		must(t, json.Unmarshal([]byte(a.call(t, "POST", path+"preview", "{}", 200)), &v))
		if v.Token == "" || v.Before.Runs != 7 || v.Before.Conflicts != 7 || v.After.Runs != 7 || v.After.Conflicts != 0 || v.After.TotalConflicts != 0 || v.Shift == 0 {
			t.Fatal(v)
		}
		return v
	}
	apply := func(who *client, v staggerPreview, status int) {
		t.Helper()
		b, _ := json.Marshal(action{Token: v.Token, Cron: "* * * * *"})
		who.call(t, "POST", path+"apply", string(b), status)
	}
	check := func(want string) {
		t.Helper()
		rows, e := c.db.Query("SELECT cron FROM plans WHERE id=?", job)
		must(t, e)
		if rows[0][0] != want {
			t.Fatal(rows, want)
		}
	}
	v := preview()
	check(expr)
	apply(op, v, 403)
	apply(f.login(t, "otheradmin", "admin", ""), v, 403)
	must(t, c.db.Exec("UPDATE plans SET due=due+60 WHERE id=?", other))
	apply(a, v, 403)
	check(expr)
	must(t, c.db.Exec("UPDATE plans SET due=due-60 WHERE id=?", other))
	v = preview()
	must(t, c.db.Exec(`CREATE TRIGGER fail_stagger BEFORE INSERT ON plan_changes BEGIN SELECT RAISE(ABORT,'rollback'); END`))
	apply(a, v, 500)
	check(expr)
	must(t, c.db.Exec("DROP TRIGGER fail_stagger"))
	apply(a, v, 200)
	check(v.After.Cron)
	apply(a, v, 403)
	rows, e := c.db.Query("SELECT action FROM activity WHERE target=? AND action LIKE '%错峰%'", job)
	must(t, e)
	if len(rows) != 1 || !strings.Contains(rows[0][0], expr) {
		t.Fatal(rows)
	}
	must(t, c.db.Exec("INSERT INTO plan_flows(job,predecessor,retries,opens,closes) VALUES(?,?,1,'','')", other, job))
	a.call(t, "POST", path+"preview", "{}", 403)
}

func TestStaggerScheduledCopy(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	c := f.c
	rid := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault","Cron":"0 12 * * *"}`)
	due := time.Now().UTC().Add(8 * time.Hour).Truncate(time.Hour)
	must(t, c.db.Exec("UPDATE replicas SET cron=?,due=?,zone='UTC' WHERE id=?", "0 "+due.Format("15")+" * * *", stamp(due.Unix()), rid))
	g := diagnosticGroup{Name: "weekly", Minutes: -1, Start: due.Unix(), End: due.Unix() + 3600, Window: maintenanceWindow{Copies: true}, Members: []string{diagnosticKind("target", "vault")}}
	groupRequest(t, a, "save", g, 200)
	path := "jobs/" + job + "/stagger/"
	var p staggerPreview
	must(t, json.Unmarshal([]byte(a.call(t, "POST", path+"preview", `{"Target":"vault"}`, 200)), &p))
	if p.Before.Maintenance != 1 || p.Token == "" || p.After.Maintenance != 0 || p.After.Runs != p.Before.Runs {
		t.Fatal(p)
	}
	raw, _ := json.Marshal(action{Token: p.Token, Target: "vault"})
	a.call(t, "POST", path+"apply", string(raw), 200)
	rows, e := c.db.Query("SELECT cron,due FROM replicas WHERE id=?", rid)
	must(t, e)
	if rows[0][0] != p.After.Cron || rows[0][1] != stamp(p.After.Next) {
		t.Fatal(rows)
	}
}

func TestStaggerBounds(t *testing.T) {
	for _, tc := range []struct {
		cron  string
		delta int
		want  string
	}{
		{"*/5 * * * *", 2, "2-59/5 * * * *"}, {"*/7 * * * *", 1, ""}, {"0 0 * * 1", -1, ""},
		{"0,30 * * * *", 1, ""}, {"58 7 * * 1", 5, "3 8 * * 1"}, {"30 * * * *", 1, "31 * * * *"},
	} {
		if got := shiftedCron(tc.cron, tc.delta); got != tc.want {
			t.Fatal(tc, got)
		}
	}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	in := staggerInput{tasks: taskInputs{view: taskCalendar{At: at, Until: at + 7*86400, Concurrency: 2},
		plans: []record{
			{"job": "a", "kind": "backup", "zone": "UTC", "cron": "0 1 * * *", "due": stamp(at + 3600)},
			{"job": "b", "kind": "backup", "zone": "UTC", "cron": "0 1 * * *", "due": stamp(at + 3600)},
		}, durations: []record{{"job": "a", "kind": "backup", "seconds": "901", "samples": "4"}, {"job": "b", "kind": "backup", "seconds": "901", "samples": "4"}}},
		flow: flowRule{Start: "01:00", End: "01:01"}}
	if p := in.recommend(); p.Token != "" || p.Reason == "" {
		t.Fatal(p)
	}
	in.flow.End = "02:00"
	if p := in.recommend(); p.Shift != 20 || p.Samples != 4 {
		t.Fatal(p)
	}
}
