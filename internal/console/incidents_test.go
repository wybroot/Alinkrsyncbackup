package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"strings"
	"testing"
)

func TestIncidentLifecycle(t *testing.T) {
	f := setup(t)
	c := f.c
	a := f.login(t, "boss", "admin", "")
	b := f.login(t, "shift", "admin", "")
	op := f.login(t, "ops", "operator", "web")
	job := a.job(t)
	must(t, c.ConfigureChannels(routeFile(t)))
	must(t, backup.Alarm(c.db, job, "backup", "备份失败"))
	detail := func() incidentView {
		t.Helper()
		var d incidentView
		must(t, json.Unmarshal([]byte(a.call(t, "GET", "incidents/1", "", 200)), &d))
		return d
	}
	note := func(who *client, rev, text string, code int) {
		t.Helper()
		raw, e := json.Marshal(record{"Token": rev, "Reason": text})
		must(t, e)
		who.call(t, "POST", "incidents/1/notes", string(raw), code)
	}
	d := detail()
	if d.Incident["status"] != "pending" || len(d.Events) != 1 || d.Events[0]["body"] != "备份失败" {
		t.Fatal(d)
	}
	op.call(t, "GET", "dashboard?incidents=1", "", 403)
	op.call(t, "GET", "incidents/1", "", 403)
	note(a, d.Incident["revision"], "先认领", 403)
	a.call(t, "POST", "notices/1/ack", "{}", 200)
	b.call(t, "POST", "notices/1/ack", "{}", 403)
	d = detail()
	if d.Incident["status"] != "claimed" || d.Incident["claimed"] == "" || d.Events[0]["actor"] != "boss" {
		t.Fatal(d)
	}
	rev := d.Incident["revision"]
	note(op, rev, "拒绝", 403)
	for _, bad := range []string{"  ", "内容\x00异常", strings.Repeat("字", 1001)} {
		note(a, rev, bad, 403)
	}
	note(b, rev, "  已检查 <NAS>\n请复核  ", 200)
	note(a, rev, "重复", 403)
	d = detail()
	if len(d.Events) != 3 || d.Events[0]["actor"] != "shift" || d.Events[0]["body"] != "已检查 <NAS>\n请复核" || d.Incident["notes"] != "1" {
		t.Fatal(d)
	}
	must(t, backup.Alarm(c.db, job, "backup", ""))
	note(b, d.Incident["revision"], "过期提交", 403)
	d = detail()
	if d.Incident["status"] != "resolved" || d.Incident["elapsed"] == "" || d.Events[0]["action"] != "resolved" {
		t.Fatal(d)
	}
	note(a, d.Incident["revision"], "事后复盘", 200)
	must(t, backup.Alarm(c.db, job, "backup", "再次失败"))
	rows, e := c.db.Query("SELECT event FROM outbox WHERE incident=1 ORDER BY rowid")
	must(t, e)
	if len(rows) != 2 || rows[0][0] != "raised" || rows[1][0] != "resolved" {
		t.Fatal(rows)
	}
	for _, who := range []*client{a, op} {
		if strings.Contains(who.call(t, "GET", "dashboard", "", 200), "已检查") {
			t.Fatal("note leaked into dashboard")
		}
	}
	var next incidentView
	must(t, json.Unmarshal([]byte(a.call(t, "GET", "incidents/2", "", 200)), &next))
	if next.Incident["ack"] != "" || len(next.Events) != 1 {
		t.Fatal(next)
	}
}

