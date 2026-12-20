package console

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"
)

type staggerScore struct {
	Cron                                         string
	Next                                         int64
	Runs, Conflicts, Maintenance, TotalConflicts int
}
type staggerPreview struct {
	Job, Task, Target, Zone, Token, Reason string
	At, Until, Expires, Seconds            int64
	Samples, Shift                         int
	Before, After                          staggerScore
	fingerprint                            [32]byte
}
type staggerInput struct {
	tasks       taskInputs
	guard       scheduleGuard
	index       int
	flow        flowRule
	fingerprint [32]byte
}

// All choices in a batch share one calendar digest. Calculate it before
// any recommendation can modify the private working copy.
type staggerCalendar struct {
	tasks  taskInputs
	digest [32]byte
}

func (c *Console) staggerCalendar(at int64) (staggerCalendar, error) {
	tasks, err := c.taskCalendarInputs(at, 7)
	if err != nil {
		return staggerCalendar{}, err
	}
	body, err := json.Marshal([]any{tasks.view.Concurrency, tasks.plans, tasks.groups, tasks.durations})
	if err != nil {
		return staggerCalendar{}, err
	}
	return staggerCalendar{tasks, sha256.Sum256(body)}, nil
}

// Called with c.mu held. Never move an active job, an overdue trigger,
// or a chain whose additional work isn't represented by the calendar.
func (c *Console) staggerInputs(s session, job, target string, at int64) (staggerInput, error) {
	return c.staggerFrom(s, job, target, at, nil)
}

func (c *Console) staggerFrom(s session, job, target string, at int64, shared *staggerCalendar) (staggerInput, error) {
	var in staggerInput
	if s.Role != "admin" {
		return in, problem("仅管理员可调整错峰计划")
	}
	v, err := c.inspectPlan(s, job)
	if err != nil {
		return in, err
	}
	if v.Config.Archived || v.Busy {
		return in, problem("任务已归档或正忙，请稍后重新分析")
	}
	in.guard.Plan = v.Token
	if target == "" {
		rows, e := c.db.Query(`SELECT pending_due,EXISTS(SELECT 1 FROM plan_flows WHERE predecessor=?) FROM plan_freshness WHERE job=?`, job, job)
		if e != nil {
			return in, e
		}
		if len(rows) != 1 || rows[0][0] != "0" {
			return in, problem("存在尚未启动的备份，请先核对执行记录")
		}
		if v.Config.Flow.Before != "" || rows[0][1] == "1" {
			return in, problem("任务存在前后置依赖，请结合任务链单独调整")
		}
		in.flow = v.Config.Flow
	} else {
		matches, e := c.db.Query("SELECT id,config,cron,zone,pool FROM replicas WHERE job=? AND target=? AND enabled=1", job, target)
		if e != nil {
			return in, e
		}
		if len(matches) != 1 {
			return in, problem("请核对目标池的复制计划")
		}
		identity, _ := json.Marshal(matches[0])
		in.guard.Replica = matches[0][0]
		in.guard.Binding = sha256.Sum256(identity)
		rows, e := c.db.Query(`SELECT 1 FROM copies c JOIN replicas r ON c.replica=r.id WHERE r.job=? AND r.target=? AND c.state IN ('queued','running') LIMIT 1`, job, target)
		if e != nil {
			return in, e
		}
		if len(rows) > 0 {
			return in, problem("复制正在排队或执行，请稍后重新分析")
		}
	}
	if shared == nil {
		calendar, e := c.staggerCalendar(at)
		if e != nil {
			return in, e
		}
		shared = &calendar
	}
	in.tasks = shared.tasks
	for i, r := range in.tasks.plans {
		if r["job"] != job || r["target"] != target || r["cron"] == "" || !(r["kind"] == "backup" || r["kind"] == "copy") {
			continue
		}
		due, e := strconv.ParseInt(r["due"], 10, 64)
		if e != nil || due <= at {
			return in, problem("计划已到期，请等待调度后重新分析")
		}
		in.index = i
		body, e := json.Marshal([]any{in.guard, shared.digest})
		if e != nil {
			return in, e
		}
		in.fingerprint = sha256.Sum256(body)
		return in, nil
	}
	return in, problem("未找到启用的定时计划")
}

// Preserve calendar days, time zone and frequency. A numeric minute can
// move within its hour, or across hours for a single daily firing time.
// Evenly spaced minute schedules can change phase within their cycle.
func shiftedCron(expr string, delta int) string {
	f := strings.Fields(expr)
	if len(f) != 5 {
		return ""
	}
	minute, err := strconv.Atoi(f[0])
	if err != nil {
		first, step, ok := strings.Cut(f[0], "/")
		if !ok {
			return ""
		}
		stride, e := strconv.Atoi(step)
		if e != nil || stride < 2 || 60%stride != 0 {
			return ""
		}
		offset := 0
		if first != "*" {
			start, end, ok := strings.Cut(first, "-")
			if !ok || end != "59" {
				return ""
			}
			offset, e = strconv.Atoi(start)
			if e != nil || offset < 0 || offset >= stride {
				return ""
			}
		}
		n := offset + delta
		if n < 0 || n >= stride {
			return ""
		}
		f[0] = fmt.Sprintf("%d-59/%d", n, stride)
	} else if h, e := strconv.Atoi(f[1]); e == nil {
		n := h*60 + minute + delta
		if n < 0 || n >= 1440 {
			return ""
		}
		f[0], f[1] = strconv.Itoa(n%60), strconv.Itoa(n/60)
	} else {
		n := minute + delta
		if n < 0 || n >= 60 {
			return ""
		}
		f[0] = strconv.Itoa(n)
	}
	return strings.Join(f, " ")
}

