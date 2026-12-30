package console

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

func checkAuditCount(t *testing.T, c *Console, actor, action, origin, outcome string, want int) {
	t.Helper()
	q := url.Values{"actor": {actor}, "action": {action}, "target": {origin}, "outcome": {outcome}}
	rows, _, err := c.auditPage(session{Role: "auditor", Scope: "*"}, q, 25)
	must(t, err)
	if len(rows) != want {
		t.Errorf("audit %s %s %s: got %d, want %d", actor, action, outcome, len(rows), want)
	}
}

func TestAuditHistory(t *testing.T) {
	f := setup(t)
	a := f.login(t, "audit", "auditor", "*")
	ops := f.login(t, "ops", "operator", "web")
	db := f.c.db
	for i := 0; i < 30; i++ {
		must(t, db.Exec("INSERT INTO activity(at,actor,action,target,outcome) VALUES(500,?,?,?,'failed')", "ops", "测试", "task-"+fmt.Sprint(i)))
	}
	must(t, db.Exec("INSERT INTO activity(at,actor,action,target) VALUES(500,'someone','测试','other')"))
	must(t, db.Exec("INSERT INTO audit(at,action,version,result) VALUES(datetime(500,'unixepoch'),'auto-lock','version','private diagnostic')"))
	query := "dashboard?audit=1&from=500&until=501"
	var page struct {
		Audit     []record
		NextAudit string
	}
	must(t, json.Unmarshal([]byte(a.call(t, "GET", query, "", 200)), &page))
	if len(page.Audit) != 25 || page.NextAudit == "" || page.Audit[0]["target"] != "other" {
		t.Fatal(page)
	}
	must(t, db.Exec("INSERT INTO activity(at,actor,action,target) VALUES(500,'ops','新记录','added')"))
	must(t, json.Unmarshal([]byte(a.call(t, "GET", query+"&before="+page.NextAudit, "", 200)), &page))
	if len(page.Audit) != 7 || page.NextAudit != "" || page.Audit[0]["target"] != "task-5" || page.Audit[6]["target"] != "version" {
		t.Fatal(page)
	}
	var rows []record
	export := "audit/export?from=500&until=501"
	result := ops.call(t, "POST", export, "{}", 200)
	if strings.Contains(result, "other") || strings.Contains(result, "version") {
		t.Fatal(result)
	}
	must(t, json.Unmarshal([]byte(result), &rows))
	if len(rows) != 31 {
		t.Fatal(len(rows))
	}
	if ops.call(t, "POST", export+"&actor=someone", "{}", 200) != "[]\n" {
		t.Fatal("scope bypass")
	}
	result = a.call(t, "POST", export+"&actor=ops&action=测试&target=task-2&outcome=failed", "{}", 200)
	must(t, json.Unmarshal([]byte(result), &rows))
	if len(rows) != 11 {
		t.Fatal(result)
	}
	result = a.call(t, "POST", export, "{}", 200)
	if strings.Contains(result, "private diagnostic") || !strings.Contains(result, "version") {
		t.Fatal(result)
	}
	for _, bad := range []string{"from=5&until=5", "before=1.4.3", "outcome=x", "target=%00", "actor=%ff"} {
		a.call(t, "GET", "dashboard?audit=1&"+bad, "", 400)
	}
	a.call(t, "POST", export+"&before=500.1.2", "{}", 400)
	must(t, db.Exec("WITH RECURSIVE numbers(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM numbers WHERE i<5001) INSERT INTO activity(at,actor,action,target) SELECT 500,'bulk','batch',i FROM numbers"))
	a.call(t, "POST", export+"&actor=bulk", "{}", 403)
}

func TestAuditMigration(t *testing.T) {
	f := setup(t)
	db := f.c.db
	must(t, db.Exec("DROP TABLE activity"))
	must(t, db.Exec("CREATE TABLE activity(seq INTEGER PRIMARY KEY,at INTEGER,actor TEXT,action TEXT,target TEXT)"))
	must(t, db.Exec("INSERT INTO activity(at,actor,action,target) VALUES(500,'@worker','failed','id'),(500,'boss','提交恢复演练','id')"))
	must(t, auditSchema(db))
	must(t, auditSchema(db))
	rows, e := db.Query("SELECT outcome FROM activity ORDER BY seq")
	must(t, e)
	if rows[0][0] != "failed" || rows[1][0] != "recorded" {
		t.Fatal(rows)
	}
}
