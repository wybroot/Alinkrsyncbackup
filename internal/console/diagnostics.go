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
	catalog            string
	requests           chan string
	heartbeat, localAt int64
	rsync, pool, db    bool
	targets            map[string]targetReading
	progress           diagnosticProgress
}
type diagnosticProgress struct {
	Mode           string
	Running        bool
	Started, Ended int64
	Done, Total    int
	Error          string
}
type diagnosticReport struct {
	Checks   []record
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
		d.progress = diagnosticProgress{Mode: op, Started: now(), Running: true}
		d.requests <- op
	}, nil
}

func (c *Console) diagnosticWorker(ctx context.Context) {
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	// The hourly sweep is local. Remote checks require an explicit request.
	automatic := func() {
		c.mu.Lock()
		if c.diagnostics.progress.Running {
			c.mu.Unlock()
			return
		}
		c.diagnostics.progress = diagnosticProgress{Mode: "auto", Started: now(), Running: true}
		c.mu.Unlock()
		c.runDiagnostics(ctx, false)
	}
	automatic()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			automatic()
		case mode := <-c.diagnostics.requests:
			c.runDiagnostics(ctx, mode == "connections")
		}
	}
}

func (c *Console) runDiagnostics(ctx context.Context, connections bool) {
	d := &c.diagnostics
	var hosts [][]string
	var targets map[string]backup.Target
	var err error
	c.mu.Lock()
	if connections {
		hosts, err = c.db.Query("SELECT id,fingerprint FROM hosts ORDER BY id")
		targets = maps.Clone(c.targets)
		for id, t := range targets {
			if t.ID == "" {
				delete(targets, id)
			}
		}
	}
	d.progress.Total = 3 + len(hosts) + len(targets)
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if err != nil {
			d.progress.Error = "部分结果无法读取或保存，请检查控制库"
		}
		if ctx.Err() != nil {
			d.progress.Error = "巡检已中断"
		}
		d.progress.Running = false
		d.progress.Ended = now()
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
	c.mu.Lock()
	d.localAt, d.rsync, d.pool, d.db = now(), rsync, pool, db
	d.progress.Done++
	c.mu.Unlock()
	for _, h := range hosts {
		if ctx.Err() != nil {
			return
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
		msg := "连接正常"
		if e != nil {
			msg = reason(e)
		}
		c.mu.Lock()
		if e = c.db.Exec("UPDATE hosts SET probe=?,checked=unixepoch() WHERE id=? AND fingerprint=?", msg, h[0], h[1]); e != nil {
			err = e
		}
		d.progress.Done++
		c.mu.Unlock()
	}
	for _, id := range slices.Sorted(maps.Keys(targets)) {
		if ctx.Err() != nil {
			return
		}
		t := targets[id]
		check, cancel = context.WithTimeout(ctx, 20*time.Second)
		ok := t.CheckIdentity(check) == nil
		cancel()
		if ctx.Err() != nil {
			return
		}
		c.mu.Lock()
		d.targets[id] = targetReading{t.Fingerprint(), now(), ok}
		d.progress.Done++
		c.mu.Unlock()
	}
}

// Cached probes never grant write authorization or mark a destination selectable.
func (c *Console) diagnosticView(s session, result map[string]any, at int64) (diagnosticReport, error) {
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
	cap := result["capacity"].(backup.Capacity)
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
	for _, h := range result["hosts"].([]record) {
		if h["configChanged"] == "1" {
			add("source", h["name"], "failed", "来源配置缺失或变更", "核对已登记来源与当前配置", at)
			continue
		}
		t, e := strconv.ParseInt(h["checked"], 10, 64)
		if e != nil {
			return v, e
		}
		reading("source", h["name"], t, 900, h["probe"] == "连接正常", "连接正常", h["probe"], "核对来源可用性、访问权限和连接配置")
	}
	if s.Role == "admin" {
		for _, id := range slices.Sorted(maps.Keys(c.targets)) {
			target := c.targets[id]
			if target.ID == "" {
				add("target", id, "unknown", "尚未登记", "请在存储池页面核对并登记", 0)
				continue
			}
			r := d.targets[id]
			if r.fingerprint != target.Fingerprint() {
				r = targetReading{}
			}
			reading("target", id, r.checked, 900, r.ok, "池标识读回一致", "无法读取或标识不匹配", "核对目标网络、凭据、挂载和池标识")
		}
		if c.control.dir == "" {
			add("system", "控制库备份", "warning", "未配置每日备份", "配置独立备份目录和密钥并验证恢复", 0)
		} else {
			rows, e := c.db.Query("SELECT coalesce(max(at),0) FROM activity WHERE actor='@worker' AND action='控制备份完成'")
			if e != nil {
				return v, e
			}
			last, e := strconv.ParseInt(rows[0][0], 10, 64)
			if e != nil {
				return v, e
			}
			if last == 0 {
				add("system", "控制库备份", "unknown", "暂无成功记录", "核对每日控制备份配置和运行日志", 0)
			} else {
				reading("system", "控制库备份", last, 26*3600, at-last <= 26*3600, "近期有成功记录", "超过 26 小时未完成", "核对控制备份目录、空间和密钥")
			}
		}
	}
	return v, nil
}
