package console

import (
	"alinkbackup/internal/catalog"
	"encoding/json"
	"fmt"
	"time"
)

type reminderPolicy struct {
	UnclaimedMinutes, EscalateMinutes, RepeatMinutes int
	QuietStart, QuietEnd, Zone                       string
}
type reminderView struct {
	Policy reminderPolicy
	Token  string
	Quiet  bool
}

func reminderSchema(db *catalog.DB) error {
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS reminder_policy(id INTEGER PRIMARY KEY, revision TEXT NOT NULL, body TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS notice_followups(id TEXT PRIMARY KEY REFERENCES outbox(id),initial TEXT NOT NULL REFERENCES outbox(id),stage TEXT NOT NULL,attempted INTEGER NOT NULL DEFAULT 0)`,
		`CREATE INDEX IF NOT EXISTS followup_history ON notice_followups(initial,stage,attempted)`,
		`CREATE TRIGGER IF NOT EXISTS stop_followups AFTER UPDATE OF ack,closed ON incidents BEGIN
 UPDATE outbox SET state='retired',detail='告警已认领或结束'
 WHERE incident=NEW.id AND state IN ('queued','failed') AND
 (event GLOB 'reminder:*' OR (NEW.closed IS NOT NULL AND event GLOB 'escalated:*')); END`,
	} {
		if err := db.Exec(q); err != nil {
			return err
		}
	}
	return nil
}

func (p reminderPolicy) quiet(at int64) (bool, error) {
	for _, m := range []int{p.UnclaimedMinutes, p.EscalateMinutes, p.RepeatMinutes} {
		if m < 0 || m > 43200 {
			return false, problem("时限和重复间隔应为 0 至 43200 分钟")
		}
	}
	if p.UnclaimedMinutes > 0 && p.EscalateMinutes > 0 && p.EscalateMinutes <= p.UnclaimedMinutes {
		return false, problem("升级时限应大于无人认领提醒时限")
	}
	if p.RepeatMinutes > 0 && p.UnclaimedMinutes == 0 && p.EscalateMinutes == 0 {
		return false, problem("请先开启提醒或升级")
	}
	if p.Zone == "" || p.Zone == "Local" || len(p.Zone) > 64 {
		return false, problem("请填写 IANA 时区")
	}
	zone, err := time.LoadLocation(p.Zone)
	if err != nil {
		return false, problem("提醒时区无效")
	}
	if p.QuietStart == "" && p.QuietEnd == "" {
		return false, nil
	}
	window := flowRule{Start: p.QuietStart, End: p.QuietEnd}
	if err = window.validate(); err != nil {
		return false, err
	}
	return window.allows(time.Unix(at, 0).In(zone)), nil
}

func (c *Console) reminders(at int64) (reminderView, error) {
	v := reminderView{Policy: reminderPolicy{Zone: "Asia/Shanghai"}, Token: "initial"}
	rows, err := c.db.Query("SELECT revision,body FROM reminder_policy WHERE id=1")
	if err != nil || len(rows) == 0 {
		return v, err
	}
	v.Token = rows[0][0]
	if err = json.Unmarshal([]byte(rows[0][1]), &v.Policy); err != nil {
		return v, err
	}
	v.Quiet, err = v.Policy.quiet(at)
	return v, err
}

func (c *Console) setReminders(s session, in action) error {
	if s.Role != "admin" || in.Reminders == nil {
		return problem("仅管理员可设置提醒策略")
	}
	p := *in.Reminders
	at := now()
	if _, err := p.quiet(at); err != nil {
		return err
	}
	v, err := c.reminders(at)
	if err != nil {
		return err
	}
	if in.Token != v.Token {
		return problem("提醒策略已变化，请刷新后核对")
	}
	body, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if err = c.db.Exec("INSERT OR REPLACE INTO reminder_policy VALUES(1,?,?)", token(), string(body)); err != nil {
		return err
	}
	if err = c.scheduleReminders(at); err != nil {
		return err
	}
	return audit(c.db, s.Name, fmt.Sprintf("修改告警提醒 未认领 %d 升级 %d 重复 %d 分钟 静默 %s–%s %s", p.UnclaimedMinutes, p.EscalateMinutes, p.RepeatMinutes, p.QuietStart, p.QuietEnd, p.Zone), "@system")
}

// Check again at dispatch, including after a restart or a change of routes.
// A reminder waiting for retry must never delay a recovery notification.
func (c *Console) retireFollowups(at int64, p reminderPolicy) error {
	return c.db.Exec(`UPDATE outbox SET state='retired',detail='提醒已失效'
 WHERE state IN ('queued','failed') AND instr(event,':')>0
 AND NOT EXISTS(SELECT 1 FROM incidents i JOIN incident_routes r ON r.incident=i.id
 WHERE i.id=outbox.incident AND i.closed IS NULL AND r.route=outbox.route AND r.fingerprint=outbox.fingerprint
 AND CASE WHEN ?='1' AND i.opened<=? THEN outbox.event GLOB 'escalated:*'
 WHEN ?='1' AND i.ack='' AND i.opened<=? THEN outbox.event GLOB 'reminder:*' ELSE 0 END)`,
		enabledFlag(p.EscalateMinutes), stamp(at-int64(p.EscalateMinutes)*60),
		enabledFlag(p.UnclaimedMinutes), stamp(at-int64(p.UnclaimedMinutes)*60))
}
func enabledFlag(n int) string {
	if n > 0 {
		return "1"
	}
	return "0"
}

// Match only the current, fingerprint-pinned recipients of the initial alert.
// Record each delivery separately, but never replay missed intervals in bulk.
func (c *Console) scheduleReminders(at int64) error {
	v, err := c.reminders(at)
	if err != nil || v.Token == "initial" {
		return err
	}
	p := v.Policy
	if err = c.retireFollowups(at, p); err != nil {
		return err
	}
	if v.Quiet || p.UnclaimedMinutes == 0 && p.EscalateMinutes == 0 {
		return nil
	}
	for _, rule := range []struct {
		stage   string
		minutes int
	}{{"escalated", p.EscalateMinutes}, {"reminder", p.UnclaimedMinutes}} {
		if rule.minutes == 0 {
			continue
		}
		rows, e := c.db.Query(`SELECT b.id,b.incident,b.route,b.fingerprint FROM incidents i
 JOIN incident_routes r ON r.incident=i.id JOIN outbox b ON b.incident=i.id AND b.route=r.route AND b.fingerprint=r.fingerprint AND b.event='raised'
 WHERE i.closed IS NULL AND b.state IN ('succeeded','failed') AND i.opened<=?
 AND (?='escalated' OR (i.ack='' AND (?='0' OR i.opened>?)))
 AND NOT EXISTS(SELECT 1 FROM diagnostic_members m JOIN diagnostic_groups g ON g.id=m.group_id
 WHERE i.job='@system' AND m.kind=i.kind AND g.starts<=? AND g.ends>?)
 AND NOT EXISTS(SELECT 1 FROM notice_followups f JOIN outbox o ON o.id=f.id
 WHERE f.initial=b.id AND (o.state IN ('queued','sending') OR
 (f.stage=? AND f.attempted>0 AND (?='0' OR f.attempted>?))))
 ORDER BY i.id,b.route LIMIT 100`,
			stamp(at-int64(rule.minutes)*60), rule.stage, enabledFlag(p.EscalateMinutes), stamp(at-int64(p.EscalateMinutes)*60),
			stamp(at), stamp(at), rule.stage, enabledFlag(p.RepeatMinutes), stamp(at-int64(p.RepeatMinutes)*60))
		if e != nil {
			return e
		}
		for _, r := range rows {
			id := token()
			if err = c.db.Exec(`UPDATE outbox SET state='retired',detail='已由下一轮提醒接替' WHERE state='failed' AND id IN (SELECT id FROM notice_followups WHERE initial=?)`, r[0]); err != nil {
				return err
			}
			if err = c.db.Exec("INSERT INTO outbox(id,incident,route,fingerprint,event,created) VALUES(?,?,?,?,?,?)", id, r[1], r[2], r[3], rule.stage+":"+id, stamp(at)); err != nil {
				return err
			}
			if err = c.db.Exec("INSERT INTO notice_followups(id,initial,stage) VALUES(?,?,?)", id, r[0], rule.stage); err != nil {
				return err
			}
		}
	}
	return nil
}
