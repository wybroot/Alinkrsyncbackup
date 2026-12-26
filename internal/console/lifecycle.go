package console

import (
	"alinkbackup/internal/backup"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strconv"
	"time"
)

type planConfig struct {
	Options                backup.PlanOptions
	Freshness              freshnessPolicy
	Flow                   flowRule
	Name, Host, Cron, Zone string
	Enabled, Archived      bool
	Policy                 backup.Policy
	Routes                 []string
}

func (c *Console) requireActive(id string) error {
	rows, err := c.db.Query("SELECT 1 FROM plan_archives WHERE job=?", id)
	if err == nil && len(rows) > 0 {
		return problem("任务已归档，请先解除归档")
	}
	return err
}

func (c *Console) planConfig(id string) (planConfig, error) {
	var p planConfig
	rows, err := c.db.Query(`SELECT name,host,cron,zone,due,EXISTS(SELECT 1 FROM plan_archives WHERE job=plans.id) ,max_hours,grace_minutes FROM plans JOIN plan_freshness ON job=plans.id WHERE id=?`, id)
	if err != nil {
		return p, err
	}
	if len(rows) != 1 {
		return p, problem("任务不存在或已移除")
	}
	r := rows[0]
	p.Name, p.Host, p.Cron, p.Zone, p.Enabled, p.Archived = r[0], r[1], r[2], r[3], r[4] != "0", r[5] == "1"
	p.Freshness.MaxHours, err = strconv.Atoi(r[6])
	if err != nil {
		return p, err
	}
	p.Freshness.GraceMinutes, err = strconv.Atoi(r[7])
	if err != nil {
		return p, err
	}
	p.Policy, err = backup.Current(c.db, id, p.Zone)
	if err != nil {
		return p, err
	}
	routes, err := c.db.Query("SELECT route FROM job_routes WHERE job=? ORDER BY route", id)
	if err != nil {
		return p, err
	}
	if len(routes) > 0 {
		p.Routes = []string{}
		for _, route := range routes {
			if route[0] != "" {
				p.Routes = append(p.Routes, route[0])
			}
		}
	}
	p.Options, err = c.planOptions(id)
	if err != nil {
		return p, err
	}
	p.Flow, err = c.flowFor(id)
	return p, err
}

func (c *Console) recordPlan(actor, id, op string) error {
	p, err := c.planConfig(id)
	if err != nil {
		return err
	}
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return c.db.Exec("INSERT INTO plan_changes(job,actor,at,action,body) VALUES(?,?,unixepoch(),?,?)", id, actor, op, string(data))
}

type lifecycle struct {
	Config          planConfig
	Busy, CanDelete bool
	Revision, Token string
	History         []record
}

func (c *Console) inspectPlan(s session, id string) (lifecycle, error) {
	var view lifecycle
	if !s.canRun() {
		return view, problem("无任务管理权限")
	}
	p, err := c.planConfig(id)
	if err != nil {
		return view, err
	}
	if !s.allowsJob(p.Host, id) {
		return view, problem("无权管理此任务")
	}
	rows, err := c.db.Query(`WITH selected AS (SELECT ? AS job)
 SELECT coalesce((SELECT max(seq) FROM plan_changes WHERE job=selected.job),0),
 EXISTS(SELECT 1 FROM queue WHERE job=selected.job AND state IN ('queued','running','canceling'))
 OR EXISTS(SELECT 1 FROM runs WHERE job=selected.job AND state='running')
 OR EXISTS(SELECT 1 FROM removals JOIN runs USING(id) WHERE runs.job=selected.job AND deleted=0),
 EXISTS(SELECT 1 FROM queue WHERE job=selected.job)
 OR EXISTS(SELECT 1 FROM runs WHERE job=selected.job)
 OR EXISTS(SELECT 1 FROM jobs WHERE id=selected.job)
 OR EXISTS(SELECT 1 FROM replicas WHERE job=selected.job)
 OR EXISTS(SELECT 1 FROM drills WHERE job=selected.job)
 OR EXISTS(SELECT 1 FROM drill_plans WHERE job=selected.job)
 OR EXISTS(SELECT 1 FROM incidents WHERE job=selected.job)
 OR EXISTS(SELECT 1 FROM alarms WHERE job=selected.job)
 FROM selected`, id)
	if err != nil {
		return view, err
	}
	view.Config = p
	view.Revision = rows[0][0]
	view.Busy = rows[0][1] == "1"
	view.CanDelete = p.Archived && !view.Busy && rows[0][2] == "0"
	data, _ := json.Marshal([]any{id, view})
	view.Token = fmt.Sprintf("%x", sha256.Sum256(data))
	if s.Role != "admin" {
		view.Config.Options = backup.PlanOptions{}
		view.Config.Routes = nil
		view.Config.Flow.Before = ""
	}
	return view, nil
}

