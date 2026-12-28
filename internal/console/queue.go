package console

import (
	"alinkbackup/internal/backup"
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func (c *Console) event(id, msg string) error {
	return c.db.Exec("INSERT INTO events(run,at,message) VALUES(?,unixepoch(),?)", id, msg)
}
func (c *Console) finish(id, state, msg string) error {
	if err := c.db.Exec("UPDATE queue SET state=?,phase=?,ended=unixepoch() WHERE id=?", state, msg, id); err != nil {
		return err
	}
	if state == "succeeded" {
		if err := c.db.Exec(`INSERT INTO run_metrics(run,entries,bytes) SELECT id,entries,bytes FROM snapshots WHERE id=?
  ON CONFLICT(run) DO UPDATE SET entries=excluded.entries,bytes=excluded.bytes`, id); err != nil {
			return err
		}
	}
	if err := c.event(id, msg); err != nil {
		return err
	}
	return auditResult(c.db, "@worker", state, id, state)
}

var errTriggerBlocked = errors.New("任务或前置备份正在取消，或前置备份未成功，请等待当前任务结束后重试")

// Caller holds mu and a short control transaction.
func (c *Console) enqueue(job, actor, request string) (string, error) {
	return c.enqueueAttempt(job, actor, request, false)
}
func (c *Console) enqueueAttempt(job, actor, request string, retry bool) (string, error) {
	if request != "" {
		rows, err := c.db.Query("SELECT run FROM requests WHERE actor=? AND job=? AND key=?", actor, job, request)
		if err != nil {
			return "", err
		}
		if len(rows) > 0 {
			return rows[0][0], nil
		}
	}
	rows, err := c.db.Query("SELECT id,state FROM queue WHERE job=? AND state IN ('queued','running','canceling')", job)
	if err != nil {
		return "", err
	}
	id, action := token(), "加入队列"
	if len(rows) > 0 {
		switch rows[0][1] {
		case "canceling":
			return "", errTriggerBlocked
		case "queued":
			// A queued descendant is still bound to its original attempts,
			// even after a different attempt of the prerequisite starts.
			blocked, err := c.db.Query(`WITH RECURSIVE deps(id) AS (
              SELECT previous FROM run_flows WHERE run=?
              UNION SELECT previous FROM run_flows JOIN deps ON run=deps.id)
              SELECT 1 FROM deps JOIN queue USING(id)
              WHERE state IN ('canceling','canceled','failed') LIMIT 1`, rows[0][0])
			if err != nil {
				return "", err
			}
			if len(blocked) > 0 {
				return "", errTriggerBlocked
			}
		}
		id, action = rows[0][0], "合并触发"
	} else {
		if err = c.db.Exec("INSERT INTO queue(id,job,actor,created,state,phase) VALUES(?,?,?,unixepoch(),'queued','等待执行')", id, job, actor); err != nil {
			return "", err
		}
		if !retry {
			if err = c.db.Exec("INSERT INTO run_options SELECT ?,body FROM plan_options WHERE job=?", id, job); err != nil {
				return "", err
			}
			if err = c.bindFlow(id, job, actor); err != nil {
				return "", err
			}
		}
	}
	if request != "" {
		if err = c.db.Exec("INSERT INTO requests VALUES(?,?,?,?)", actor, job, request, id); err != nil {
			return "", err
		}
	}
	if err = c.event(id, action); err != nil {
		return "", err
	}
	return id, audit(c.db, actor, action, id)
}

func (c *Console) schedule(at int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	err := c.db.Transaction(func() error {
		if err := c.scheduleDrills(at); err != nil {
			return err
		}
		if err := c.due(at, ""); err != nil {
			return err
		}
		if err := c.monitorFreshness(at, ""); err != nil {
			return err
		}
		if err := c.monitorReplicas(at, ""); err != nil {
			return err
		}
		if err := c.scheduleMaintenanceNotices(at); err != nil {
			return err
		}
		return c.scheduleReminders(at)
	})
	if err == nil {
		c.diagnostics.heartbeat = at
	}
	return err
}

// Consume due slots before finishing a fast manual run, even between timer ticks.
// The queue state and schedule cursor change in the same transaction.
func (c *Console) due(at int64, job string) error {
	rows, err := c.db.Query("SELECT id,cron,zone,due FROM plans WHERE due>0 AND due<=? AND (?='' OR id=?)", stamp(at), job, job)
	if err != nil || len(rows) == 0 {
		return err
	}
	queued := false
	for _, r := range rows {
		p, err := parsePlan(r[1], r[2])
		if err != nil {
			return err
		}
		due, err := strconv.ParseInt(r[3], 10, 64)
		if err != nil {
			return err
		}
		n := 0
		for due <= at {
			n++
			due, err = p.next(time.Unix(due, 0))
			if err != nil {
				return err
			}
		}
		// A prerequisite can reject a new trigger after descendants were
		// inserted. Keep this slot due and let independent jobs proceed.
		if err = c.db.Exec("SAVEPOINT due_slot"); err != nil {
			return err
		}
		id, err := c.enqueue(r[0], "@timer", "")
		deferred := errors.Is(err, errTriggerBlocked)
		if deferred {
			err = c.db.Exec("ROLLBACK TO due_slot")
		}
		if err != nil {
			return err
		}
		if err = c.db.Exec("RELEASE due_slot"); err != nil {
			return err
		}
		// Deferred and queued slots both count toward the start deadline.
		// Only a merge into an already running backup covers the slot.
		if err = c.db.Exec(`UPDATE plan_freshness SET pending_due=? WHERE job=? AND pending_due=0
 AND NOT EXISTS(SELECT 1 FROM queue WHERE id=? AND started IS NOT NULL)`, r[3], r[0], id); err != nil {
			return err
		}
		if deferred {
			continue
		}
		queued = true
		if n > 1 {
			if err = c.event(id, fmt.Sprintf("合并 %d 个到期时段", n)); err != nil {
				return err
			}
		}
		if err = c.db.Exec("UPDATE plans SET due=? WHERE id=?", stamp(due), r[0]); err != nil {
			return err
		}
	}
	if queued {
		c.notify()
	}
	return nil
}

func (c *Console) timer(ctx context.Context) error {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		// This timer runs independently of long transfers and scrubs.
		capacity := c.store.Capacity()
		warnings := []string{}
		if msg := capacity.Warning(); msg != "" {
			warnings = append(warnings, msg)
		}
		volumes := c.store.AdditionalCapacity()
		for _, name := range c.store.PrimaryNames() {
			if msg := volumes[name].Message; msg != "" {
				warnings = append(warnings, "主池 "+name+" · "+msg)
			}
		}
		c.mu.Lock()
		if err := c.trimEvents(now()); err != nil {
			log.Print("运行事件清理失败 ", err)
		}
		if e := c.sampleCapacity(now(), capacity, volumes); e != nil {
			if !c.sampleError {
				log.Print("无法记录容量趋势 ", e)
			}
			c.sampleError = true
		}
		err := backup.Alarm(c.db, "@system", "capacity", strings.Join(warnings, " / "))
		c.mu.Unlock()
		if err != nil {
			return err
		}
		if err := c.schedule(now()); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			c.notify()
		}
	}
	return nil
}

