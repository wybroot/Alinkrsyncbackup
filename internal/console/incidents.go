package console

import (
	"alinkbackup/internal/catalog"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Capture transitions from all catalog writers. Historical rows retain their
// original timestamps, including unknown claim/abandonment times.
func incidentSchema(db *catalog.DB) error {
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS incident_events(seq INTEGER PRIMARY KEY,incident INTEGER NOT NULL REFERENCES incidents(id),at INTEGER NOT NULL,actor TEXT NOT NULL,action TEXT NOT NULL,body TEXT NOT NULL DEFAULT '')`,
		`CREATE INDEX IF NOT EXISTS incident_timeline ON incident_events(incident,seq)`,
		`CREATE INDEX IF NOT EXISTS incident_history ON incidents(job,id)`,
		`CREATE TRIGGER IF NOT EXISTS incident_started AFTER INSERT ON incidents BEGIN
 INSERT INTO incident_events(incident,at,actor,action,body) VALUES(NEW.id,NEW.opened,'@system','opened',
 coalesce((SELECT message FROM alarms WHERE job=NEW.job AND kind=NEW.kind),
 (SELECT phase FROM copies WHERE NEW.kind='copy-'||id AND id=cast(substr(NEW.kind,6) AS INTEGER)),'')); END`,
		`CREATE TRIGGER IF NOT EXISTS incident_claimed AFTER UPDATE OF ack ON incidents
 WHEN NEW.ack<>'' AND OLD.ack='' BEGIN
 INSERT INTO incident_events(incident,at,actor,action) VALUES(NEW.id,unixepoch(),NEW.ack,'claimed'); END`,
		`CREATE TRIGGER IF NOT EXISTS incident_ended AFTER UPDATE OF closed ON incidents
 WHEN OLD.closed IS NULL AND NEW.closed IS NOT NULL BEGIN
 INSERT INTO incident_events(incident,at,actor,action) VALUES(NEW.id,
 CASE WHEN NEW.closed>0 THEN NEW.closed ELSE unixepoch() END,'@system',
 CASE WHEN NEW.closed>0 THEN 'resolved' ELSE 'abandoned' END); END`,
	} {
		if err := db.Exec(q); err != nil {
			return err
		}
	}
	return nil
}

var errIncidentFilter = errors.New("告警筛选条件、时间范围或分页参数无效")

const incidentColumns = "id job name kind opened closed ack status elapsed claimed abandoned notes revision"
const incidentSelect = `SELECT i.id,i.job,coalesce(p.name,i.job),i.kind,i.opened,i.closed,i.ack,
 CASE WHEN i.closed>0 THEN 'resolved' WHEN i.closed IS NOT NULL THEN 'abandoned' WHEN i.ack='' THEN 'pending' ELSE 'claimed' END,
 CASE WHEN i.closed IS NULL OR i.closed>0 THEN max(0,coalesce(i.closed,unixepoch())-i.opened) END,
 (SELECT at FROM incident_events WHERE incident=i.id AND action='claimed' LIMIT 1),
 (SELECT at FROM incident_events WHERE incident=i.id AND action='abandoned' LIMIT 1),
 (SELECT count(*) FROM incident_events WHERE incident=i.id AND action='note'),
 coalesce((SELECT max(seq) FROM incident_events WHERE incident=i.id),0)
 FROM incidents i LEFT JOIN plans p ON p.id=i.job WHERE 1=1`

func incidentNumber(raw string) (int64, error) {
	n, e := strconv.ParseInt(raw, 10, 64)
	if e != nil || n <= 0 || stamp(n) != raw {
		return 0, errIncidentFilter
	}
	return n, nil
}

func (c *Console) incidentHistory(s session, q url.Values, result map[string]any) error {
	if s.Role != "admin" {
		return problem("仅管理员可查看告警处置记录")
	}
	sql := incidentSelect
	args := []string{}
	switch q.Get("status") {
	case "":
	case "pending":
		sql += " AND i.closed IS NULL AND i.ack=''"
	case "claimed":
		sql += " AND i.closed IS NULL AND i.ack<>''"
	case "resolved":
		sql += " AND i.closed>0"
	case "abandoned":
		sql += " AND i.closed<0"
	default:
		return errIncidentFilter
	}
	if job := q.Get("job"); job != "" {
		if job != "@system" && !key.MatchString(job) {
			return errIncidentFilter
		}
		sql += " AND i.job=?"
		args = append(args, job)
	}
	if v := strings.TrimSpace(q.Get("q")); v != "" {
		if !utf8.ValidString(v) || len(v) > 256 || strings.ContainsRune(v, 0) {
			return errIncidentFilter
		}
		sql += " AND (cast(i.id AS TEXT)=? OR instr(lower(i.kind),lower(?))>0 OR instr(lower(i.ack),lower(?))>0 OR instr(lower(coalesce(p.name,i.job)),lower(?))>0)"
		args = append(args, v, v, v, v)
	}
	var from int64
	for _, field := range []string{"from", "until", "before"} {
		raw := q.Get(field)
		if raw == "" {
			continue
		}
		n, e := strconv.ParseInt(raw, 10, 64)
		if e != nil || n < 0 || field != "before" && n > 253402300799 {
			return errIncidentFilter
		}
		switch field {
		case "from":
			from = n
			sql += " AND i.opened>=?"
		case "until":
			if n <= from {
				return errIncidentFilter
			}
			sql += " AND i.opened<?"
		case "before":
			if n == 0 {
				return errIncidentFilter
			}
			sql += " AND i.id<?"
		}
		args = append(args, stamp(n))
	}
	rows, e := c.records(incidentColumns, sql+" ORDER BY i.id DESC LIMIT 26", args...)
	if e != nil {
		return e
	}
	if len(rows) > 25 {
		rows = rows[:25]
		result["nextIncident"] = rows[24]["id"]
	}
	result["incidentHistory"] = rows
	return nil
}

type incidentView struct {
	Readback record `json:",omitempty"`
	Incident record
	Events   []record
	Next     string
}

func (c *Console) incidentDetail(s session, id, before string) (incidentView, error) {
	var v incidentView
	if s.Role != "admin" {
		return v, problem("仅管理员可查看告警处置记录")
	}
	if _, err := incidentNumber(id); err != nil {
		return v, err
	}
	rows, e := c.records(incidentColumns, incidentSelect+" AND i.id=?", id)
	if e != nil {
		return v, e
	}
	if len(rows) != 1 {
		return v, problem("告警不存在，请刷新")
	}
	v.Incident = rows[0]
	if strings.HasPrefix(v.Incident["kind"], "readback-") {
		v.Readback, e = c.incidentCopy(s, id)
		if e != nil {
			return v, e
		}
	}
	sql := "SELECT seq,at,actor,action,body FROM incident_events WHERE incident=?"
	args := []string{id}
	if before != "" {
		if _, err := incidentNumber(before); err != nil {
			return v, err
		}
		sql += " AND seq<?"
		args = append(args, before)
	}
	v.Events, e = c.records("seq at actor action body", sql+" ORDER BY seq DESC LIMIT 51", args...)
	if e != nil {
		return v, e
	}
	if len(v.Events) > 50 {
		v.Events = v.Events[:50]
		v.Next = v.Events[49]["seq"]
	}
	return v, nil
}

// The HTTP writer transaction guards the revision check, note and audit.
// Never put operator-supplied text in the shared activity feed or outbox.
func (c *Console) incidentNote(s session, id string, in action) error {
	if s.Role != "admin" {
		return problem("仅管理员可记录告警处置")
	}
	if _, err := incidentNumber(id); err != nil {
		return err
	}
	body := strings.TrimSpace(in.Reason)
	if body == "" || utf8.RuneCountInString(body) > 1000 || strings.IndexFunc(body, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' }) >= 0 {
		return problem("请填写 1 至 1000 字的处置备注，不能包含非法控制字符")
	}
	rows, e := c.db.Query(`SELECT ack,closed,coalesce((SELECT max(seq) FROM incident_events WHERE incident=i.id),0) FROM incidents i WHERE id=?`, id)
	if e != nil {
		return e
	}
	if len(rows) != 1 || rows[0][2] != in.Token {
		return problem("处置记录已变化，请重新打开告警核对")
	}
	if rows[0][0] == "" && rows[0][1] == "" {
		return problem("请先认领告警")
	}
	if e = c.db.Exec("INSERT INTO incident_events(incident,at,actor,action,body) VALUES(?,unixepoch(),?,'note',?)", id, s.Name, body); e != nil {
		return e
	}
	return audit(c.db, s.Name, "追加告警处置备注", id)
}