func (c *Console) lifecycleView(s session, id string) (lifecycle, error) {
	view, err := c.inspectPlan(s, id)
	if err == nil && s.Role == "admin" {
		view.History, err = c.records("seq at actor action body", "SELECT seq,at,actor,action,body FROM plan_changes WHERE job=? ORDER BY seq DESC LIMIT 30", id)
	}
	return view, err
}

// The API runs the check, state transition, configuration history and audit
// in one writer transaction. No filesystem content is deleted here.
func (c *Console) lifecycleAction(s session, id, op string, in action) (any, error) {
	view, err := c.inspectPlan(s, id)
	if err != nil {
		return nil, err
	}
	if s.Role != "admin" && op != "pause" && op != "resume" {
		return nil, problem("需要管理员权限")
	}
	if in.Token != view.Token {
		return nil, problem("任务状态已变化，请重新核对")
	}
	p := view.Config
	label := ""
	switch op {
	case "pause", "resume":
		if p.Archived || p.Enabled != (op == "pause") {
			return nil, problem("当前计划状态不支持此操作")
		}
		due := int64(0)
		label = "暂停计划"
		if op == "resume" {
			if err = c.checkFlowScope(s, id); err != nil {
				return nil, err
			}
			if _, err = c.previewPlan(s, action{Host: p.Host, Cron: p.Cron, Zone: p.Zone}, time.Now()); err != nil {
				return nil, err
			}
			schedule, e := parsePlan(p.Cron, p.Zone)
			if e != nil {
				return nil, e
			}
			due, err = schedule.next(time.Now())
			if err != nil {
				return nil, err
			}
			label = "恢复计划"
		}
		err = c.db.Exec("UPDATE plans SET due=? WHERE id=?", stamp(due), id)
	case "clone":
		p.Policy.Enabled = false
		result, _, e := c.change(s, "POST /api/v1/jobs", "", "", action{Name: in.Name, Host: p.Host, Cron: p.Cron, Zone: p.Zone, Policy: &p.Policy, Setup: &jobSetup{Routes: p.Routes, Options: &p.Options}})
		if e != nil {
			return nil, e
		}
		return result, audit(c.db, s.Name, "克隆任务 "+id, result.(map[string]string)["id"])
	case "archive":
		if view.Busy || p.Archived || in.Name != p.Name {
			return nil, problem("请核对任务名称并等待在途备份、重试和清理结束")
		}
		linked, e := c.db.Query("SELECT 1 FROM plan_flows WHERE predecessor=? LIMIT 1", id)
		if e != nil {
			return nil, e
		}
		if len(linked) > 0 {
			return nil, problem("请先解除其他任务对此任务的依赖")
		}
		label = "归档任务"
		if err = c.db.Exec("UPDATE plans SET due=0 WHERE id=?", id); err != nil {
			return nil, err
		}
		p.Policy.Enabled = false
		policy, _ := json.Marshal(p.Policy)
		if err = c.db.Exec("INSERT OR REPLACE INTO retention(job,policy) VALUES(?,?)", id, string(policy)); err != nil {
			return nil, err
		}
		if err = c.db.Exec("UPDATE protection SET expires=0 WHERE id IN (SELECT id FROM runs WHERE job=?)", id); err != nil {
			return nil, err
		}
		err = c.db.Exec("INSERT INTO plan_archives(job,at) VALUES(?,unixepoch())", id)
	case "unarchive":
		if !p.Archived {
			return nil, problem("任务尚未归档")
		}
		label = "解除归档，保持计划与清理停用"
		err = c.db.Exec("DELETE FROM plan_archives WHERE job=?", id)
	case "delete":
		if !view.CanDelete || in.Name != p.Name {
			return nil, problem("只允许删除已归档且无历史或关联记录的空任务，请核对任务名称")
		}
		label = "删除空任务"
		if err = c.recordPlan(s.Name, id, label); err != nil {
			return nil, err
		}
		for _, q := range []string{"DELETE FROM job_routes WHERE job=?", "DELETE FROM retention WHERE job=?", "DELETE FROM plan_archives WHERE job=?", "DELETE FROM plans WHERE id=?"} {
			if err = c.db.Exec(q, id); err != nil {
				return nil, err
			}
		}
	default:
		return nil, problem("不支持的任务操作")
	}
	if err != nil {
		return nil, err
	}
	if op != "delete" {
		if err = c.recordPlan(s.Name, id, label); err != nil {
			return nil, err
		}
	}
	return record{"id": id}, audit(c.db, s.Name, label, id)
}