// Do not expose paths, credentials, file names or untrusted remote output.
func reason(err error) string {
	if e := backup.PrimaryFailure(err); e != nil {
		return e.Error()
	}
	if e := backup.CapacityError(err); e != nil {
		return e.Error()
	}
	if e := backup.DatabaseFailure(err); e != nil {
		return e.Error()
	}
	for _, e := range []error{backup.ErrVM, backup.ErrExpired, backup.ErrDuplicate, backup.ErrIncomplete, backup.ErrMismatch, backup.ErrSMB, backup.ErrWinTicket, backup.ErrWinManifest, backup.ErrWinChanged, backup.ErrWinUnsafe} {
		if errors.Is(err, e) {
			return e.Error()
		}
	}
	var exit *exec.ExitError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "执行超时"
	case errors.Is(err, syscall.ENOSPC):
		return "存储空间不足"
	case errors.Is(err, os.ErrPermission):
		return "访问被拒绝，请检查权限"
	case errors.As(err, &exit):
		if exit.ExitCode() < 0 {
			return "rsync 进程异常终止，请检查系统日志和资源占用"
		}
		if label := connectionFailure(err); label != "" {
			return label
		}
		if strings.Contains(err.Error(), "Permission denied") {
			return "SSH 或源目录访问被拒绝"
		}
		switch exit.ExitCode() {
		case 23:
			return "rsync 退出码 23，部分文件或属性未能传输，请检查读取权限和文件系统支持"
		case 24:
			return "rsync 退出码 24，传输期间有源文件消失，请在来源稳定后重试"
		case 30:
			return "rsync 退出码 30，传输超时，请检查网络和来源负载"
		case 35:
			return "rsync 退出码 35，连接超时，请检查网络和源端服务"
		}
		return fmt.Sprintf("rsync 退出码 %d，请检查网络和源端配置", exit.ExitCode())
	case strings.Contains(err.Error(), "源目录为空"):
		return "源目录为空，未发布版本"
	case strings.Contains(err.Error(), "暂停发布"):
		return "缺失条目超限，已暂停发布"
	default:
		return "执行失败，请检查来源、存储池与版本完整性"
	}
}

