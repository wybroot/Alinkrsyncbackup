package console

import (
	"strconv"
	"time"
)

// A plan has at most one prerequisite. A run binds to one concrete attempt,
// never to the latest successful version of another job.
type flowRule struct {
	Before, Start, End string
	Retries            int
}

func (c *Console) flowFor(job string) (flowRule, error) {
	f := flowRule{Retries: 2}
	rows, err := c.db.Query("SELECT predecessor,opens,closes,retries FROM plan_flows WHERE job=?", job)
	if err != nil || len(rows) == 0 {
		return f, err
	}
	r := rows[0]
	f.Before, f.Start, f.End = r[0], r[1], r[2]
	f.Retries, err = strconv.Atoi(r[3])
	return f, err
}

func (f flowRule) validate() error {
	if f.Retries < 0 || f.Retries > 2 {
		return problem("估算或传输超时重试次数应为 0 至 2")
	}
	if f.Start == "" && f.End == "" {
		return nil
	}
	for _, v := range []string{f.Start, f.End} {
		if _, err := time.Parse("15:04", v); err != nil || len(v) != 5 || f.Start == f.End {
			return problem("请填写两个不同的窗口时间，格式为 HH:MM")
		}
	}
	return nil
}

func (f flowRule) allows(at time.Time) bool {
	if f.Start == "" {
		return true
	}
	clock := at.Format("15:04")
	if f.Start < f.End {
		return clock >= f.Start && clock < f.End
	}
	return clock >= f.Start || clock < f.End
}

// A scoped operator must not schedule a chain that would start other jobs outside their grant.
func (c *Console) checkFlowScope(s session, job string) error {
	if s.Scope == "*" {
		return nil
	}
	rows, err := c.db.Query(`WITH RECURSIVE chain(id) AS (
 SELECT ? UNION SELECT predecessor FROM plan_flows JOIN chain ON job=chain.id WHERE predecessor IS NOT NULL)
 SELECT 1 FROM plans JOIN chain USING(id) WHERE ? NOT IN (host,'job:'||id) LIMIT 1`, job, s.Scope)
	if err == nil && len(rows) > 0 {
		return problem("任务链包含未授权的来源或任务")
	}
	return err
}

func (c *Console) setFlow(s session, job string, in action) error {
	if s.Role != "admin" || in.Flow == nil {
		return problem("仅管理员可设置任务编排")
	}
	v, err := c.inspectPlan(s, job)
	if err != nil {
		return err
	}
	if v.Config.Archived || v.Busy || v.Token != in.Token {
		return problem("任务已归档、正在执行或配置已变更，请重新核对")
	}
	f := *in.Flow
	if err = f.validate(); err != nil {
		return err
	}
	if f.Before != "" {
		rows, e := c.db.Query("SELECT host FROM plans WHERE id=? AND NOT EXISTS(SELECT 1 FROM plan_archives WHERE job=plans.id)", f.Before)
		if e != nil {
			return e
		}
		if len(rows) != 1 || !s.allowed(rows[0][0]) {
			return problem("前置任务不可用")
		}
	}
	if err = c.db.Exec(`INSERT INTO plan_flows(job,predecessor,opens,closes,retries) VALUES(?,NULLIF(?,''),?,?,?)
 ON CONFLICT(job) DO UPDATE SET predecessor=excluded.predecessor,opens=excluded.opens,closes=excluded.closes,retries=excluded.retries`, job, f.Before, f.Start, f.End, strconv.Itoa(f.Retries)); err != nil {
		return err
	}
	// Check all paths, including downstream plans which use this job.
	rows, err := c.db.Query(`WITH RECURSIVE paths(id,depth) AS (
 SELECT predecessor,2 FROM plan_flows WHERE predecessor IS NOT NULL UNION ALL
 SELECT predecessor,depth+1 FROM plan_flows JOIN paths ON job=paths.id WHERE predecessor IS NOT NULL AND depth<=32)
 SELECT 1 FROM paths WHERE depth>32 LIMIT 1`)
	if err != nil {
		return err
	}
	if len(rows) > 0 {
		return problem("存在循环依赖或任务链超过 32 项")
	}
	if err = c.recordPlan(s.Name, job, "修改任务编排"); err != nil {
		return err
	}
	return audit(c.db, s.Name, "修改任务编排", job)
}

