package console

import (
	"alinkbackup/internal/backup"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

func (c *Console) ConfigureTargets(path string) error {
	return c.ConfigureStorage(path, "")
}
func (c *Console) ConfigureStorage(path, profiles string) error {
	targets := map[string]backup.Target{}
	var err error
	if path != "" {
		targets, err = backup.LoadTargets(path)
		if err != nil {
			return err
		}
	}
	c.targets = targets
	c.poolLabels = map[string]string{}
	if err = c.loadConnections(profiles); err != nil {
		return err
	}
	hasPools := false
	if c.db != nil && len(targets) > 0 {
		tables, e := c.db.Query("SELECT name FROM sqlite_master WHERE type='table' AND name='web_pools'")
		if e != nil {
			return e
		}
		hasPools = len(tables) > 0
	}
	seen := map[string]bool{}
	for name, t := range targets {
		if hasPools {
			// An ID copied from a remote marker is not proof that registration
			// finished. A pending reservation must resume under its original name.
			rows, e := c.db.Query("SELECT pool,fingerprint,label,ready,name FROM web_pools WHERE name=? OR (pool=? AND ready=0)", name, t.ID)
			if e != nil {
				return e
			}
			if len(rows) > 0 {
				if len(rows) != 1 || rows[0][4] != name {
					return errors.New("目标池登记尚未完成，请恢复原目标名称和配置后重试登记")
				}
				configuredID := t.ID
				t.ID = ""
				if rows[0][1] != t.Fingerprint() || configuredID != "" && configuredID != rows[0][0] {
					return errors.New("目标已绑定其他配置，请恢复原配置或换用新名称")
				}
				if rows[0][3] == "1" {
					t.ID = rows[0][0]
				}
				targets[name] = t
				c.poolLabels[name] = rows[0][2]
			}
		}
		if t.ID != "" {
			if seen[t.ID] {
				return errors.New("目标池标识不能重复")
			}
			seen[t.ID] = true
		}
		for other, d := range targets {
			if other != name && (d.Driver == "local" || d.Driver == "nas") && t.CheckPaths(d.Root) != nil {
				return errors.New("目标池目录不能重复或嵌套")
			}
		}
		if err = c.store.CheckTarget(t); err != nil {
			return err
		}
		for _, src := range c.sources {
			if err = t.CheckPaths(src.Local); err != nil {
				return err
			}
		}
	}
	c.probes = map[string]backup.ProbeResult{}
	c.probeTimes = map[string]int64{}
	c.probing = map[string]bool{}
	return nil
}
func (c *Console) probeTarget(w http.ResponseWriter, r *http.Request, s session, id string, in action) {
	register := r.Pattern == "POST /api/v1/targets/{id}/register"
	c.mu.Lock()
	t, ok := c.targets[id]
	if !ok || s.Role != "admin" {
		c.mu.Unlock()
		fail(w, 403, "无目标池管理权限")
		return
	}
	if c.probing[id] || register != (t.ID == "") {
		c.mu.Unlock()
		fail(w, 409, "目标正在探测或登记状态已变化，请刷新")
		return
	}
	label := strings.TrimSpace(in.Name)
	var reserved backup.PoolReservation
	if register {
		if in.Target != id || in.Token != t.Fingerprint() || label == "" || len(label) > 128 || strings.ContainsAny(label, "\r\n\x00") {
			c.mu.Unlock()
			fail(w, 409, "请核对目标配置和登记名称")
			return
		}
		err := c.db.Transaction(func() error {
			if e := c.db.Exec("INSERT INTO web_pools(name,pool,fingerprint,label) VALUES(?,?,?,?) ON CONFLICT(name) DO UPDATE SET label=excluded.label WHERE ready=0", id, token(), t.Fingerprint(), label); e != nil {
				return e
			}
			rows, e := c.db.Query("SELECT p.pool,coalesce(l.deadline,0) FROM web_pools p LEFT JOIN pending_pool_locks l ON l.pool=p.pool WHERE p.name=? AND p.fingerprint=? AND p.ready=0", id, t.Fingerprint())
			if e != nil {
				return e
			}
			if len(rows) != 1 {
				return errors.New("目标登记状态不一致")
			}
			reserved.ID = rows[0][0]
			reserved.LockUntil, e = strconv.ParseInt(rows[0][1], 10, 64)
			if e != nil {
				return e
			}
			return audit(c.db, s.Name, "开始登记目标池", id)
		})
		if err != nil {
			c.mu.Unlock()
			internal(w, err)
			return
		}
	}
	c.probing[id] = true
	delete(c.probes, id)
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	var report backup.ProbeResult
	var err error
	if register {
		reserved.SaveDeadline = func(deadline int64) error {
			c.mu.Lock()
			defer c.mu.Unlock()
			return c.db.Exec("INSERT OR REPLACE INTO pending_pool_locks(pool,deadline) VALUES(?,?)", reserved.ID, stamp(deadline))
		}
		report, err = t.Register(ctx, c.store.Pool, reserved)
	} else {
		report, err = t.Probe(ctx, false, c.store.Pool)
	}
	c.mu.Lock()
	delete(c.probing, id)
	c.probeTimes[id] = now()
	msg := "目标读写及清理测试通过"
	state := "succeeded"
	if err != nil {
		state = "failed"
		msg = "目标探测失败，请核对连接、池标识和读写权限"
		if failure := backup.RemoteFailure(err); failure != nil {
			msg = failure.Error()
		}
	} else if register {
		msg = "目标池登记及读回测试通过"
	} else if t.ObjectLockMode != "" {
		msg = "目标池标识、桶版本控制和对象锁配置核对通过"
	}
	dbErr := c.db.Transaction(func() error {
		if register && err == nil {
			if e := c.db.Exec("UPDATE web_pools SET ready=1 WHERE name=? AND pool=?", id, reserved.ID); e != nil {
				return e
			}
			if e := c.db.Exec("DELETE FROM pending_pool_locks WHERE pool=?", reserved.ID); e != nil {
				return e
			}
		}
		return auditResult(c.db, s.Name, msg, id, state)
	})
	if dbErr == nil && err == nil {
		if register {
			t.ID = reserved.ID
			c.targets[id] = t
			c.poolLabels[id] = label
		}
		c.probes[id] = report
	}
	c.mu.Unlock()
	if dbErr != nil {
		internal(w, dbErr)
		return
	}
	if err != nil {
		fail(w, 409, msg)
		return
	}
	send(w, record{"message": msg + " · " + report.Placement})
}

func (c *Console) selectable(id string) bool {
	t := c.targets[id]
	elapsed := now() - c.probeTimes[id]
	return t.ID != "" && c.probes[id].ID == t.ID && elapsed >= 0 && elapsed < 900
}

func (c *Console) newReplica(s session, job string, in action) (any, error) {
	t, ok := c.targets[in.Target]
	if s.Role != "admin" || !ok || !c.selectable(in.Target) || in.Token != "" && in.Token != t.ID {
		return nil, problem("请由管理员先测试目标池")
	}
	rows, err := c.db.Query("SELECT zone FROM plans WHERE id=?", job)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, problem("来源任务无效")
	}
	zone := rows[0][0]
	due, state := int64(0), "queued"
	if in.Cron != "" {
		p, e := parsePlan(in.Cron, zone)
		if e != nil {
			return nil, e
		}
		due, e = p.next(time.Now())
		if e != nil {
			return nil, e
		}
		state = "waiting"
	}
	id := token()
	recheck := "0"
	if in.Recheck {
		recheck = "1"
	}
	if err = c.db.Exec("INSERT INTO replicas(id,job,target,pool,config,cron,zone,due,recheck) VALUES(?,?,?,?,?,?,?,?,?)", id, job, in.Target, t.ID, t.Fingerprint(), in.Cron, zone, stamp(due), recheck); err != nil {
		return nil, err
	}
	// Include the latest ready point on creation. Future publications enqueue
	// atomically in Store.register, even while the destination is unreachable.
	err = c.queueLatest(id, state)
	if err != nil {
		return nil, err
	}
	return record{"id": id}, audit(c.db, s.Name, "创建复制任务 "+in.Target, id)
}