func (c *Console) worker(ctx context.Context) error {
	for ctx.Err() == nil {
		if err := c.maintenance(ctx, time.Now()); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return nil
		}
		more, err := c.runOne(ctx)
		if err == nil && !more && ctx.Err() == nil {
			more, err = c.runDrill(ctx)
		}
		if err != nil {
			return err
		}
		if !more {
			select {
			case <-ctx.Done():
				return nil
			case <-c.wake:
			}
		}
	}
	return nil
}

func (c *Console) runOne(parent context.Context) (bool, error) {
	c.mu.Lock()
	c.transfers.waiting[primaryLane] = false
	r, err := c.readyRun(time.Now())
	if err != nil || r == nil {
		c.mu.Unlock()
		return false, err
	}
	settings := c.settings.Values
	opts, err := c.readOptions("SELECT body FROM run_options WHERE run=?", r[0])
	if err != nil {
		c.mu.Unlock()
		return false, err
	}
	settings = effectivePlanSettings(settings, opts)
	if !c.transfers.claim(primaryLane, settings.Concurrency) {
		c.mu.Unlock()
		return false, nil
	}
	defer c.releaseTransfer(primaryLane)
	id := r[0]
	if err = c.db.Exec("INSERT INTO run_metrics(run,rate,hours) VALUES(?,?,?) ON CONFLICT(run) DO UPDATE SET rate=excluded.rate,hours=excluded.hours,estimate_exit=NULL,transfer_exit=NULL", id, strconv.Itoa(settings.RsyncKiB), strconv.Itoa(settings.BackupHours)); err != nil {
		c.mu.Unlock()
		return false, err
	}
	if err = c.db.Exec("UPDATE queue SET state='running',started=unixepoch(),phase='准备' WHERE id=?", id); err != nil {
		c.mu.Unlock()
		return false, err
	}
	ctx, cancel := context.WithTimeout(parent, time.Duration(settings.BackupHours)*time.Hour)
	ctx = backup.WithBandwidth(ctx, settings.RsyncKiB)
	c.cancel = cancel
	c.mu.Unlock()
	defer cancel()
	var progressErr error
	var failedStage string
	ctx = backup.ObserveRsync(ctx, func(stage string, code int) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if progressErr != nil {
			return
		}
		column, label := "transfer_exit", "传输"
		if stage == "estimate" {
			column, label = "estimate_exit", "估算"
		}
		if code != 0 {
			failedStage = stage
		}
		progressErr = c.db.Transaction(func() error {
			if e := c.db.Exec("UPDATE run_metrics SET "+column+"=? WHERE run=?", strconv.Itoa(code), id); e != nil {
				return e
			}
			return c.event(id, "rsync "+label+"退出码 "+strconv.Itoa(code))
		})
		if progressErr != nil {
			cancel()
		}
	})
	c.store.Progress = func(msg string) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if progressErr != nil || ctx.Err() != nil {
			return
		}
		progressErr = c.db.Transaction(func() error {
			if err := c.db.Exec("UPDATE queue SET phase=? WHERE id=?", msg, id); err != nil {
				return err
			}
			if stage := runStage(msg); stage != "" {
				if err := c.db.Exec(`INSERT INTO run_stages(run,stage,detail) VALUES(?,?,?)
 ON CONFLICT(run,stage) DO UPDATE SET detail=excluded.detail`, id, stage, msg); err != nil {
					return err
				}
			}
			if err := c.event(id, msg); err != nil {
				return err
			}
			return c.db.Exec("DELETE FROM events WHERE run=? AND seq <= (SELECT seq FROM events WHERE run=? ORDER BY seq DESC LIMIT 1 OFFSET 300)", id, id)
		})
		if progressErr != nil {
			cancel()
		}
	}
	src, err := c.source(r[2], r[3])
	if err == nil {
		_, err = c.store.BackupPlan(ctx, r[1], src, id, opts)
	} else {
		c.mu.Lock()
		e := backup.Alarm(c.db, r[1], "backup", "来源不可用，已冻结清理")
		c.mu.Unlock()
		if e != nil {
			return false, e
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cancel = nil
	if progressErr != nil {
		return false, progressErr
	}
	state, msg := "succeeded", "读回校验通过，版本已发布"
	if err != nil {
		state, msg = "failed", runFailure(err, failedStage)
		if errors.Is(ctx.Err(), context.Canceled) {
			if parent.Err() == nil {
				state, msg = "canceled", "已取消"
			} else {
				msg = "服务停止，备份中断"
			}
		}
		// An ambiguous publication must be reconciled before accepting more work.
		pending, e := c.db.Query("SELECT 1 FROM runs WHERE id=? AND state='running'", id)
		if e != nil {
			return false, e
		}
		if len(pending) > 0 {
			return false, fmt.Errorf("版本 %s 待重启对账", id)
		}
	}
	return true, c.db.Transaction(func() error {
		if err := c.due(now(), r[1]); err != nil {
			return err
		}
		if e := c.finish(id, state, msg); e != nil {
			return e
		}
		if e := c.monitorFreshness(now(), r[1]); e != nil {
			return e
		}
		if state == "failed" && src.Host != "" && ctx.Err() == nil && transientTransfer(err) {
			return c.retryBackup(id, r[1], failedStage)
		}
		return nil
	})
}

func timeoutLabel(stage string) string {
	if stage == "estimate" {
		return "容量估算超时"
	}
	return "传输超时"
}

func runFailure(err error, failedStage string) string {
	if failedStage == "estimate" && transientTransfer(err) {
		return timeoutLabel(failedStage) + "，请检查网络和来源负载"
	}
	return reason(err)
}

func transientTransfer(err error) bool {
	var e *exec.ExitError
	if !errors.As(err, &e) || (e.ExitCode() != 30 && e.ExitCode() != 35) || backup.CapacityError(err) != nil {
		return false
	}
	d := diagnostic(err.Error())
	return !d.has("Permission denied") && d.sshFailure() == ""
}

// Runs in the same transaction as the failed attempt. A new attempt gets
// its own publication ID, while the existing queue still handles cancellation.
func (c *Console) retryBackup(id, job, failedStage string) error {
	rows, err := c.db.Query("SELECT origin,attempt FROM backup_retries WHERE run=?", id)
	if err != nil {
		return err
	}
	root, number := id, 1
	if len(rows) > 0 {
		root = rows[0][0]
		number, err = strconv.Atoi(rows[0][1])
		if err != nil {
			return err
		}
		number++
	}
	flow, err := c.db.Query("SELECT retries FROM run_flows WHERE run=?", id)
	if err != nil {
		return err
	}
	limit := 2
	if len(flow) > 0 {
		limit, err = strconv.Atoi(flow[0][0])
		if err != nil {
			return err
		}
	}
	if number > limit {
		return nil
	}
	delay := []int{60, 300}[number-1] + rand.IntN(11)
	next, err := c.enqueueAttempt(job, "@retry", "", true)
	if err != nil {
		return err
	}
	if err = c.db.Exec("INSERT INTO run_options SELECT ?,body FROM run_options WHERE run=?", next, id); err != nil {
		return err
	}
	if err = c.inheritFlow(id, next); err != nil {
		return err
	}
	if err = c.db.Exec("INSERT INTO backup_retries VALUES(?,?,?,?)", next, root, strconv.Itoa(number), stamp(now()+int64(delay))); err != nil {
		return err
	}
	msg := fmt.Sprintf("%s，第 %d 次重试将在 %d 秒后到期", timeoutLabel(failedStage), number, delay)
	if err = c.db.Exec("UPDATE queue SET phase=? WHERE id=?", msg, next); err != nil {
		return err
	}
	return c.event(next, msg+" · 首次运行 "+root)
}
