package console

import (
	"alinkbackup/internal/backup"
	"context"
	"fmt"
)

// The worker and API serialize stopping and final publication with Console.mu.
// Keep the persisted state running until the worker releases its private tree.
type archiveRun struct {
	cancel               context.CancelFunc
	stopping, publishing bool
	stats                archiveProgress
}

type archiveProgress struct {
	Started                              int64
	Known                                bool
	ReadBytes, VerifiedBytes, TotalBytes int64
	VerifiedFiles, TotalFiles            int
}

func (a *archiveRun) snapshot() *archiveProgress {
	stats := a.stats
	return &stats
}

func (a *archiveRun) observe(v backup.CopyProgress) {
	a.stats.Known = true
	a.stats.ReadBytes, a.stats.VerifiedBytes, a.stats.TotalBytes = v.Done, v.VerifiedBytes, v.Total
	a.stats.VerifiedFiles, a.stats.TotalFiles = v.Entries, v.Count
}

func (a *archiveRun) describe(row record) {
	if a.publishing {
		row["phase"] = "正在发布隔离目录"
		return
	}
	if a.stopping {
		row["phase"] = "正在停止，等待清理临时文件"
		return
	}
	row["canStop"] = "1"
	p := a.stats
	if p.Known {
		row["phase"] = "恢复并读回文件"
		if p.TotalBytes > 0 {
			pct := min(99, int(100*float64(p.ReadBytes)/float64(p.TotalBytes)))
			row["phase"] += fmt.Sprintf(" %d%% · ", pct)
		}
		row["phase"] += fmt.Sprintf("已校验 %d/%d 个文件", p.VerifiedFiles, p.TotalFiles)
		if p.VerifiedFiles == p.TotalFiles {
			row["phase"] = "正在还原属性并核对发布条件"
		}
	}
}

func (c *Console) stopArchive(s session, id string) (func(), error) {
	if s.Role != "admin" && s.Role != "restorer" {
		return nil, problem("无恢复权限")
	}
	rows, err := c.db.Query(`SELECT c.origin FROM replica_restores z JOIN copies c ON z.copy=c.id
 JOIN replicas r ON r.id=c.replica JOIN plans p ON p.id=r.job
 WHERE z.id=? AND z.actor=? AND z.state='running' AND (?='*' OR p.host=?)`, id, s.Name, s.Scope, s.Scope)
	if err != nil {
		return nil, err
	}
	run := c.archiveRuns[id]
	if len(rows) != 1 || run == nil || run.publishing || run.stopping {
		return nil, problem("只能停止本人正在执行且尚未进入发布阶段的恢复任务")
	}
	if err = audit(c.db, s.Name, "请求停止副本隔离恢复 "+id, rows[0][0]); err != nil {
		return nil, err
	}
	// Called after the audit transaction commits, still under Console.mu.
	return func() { run.stopping = true; run.cancel() }, nil
}