func (c *Console) replicaAction(s session, id, op string) error {
	if s.Role != "admin" || (op != "pause" && op != "resume") {
		return problem("无法修改复制任务")
	}
	rows, err := c.db.Query("SELECT target,config FROM replicas WHERE id=?", id)
	if err != nil {
		return err
	}
	if len(rows) != 1 {
		return problem("复制任务不存在")
	}
	flag, msg := "0", "暂停复制"
	if op == "resume" {
		if t, ok := c.targets[rows[0][0]]; !ok || t.Fingerprint() != rows[0][1] {
			return problem("目标池已变更")
		}
		flag, msg = "1", "恢复复制"
	}
	if err = c.db.Exec("UPDATE replicas SET enabled=? WHERE id=?", flag, id); err != nil {
		return err
	}
	if err = c.monitorReplicas(now(), id); err != nil {
		return err
	}
	return audit(c.db, s.Name, msg, id)
}

// Archive operations recheck their source binding before work starts. Do
// not invalidate it by queuing a whole-copy verification in the meantime.
// All callers alias the copies row as c.
const replicaInUse = `(EXISTS(SELECT 1 FROM archive_checks z WHERE z.copy=c.id AND z.state IN ('queued','running','canceling'))
 OR EXISTS(SELECT 1 FROM replica_restores z WHERE z.copy=c.id AND z.state IN ('queued','running'))
 OR EXISTS(SELECT 1 FROM restore_reviews v JOIN replica_restores z ON z.id=v.run
 WHERE z.copy=c.id AND v.state IN ('queued','running','canceling')))`

