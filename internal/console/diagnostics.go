package console

import (
	"alinkbackup/internal/backup"
	"alinkbackup/internal/catalog"
	"context"
	"maps"
	"slices"
	"strconv"
	"time"
)

type targetReading struct {
	fingerprint string
	checked     int64
	ok          bool
}

type diagnosticState struct {
	catalog                      string
	requests                     chan string
	heartbeat, localAt, lastAuto int64
	rsync, pool, db              bool
	targets                      map[string]targetReading
	progress                     diagnosticProgress
}
type diagnosticProgress struct {
	slots          diagnosticSlots
	Mode, Actor    string
	Running        bool
	Started, Ended int64
	Done, Total    int
	Error          string
}
type diagnosticReport struct {
	Schedule *diagnosticSchedule `json:",omitempty"`
	Checks   []record
	History  []record            `json:",omitempty"`
	Next     string              `json:",omitempty"`
	Progress *diagnosticProgress `json:",omitempty"`
}

// Only enqueue after the audit transaction commits. c.mu protects the busy
// check and the enqueue, so two admins cannot start overlapping sweeps.
func (c *Console) requestDiagnostics(s session, op string) (func(), error) {
	if s.Role != "admin" || op != "local" && op != "connections" {
		return nil, problem("仅管理员可启动系统诊断")
	}
	d := &c.diagnostics
	if d.progress.Running {
		return nil, problem("已有巡检在执行，请等待完成")
	}
	if err := audit(c.db, s.Name, "请求系统巡检", op); err != nil {
		return nil, err
	}
	return func() {
		d.progress = diagnosticProgress{Mode: op, Actor: s.Name, Started: now(), Running: true}
		d.requests <- op
	}, nil
}

func (c *Console) diagnosticWorker(ctx context.Context) {
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	c.automaticDiagnostics(ctx, now())
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			c.automaticDiagnostics(ctx, now())
		case mode := <-c.diagnostics.requests:
			c.runDiagnostics(ctx, mode == "connections")
		}
	}
}