func TestIncidentHistoryAndUpgrade(t *testing.T) {
	f := setup(t)
	a := f.login(t, "boss", "admin", "")
	db := f.c.db
	job := a.job(t)
	must(t, db.Transaction(func() error {
		for i := int64(1); i <= 32; i++ {
			if e := db.Exec("INSERT INTO incidents(job,kind,opened) VALUES(?,?,?)", job, "copy-"+stamp(i), stamp(i)); e != nil {
				return e
			}
		}
		return db.Exec("UPDATE incidents SET closed=-1 WHERE id=1")
	}))
	type history struct {
		IncidentHistory []record
		NextIncident    string
	}
	read := func(q string) history {
		t.Helper()
		var h history
		must(t, json.Unmarshal([]byte(a.call(t, "GET", "dashboard?incidents=1"+q, "", 200)), &h))
		return h
	}
	one := read("&job=" + job + "&status=pending")
	if len(one.IncidentHistory) != 25 || one.NextIncident != "8" {
		t.Fatal(one)
	}
	two := read("&before=" + one.NextIncident + "&status=pending")
	if len(two.IncidentHistory) != 6 || two.NextIncident != "" || two.IncidentHistory[0]["id"] != "7" {
		t.Fatal(two)
	}
	h := read("&from=1&until=2&q=copy&status=abandoned")
	if len(h.IncidentHistory) != 1 || h.IncidentHistory[0]["elapsed"] != "" || h.IncidentHistory[0]["abandoned"] == "" {
		t.Fatal(h)
	}
	for _, q := range []string{"status=bad", "until=1&from=10", "before=-1", "job=../", "q=%00"} {
		a.call(t, "GET", "dashboard?incidents=1&"+q, "", 400)
	}
	must(t, db.Exec("UPDATE incidents SET ack='old' WHERE id=2"))
	must(t, db.Exec("DELETE FROM incident_events WHERE incident IN (1,2)"))
	other, e := openDB(f.state)
	must(t, e)
	other.Close()
	if x := read("&status=claimed&q=old").IncidentHistory; len(x) != 1 || x[0]["claimed"] != "" || x[0]["revision"] != "0" {
		t.Fatal(x)
	}
	if x := read("&status=abandoned").IncidentHistory; x[0]["abandoned"] != "" {
		t.Fatal(x)
	}
	must(t, db.Exec(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<51)
 INSERT INTO incident_events(incident,at,actor,action,body) SELECT 2,x,'old','note','test' FROM n`))
	var v incidentView
	must(t, json.Unmarshal([]byte(a.call(t, "GET", "incidents/2", "", 200)), &v))
	if len(v.Events) != 50 || v.Next == "" {
		t.Fatal(len(v.Events))
	}
	var older incidentView
	must(t, json.Unmarshal([]byte(a.call(t, "GET", "incidents/2?before="+v.Next, "", 200)), &older))
	if len(older.Events) != 1 || older.Events[0]["at"] != "1" {
		t.Fatal(older)
	}
}

func TestIncidentNoticePages(t *testing.T) {
	f := setup(t)
	c := f.c
	admin := f.login(t, "boss", "admin", "")
	must(t, c.ConfigureChannels(routeFile(t)))
	job := admin.job(t)
	must(t, backup.Alarm(c.db, job, "backup", "故障"))
	must(t, backup.Alarm(c.db, job, "source", "无关事件"))
	for i := range 25 {
		id := "follow" + stamp(int64(i))
		must(t, c.db.Exec("INSERT INTO outbox(id,incident,route,fingerprint,event,created) VALUES(?,1,'hook','fp',?,unixepoch())", id, "reminder:"+id))
		must(t, c.db.Exec("INSERT INTO notice_followups(id,initial,stage) SELECT ?,id,'reminder' FROM outbox WHERE incident=1 AND event='raised'", id))
	}
	path := "incidents/1/notices"
	f.login(t, "other", "operator", "web").call(t, "GET", path, "", 403)
	admin.call(t, "GET", path+"?before=0", "", 400)
	admin.call(t, "GET", "incidents/bad/notices", "", 400)
	var page struct {
		Notices []record
		Next    string
	}
	read := func(query string) {
		t.Helper()
		raw := admin.call(t, "GET", path+query, "", 200)
		if strings.Contains(raw, "fingerprint") || strings.Contains(raw, "source") || strings.Contains(raw, "example.invalid") {
			t.Fatal("unrelated or private notice")
		}
		must(t, json.Unmarshal([]byte(raw), &page))
	}
	read("")
	if len(page.Notices) != 25 || page.Next == "" || page.Notices[0]["event"] != "reminder" {
		t.Fatal(page)
	}
	must(t, backup.Alarm(c.db, job, "backup", ""))
	read("?before=" + page.Next)
	if len(page.Notices) != 1 || page.Next != "" || page.Notices[0]["event"] != "raised" {
		t.Fatal(page)
	}
	read("")
	if page.Notices[0]["event"] != "resolved" {
		t.Fatal(page)
	}
}
