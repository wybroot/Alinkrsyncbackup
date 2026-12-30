package console

import (
	"alinkbackup/internal/backup"
	"alinkbackup/internal/catalog"
	"fmt"
	"strconv"
	"time"
)

type freshnessPolicy struct {
	MaxHours, GraceMinutes int
}

// Keep the first slot across normal cursor advances, queue merges and restarts.
// Older catalogs only know the next unconsumed slot.
func freshnessSchema(db *catalog.DB) error {
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS plan_freshness(
 job TEXT PRIMARY KEY REFERENCES plans(id) ON DELETE CASCADE,
 first_due INTEGER NOT NULL,pending_due INTEGER NOT NULL DEFAULT 0,
 max_hours INTEGER NOT NULL DEFAULT 0,grace_minutes INTEGER NOT NULL DEFAULT 120)`,
		`INSERT OR IGNORE INTO plan_freshness(job,first_due) SELECT id,due FROM plans`,
		`CREATE TRIGGER IF NOT EXISTS freshness_create AFTER INSERT ON plans BEGIN
 INSERT INTO plan_freshness(job,first_due) VALUES(NEW.id,NEW.due); END`,
		`CREATE TRIGGER IF NOT EXISTS freshness_reset AFTER UPDATE OF cron,zone,due ON plans
 WHEN OLD.cron<>NEW.cron OR OLD.zone<>NEW.zone OR (OLD.due=0)<>(NEW.due=0) BEGIN
 UPDATE plan_freshness SET first_due=NEW.due,pending_due=0 WHERE job=NEW.id;
 DELETE FROM alarms WHERE job=NEW.id AND (kind='missed' OR (NEW.due=0 AND kind='freshness')); END`,
		`CREATE TRIGGER IF NOT EXISTS freshness_started AFTER UPDATE OF started ON queue
 WHEN NEW.started IS NOT NULL BEGIN
 UPDATE plan_freshness SET pending_due=0 WHERE job=NEW.job AND pending_due>0;
 DELETE FROM alarms WHERE job=NEW.job AND kind='missed'; END`,
	} {
		if err := db.Exec(q); err != nil {
			return err
		}
	}
	return nil
}

func (c *Console) setFreshness(s session, job string, in action) error {
	f := in.Freshness
	if s.Role != "admin" || f == nil {
		return problem("仅管理员可设置备份时效")
	}
	if f.MaxHours < 0 || f.MaxHours > 8760 || f.GraceMinutes < 1 || f.GraceMinutes > 10080 {
		return problem("数据时限应为 0 至 8760 小时，宽限应为 1 至 10080 分钟")
	}
	v, err := c.inspectPlan(s, job)
	if err != nil {
		return err
	}
	if v.Config.Archived || v.Token != in.Token {
		return problem("任务已归档或状态已变化，请重新核对")
	}
	if err = c.db.Exec("UPDATE plan_freshness SET max_hours=?,grace_minutes=? WHERE job=?", strconv.Itoa(f.MaxHours), strconv.Itoa(f.GraceMinutes), job); err != nil {
		return err
	}
	if err = c.monitorFreshness(now(), job); err != nil {
		return err
	}
	if err = c.recordPlan(s.Name, job, "修改备份时效"); err != nil {
		return err
	}
	return audit(c.db, s.Name, "修改备份时效", job)
}

// SQLite date functions round fractional seconds to milliseconds. Convert the
// whole second to UTC and append nine decimal places separately. Only fixed
// column names from the queries below are passed here.
func dataTimeKey(column string) string {
	const zone = `CASE WHEN substr(%[1]s,-1)='Z' THEN 'Z' ELSE substr(%[1]s,-6) END`
	return fmt.Sprintf(`(strftime('%%Y-%%m-%%dT%%H:%%M:%%S',substr(%[1]s,1,19)||%[2]s)||'.'||
 CASE WHEN substr(%[1]s,20,1) IN ('.',',')
 THEN substr(substr(%[1]s,21,length(%[1]s)-20-length(%[2]s))||'000000000',1,9)
 ELSE '000000000' END||'Z')`, column, fmt.Sprintf(zone, column))
}

var freshnessFields = `p.id,p.cron,p.zone,p.due,f.first_due,f.pending_due,f.max_hours,f.grace_minutes,
 (SELECT data_time FROM runs r JOIN snapshots USING(id) JOIN protection USING(id)
 WHERE r.job=p.id AND r.state='succeeded' AND status='ready'
 AND id NOT IN (SELECT id FROM removals) AND unixepoch(data_time) IS NOT NULL
 ORDER BY ` + dataTimeKey("data_time") + ` DESC,r.rowid DESC LIMIT 1),
 EXISTS(SELECT 1 FROM runs WHERE job=p.id AND state='succeeded')`

const freshnessNames = "id cron zone due firstDue pendingDue maxHours graceMinutes latest published"

func dataDeadline(data time.Time, hours, cron, zone string, grace int64) (int64, error) {
	n, err := strconv.ParseInt(hours, 10, 64)
	if err != nil {
		return 0, err
	}
	if n != 0 {
		return data.Unix() + n*3600, nil
	}
	plan, err := parsePlan(cron, zone)
	if err != nil {
		return 0, err
	}
	slot, err := plan.next(data)
	if err != nil {
		return 0, err
	}
	return max(data.Unix()+26*3600, slot+grace), nil
}

func freshnessStatus(r record, at int64) (stale, missed string, err error) {
	if r["due"] == "0" {
		return
	}
	grace, err := strconv.ParseInt(r["graceMinutes"], 10, 64)
	if err != nil {
		return
	}
	grace *= 60
	pending, err := strconv.ParseInt(r["pendingDue"], 10, 64)
	if err != nil {
		return
	}
	if pending > 0 {
		r["startDeadline"] = stamp(pending + grace)
		if at > pending+grace {
			missed = "计划超过宽限时间仍未启动，请检查队列、前置任务和启动窗口"
		}
	}
	var deadline int64
	if r["latest"] == "" {
		if r["published"] == "1" {
			return "主池已无有效恢复点，请检查版本状态和清理记录", missed, nil
		}
		first, e := strconv.ParseInt(r["firstDue"], 10, 64)
		if e != nil {
			return "", "", e
		}
		deadline = first + grace
		if at > deadline {
			stale = "首次计划已超时，尚无可用恢复点"
		}
	} else {
		data, e := time.Parse(time.RFC3339Nano, r["latest"])
		if e != nil {
			return "主池恢复点数据时间无效", missed, nil
		}
		// Schedule ticks only carry whole seconds. A later second cannot
		// establish freshness, even if the previous point was already stale.
		if data.Unix() > at {
			return "主池恢复点的数据时间在未来，请核对时钟和源数据时间", missed, nil
		}
		deadline, e = dataDeadline(data, r["maxHours"], r["cron"], r["zone"], grace)
		if e != nil {
			return "", "", e
		}
		if at > deadline {
			stale = "主池最近可用恢复点的数据已过期，请检查备份和源数据时间"
		}
	}
	r["dataDeadline"] = stamp(deadline)
	return
}

// Called under the same writer transaction as the schedule cursor update.
func (c *Console) monitorFreshness(at int64, job string) error {
	rows, err := c.records(freshnessNames+" stale missed", `SELECT `+freshnessFields+`,
 (SELECT message FROM alarms WHERE job=p.id AND kind='freshness'),
 (SELECT message FROM alarms WHERE job=p.id AND kind='missed')
 FROM plans p JOIN plan_freshness f ON f.job=p.id WHERE p.due>0 AND (?='' OR p.id=?)`, job, job)
	if err != nil {
		return err
	}
	for _, r := range rows {
		stale, missed, e := freshnessStatus(r, at)
		if e != nil {
			return e
		}
		if stale != r["stale"] {
			if err = backup.Alarm(c.db, r["id"], "freshness", stale); err != nil {
				return err
			}
		}
		if missed != r["missed"] {
			if err = backup.Alarm(c.db, r["id"], "missed", missed); err != nil {
				return err
			}
		}
	}
	return nil
}