func (c *Console) runDiagnostics(ctx context.Context, connections bool) {
	d := &c.diagnostics
	var checks []record
	var hosts [][]string
	var targets map[string]backup.Target
	var err error
	c.mu.Lock()
	members := map[string]diagnosticGroup{}
	if connections {
		var groups []diagnosticGroup
		groups, err = c.diagnosticGroups()
		for _, g := range groups {
			for _, kind := range g.Members {
				members[kind] = g
			}
		}
		if err == nil {
			hosts, err = c.db.Query("SELECT id,fingerprint,name FROM hosts ORDER BY id")
		}
		if err == nil {
			hosts = slices.DeleteFunc(hosts, func(h []string) bool {
				return !d.progress.includes(members[diagnosticKind("source", h[0])], d.progress.Started)
			})
			targets = maps.Clone(c.targets)
			for id, t := range targets {
				if t.ID == "" || !d.progress.includes(members[diagnosticKind("target", id)], d.progress.Started) {
					delete(targets, id)
				}
			}
		}
	}
	d.progress.Total = 3 + len(hosts) + len(targets)
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		d.progress.Ended = now()
		if d.progress.Actor == "@system" {
			d.lastAuto = d.progress.Ended
		}
		if err == nil && ctx.Err() == nil {
			checks = slices.DeleteFunc(checks, func(r record) bool {
				return members[diagnosticKind(r["group"], r["subject"])].paused(d.progress.Ended)
			})
			err = c.saveDiagnostics(d.progress, checks)
		}
		if err != nil {
			d.progress.Error = "部分结果无法读取或保存，请检查控制库"
		}
		if ctx.Err() != nil {
			d.progress.Error = "巡检已中断"
		}
		d.progress.Running = false
	}()
	step := func() { c.mu.Lock(); d.progress.Done++; c.mu.Unlock() }
	check, cancel := context.WithTimeout(ctx, 5*time.Second)
	rsync := backup.CheckRsync(check) == nil
	cancel()
	step()
	pool := c.store.CheckPool() == nil
	step()
	check, cancel = context.WithTimeout(ctx, 60*time.Second)
	db := catalog.Diagnose(check, d.catalog) == nil
	cancel()
	cap := c.store.Capacity()
	c.mu.Lock()
	d.localAt, d.rsync, d.pool, d.db = now(), rsync, pool, db
	d.progress.Done++
	// Freeze local readings before the potentially long connection sweep.
	if err == nil {
		var local diagnosticReport
		local, err = c.diagnosticChecks(session{Role: "admin"}, nil, cap, d.localAt, nil)
		checks = local.Checks
	}
	c.mu.Unlock()
	for _, h := range hosts {
		if ctx.Err() != nil {
			return
		}
		group := members[diagnosticKind("source", h[0])]
		if group.paused(now()) {
			step()
			continue
		}
		check, cancel = context.WithTimeout(ctx, 20*time.Second)
		src, e := c.source(h[0], h[1])
		if e == nil {
			e = c.store.Probe(check, src)
		}
		cancel()
		if ctx.Err() != nil {
			return
		}
		if group.paused(now()) {
			step()
			continue
		}
		r := record{"group": "source", "subject": h[0], "name": h[2], "state": "ok", "checked": stamp(now()), "message": "连接正常"}
		if e != nil {
			r["state"], r["message"], r["advice"] = "failed", probeReason(src, e), sourceAdvice
		}
		checks = append(checks, r)
		c.mu.Lock()
		if e = c.db.Exec("UPDATE hosts SET probe=?,checked=? WHERE id=? AND fingerprint=?", r["message"], r["checked"], h[0], h[1]); e != nil {
			err = e
		}
		d.progress.Done++
		c.mu.Unlock()
	}
	for _, id := range slices.Sorted(maps.Keys(targets)) {
		if ctx.Err() != nil {
			return
		}
		group := members[diagnosticKind("target", id)]
		if group.paused(now()) {
			step()
			continue
		}
		t := targets[id]
		check, cancel = context.WithTimeout(ctx, 20*time.Second)
		ok := t.CheckIdentity(check) == nil
		cancel()
		if ctx.Err() != nil {
			return
		}
		at := now()
		if group.paused(at) {
			step()
			continue
		}
		r := record{"group": "target", "subject": id, "name": id, "state": "ok", "checked": stamp(at), "message": targetOK}
		if !ok {
			r["state"], r["message"], r["advice"] = "failed", targetFailure, targetAdvice
		}
		checks = append(checks, r)
		c.mu.Lock()
		fingerprint := t.Fingerprint()
		if current, exists := c.targets[id]; exists && current.Fingerprint() == fingerprint {
			d.targets[id] = targetReading{fingerprint, at, ok}
			// An identity read can invalidate a cached write probe, but a
			// later successful read must not restore that approval.
			if !ok {
				delete(c.probes, id)
				delete(c.probeTimes, id)
			}
		}
		d.progress.Done++
		c.mu.Unlock()
	}
}

const (
	sourceAdvice  = "核对来源可用性、访问权限和连接配置"
	targetOK      = "池标识读回一致"
	targetFailure = "无法读取或标识不匹配"
	targetAdvice  = "核对目标网络、凭据、挂载和池标识"
)

// Cached probes never grant write authorization or mark a destination selectable.
func (c *Console) diagnosticView(s session, result map[string]any, at int64) (diagnosticReport, error) {
	return c.diagnosticChecks(s, result["hosts"].([]record), result["capacity"].(backup.Capacity), at, c.targets)
}