// Called only for a newly inserted run, inside the trigger transaction.
// A retry copies the original window and must not trigger a new prerequisite.
func (c *Console) bindFlow(id, job, actor string) error {
	f, err := c.flowFor(job)
	if err != nil || f == (flowRule{Retries: 2}) {
		return err
	}
	previous := ""
	if f.Before != "" {
		previous, err = c.enqueue(f.Before, actor, "")
		if err != nil {
			return err
		}
		if err = c.event(previous, "前置备份 · 由任务链触发"); err != nil {
			return err
		}
		if err = c.waitPhase(id, "等待前置备份 · "+previous); err != nil {
			return err
		}
	}
	return c.db.Exec(`INSERT INTO run_flows(run,previous,opens,closes,zone,retries)
 SELECT ?,NULLIF(?,''),?,?,zone,? FROM plans WHERE id=?`, id, previous, f.Start, f.End, strconv.Itoa(f.Retries), job)
}

func (c *Console) waitPhase(id, msg string) error {
	if err := c.db.Exec("UPDATE queue SET phase=? WHERE id=?", msg, id); err != nil {
		return err
	}
	return c.event(id, msg)
}

func (c *Console) inheritFlow(id, next string) error {
	if err := c.db.Exec(`INSERT INTO run_flows(run,previous,opens,closes,zone,retries)
 SELECT ?,previous,opens,closes,zone,retries FROM run_flows WHERE run=?`, next, id); err != nil {
		return err
	}
	return c.db.Exec(`UPDATE run_flows SET previous=? WHERE previous=? AND run IN (SELECT id FROM queue WHERE state='queued')`, next, id)
}

// Scan past blocked rows so independent jobs can still use the transfer lane.
// The caller holds c.mu. Rechecking persisted queue states also handles restart.
func (c *Console) readyRun(at time.Time) ([]string, error) {
	rows, err := c.db.Query(`SELECT q.id,q.job,h.id,h.fingerprint,q.phase,f.previous,pred.state,f.opens,f.closes,f.zone
 FROM queue q JOIN plans p ON p.id=q.job JOIN hosts h ON h.id=p.host
 LEFT JOIN backup_retries b ON b.run=q.id LEFT JOIN run_flows f ON f.run=q.id LEFT JOIN queue pred ON pred.id=f.previous
 WHERE q.state='queued' AND (b.due IS NULL OR b.due<=?) ORDER BY q.rowid`, stamp(at.Unix()))
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	active, err := c.activeMaintenance(at.Unix())
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		message := ""
		// Settle failed dependencies even when maintenance prevents starting.
		if r[5] != "" && r[6] != "succeeded" {
			switch r[6] {
			case "running", "queued", "canceling":
				message = "等待前置备份 · " + r[5]
			default:
				if err = c.db.Transaction(func() error { return c.finish(r[0], "failed", "前置备份未成功，已停止 · "+r[5]) }); err != nil {
					return nil, err
				}
				// A child might have been scanned before its predecessor.
				c.notify()
				continue
			}
		}
		if active[diagnosticKind("source", r[2])].Backups {
			message = "等待来源维护结束"
		} else if message == "" && r[7] != "" {
			zone, e := time.LoadLocation(r[9])
			if e != nil {
				return nil, e
			}
			f := flowRule{Start: r[7], End: r[8]}
			if !f.allows(at.In(zone)) {
				message = "等待执行窗口 · " + f.Start + "–" + f.End + " " + r[9]
			}
		}
		if message == "" {
			return r[:4], nil
		}
		if message != r[4] {
			if err = c.db.Transaction(func() error { return c.waitPhase(r[0], message) }); err != nil {
				return nil, err
			}
		}
	}
	return nil, nil
}