func scoreStagger(v taskCalendar, job, target string) (staggerScore, []taskSlot) {
	var score staggerScore
	var slots []taskSlot
	for _, s := range v.Entries {
		if s.Conflict != "" {
			score.TotalConflicts++
		}
		if s.Job != job || s.Target != target || s.Kind != "backup" && s.Kind != "copy" {
			continue
		}
		slots = append(slots, s)
		if s.Conflict != "" {
			score.Conflicts++
		}
		if s.Maintenance != "" {
			score.Maintenance++
		}
	}
	score.Runs = len(slots)
	return score, slots
}

func (in staggerInput) recommend() staggerPreview {
	r := in.tasks.plans[in.index]
	v := in.tasks.project()
	p := staggerPreview{Job: r["job"], Task: r["name"], Target: r["target"], Zone: r["zone"], At: v.At, Until: v.Until, fingerprint: in.fingerprint}
	var original []taskSlot
	p.Before, original = scoreStagger(v, p.Job, p.Target)
	p.Before.Cron = r["cron"]
	p.Before.Next, _ = strconv.ParseInt(r["due"], 10, 64)
	switch {
	case v.Truncated:
		p.Reason = "7 天内超过 5000 次触发，无法完整比较"
	case len(original) == 0:
		p.Reason = "未来 7 天内没有该计划的触发时间"
	case p.Before.Conflicts+p.Before.Maintenance == 0:
		p.Reason = "未来 7 天没有预计排队或维护暂停"
	}
	if p.Reason != "" {
		return p
	}
	p.Seconds, p.Samples = original[0].Seconds, original[0].Samples
	best := p.Before
	// Prefer smaller changes for equivalent scores. Compare the same
	// occurrences so moving a trigger out of the forecast cannot win.
	for minutes := 1; minutes <= 120; minutes++ {
		if minutes > 5 && minutes%5 != 0 {
			continue
		}
		for _, shift := range []int{-minutes, minutes} {
			expr := shiftedCron(r["cron"], shift)
			if expr == "" {
				continue
			}
			plan, e := parsePlan(expr, p.Zone)
			if e != nil {
				continue
			}
			due, e := plan.next(time.Unix(v.At, 0))
			if e != nil || due != p.Before.Next+int64(shift)*60 {
				continue
			}
			candidate := maps.Clone(r)
			candidate["cron"], candidate["due"] = expr, stamp(due)
			in.tasks.plans[in.index] = candidate
			next := in.tasks.project()
			if next.Truncated {
				continue
			}
			score, slots := scoreStagger(next, p.Job, p.Target)
			if score.Runs != len(original) || score.Maintenance != 0 || score.TotalConflicts > p.Before.TotalConflicts {
				continue
			}
			valid := true
			for j, s := range slots {
				if s.Start != original[j].Start+int64(shift)*60 || !in.flow.allows(time.Unix(s.Start, 0).In(plan.zone)) {
					valid = false
					break
				}
			}
			if !valid || score.Conflicts > p.Before.Conflicts || score.Conflicts >= p.Before.Conflicts+p.Before.Maintenance {
				continue
			}
			if p.Shift != 0 && (score.Conflicts > best.Conflicts || score.Conflicts == best.Conflicts && score.TotalConflicts >= best.TotalConflicts) {
				continue
			}
			score.Cron, score.Next = expr, due
			best, p.Shift = score, shift
		}
	}
	in.tasks.plans[in.index] = r
	if p.Shift == 0 {
		p.Reason = "没有找到保持频率、满足执行窗口并减少冲突的时间"
		return p
	}
	p.After = best
	p.Token = token()
	p.Expires = min(v.At+300, p.Before.Next, best.Next)
	return p
}

func (c *Console) rememberStagger(s session, p staggerPreview) {
	if c.staggers == nil {
		c.staggers = map[string]staggerPreview{}
	}
	for k, v := range c.staggers {
		if v.Expires <= now() {
			delete(c.staggers, k)
		}
	}
	c.staggers[s.CSRF] = p
}

// The caller wraps the update, history and audit entry in one transaction.
// Only values held by the server from the preview are eligible for writing.
func (c *Console) applyStagger(s session, id string, in action) error {
	p, ok := c.staggers[s.CSRF]
	if s.Role != "admin" || !ok || p.Token != in.Token || p.Job != id || p.Target != in.Target || now() >= p.Expires {
		return problem("建议已失效，请重新分析并确认")
	}
	current, err := c.staggerInputs(s, id, in.Target, p.At)
	if err != nil {
		return err
	}
	if current.fingerprint != p.fingerprint || now() >= p.Expires {
		return problem("计划、维护窗口或运行记录已变化，请重新分析")
	}
	return c.writeStagger(s, p, "")
}

func (c *Console) writeStagger(s session, p staggerPreview, prefix string) error {
	id := p.Job
	var err error
	label := "主备份错峰"
	if p.Target == "" {
		err = c.db.Exec("UPDATE plans SET cron=?,due=? WHERE id=?", p.After.Cron, stamp(p.After.Next), id)
		if err == nil {
			err = c.monitorFreshness(now(), id)
		}
	} else {
		label = "复制错峰 " + p.Target
		err = c.db.Exec("UPDATE replicas SET cron=?,due=? WHERE job=? AND target=? AND enabled=1", p.After.Cron, stamp(p.After.Next), id, p.Target)
	}
	if err != nil {
		return err
	}
	label += " " + p.Before.Cron + " → " + p.After.Cron + " " + p.Zone
	if err = c.recordPlan(s.Name, id, prefix+label); err != nil {
		return err
	}
	return audit(c.db, s.Name, prefix+label, id)
}