func (c *Console) diagnosticChecks(s session, hosts []record, cap backup.Capacity, at int64, targets map[string]backup.Target) (diagnosticReport, error) {
	d := &c.diagnostics
	v := diagnosticReport{}
	if s.Role == "admin" {
		p := d.progress
		v.Progress = &p
	}
	add := func(group, name, state, msg, advice string, checked int64) {
		v.Checks = append(v.Checks, record{"group": group, "name": name, "state": state, "message": msg, "advice": advice, "checked": stamp(checked)})
	}
	reading := func(group, name string, t, ttl int64, ok bool, good, bad, fix string) {
		switch {
		case t == 0:
			add(group, name, "unknown", "未检查", "请运行相应巡检", 0)
		case t > at:
			add(group, name, "warning", "检查时间异常", "核对系统时钟", t)
		case !ok:
			add(group, name, "failed", bad, fix, t)
		case at-t > ttl:
			add(group, name, "warning", "上次通过，结果已过期", "请重新检查", t)
		default:
			add(group, name, "ok", good, "", t)
		}
	}
	if d.heartbeat == 0 && at-c.opened > 60 {
		add("system", "调度心跳", "failed", "启动后未收到心跳", "检查服务日志、调度器和控制库", 0)
	} else {
		reading("system", "调度心跳", d.heartbeat, 60, at-d.heartbeat <= 60, "最近一轮调度已提交", "超过 60 秒未更新", "检查服务负载、挂载和调度日志")
	}
	reading("system", "rsync", d.localAt, 7200, d.rsync, "版本命令执行成功", "依赖不可用", "检查 /usr/bin/rsync 安装及服务账号执行权限")
	reading("system", "主池身份", d.localAt, 7200, d.pool, "目录、标识与锁定位置一致", "主池不可用或身份不符", "核对存储挂载和仓库标识，避免重新初始化")
	reading("system", "控制库", d.localAt, 7200, d.db, "快速检查与外键检查通过", "检查失败或超时", "检查磁盘与 SQLite 日志，保留现场并核对控制库备份")

	for _, vol := range []struct {
		name  string
		value backup.Volume
	}{{"主池", cap.Pool}, {"控制目录", cap.Control}} {
		state, msg, fix := vol.value.Status, vol.value.Message, ""
		switch state {
		case "ok":
			msg = "容量未触发预警"
		case "warning":
			fix = "核对增长趋势和保留规则，安排扩容"
		case "blocked":
			state = "failed"
			fix = "检查空间与 inode 使用量，释放空间或扩容后复查"
		default:
			state = "unknown"
			fix = "检查挂载与读取权限"
		}
		add("capacity", vol.name, state, msg, fix, at)
	}
	for _, h := range hosts {
		if h["configChanged"] == "1" {
			add("source", h["name"], "failed", "来源配置缺失或变更", "核对已登记来源与当前配置", at)
			continue
		}
		t, e := strconv.ParseInt(h["checked"], 10, 64)
		if e != nil {
			return v, e
		}
		reading("source", h["name"], t, 900, h["probe"] == "连接正常", "连接正常", h["probe"], sourceAdvice)
	}
	if s.Role == "admin" {
		for _, id := range slices.Sorted(maps.Keys(targets)) {
			target := targets[id]
			if target.ID == "" {
				add("target", id, "unknown", "尚未登记", "请在存储池页面核对并登记", 0)
				continue
			}
			r := d.targets[id]
			if r.fingerprint != target.Fingerprint() {
				r = targetReading{}
			}
			reading("target", id, r.checked, 900, r.ok, targetOK, targetFailure, targetAdvice)
		}
		if c.control.dir == "" {
			add("system", "控制库备份", "warning", "未配置每日备份", "配置独立备份目录和密钥并验证恢复", 0)
		} else {
			rows, e := c.db.Query("SELECT coalesce((SELECT at FROM activity WHERE actor='@worker' AND action='控制备份完成' ORDER BY seq DESC LIMIT 1),0),i.message,coalesce(i.at,0) FROM (SELECT 1) LEFT JOIN alarms i ON i.job='@system' AND i.kind='control' ")
			if e != nil {
				return v, e
			}
			last, e := strconv.ParseInt(rows[0][0], 10, 64)
			if e != nil {
				return v, e
			}
			alarmAt, e := strconv.ParseInt(rows[0][2], 10, 64)
			if e != nil {
				return v, e
			}
			if rows[0][1] != "" {
				add("system", "控制库备份", "failed", rows[0][1], "核对独立密钥、目录和空间，保留异常文件，等待重新校验或生成", alarmAt)
			} else if last == 0 {
				add("system", "控制库备份", "unknown", "暂无成功记录", "核对每日控制备份配置和运行日志", 0)
			} else {
				reading("system", "控制库备份", last, 26*3600, at-last <= 26*3600, "近期有成功记录", "超过 26 小时未完成", "核对控制备份目录、空间和密钥")
			}
		}
	}
	return v, nil
}
