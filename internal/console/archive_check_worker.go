package console

import (
	"alinkbackup/internal/backup"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"
)

func (c *Console) checkPermission(row []string) (archivePreview, error) {
	roles, err := c.db.Query("SELECT role,scope FROM accounts WHERE name=? AND revision=?", row[2], row[3])
	if err != nil {
		return archivePreview{}, err
	}
	if len(roles) != 1 {
		return archivePreview{}, errArchiveChanged
	}
	p, err := c.archivePlan(session{Name: row[2], Role: roles[0][0], Scope: roles[0][1]}, row[1], row[4])
	if err != nil || scopeBinding(p.binding, row[7]) != row[5] {
		return archivePreview{}, errArchiveChanged
	}
	return p, nil
}

func (c *Console) finishCheck(row []string, state, msg string) error {
	return c.db.Transaction(func() error {
		if err := c.db.Exec("UPDATE archive_checks SET state=?,phase=?,ended=unixepoch() WHERE id=?", state, msg, row[0]); err != nil {
			return err
		}
		return auditResult(c.db, row[2], "副本批量读回 "+row[0]+" · "+msg, row[6], state)
	})
}

func (c *Console) checkArchiveOne(parent context.Context) (bool, error) {
	c.mu.Lock()
	filter, args, err := c.maintenanceFilter(now(), false, true)
	if err != nil {
		c.mu.Unlock()
		return false, err
	}
	rows, err := c.db.Query(`SELECT z.id,z.copy,z.actor,z.revision,z.destination,z.binding,c.origin,z.items
 FROM archive_checks z JOIN copies c ON c.id=z.copy JOIN replicas r ON r.id=c.replica
 WHERE z.state='queued'`+filter+" ORDER BY z.rowid LIMIT 1", args...)
	if err != nil || len(rows) == 0 {
		c.mu.Unlock()
		return false, err
	}
	row := rows[0]
	p, err := c.checkPermission(row)
	var items []backup.ArchiveCheckItem
	if err != nil || json.Unmarshal([]byte(row[7]), &items) != nil || len(items) == 0 {
		err = c.finishCheck(row, "failed", "授权、副本或文件清单已变化，请重新预览")
		c.mu.Unlock()
		return true, err
	}
	settings := c.settings.Values
	c.transfers.waiting[copyLane] = false
	if !c.transfers.claim(copyLane, settings.Concurrency) {
		c.mu.Unlock()
		return false, nil
	}
	defer c.releaseTransfer(copyLane)
	if err = c.db.Exec("UPDATE archive_checks SET state='running',phase='核对目标池和签名清单' WHERE id=?", row[0]); err != nil {
		c.mu.Unlock()
		return false, err
	}
	target := c.targets[p.Pool]
	ctx, cancel := context.WithTimeout(parent, time.Duration(settings.CopyHours)*time.Hour)
	defer cancel()
	if c.checkCancels == nil {
		c.checkCancels = map[string]context.CancelFunc{}
	}
	c.checkCancels[row[0]] = cancel
	c.mu.Unlock()

	passed, failed, saved := 0, 0, 0
	// Checkpoint large selections every batch and during slower reads. A
	// normal cancellation flushes the completed prefix before closing the run.
	var lastSave time.Time
	saveFiles := func() error {
		done := passed + failed
		if done == saved {
			return nil
		}
		raw, e := json.Marshal(items)
		if e != nil {
			return e
		}
		phase := fmt.Sprintf("已读回 %d/%d 个文件", done, len(items))
		if e = c.db.Exec("UPDATE archive_checks SET items=?,passed=?,failed=?,phase=CASE WHEN state='canceling' THEN phase ELSE ? END WHERE id=?", string(raw), strconv.Itoa(passed), strconv.Itoa(failed), phase, row[0]); e != nil {
			return e
		}
		saved = done
		lastSave = time.Now()
		return nil
	}
	progress := func() error {
		item := items[passed+failed]
		if item.State == "passed" {
			passed++
		} else {
			failed++
		}
		done := passed + failed
		boundary := done%backup.ArchiveCheckBatchSize == 0
		if !boundary && len(items) > backup.ArchiveCheckBatchSize && time.Since(lastSave) < time.Second {
			return ctx.Err()
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if e := saveFiles(); e != nil {
			return e
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if boundary && done < len(items) {
			_, e := c.checkPermission(row)
			return e
		}
		return nil
	}
	var readParts, readBytes int64
	var last time.Time
	saveStats := func() error {
		return c.db.Exec("UPDATE archive_check_stats SET read_parts=?,read_bytes=? WHERE run=?", stamp(readParts), stamp(readBytes), row[0])
	}
	onPart := func(size int64) error {
		readParts++
		readBytes += size
		if time.Since(last) < time.Second {
			return nil
		}
		last = time.Now()
		c.mu.Lock()
		defer c.mu.Unlock()
		return saveStats()
	}
	runErr := c.store.CheckReplicaFiles(backup.WithBandwidth(ctx, settings.CopyKiB), target, p.version, items, progress, onPart)
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.checkCancels, row[0])
	if err = saveFiles(); err != nil {
		return true, err
	}
	if err = saveStats(); err != nil {
		return true, err
	}
	state, err := c.db.Query("SELECT state FROM archive_checks WHERE id=?", row[0])
	if err != nil {
		return true, err
	}
	if len(state) == 1 && state[0][0] == "canceling" {
		return true, c.finishCheck(row, "canceled", "用户取消，保留已完成明细")
	}
	if ctx.Err() != nil {
		return true, c.finishCheck(row, "interrupted", "读回中断或超时")
	}
	if _, err = c.checkPermission(row); err != nil {
		return true, c.finishCheck(row, "failed", "副本或授权已变化，结果未确认")
	}
	if runErr != nil || passed+failed != len(items) {
		return true, c.finishCheck(row, "failed", "读回未确认，请检查目标池、清单及任务记录")
	}
	if failed > 0 {
		return true, c.finishCheck(row, "failed", fmt.Sprintf("%d 个文件读回失败", failed))
	}
	return true, c.finishCheck(row, "succeeded", "所选文件全部读回通过")
}