const replicaCheckBusy = `(` + replicaInUse + ` OR EXISTS(SELECT 1 FROM replica_cleanup x WHERE x.copy=c.id AND x.state IN ('waiting','deleting')))`

func (c *Console) copyAction(s session, id, op string, in action) error {
	rows, err := c.db.Query("SELECT p.host,c.state,c.origin,c.checked,c.replica,r.job,r.enabled FROM copies c JOIN replicas r ON c.replica=r.id JOIN plans p ON p.id=r.job WHERE c.id=?", id)
	if err != nil {
		return err
	}
	if len(rows) != 1 || !s.canRun() || !s.allowsJob(rows[0][0], rows[0][5]) {
		return problem("无操作权限")
	}
	state := rows[0][1]
	if state == "retiring" || state == "expired" {
		return problem("副本已进入清理流程")
	}
	if rows[0][6] != "1" && (op == "retry" || op == "verify") {
		return problem("复制任务已暂停，请先恢复复制")
	}
	next, msg := "queued", "重试原版本"
	switch op {
	case "verify":
		busy, e := c.db.Query("SELECT 1 FROM copies c WHERE c.id=? AND "+replicaCheckBusy, id)
		if e != nil {
			return e
		}
		if len(busy) > 0 {
			return problem("副本有恢复、目录复查、批量读回或清理任务，请完成后再复核")
		}
		if state != "succeeded" {
			return problem("只能复核已发布副本")
		}
		msg = "已申请副本复核"
	case "retry":
		if rows[0][3] != "0" {
			msg = "重新复核副本"
		}
		if state != "failed" && state != "waiting" {
			return problem("当前状态无法重试")
		}
	case "abandon":
		if s.Role != "admin" || in.Origin != rows[0][2] || state == "running" || state == "succeeded" || state == "abandoned" {
			return problem("无法放弃该版本")
		}
		next, msg = "abandoned", "已放弃复制并解除引用"
	default:
		return problem("未知操作")
	}
	if err = c.db.Exec("UPDATE copies SET state=?,phase=? WHERE id=?", next, msg, id); err != nil {
		return err
	}
	if err = c.monitorReplicas(now(), rows[0][4]); err != nil {
		return err
	}
	return audit(c.db, s.Name, msg, rows[0][2])
}

