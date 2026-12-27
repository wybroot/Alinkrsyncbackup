package console

import (
	"alinkbackup/internal/catalog"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

var errAuditFilter = errors.New("审计查询条件、日期或翻页位置无效")

func auditSchema(db *catalog.DB) error {
	cols, err := db.Query("PRAGMA table_info(activity)")
	if err != nil {
		return err
	}
	found := false
	for _, row := range cols {
		if row[1] == "outcome" {
			found = true
		}
	}
	if !found {
		if err = db.Exec("ALTER TABLE activity ADD COLUMN outcome TEXT NOT NULL DEFAULT 'recorded'"); err != nil {
			return err
		}
		// Old submissions do not imply success. Only classify explicit results.
		if err = db.Exec(`UPDATE activity SET outcome=CASE WHEN action='登录' THEN 'succeeded'
   WHEN action IN ('登录失败','账号操作验证失败') THEN 'failed'
   WHEN actor='@worker' AND action IN ('failed','succeeded','canceled') THEN action ELSE 'recorded' END`); err != nil {
			return err
		}
	}
	if err = db.Exec("CREATE INDEX IF NOT EXISTS activity_time ON activity(at DESC,seq DESC)"); err != nil {
		return err
	}
	if err = db.Exec("CREATE INDEX IF NOT EXISTS audit_epoch_seq ON audit(unixepoch(at) DESC,seq DESC)"); err != nil {
		return err
	}
	return db.Exec("CREATE INDEX IF NOT EXISTS activity_actor_time ON activity(actor,at DESC,seq DESC)")
}

func auditResult(db *catalog.DB, actor, action, target, state string) error {
	switch state {
	case "failed", "succeeded", "partial", "canceled":
	case "reverted":
		state = "succeeded"
	case "stopped":
		state = "canceled"
	case "interrupted":
		state = "failed"
	default:
		state = "recorded"
	}
	return db.Exec("INSERT INTO activity(at,actor,action,target,outcome) VALUES(unixepoch(),?,?,?,?)", actor, action, target, state)
}

// Scope is enforced for every page, including exports. Never expose arbitrary
// diagnostic text in audit.result from the storage engine.
func (c *Console) auditPage(s session, q url.Values, limit int) ([]record, string, error) {
	return auditPageThrough(c.db, s, q, limit, nil)
}

// Capture independent sequence ceilings because timestamps can be equal or backdated.
type auditCeilings struct{ activity, worker string }

func auditPageThrough(db *catalog.DB, s session, q url.Values, limit int, through *auditCeilings) ([]record, string, error) {
	const userEvents = `SELECT at,actor,action,target,outcome,1 AS source,seq FROM activity`
	const workerEvents = `SELECT unixepoch(at) AS at,'@worker' AS actor,CASE action WHEN 'expire' THEN '已按保留策略清理' WHEN 'backup' THEN '主池备份'
 WHEN 'restore' THEN '主池恢复' WHEN 'verify' THEN '主池校验' WHEN 'auto-lock' THEN '版本自动锁定'
 WHEN 'save-control' THEN '保存控制备份' WHEN 'rebuild' THEN '重建目录' END AS action,version AS target,
 CASE WHEN result IN ('deleted','verified','ready','succeeded') THEN 'succeeded'
 WHEN result IN ('failed','suspect') THEN 'failed' WHEN result='partial' THEN 'partial'
 WHEN result='canceled' THEN 'canceled' ELSE 'recorded' END AS outcome,0 AS source,seq FROM audit
 WHERE action IN ('expire','backup','restore','verify','auto-lock','save-control','rebuild')
`
	sql := " WHERE 1=1"
	var args []string
	if s.Role != "admin" && s.Role != "auditor" {
		sql += " AND actor=?"
		args = append(args, s.Name)
	}
	for _, field := range []string{"actor", "target", "action"} {
		text := strings.TrimSpace(q.Get(field))
		if len(text) > 256 || !utf8.ValidString(text) || strings.ContainsAny(text, "\x00\r\n") {
			return nil, "", errAuditFilter
		}
		if text != "" {
			if field == "actor" {
				sql += " AND actor=?"
			} else {
				sql += " AND instr(lower(" + field + "),lower(?))>0"
			}
			args = append(args, text)
		}
	}
	switch state := q.Get("outcome"); state {
	case "":
	case "recorded", "failed", "succeeded", "partial", "canceled":
		sql += " AND outcome=?"
		args = append(args, state)
	default:
		return nil, "", errAuditFilter
	}
	var from int64
	for _, field := range []string{"from", "until"} {
		if raw := q.Get(field); raw != "" {
			n, e := strconv.ParseInt(raw, 10, 64)
			if e != nil || n < 0 || n > 253402300799 || field == "until" && n <= from {
				return nil, "", errAuditFilter
			}
			if field == "from" {
				from = n
				sql += " AND at>=CAST(? AS INTEGER)"
			} else {
				sql += " AND at<CAST(? AS INTEGER)"
			}
			args = append(args, raw)
		}
	}
	if raw := q.Get("before"); raw != "" {
		parts := strings.Split(raw, ".")
		if len(parts) != 3 || parts[1] != "0" && parts[1] != "1" {
			return nil, "", errAuditFilter
		}
		for _, v := range parts {
			if _, e := strconv.ParseUint(v, 10, 63); e != nil {
				return nil, "", errAuditFilter
			}
		}
		sql += " AND (at,source,seq)<(CAST(? AS INTEGER),CAST(? AS INTEGER),CAST(? AS INTEGER))"
		args = append(args, parts...)
	}
	// An event outside its own source's first page cannot enter the
	// combined first page. Apply every filter before either local limit.
	maxRows := strconv.Itoa(limit + 1)
	var values []string
	branch := func(events string, worker bool) string {
		where := sql
		values = append(values, args...)
		if through != nil {
			where += " AND seq<=CAST(? AS INTEGER)"
			end := through.activity
			if worker {
				end = through.worker
			}
			values = append(values, end)
		}
		return "SELECT * FROM (SELECT * FROM (" + events + ")" + where + " ORDER BY at DESC,seq DESC LIMIT " + maxRows + ")"
	}
	combined := branch(userEvents, false)
	if (s.Role == "admin" || s.Role == "auditor") && (strings.TrimSpace(q.Get("actor")) == "" || strings.TrimSpace(q.Get("actor")) == "@worker") {
		combined += " UNION ALL " + branch(workerEvents, true)
	}
	sql = "SELECT * FROM (" + combined + ") ORDER BY at DESC,source DESC,seq DESC LIMIT " + maxRows
	rows, err := recordsFrom(db, "at actor action target outcome source seq", sql, values...)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		next = last["at"] + "." + last["source"] + "." + last["seq"]
	}
	for _, item := range rows {
		delete(item, "seq")
		delete(item, "source")
	}
	return rows, next, nil
}

