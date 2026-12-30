package console

import (
	"alinkbackup/internal/catalog"
	"context"
	"errors"
	"strconv"
	"time"
)

// The same triggers run for CLI and Web catalog writers. Only routing IDs
// and configuration digests are stored, never network credentials.
func noticeSchema(db *catalog.DB) error {
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS notice_routes(id TEXT PRIMARY KEY, fingerprint TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS incidents(id INTEGER PRIMARY KEY,job TEXT NOT NULL,kind TEXT NOT NULL,opened INTEGER NOT NULL,closed INTEGER,ack TEXT DEFAULT '')`,
		`CREATE UNIQUE INDEX IF NOT EXISTS one_incident ON incidents(job,kind) WHERE closed IS NULL`,
		// Recovery notices also need closed incidents. The implicit rowid
		// orders successive alerts within the same job and kind.
		`CREATE INDEX IF NOT EXISTS incident_by_kind ON incidents(job,kind)`,
		`CREATE TABLE IF NOT EXISTS outbox(id TEXT PRIMARY KEY,incident INTEGER,route TEXT NOT NULL,fingerprint TEXT NOT NULL,event TEXT NOT NULL,created INTEGER NOT NULL,state TEXT DEFAULT 'queued',due INTEGER DEFAULT 0,attempts INTEGER DEFAULT 0,detail TEXT DEFAULT '',UNIQUE(incident,route,fingerprint,event))`,
		`CREATE INDEX IF NOT EXISTS outbox_incident ON outbox(incident)`,
		`CREATE TABLE IF NOT EXISTS notice_attempts(notice TEXT NOT NULL REFERENCES outbox(id) ON DELETE CASCADE,attempt INTEGER NOT NULL,started INTEGER NOT NULL,ended INTEGER,state TEXT NOT NULL,detail TEXT DEFAULT '',due INTEGER DEFAULT 0,PRIMARY KEY(notice,attempt))`,
		`CREATE TABLE IF NOT EXISTS maintenance_notices(id TEXT PRIMARY KEY REFERENCES outbox(id) ON DELETE CASCADE,group_id TEXT NOT NULL,revision TEXT NOT NULL,starts INTEGER NOT NULL,ends INTEGER NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS maintenance_notice_pending ON outbox(state) WHERE event='maintenance'`,
		`CREATE INDEX IF NOT EXISTS maintenance_notice_start ON maintenance_notices(group_id,starts)`,
		`CREATE INDEX IF NOT EXISTS pending_notice ON outbox(state,due)`,
		`CREATE TABLE IF NOT EXISTS job_routes(job TEXT NOT NULL REFERENCES plans(id),route TEXT NOT NULL,PRIMARY KEY(job,route))`,
		// Missing rows inherit the global channels. An empty route is the site-only sentinel.
		`CREATE VIEW IF NOT EXISTS incident_routes AS
 SELECT i.id AS incident,r.id AS route,r.fingerprint FROM incidents i CROSS JOIN notice_routes r
 WHERE NOT EXISTS(SELECT 1 FROM job_routes j WHERE j.job=i.job)
 OR EXISTS(SELECT 1 FROM job_routes j WHERE j.job=i.job AND j.route=r.id)`,
		`DROP TRIGGER IF EXISTS incident_open`,
		`CREATE TRIGGER incident_open AFTER INSERT ON incidents BEGIN
 INSERT INTO outbox(id,incident,route,fingerprint,event,created)
 SELECT lower(hex(randomblob(16))),NEW.id,route,fingerprint,'raised',NEW.opened FROM incident_routes WHERE incident=NEW.id;
 END`,
		`DROP TRIGGER IF EXISTS incident_close`,
		`CREATE TRIGGER incident_close AFTER UPDATE OF closed ON incidents WHEN OLD.closed IS NULL AND NEW.closed>0 BEGIN
 INSERT INTO outbox(id,incident,route,fingerprint,event,created)
 SELECT lower(hex(randomblob(16))),NEW.id,r.id,r.fingerprint,'resolved',NEW.closed FROM notice_routes r
 JOIN outbox o ON o.route=r.id AND o.fingerprint=r.fingerprint AND o.incident=NEW.id AND o.event='raised'
 WHERE o.state NOT IN ('paused','retired');
 END`,
		`CREATE TRIGGER IF NOT EXISTS retire_paused_alert AFTER UPDATE OF closed ON incidents WHEN NEW.closed IS NOT NULL BEGIN
 UPDATE outbox SET state='retired',detail='告警已结束' WHERE incident=NEW.id AND state='paused';
 END`,
		`CREATE TRIGGER IF NOT EXISTS notice_raise AFTER INSERT ON alarms BEGIN
 INSERT INTO incidents(job,kind,opened) VALUES(NEW.job,NEW.kind,NEW.at); END`,
		`CREATE TRIGGER IF NOT EXISTS notice_clear AFTER DELETE ON alarms BEGIN
 UPDATE incidents SET closed=unixepoch() WHERE job=OLD.job AND kind=OLD.kind AND closed IS NULL; END`,
		`CREATE TRIGGER IF NOT EXISTS notice_bad AFTER UPDATE OF status ON snapshots WHEN NEW.status='suspect' BEGIN
 INSERT OR IGNORE INTO incidents(job,kind,opened) SELECT job,'integrity',unixepoch() FROM runs WHERE id=NEW.id; END`,
		`CREATE TRIGGER IF NOT EXISTS notice_good AFTER UPDATE OF status ON snapshots WHEN NEW.status='ready' AND OLD.status='suspect' BEGIN
 UPDATE incidents SET closed=unixepoch() WHERE job=(SELECT job FROM runs WHERE id=NEW.id) AND kind='integrity' AND closed IS NULL
 AND NOT EXISTS(SELECT 1 FROM snapshots s JOIN runs r USING(id) WHERE r.job=incidents.job AND s.status='suspect'); END`,
		// A failed file is evidence even if the run is later canceled. Store
		// the warning with the first failed checkpoint, independently of copy state.
		`CREATE VIEW IF NOT EXISTS readback_warnings AS
 SELECT c.id AS copy,c.replica,i.id AS incident,i.opened FROM copies c JOIN replicas r ON r.id=c.replica
 JOIN incidents i ON i.job=r.job AND i.kind='readback-'||c.id AND i.closed IS NULL`,
		`DROP TRIGGER IF EXISTS readback_raise`,
		`CREATE TRIGGER readback_raise AFTER UPDATE OF failed ON archive_checks
 WHEN NEW.failed>0 AND OLD.failed=0 BEGIN
 INSERT OR IGNORE INTO incidents(job,kind,opened)
 SELECT r.job,'readback-'||c.id,unixepoch() FROM copies c JOIN replicas r ON r.id=c.replica WHERE c.id=NEW.copy;
 INSERT INTO incident_events(incident,at,actor,action)
 SELECT w.incident,unixepoch(),'@system','batch-read' FROM readback_warnings w WHERE w.copy=NEW.copy
 AND NOT EXISTS(SELECT 1 FROM incident_events WHERE incident=w.incident AND action='batch-read');
 END`,
		`CREATE TRIGGER IF NOT EXISTS readback_clear AFTER UPDATE OF state ON copies
 WHEN (OLD.state='running' AND OLD.checked>0 AND NEW.state='succeeded') OR NEW.state='abandoned' BEGIN
 UPDATE incidents SET closed=CASE WHEN NEW.state='abandoned' THEN -1 ELSE unixepoch() END
 WHERE job=(SELECT job FROM replicas WHERE id=NEW.replica) AND kind='readback-'||NEW.id AND closed IS NULL;
 END`,
		`CREATE TRIGGER IF NOT EXISTS notice_copy AFTER UPDATE OF state ON copies WHEN NEW.state='failed' BEGIN
 INSERT OR IGNORE INTO incidents(job,kind,opened) SELECT job,'copy-'||NEW.id,unixepoch() FROM replicas WHERE id=NEW.replica; END`,
		`CREATE TRIGGER IF NOT EXISTS notice_copy_end AFTER UPDATE OF state ON copies WHEN NEW.state IN ('succeeded','abandoned') BEGIN
 UPDATE incidents SET closed=CASE WHEN NEW.state='abandoned' THEN -1 ELSE unixepoch() END WHERE kind='copy-'||NEW.id AND closed IS NULL; END`,
		`INSERT OR IGNORE INTO incidents(job,kind,opened) SELECT job,kind,at FROM alarms`,
		`INSERT OR IGNORE INTO incidents(job,kind,opened) SELECT DISTINCT job,'integrity',unixepoch() FROM snapshots JOIN runs USING(id) WHERE status='suspect'`,
		`INSERT OR IGNORE INTO incidents(job,kind,opened) SELECT r.job,'copy-'||c.id,unixepoch() FROM copies c JOIN replicas r ON c.replica=r.id WHERE c.state='failed'`,
	} {
		if err := db.Exec(q); err != nil {
			return err
		}
	}
	return nil
}

func CheckChannels(path string) error { _, err := loadChannels(path); return err }

func (c *Console) ConfigureChannels(path string) error {
	routes, err := loadChannels(path)
	if err != nil {
		return err
	}
	err = c.db.Transaction(func() error {
		if err := c.db.Exec("DELETE FROM notice_routes"); err != nil {
			return err
		}
		for id, r := range routes {
			if err := c.db.Exec("INSERT INTO notice_routes VALUES(?,?)", id, r.fingerprint); err != nil {
				return err
			}
		}
		for _, q := range []string{
			`UPDATE notice_attempts SET state='interrupted',detail='服务重启，渠道接收结果未知' WHERE state='sending'`,
			// Only pending alerts can resume. Preserve the original ID, due time
			// and attempt count. Retired rows include disaster recovery history.
			`UPDATE outbox SET state='paused',detail='等待原渠道恢复'
 WHERE event='raised' AND state IN ('queued','sending')
 AND EXISTS(SELECT 1 FROM incidents i WHERE i.id=outbox.incident AND i.closed IS NULL)
 AND NOT EXISTS(SELECT 1 FROM notice_routes r WHERE r.id=outbox.route AND r.fingerprint=outbox.fingerprint)`,
			`UPDATE outbox SET state='retired',detail='渠道已移除或变更' WHERE state IN ('queued','sending','failed') AND NOT EXISTS(SELECT 1 FROM notice_routes r WHERE r.id=outbox.route AND r.fingerprint=outbox.fingerprint)`,
			`UPDATE outbox SET state='queued',detail='原渠道已恢复'
 WHERE state='paused' AND event='raised' AND EXISTS(
 SELECT 1 FROM incident_routes r JOIN incidents i ON i.id=r.incident
 WHERE r.incident=outbox.incident AND r.route=outbox.route AND r.fingerprint=outbox.fingerprint AND i.closed IS NULL)`,
			`UPDATE outbox SET state='queued',due=0,detail='重启后重试' WHERE state='sending'`,
			`INSERT OR IGNORE INTO outbox(id,incident,route,fingerprint,event,created)
   SELECT lower(hex(randomblob(16))),i.id,r.route,r.fingerprint,'raised',i.opened FROM incidents i JOIN incident_routes r ON r.incident=i.id WHERE i.closed IS NULL`,
		} {
			if err := c.db.Exec(q); err != nil {
				return err
			}
		}
		// Older releases could have queued a manual retry after a newer
		// incident had already been delivered.
		return c.retireOldResolutions("")
	})
	if err == nil {
		c.channels = routes
	}
	return err
}

// From the first attempt on a newer alert the receiver may have seen it,
// even if the acknowledgement was lost. An older recovery would contradict
// that alert. Match both the channel and its destination across restarts.
func (c *Console) retireOldResolutions(alert string) error {
	q := `UPDATE outbox AS prior SET state='retired',detail='同一任务已有更新的同类告警'
 WHERE prior.event='resolved' AND prior.state IN ('queued','failed')
 AND EXISTS (
 SELECT 1 FROM incidents old
 JOIN incidents recent ON recent.job=old.job AND recent.kind=old.kind AND recent.id>old.id
 JOIN outbox newer ON newer.incident=recent.id AND newer.route=prior.route AND newer.fingerprint=prior.fingerprint
 WHERE old.id=prior.incident
 AND newer.event='raised' AND newer.attempts>0`
	if alert != "" {
		return c.db.Exec(q+" AND newer.id=?)", alert)
	}
	return c.db.Exec(q + ")")
}

func (c *Console) noticeAction(s session, id, op string) error {
	if s.Role != "admin" {
		return problem("仅管理员可操作通知")
	}
	var err error
	switch op {
	case "test":
		r, ok := c.channels[id]
		if !ok {
			return problem("渠道不存在")
		}
		err = c.db.Exec("INSERT INTO outbox(id,route,fingerprint,event,created) VALUES(?,?,?,'test',unixepoch())", token(), id, r.fingerprint)
	case "ack":
		err = c.db.Exec("UPDATE incidents SET ack=? WHERE id=? AND closed IS NULL AND ack=''", s.Name, id)
	case "retry":
		if err = c.retireMaintenance(now()); err != nil {
			return err
		}
		err = c.db.Exec(`UPDATE outbox SET state='queued',due=0,detail='人工补发' WHERE id=? AND state='failed'
  AND EXISTS(SELECT 1 FROM notice_routes r WHERE r.id=outbox.route AND r.fingerprint=outbox.fingerprint)
  AND (event!='raised' OR EXISTS(SELECT 1 FROM incidents i WHERE i.id=outbox.incident AND i.closed IS NULL))`, id)
	default:
		return problem("操作无效")
	}
	if err != nil {
		return err
	}
	changed, err := c.db.Query("SELECT changes()")
	if err != nil {
		return err
	}
	if changed[0][0] != "1" {
		return problem("通知状态已变更，请刷新")
	}
	return audit(c.db, s.Name, "通知 "+op, id)
}

type pendingNotice struct {
	notification
	route    string
	attempts int
}

func (c *Console) claimNotice(at int64) (p pendingNotice, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	err = c.db.Transaction(func() error {
		policy, e := c.reminders(at)
		if e != nil {
			return e
		}
		if policy.Token != "initial" {
			if e = c.retireFollowups(at, policy.Policy); e != nil {
				return e
			}
		}
		quiet := "0"
		if policy.Quiet {
			quiet = "1"
		}
		if e = c.retireMaintenance(at); e != nil {
			return e
		}
		muted, e := c.mutedDiagnostics(at)
		if e != nil {
			return e
		}
		rows, err := c.db.Query(`SELECT o.id,coalesce(f.stage,o.event),coalesce(i.job,'@system'),coalesce(i.kind,'test'),o.created,o.route,o.attempts
  FROM outbox o LEFT JOIN notice_followups f ON f.id=o.id LEFT JOIN incidents i ON i.id=o.incident JOIN notice_routes r ON r.id=o.route AND r.fingerprint=o.fingerprint
  WHERE o.state='queued' AND o.due<=? AND (?='0' OR f.id IS NULL)
  AND NOT (coalesce(i.job,'')='@system' AND instr(?,char(10)||i.kind||char(10))>0)
  AND NOT EXISTS(
   SELECT 1 FROM outbox prior JOIN incidents old ON old.id=prior.incident
   WHERE prior.route=o.route AND old.job=i.job AND old.kind=i.kind AND prior.rowid<o.rowid AND prior.state IN ('queued','sending'))
  ORDER BY o.rowid LIMIT 1`, stamp(at), quiet, muted)
		if err != nil || len(rows) == 0 {
			return err
		}
		a := rows[0]
		p.ID, p.Event, p.Job, p.Kind, p.route = a[0], a[1], a[2], a[3], a[5]
		p.At, _ = strconv.ParseInt(a[4], 10, 64)
		p.attempts, _ = strconv.Atoi(a[6])
		if p.Event == "maintenance" {
			n, e := c.db.Query("SELECT group_id,starts,ends FROM maintenance_notices WHERE id=?", p.ID)
			if e != nil {
				return e
			}
			p.Kind = "maintenance-window"
			p.Group = n[0][0]
			p.Start, _ = strconv.ParseInt(n[0][1], 10, 64)
			p.End, _ = strconv.ParseInt(n[0][2], 10, 64)
		}
		if p.Event == "reminder" || p.Event == "escalated" {
			if err = c.db.Exec("UPDATE notice_followups SET attempted=? WHERE id=?", stamp(at), p.ID); err != nil {
				return err
			}
		}
		if err := c.db.Exec("UPDATE outbox SET state='sending',attempts=attempts+1 WHERE id=?", p.ID); err != nil {
			return err
		}
		if p.Event == "raised" && p.attempts == 0 {
			if err := c.retireOldResolutions(p.ID); err != nil {
				return err
			}
		}
		return c.db.Exec(`INSERT INTO notice_attempts(notice,attempt,started,state) SELECT id,attempts,?,'sending' FROM outbox WHERE id=?`, stamp(at), p.ID)
	})
	return p, err
}

func (c *Console) sendOne(ctx context.Context, at int64, send func(context.Context, channel, notification) receipt) (bool, error) {
	p, err := c.claimNotice(at)
	if err != nil || p.ID == "" {
		return false, err
	}
	r, ok := c.channels[p.route]
	if !ok {
		return false, errors.New("通知渠道与队列不匹配")
	}
	started := time.Now()
	request, cancel := context.WithTimeout(ctx, 12*time.Second)
	result := send(request, r, p.notification)
	cancel()
	ended := at + int64(time.Since(started)/time.Second)
	state, due := "failed", int64(0)
	if result.ok {
		state = "succeeded"
	} else if result.retry && p.attempts < 2 {
		state = "queued"
		due = at + []int64{60, 300}[p.attempts]
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return true, c.db.Transaction(func() error {
		attemptState := "failed"
		if result.ok {
			attemptState = "succeeded"
		}
		if err := c.db.Exec(`UPDATE notice_attempts SET ended=?,state=?,detail=?,due=? WHERE notice=? AND attempt=? AND state='sending'`, stamp(ended), attemptState, result.detail, stamp(due), p.ID, strconv.Itoa(p.attempts+1)); err != nil {
			return err
		}
		if err := c.db.Exec("UPDATE outbox SET state=?,due=?,detail=? WHERE id=?", state, stamp(due), result.detail, p.ID); err != nil {
			return err
		}
		if !result.ok && (p.Event == "reminder" || p.Event == "escalated") {
			v, e := c.reminders(at)
			if e != nil {
				return e
			}
			if e = c.retireFollowups(at, v.Policy); e != nil {
				return e
			}
		}
		return audit(c.db, "@notify", state+" · "+result.detail, p.ID)
	})
}

func (c *Console) notificationWorker(ctx context.Context) error {
	if len(c.channels) == 0 {
		<-ctx.Done()
		return nil
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		more, err := c.sendOne(ctx, now(), deliver)
		if err != nil {
			return err
		}
		if !more {
			select {
			case <-ticker.C:
			case <-ctx.Done():
				return nil
			}
		}
	}
	return nil
}

// Use the same predicate for the risk count and the filtered inbox.
const failedNoticeSQL = "o.state='failed' AND (o.event<>'raised' OR i.closed IS NULL)"

const noticeColumns = "id route event job kind created state attempts due detail closed"
const noticeSelect = "SELECT " + noticeFields
const noticeFields = `o.id,o.route,coalesce(f.stage,o.event),coalesce(p.name,i.job,'@system'),coalesce(i.kind,CASE WHEN o.event='maintenance' THEN 'maintenance-window' ELSE 'test' END),o.created,o.state,o.attempts,o.due,o.detail,i.closed
		FROM outbox o LEFT JOIN notice_followups f ON f.id=o.id LEFT JOIN incidents i ON i.id=o.incident LEFT JOIN plans p ON p.id=i.job`

func (c *Console) noticeDetail(s session, id string) (any, error) {
	if s.Role != "admin" {
		return nil, problem("仅管理员可查看通知投递记录")
	}
	rows, err := c.records(noticeColumns, noticeSelect+" WHERE o.id=?", id)
	if err != nil {
		return nil, err
	}
	if len(rows) != 1 {
		return nil, problem("通知记录不存在，请刷新")
	}
	attempts, err := c.records("attempt started ended state detail due", `SELECT attempt,started,ended,state,detail,due FROM notice_attempts WHERE notice=? ORDER BY attempt DESC LIMIT 50`, id)
	if err != nil {
		return nil, err
	}
	return map[string]any{"notice": rows[0], "attempts": attempts}, nil
}

func (c *Console) incidentNotices(s session, id, before string) (any, error) {
	if s.Role != "admin" {
		return nil, problem("仅管理员可查看通知投递记录")
	}
	if _, err := incidentNumber(id); err != nil {
		return nil, err
	}
	return c.noticePage("o.incident=?", before, id)
}

func (c *Console) noticePage(filter, before string, args ...string) (map[string]any, error) {
	query := "SELECT o.rowid," + noticeFields + " WHERE " + filter
	if before != "" {
		if _, err := incidentNumber(before); err != nil {
			return nil, err
		}
		query += " AND o.rowid<?"
		args = append(args, before)
	}
	rows, err := c.records("cursor "+noticeColumns, query+" ORDER BY o.rowid DESC LIMIT 26", args...)
	if err != nil {
		return nil, err
	}
	next := ""
	if len(rows) > 25 {
		rows = rows[:25]
		next = rows[24]["cursor"]
	}
	return map[string]any{"notices": rows, "next": next}, nil
}
