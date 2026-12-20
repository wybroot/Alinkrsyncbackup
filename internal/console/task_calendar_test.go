package console

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestTaskCalendarAPI(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	c := f.c
	f.login(t, "op", "operator", "*").call(t, "GET", "task-calendar", "", 403)
	a.call(t, "GET", "task-calendar?days=0", "", 400)
	rid := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault","Recheck":true}`)
	origin := a.post(t, "jobs/"+job+"/runs", "{}")
	_, e := c.runOne(t.Context())
	must(t, e)
	_, e = c.copyOne(t.Context())
	must(t, e)
	a.call(t, "PUT", "jobs/"+job, planBody, 200)
	due := now() + 3600
	must(t, c.db.Exec("UPDATE queue SET started=100,ended=225 WHERE id=?", origin))
	must(t, c.db.Exec("UPDATE protection SET checked=? WHERE id=?", stamp(due-30*86400), origin))
	must(t, c.db.Exec("UPDATE copies SET checked=? WHERE replica=?", stamp(due-30*86400), rid))
	must(t, c.db.Exec("INSERT INTO drill_plans VALUES(?,1,2,32,?)", job, stamp(due)))
	must(t, c.db.Exec("INSERT INTO replica_drill_plans VALUES(?,1,2,32,?)", rid, stamp(due)))
	raw := a.call(t, "GET", "task-calendar?days=1", "", 200)
	var v taskCalendar
	must(t, json.Unmarshal([]byte(raw), &v))
	if strings.Contains(raw, target.Root) || strings.Contains(raw, f.src) || v.Days != 1 || len(v.OnPublish) != 1 || v.OnPublish[0].Target != "vault" {
		t.Fatal(v.Days, v.OnPublish)
	}
	seen := map[string]int{}
	for i, s := range v.Entries {
		if i > 0 && s.Start < v.Entries[i-1].Start || s.Start >= v.Until || s.Start < v.At {
			t.Fatal(s)
		}
		seen[s.Kind+s.Target]++
		if s.Kind == "backup" && (s.Samples != 1 || s.Seconds != 125) {
			t.Fatal(s)
		}
		if s.Kind == "inspect" && (s.Origin != origin || s.Start != due) {
			t.Fatal(s)
		}
	}
	if seen["backup"] < 280 || seen["inspect"] != 1 || seen["inspectvault"] != 1 || seen["drill"] != 1 || seen["drillvault"] != 1 {
		t.Fatal(seen)
	}
}

func TestTaskCalendarResources(t *testing.T) {
	for _, tc := range []struct {
		one, two taskSlot
		limit    int
		conflict bool
	}{
		{taskSlot{Kind: "backup"}, taskSlot{Kind: "drill"}, 2, true},
		{taskSlot{Kind: "backup"}, taskSlot{Kind: "copy", Target: "t"}, 2, false},
		{taskSlot{Kind: "backup"}, taskSlot{Kind: "copy", Target: "t"}, 1, true},
		{taskSlot{Kind: "inspect"}, taskSlot{Kind: "copy", Target: "t"}, 1, false},
		{taskSlot{Kind: "inspect"}, taskSlot{Kind: "backup"}, 2, true},
		{taskSlot{Kind: "inspect", Target: "t"}, taskSlot{Kind: "drill", Target: "other"}, 2, true},
		{taskSlot{Kind: "backup", Maintenance: "m"}, taskSlot{Kind: "drill"}, 1, false},
	} {
		tc.one.Start, tc.one.Seconds, tc.two.Start, tc.two.Seconds = 100, 45, 144, 60
		v := taskCalendar{Entries: []taskSlot{tc.one, tc.two}, Concurrency: tc.limit}
		v.markConflicts()
		for _, s := range v.Entries {
			if (s.Conflict != "") != tc.conflict {
				t.Fatal(tc, s)
			}
		}
		v.Entries = []taskSlot{tc.one, tc.two}
		v.Entries[1].Start = 145
		v.markConflicts()
		if v.Entries[1].Conflict != "" {
			t.Fatal("touching intervals")
		}
	}
}

func TestTaskCalendarProjection(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	in := taskInputs{view: taskCalendar{At: at, Until: at + 30*86400, Concurrency: 2},
		plans: []record{
			{"kind": "backup", "name": "A", "host": "src", "cron": "* * * * *", "zone": "UTC", "due": stamp(at)},
			{"kind": "copy", "name": "B", "target": "remote", "cron": "*/5 * * * *", "zone": "UTC", "due": stamp(at)},
		}, groups: []diagnosticGroup{{Name: "m", Start: at, End: at + 300, Window: maintenanceWindow{Copies: true}, Members: []string{diagnosticKind("target", "remote")}}}}
	v := in.project()
	if len(v.Entries) != taskCalendarLimit || !v.Truncated || v.Entries[1].Task != "B" || v.Entries[1].Maintenance != "m" || v.Entries[7].Maintenance != "" || v.Entries[0].Seconds != 60 {
		t.Fatal("projection cap, ordering or maintenance")
	}
}