// readAudit releases the control lock while scanning. Callers hold c.mu on
// entry and again on return. Never keep a transaction open over HTTP writes.
func (c *Console) readAudit(r *http.Request, s session, q url.Values, limit int, end *auditCeilings) ([]record, string, error) {
	path := c.catalogPath
	c.mu.Unlock()
	defer c.mu.Lock()
	select {
	case c.auditReaders <- struct{}{}:
		defer func() { <-c.auditReaders }()
	case <-r.Context().Done():
		return nil, "", r.Context().Err()
	}
	if !c.stillAuthorized(r, s) {
		return nil, "", errReadRevoked
	}
	var rows []record
	var next string
	err := catalog.ReadOnly(r.Context(), path, func(db *catalog.DB) error {
		var e error
		rows, next, e = auditPageThrough(db, s, q, limit, end)
		return e
	})
	if err != nil {
		return nil, "", err
	}
	return rows, next, nil
}

func (c *Console) authorizedAudit(r *http.Request, s session, q url.Values, limit int, end *auditCeilings) ([]record, string, error) {
	rows, next, err := c.readAudit(r, s, q, limit, end)
	if active, ok := c.current(r); !ok || active != s {
		return nil, "", errReadRevoked
	}
	return rows, next, err
}

func (c *Console) exportAudit(r *http.Request, s session, q url.Values) (any, error) {
	if q.Get("before") != "" {
		return nil, errAuditFilter
	}
	rows, next, err := c.authorizedAudit(r, s, q, 5000, nil)
	if err != nil {
		return nil, err
	}
	if next != "" {
		return nil, problem("超过 5000 条，请缩小审计筛选范围再导出")
	}
	if err = audit(c.db, s.Name, "导出操作审计", strconv.Itoa(len(rows))+" 条"); err != nil {
		return nil, err
	}
	return rows, nil
}
