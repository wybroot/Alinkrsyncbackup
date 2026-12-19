package console

import (
	"alinkbackup/internal/backup"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestReminderLifecycle(t *testing.T) {
	f := setup(t)
	c := f.c
	a := f.login(t, "boss", "admin", "")
	job := a.job(t)
	cfg := routeFile(t)
	must(t, c.ConfigureChannels(cfg))
	must(t, backup.Alarm(c.db, job, "backup", "首次失败"))
	base := now() + 120
	must(t, c.db.Exec("UPDATE incidents SET opened=?", stamp(base)))
	send := func(at int64, want string, rc receipt) string {
		t.Helper()
		var got notification
		more, e := c.sendOne(t.Context(), at, func(_ context.Context, _ channel, n notification) receipt { got = n; return rc })
		must(t, e)
		if more != (want != "") || got.Event != want {
			t.Fatalf("at %d want %q got %+v", at-base, want, got)
		}
		return got.ID
	}
	ok := receipt{true, false, "HTTP 200"}
	send(base, "raised", ok)
	must(t, c.schedule(base+9999))
	send(base+9999, "", ok)
	body := `{"Token":"initial","Reminders":{"UnclaimedMinutes":5,"EscalateMinutes":30,"RepeatMinutes":10,"Zone":"UTC"}}`
	op := f.login(t, "ops", "operator", "web")
	op.call(t, "PUT", "reminders", body, 403)
	if strings.Contains(op.call(t, "GET", "dashboard", "", 200), `"reminders"`) {
		t.Fatal("policy leaked")
	}
	a.call(t, "PUT", "reminders", strings.Replace(body, ":30,", ":5,", 1), 403)
	a.call(t, "PUT", "reminders", body, 200)
	a.call(t, "PUT", "reminders", body, 403)
	must(t, c.schedule(base+299))
	send(base+299, "", ok)
	for range 2 {
		must(t, c.schedule(base+300))
	}
	id := send(base+300, "reminder", temporary)
	must(t, c.ConfigureChannels(cfg))
	must(t, c.schedule(base+359))
	send(base+359, "", ok)
	if next := send(base+360, "reminder", ok); next != id {
		t.Fatal("retry identity changed")
	}
	must(t, c.schedule(base+959))
	send(base+959, "", ok)
	must(t, c.schedule(base+960))
	must(t, c.schedule(base+961))
	a.call(t, "POST", "notices/1/ack", "{}", 200)
	send(base+961, "", ok)
	must(t, c.schedule(base+1799))
	send(base+1799, "", ok)
	must(t, c.schedule(base+1800))
	send(base+1800, "escalated", ok)
	must(t, c.schedule(base+7200))
	send(base+7200, "escalated", temporary)
	must(t, backup.Alarm(c.db, job, "backup", ""))
	send(base+7201, "resolved", ok)
	must(t, c.schedule(base+7800))
	send(base+7800, "", ok)
	rows, e := c.db.Query("SELECT count(*) FROM outbox WHERE state='retired'")
	must(t, e)
	if rows[0][0] != "2" {
		t.Fatal(rows)
	}
	var dash struct {
		Outbox    []record
		Reminders reminderView
	}
	must(t, json.Unmarshal([]byte(a.call(t, "GET", "dashboard", "", 200)), &dash))
	if len(dash.Outbox) != 6 || dash.Reminders.Policy.EscalateMinutes != 30 {
		t.Fatal(dash)
	}
	for _, r := range dash.Outbox {
		if strings.Contains(r["event"], ":") {
			t.Fatal(r)
		}
	}
}

func TestReminderQuietRoutesAndRestart(t *testing.T) {
	f := setup(t)
	a := f.login(t, "boss", "admin", "")
	job := a.job(t)
	c := f.c
	must(t, c.ConfigureChannels(routeFile(t)))
	policy := reminderPolicy{UnclaimedMinutes: 5, EscalateMinutes: 60, QuietStart: "22:00", QuietEnd: "07:00", Zone: "Asia/Shanghai"}
	base := time.Date(2030, 5, 3, 14, 0, 0, 0, time.UTC).Unix()
	for _, v := range []struct {
		offset int64
		want   bool
	}{{-1, false}, {0, true}, {9*3600 - 1, true}, {9 * 3600, false}} {
		quiet, e := policy.quiet(base + v.offset)
		must(t, e)
		if quiet != v.want {
			t.Fatal(v)
		}
	}
	for _, v := range []reminderPolicy{{Zone: "Invalid/Zone"}, {Zone: "UTC", QuietStart: "12:00"}, {Zone: "UTC", RepeatMinutes: 1}, {Zone: "UTC", UnclaimedMinutes: -1}, {Zone: "UTC", EscalateMinutes: 43201}} {
		if _, e := v.quiet(base); e == nil {
			t.Fatal(v)
		}
	}
	raw, e := json.Marshal(action{Reminders: &policy, Token: "initial"})
	must(t, e)
	a.call(t, "PUT", "reminders", string(raw), 200)
	must(t, backup.Alarm(c.db, job, "backup", "故障"))
	must(t, c.db.Exec("UPDATE incidents SET opened=?", stamp(base-600)))
	_, e = c.sendOne(t.Context(), base-500, func(context.Context, channel, notification) receipt { return receipt{true, false, "ok"} })
	must(t, e)
	must(t, c.schedule(base-1))
	check := func(at int64, event string) {
		t.Helper()
		n, e := c.claimNotice(at)
		must(t, e)
		if n.Event != event {
			t.Fatal(n)
		}
	}
	check(base, "")
	must(t, c.schedule(base+3600))
	check(base+3600, "")
	must(t, c.schedule(base+9*3600))
	check(base+9*3600, "escalated")
	must(t, c.db.Exec("UPDATE outbox SET state='succeeded' WHERE state='sending'"))
	must(t, c.schedule(base+10*3600))
	check(base+10*3600, "")
	must(t, backup.Alarm(c.db, job, "backup", ""))
	check(base+86400, "resolved")
	must(t, c.db.Exec("UPDATE outbox SET state='succeeded' WHERE state='sending'"))
	must(t, backup.Alarm(c.db, job, "source", "故障"))
	check(base+86400, "raised")
	must(t, c.db.Exec("UPDATE outbox SET state='succeeded' WHERE state='sending'"))
	must(t, c.schedule(base+10*3600+86400))
	must(t, c.db.Exec("INSERT INTO job_routes VALUES(?,'')", job))
	check(base+10*3600+86400, "")
	must(t, c.schedule(base+11*3600+86400))
	check(base+11*3600+86400, "")
	other, e := openDB(f.state)
	must(t, e)
	other.Close()
	v, e := c.reminders(base)
	must(t, e)
	if v.Policy != policy || !v.Quiet {
		t.Fatal(v)
	}
}
