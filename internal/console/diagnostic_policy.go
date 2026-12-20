package console

import (
	"alinkbackup/internal/backup"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
)

type diagnosticPolicy struct {
	LocalMinutes, ConnectionMinutes, Failures, KeepDays int
}

type diagnosticSchedule struct {
	Groups                     []diagnosticGroup
	Objects                    []record
	At                         int64
	Policy                     diagnosticPolicy
	Token                      string
	NextLocal, NextConnections int64
	Pending                    []record `json:",omitempty"`
}

func (p diagnosticPolicy) validate() error {
	switch {
	case p.LocalMinutes < 5 || p.LocalMinutes > 1440:
		return problem("本机巡检间隔应为 5 至 1440 分钟")
	case p.ConnectionMinutes != 0 && (p.ConnectionMinutes < 15 || p.ConnectionMinutes > 10080):
		return problem("连接巡检间隔应为 15 至 10080 分钟，填 0 关闭")
	case p.Failures < 1 || p.Failures > 10:
		return problem("连续失败次数应为 1 至 10 次")
	case p.KeepDays < 0 || p.KeepDays > 3650:
		return problem("历史保留应为 0 至 3650 天，填 0 表示不自动清理")
	}
	return nil
}

func (c *Console) diagnosticPlan() (diagnosticSchedule, error) {
	v := diagnosticSchedule{Token: "initial", Policy: diagnosticPolicy{LocalMinutes: 60, Failures: 1}}
	rows, err := c.db.Query("SELECT revision,body,due FROM diagnostic_policy WHERE id=1")
	if err != nil {
		return v, err
	}
	if len(rows) > 0 {
		row := rows[0]
		v.Token = row[0]
		if err = json.Unmarshal([]byte(row[1]), &v.Policy); err != nil {
			return v, err
		}
		if err = v.Policy.validate(); err != nil {
			return v, err
		}
		v.NextConnections, err = strconv.ParseInt(row[2], 10, 64)
		if err != nil {
			return v, err
		}
	}
	if c.diagnostics.lastAuto != 0 {
		v.NextLocal = c.diagnostics.lastAuto + int64(v.Policy.LocalMinutes)*60
	}
	return v, nil
}

func (c *Console) diagnosticScheduleView() (*diagnosticSchedule, error) {
	v, err := c.diagnosticPlan()
	if err != nil {
		return nil, err
	}
	v.At = now()
	v.Groups, err = c.diagnosticGroups()
	if err != nil {
		return nil, err
	}
	for i := range v.Groups {
		g := &v.Groups[i]
		g.WindowStart, g.WindowEnd = g.occurrence(v.At)
	}
	v.Objects, err = c.diagnosticObjects()
	if err != nil {
		return nil, err
	}
	v.Pending, err = c.records("name failures", `SELECT f.name,f.failures FROM diagnostic_failures f
 WHERE NOT EXISTS(SELECT 1 FROM alarms a WHERE a.job='@system' AND a.kind=f.kind)
 ORDER BY f.failures DESC,f.name`)
	return &v, err
}

// Called inside the API write transaction while holding c.mu. Reject edits
// during a sweep so that it finishes under the policy it started with.
func (c *Console) setDiagnosticPolicy(s session, in action) error {
	if s.Role != "admin" || in.Diagnostics == nil {
		return problem("仅管理员可设置巡检策略")
	}
	if c.diagnostics.progress.Running {
		return problem("巡检正在执行，请结束后再保存策略")
	}
	p := *in.Diagnostics
	if err := p.validate(); err != nil {
		return err
	}
	v, err := c.diagnosticPlan()
	if err != nil {
		return err
	}
	if in.Token != v.Token {
		return problem("巡检策略已变化，请刷新后核对")
	}
	due := v.NextConnections
	if p.ConnectionMinutes == 0 {
		due = 0
	} else if p.ConnectionMinutes != v.Policy.ConnectionMinutes {
		due = now() + int64(p.ConnectionMinutes)*60
	}
	body, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if err = c.db.Exec("INSERT OR REPLACE INTO diagnostic_policy VALUES(1,?,?,?)", token(), string(body), stamp(due)); err != nil {
		return err
	}
	return audit(c.db, s.Name, "设置巡检策略", fmt.Sprintf("本机 %d 分钟，连接 %d 分钟，连续失败 %d 次，历史保留 %d 天", p.LocalMinutes, p.ConnectionMinutes, p.Failures, p.KeepDays))
}

func (c *Console) automaticDiagnostics(ctx context.Context, at int64) {
	c.mu.Lock()
	d := &c.diagnostics
	if ctx.Err() != nil || d.progress.Running {
		c.mu.Unlock()
		return
	}
	v, err := c.diagnosticPlan()
	var slots diagnosticSlots
	if err == nil {
		slots, err = c.reserveDiagnostics(v, at)
	}
	remote := len(slots) > 0
	if err != nil {
		d.progress = diagnosticProgress{Mode: "auto", Actor: "@system", Started: at, Ended: at, Error: "无法读取或更新巡检策略，请检查控制库"}
		c.mu.Unlock()
		return
	}
	if !remote && at < v.NextLocal {
		c.mu.Unlock()
		return
	}
	mode := "auto"
	if remote {
		mode = "auto-connections"
	}
	d.progress = diagnosticProgress{Mode: mode, slots: slots, Actor: "@system", Started: at, Running: true}
	c.mu.Unlock()
	c.runDiagnostics(ctx, remote)
}

// Counters survive retention and restart. A skipped object has no reading
// and therefore cannot increment or reset its counter.
func (c *Console) diagnosticAlarm(kind string, r record, threshold int) error {
	if r["state"] != "failed" {
		if err := c.db.Exec("DELETE FROM diagnostic_failures WHERE kind=?", kind); err != nil {
			return err
		}
		if r["state"] == "ok" {
			return backup.Alarm(c.db, "@system", kind, "")
		}
		return nil
	}
	if err := c.db.Exec(`INSERT INTO diagnostic_failures(kind,name,failures) VALUES(?,?,1)
 ON CONFLICT(kind) DO UPDATE SET failures=failures+1,name=excluded.name`, kind, r["name"]); err != nil {
		return err
	}
	if threshold > 1 {
		rows, err := c.db.Query("SELECT 1 FROM diagnostic_failures WHERE kind=? AND failures>=?", kind, strconv.Itoa(threshold))
		if err != nil || len(rows) == 0 {
			return err
		}
	}
	return backup.Alarm(c.db, "@system", kind, r["name"]+" · "+r["message"])
}