var errCopyFilter = errors.New("复制记录范围或分页参数无效")

func (c *Console) copyView(s session, out map[string]any, q url.Values) error {
	if s.Role == "admin" {
		targets := []record{}
		for id, t := range c.targets {
			row := record{"id": id, "type": t.Driver, "pool": t.ID, "status": "待探测"}
			if t.ObjectLockMode != "" {
				row["lockMode"] = t.ObjectLockMode
				row["lockDays"] = fmt.Sprint(t.ObjectLockDays)
			}
			row["label"] = c.poolLabels[id]
			row["checked"] = stamp(c.probeTimes[id])
			row["selectable"] = fmt.Sprint(c.selectable(id))
			if t.ID == "" {
				row["status"] = "待登记"
				row["token"] = t.Fingerprint()
			}
			if c.probeTimes[id] > 0 {
				row["status"] = "上次探测失败"
			} else if last := c.diagnostics.targets[id]; !last.ok && last.fingerprint == t.Fingerprint() {
				row["status"] = "巡检未确认池标识，请重新测试"
				row["checked"] = stamp(last.checked)
			}
			if c.probing[id] {
				row["status"] = "正在探测"
			}
			if p, ok := c.probes[id]; ok {
				row["status"] = p.Placement
				if !c.selectable(id) {
					row["status"] = "需重新测试 · " + p.Placement
				}
				if p.Total != nil {
					row["total"] = fmt.Sprint(*p.Total)
				}
				if p.Free != nil {
					row["free"] = fmt.Sprint(*p.Free)
				}
			}
			targets = append(targets, row)
		}
		sort.Slice(targets, func(i, j int) bool { return targets[i]["id"] < targets[j]["id"] })
		out["targets"] = targets
	}
	bindings, err := targetBindings(c.targets)
	if err != nil {
		return err
	}
	plans, err := c.replicaOverviewWithBindings(s.Scope, "", now(), bindings)
	if err != nil {
		return err
	}
	out["replicas"] = plans
	job, target := q.Get("copyJob"), q.Get("copyTarget")
	// Join the open incident directly so SQLite need not materialize the
	// readback_warnings view for the entire history before paging.
	const from = ` FROM copies c JOIN replicas r ON r.id=c.replica JOIN plans p ON p.id=r.job
 LEFT JOIN incidents w ON w.job=r.job AND w.kind='readback-'||c.id AND w.closed IS NULL`
	const details = `SELECT c.id,p.id,p.name,r.target,c.origin,c.data_time,c.digest,c.bytes,c.state,c.phase,c.attempts,c.checked,w.opened,r.enabled,` + replicaCheckBusy + `,` + copyUnavailable + ` AS unavailable` + from
	query := " WHERE " + jobScopeSQL
	args := []string{bindings, s.Scope}
	if job != "" {
		query += " AND p.id=?"
		args = append(args, job)
	}
	if target != "" {
		query += " AND r.target=?"
		args = append(args, target)
	}
	// The live summary prioritizes active and unhealthy copies. History uses
	// immutable copy IDs so retries cannot move rows across the cursor.
	before := q.Get("copyBefore")
	state := q.Get("copyState")
	switch state {
	case "":
		if before != "" {
			return errCopyFilter
		}
		// Rank only authorized IDs. Defer busy and drill eligibility checks
		// until the live page is known, then preserve the same display order.
		const order = " ORDER BY c.state='running' DESC,w.opened IS NOT NULL DESC,c.state='failed' DESC,c.id DESC"
		query = " WHERE c.id IN (SELECT c.id" + from + query + order + " LIMIT 200)" + order
	case "all":
	case "failed":
		query += " AND c.state='failed'"
	case "warning":
		query += " AND w.opened IS NOT NULL"
	case "pending":
		query += " AND c.state IN ('waiting','queued','running')"
	case "verified":
		query += " AND c.state='succeeded' AND c.checked>0 AND unavailable=''"
	default:
		return errCopyFilter
	}
	if state != "" {
		if before != "" {
			cursor, e := backfillCursor(before)
			if e != nil {
				return errCopyFilter
			}
			query += " AND c.id<?"
			args = append(args, cursor)
		}
		query += " ORDER BY c.id DESC LIMIT 101"
	}
	rows, err := c.records("id job name target origin dataTime digest bytes state phase attempts checked warningSince enabled busy unavailable", details+query, args...)
	if err != nil {
		return err
	}
	if state != "" && len(rows) > 100 {
		rows = rows[:100]
		out["nextCopy"] = rows[99]["id"]
	}
	out["copies"] = rows
	return nil
}

