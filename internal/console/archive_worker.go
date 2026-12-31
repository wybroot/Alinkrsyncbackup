package console

import (
	"alinkbackup/internal/backup"
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"
)

var errArchiveChanged = errors.New("恢复授权、目标或副本已变化")

// Check the persisted account revision at dispatch and again just before
// publication. A queued restore can outlive the browser session.
func (c *Console) authorizeArchive(row []string) (archivePreview, error) {
	active, err := c.workSession(row[2], row[3])
	if err != nil {
		return archivePreview{}, err
	}
	p, err := c.archivePlan(active, row[1], row[4])
	if err != nil {
		return archivePreview{}, errArchiveChanged
	}
	p.bindWarning()
	raw, e := c.db.Query("SELECT scope FROM replica_restore_details WHERE run=?", row[0])
	if e != nil {
		return archivePreview{}, e
	}
	scope := "null"
	if len(raw) > 0 {
		scope = raw[0][0]
	}
	if scopeBinding(p.binding, scope) != row[5] || json.Unmarshal([]byte(scope), &p.Scope) != nil || p.Scope != nil && len(p.Scope.Paths) == 0 {
		return archivePreview{}, errArchiveChanged
	}
	return p, nil
}

func (c *Console) finishArchive(row []string, result backup.ArchiveResult, runErr error) error {
	state, msg := result.State, "已恢复并逐文件读回通过"
	run := c.archiveRuns[row[0]]
	if run != nil && run.stopping && runErr != nil {
		state, msg = "stopped", "用户已停止，未发布隔离目录"
	} else if runErr != nil {
		state, msg = "failed", "恢复失败，请核对副本完整性、目标空间和目录权限"
		switch {
		case errors.Is(runErr, backup.ErrRestoreStageChanged):
			msg = backup.ErrRestoreStageChanged.Error()
		case errors.Is(runErr, backup.ErrRestorePublishedChanged):
			msg = backup.ErrRestorePublishedChanged.Error()
		case errors.Is(runErr, backup.ErrRestoreSync):
			msg = backup.ErrRestoreSync.Error()
		case errors.Is(runErr, errArchiveChanged):
			msg = errArchiveChanged.Error()
		case errors.Is(runErr, backup.ErrArchiveSpace):
			msg = backup.ErrArchiveSpace.Error()
		case errors.Is(runErr, backup.ErrArchiveDestination):
			msg = backup.ErrArchiveDestination.Error()
		case errors.Is(runErr, backup.ErrReplicaVerify):
			msg = backup.ErrReplicaVerify.Error()
		case errors.Is(runErr, context.Canceled), errors.Is(runErr, context.DeadlineExceeded):
			state, msg = "interrupted", "恢复中断或超时，请核对隔离目录"
		}
	} else if state == "partial" {
		msg = "已发布，部分属性有差异或链接被跳过"
	}
	return c.saveArchiveOutcome(archiveRestoreWork, row[0], func() error {
		if err := c.db.Exec("UPDATE replica_restores SET state=?,phase=?,ended=unixepoch(),restored=?,warnings=? WHERE id=?", state, msg, strconv.Itoa(result.Restored), strconv.Itoa(len(result.Warnings)), row[0]); err != nil {
			return err
		}
		if run != nil {
			raw, err := json.Marshal(run.stats)
			if err != nil {
				return err
			}
			if err = c.db.Exec("INSERT INTO replica_restore_progress(run,body) VALUES(?,?)", row[0], string(raw)); err != nil {
				return err
			}
		}
		if err := c.saveArchiveResult(row[0], result, runErr); err != nil {
			return err
		}
		return auditResult(c.db, row[2], "副本隔离恢复 "+row[0]+" · "+msg, row[6], state)
	})
}

// Runs on the copy worker. No filesystem or remote reads under c.mu.
func (c *Console) restoreArchiveOne(parent context.Context) (bool, error) {
	c.mu.Lock()
	filter, args, err := c.maintenanceFilter(now(), false, true)
	if err != nil {
		c.mu.Unlock()
		return false, err
	}
	rows, err := c.db.Query(`SELECT z.id,z.copy,z.actor,z.revision,z.destination,z.binding,c.origin
 FROM replica_restores z JOIN copies c ON c.id=z.copy JOIN replicas r ON r.id=c.replica
 WHERE z.state='queued'`+filter+" ORDER BY z.rowid LIMIT 1", args...)
	if err != nil || len(rows) == 0 {
		c.mu.Unlock()
		return false, err
	}
	row := rows[0]
	p, err := c.authorizeArchive(row)
	if err != nil {
		err = c.finishArchive(row, backup.ArchiveResult{}, err)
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
	dest, target := c.destinations[p.Destination], c.targets[p.Pool]
	err = c.db.Exec("UPDATE replica_restores SET state='running',phase='核对目标池、签名清单和可用空间' WHERE id=?", row[0])
	if err != nil {
		c.mu.Unlock()
		return false, err
	}
	ctx, cancel := context.WithTimeout(parent, time.Duration(settings.CopyHours)*time.Hour)
	defer cancel()
	run := &archiveRun{cancel: cancel, stats: archiveProgress{Started: now()}}
	if c.archiveRuns == nil {
		c.archiveRuns = map[string]*archiveRun{}
	}
	c.archiveRuns[row[0]] = run
	c.mu.Unlock()
	ctx = backup.WithBandwidth(ctx, settings.CopyKiB)
	var last time.Time
	var latest backup.CopyProgress
	progress := func(v backup.CopyProgress) {
		latest = v
		if v.Entries != v.Count && time.Since(last) < time.Second {
			return
		}
		last = time.Now()
		c.mu.Lock()
		run.observe(v)
		c.mu.Unlock()
	}
	var paths []string
	if p.Scope != nil {
		paths = p.Scope.Paths
	}
	result, runErr := c.store.RestoreReplica(ctx, p.replicaPoint(target), dest, row[0], paths, progress, func() error {
		c.mu.Lock()
		defer c.mu.Unlock()
		if run.stopping {
			return context.Canceled
		}
		if _, e := c.authorizeArchive(row); e != nil {
			return e
		}
		run.publishing = true
		return nil
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	defer delete(c.archiveRuns, row[0])
	if latest.Phase != "" {
		run.observe(latest)
	}
	return true, c.finishArchive(row, result, runErr)
}