func (c *Console) releaseCopies(at time.Time) error {
	rows, err := c.db.Query("SELECT id,cron,zone FROM replicas WHERE enabled=1 AND due>0 AND due<=?", stamp(at.Unix()))
	if err != nil || len(rows) == 0 {
		return err
	}
	return c.db.Transaction(func() error {
		for _, r := range rows {
			plan, err := parsePlan(r[1], r[2])
			if err != nil {
				return err
			}
			due, err := plan.next(at)
			if err != nil {
				return err
			}
			if err = c.db.Exec("UPDATE copies SET state='queued' WHERE replica=? AND state='waiting'", r[0]); err != nil {
				return err
			}
			if err = c.db.Exec("UPDATE replicas SET due=? WHERE id=?", stamp(due), r[0]); err != nil {
				return err
			}
		}
		return nil
	})
}

func (c *Console) copyWorker(ctx context.Context) error {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		more, err := c.restoreArchiveOne(ctx)
		if err == nil && !more && ctx.Err() == nil {
			more, err = c.cleanupOne(ctx)
		}
		if err == nil && !more && ctx.Err() == nil {
			more, err = c.copyOne(ctx)
		}
		if err == nil && !more && ctx.Err() == nil {
			more, err = c.reviewOne(ctx)
		}
		if err == nil && !more && ctx.Err() == nil {
			more, err = c.checkArchiveOne(ctx)
		}
		if err == nil && !more && ctx.Err() == nil {
			more, err = c.runDrillLane(ctx, copyLane)
		}
		if err != nil {
			return err
		}
		if !more {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
			}
		}
	}
	return nil
}
func (c *Console) copyOne(parent context.Context) (bool, error) {
	c.mu.Lock()
	c.transfers.waiting[copyLane] = false
	if err := c.releaseCopies(time.Now()); err != nil {
		c.mu.Unlock()
		return false, err
	}
	filter, args, err := c.maintenanceFilter(now(), false, true)
	if err != nil {
		c.mu.Unlock()
		return false, err
	}
	rows, err := c.db.Query(`SELECT c.id,c.origin,r.job,c.digest,r.target,r.config,b.status,b.digest,c.checked,c.replica,c.bytes,c.state,EXISTS(SELECT 1 FROM replica_differences WHERE id=c.id),c.attempts,c.data_time
 FROM copies c JOIN replicas r ON r.id=c.replica LEFT JOIN snapshots b ON b.id=c.origin
 WHERE r.enabled=1 AND NOT `+replicaCheckBusy+` AND (c.state='queued' OR (r.recheck=1 AND c.state='succeeded' AND c.checked<=unixepoch()-86400*coalesce((SELECT days FROM inspection_plans WHERE job=r.job AND replica=r.id),30))) `+filter+` ORDER BY c.state='queued' DESC,c.checked,c.id LIMIT 1`, args...)
	if err != nil || len(rows) == 0 {
		c.mu.Unlock()
		return false, err
	}
	settings := c.settings.Values
	if !c.transfers.claim(copyLane, settings.Concurrency) {
		c.mu.Unlock()
		return false, nil
	}
	defer c.releaseTransfer(copyLane)
	row := rows[0]
	id, origin, job, target := row[0], row[1], row[2], row[4]
	t, ok := c.targets[target]
	inspection := ""
	err = c.db.Transaction(func() error {
		if row[8] != "0" {
			inspection = token()
			reason := "申请或重试"
			if row[11] == "succeeded" {
				reason = "定期"
			}
			if e := c.startInspection(inspection, job, origin, row[9], target, row[3], row[10], reason); e != nil {
				return e
			}
		}
		if e := c.db.Exec("UPDATE copies SET state='running',phase='预检',attempts=attempts+1 WHERE id=?", id); e != nil {
			return e
		}
		return c.db.Exec(`INSERT INTO copy_attempts(copy,attempt,kind,started,rate,hours,state,phase)
 SELECT id,attempts,CASE WHEN checked>0 THEN 'verify' ELSE 'copy' END,unixepoch(),?,?,state,phase
 FROM copies WHERE id=?`, stamp(int64(settings.CopyKiB)), stamp(int64(settings.CopyHours)), id)
	})
	c.mu.Unlock()
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(parent, time.Duration(settings.CopyHours)*time.Hour)
	ctx = backup.WithBandwidth(ctx, settings.CopyKiB)
	defer cancel()
	var progressErr error
	var meter backup.StageProgress
	var pending backup.CopyProgress
	lastPhase := "预检"
	var read int64
	var lockPhase string
	var protectedUntil, lockedThrough int64
	progress := func(p backup.CopyProgress) {
		if inspection != "" {
			read = max(read, p.Done)
		}
		if p.ProtectedUntil > 0 {
			protectedUntil, lockedThrough = p.ProtectedUntil, p.LockedThrough
			lockPhase = p.Phase
		}
		lastPhase = meter.Update(p, time.Now())
		if lastPhase == "" {
			pending = p
			return
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if progressErr == nil {
			progressErr = c.db.Exec("UPDATE copies SET phase=? WHERE id=?", lastPhase, id)
			if progressErr == nil && inspection != "" {
				progressErr = c.inspectionProgress(inspection, p)
			}
			if progressErr != nil {
				cancel()
			}
		}
	}
	recovered := false
	size, sizeErr := strconv.ParseInt(row[10], 10, 64)
	point := backup.CopyPoint{ID: origin, Digest: row[3], DataTime: row[14], Bytes: size}
	switch {
	case !ok || t.Fingerprint() != row[5]:
		err = errors.New("目标配置已变更")
	case row[12] == "1" || sizeErr != nil || size < 0:
		err = errors.New("源版本与复制记录不一致")
	case row[8] != "0":
		err = t.Recheck(ctx, c.store.Config, job, point, progress)
	case row[6] != "ready" || row[7] != row[3]:
		err = errors.New("源版本已不可用")
	default:
		// A committed receipt can outlive the worker that uploaded it.
		if row[13] != "0" {
			progress(backup.CopyProgress{Phase: "核对目标发布记录"})
			recovered, err = t.ReconcileCopy(ctx, c.store.Config, job, point, progress)
		}
		if err == nil && !recovered {
			_, err = c.store.CopyPinned(ctx, t, job, point, progress)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if progressErr != nil {
		return false, progressErr
	}
	if lastPhase == "" {
		// A failed attempt can end between live updates. Keep the latest
		// counts without estimating the remaining time for a stopped copy.
		var summary backup.StageProgress
		lastPhase = summary.Update(pending, time.Now())
	}
	return true, c.db.Transaction(func() error {
		// I/O runs outside the writer transaction. Only acknowledge the exact
		// queue entry and target whose signed data was checked above.
		if err == nil {
			valid, e := c.db.Query(`SELECT 1 FROM copies c JOIN replicas r ON r.id=c.replica
 WHERE c.id=? AND c.state='running' AND c.origin=? AND c.digest=? AND c.data_time=? AND c.bytes=?
 AND c.replica=? AND r.job=? AND r.target=? AND r.config=? AND r.pool=?
 AND NOT EXISTS (SELECT 1 FROM replica_differences d WHERE d.id=c.id)`,
				id, point.ID, point.Digest, point.DataTime, row[10], row[9], job, target, row[5], t.ID)
			if e != nil {
				return e
			}
			if len(valid) != 1 {
				err = errors.New("源版本或复制记录在传输期间发生变化，请核对后重试")
			}
		}
		state, msg, checked := "succeeded", "目标逐文件读回通过，已发布", stamp(now())
		if recovered {
			msg = "目标已有副本，签名和逐文件读回通过，已补记成功"
		} else if row[8] != "0" {
			msg = "副本复核通过"
		}
		if err == nil && t.ObjectLockMode != "" {
			if protectedUntil <= now() || lockedThrough < protectedUntil {
				err = backup.ErrObjectLock
			} else {
				msg += " · " + lockPhase
			}
		}
		if err != nil {
			state, msg, checked = "failed", copyError(err), row[8]
			if checked != "0" {
				msg = "副本复核失败，" + msg
			}
			delete(c.probes, target)
			if parent.Err() != nil {
				state, msg = "queued", "服务停止，重启后核对"
			}
		}
		attemptState := state
		if state == "queued" {
			attemptState = "interrupted"
		}
		if e := c.db.Exec(`UPDATE copy_attempts SET ended=unixepoch(),state=?,result=?,phase=?
 WHERE copy=? AND attempt=(SELECT attempts FROM copies WHERE id=?)`,
			attemptState, msg, lastPhase, id, id); e != nil {
			return e
		}
		if err := c.db.Exec("UPDATE copies SET state=?,phase=?,checked=? WHERE id=?", state, msg, checked, id); err != nil {
			return err
		}
		if inspection != "" {
			if e := c.finishInspection(inspection, attemptState, msg, read); e != nil {
				return e
			}
		}
		if state == "succeeded" {
			if e := c.db.Exec(`INSERT INTO replica_copy_facts(copy,published,locked_through) VALUES(?,?,?)
 ON CONFLICT(copy) DO UPDATE SET locked_through=max(locked_through,excluded.locked_through)`, id, checked, stamp(lockedThrough)); e != nil {
				return e
			}
			// Keep the latest full-copy observation separate from the historical
			// maximum. A legacy maximum alone cannot prove whole-copy protection.
			if protectedUntil > 0 {
				if e := c.db.Exec(`INSERT INTO replica_lock_checks(copy,checked,protected_until) VALUES(?,?,?)
 ON CONFLICT(copy) DO UPDATE SET checked=excluded.checked,protected_until=excluded.protected_until`, id, checked, stamp(protectedUntil)); e != nil {
					return e
				}
			}
			if e := c.replicaBudget(row[9]); e != nil {
				return e
			}
		}
		if err := c.db.Exec("INSERT INTO copy_history(copy,result) VALUES(?,?)", id, msg); err != nil {
			return err
		}
		if e := c.monitorReplicas(now(), row[9]); e != nil {
			return e
		}
		return auditResult(c.db, "@replica", target+" "+msg, origin, attemptState)
	})
}
func copyError(err error) string {
	if failure := backup.RemoteFailure(err); failure != nil {
		return failure.Error()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "复制超时"
	}
	msg := err.Error()
	for _, prefix := range []string{"S3 Object Lock ", "条目 ", "多余条目", "分卷 ", "目标索引", "目标池标识", "目标配置", "目标可用空间", "源版本", "异地提交", "NAS ", "SFTP 主机"} {
		if strings.HasPrefix(msg, prefix) {
			return strings.SplitN(msg, ":", 2)[0]
		}
	}
	return "复制或目标核验失败，请检查连接、权限和容量"
}
