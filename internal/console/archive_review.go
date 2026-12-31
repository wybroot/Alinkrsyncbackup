package console

import (
	"alinkbackup/internal/backup"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"
)

// Pin the original location and selected scope independently of later
// successful full-copy checks, which update the copy's checked timestamp.
func (c *Console) reviewBinding(p archivePreview, scope string) string {
	raw, _ := json.Marshal([]any{p.Copy, p.version, p.Destination, configDigest(c.destinations[p.Destination]), c.targets[p.Pool].Fingerprint(), scope})
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

func (c *Console) reviewSource(s session, id string) (archivePreview, error) {
	var empty archivePreview
	rows, err := c.db.Query(`SELECT z.copy,z.destination,d.scope,b.binding,z.binding,b.selection FROM replica_restores z
 JOIN replica_restore_details d ON d.run=z.id LEFT JOIN restore_locations b ON b.run=z.id
 WHERE z.id=?1 AND z.state IN ('succeeded','partial') AND `+archiveOwner, id, s.Name, s.Scope, c.archiveAccess(s))
	if err != nil {
		return empty, err
	}
	if len(rows) != 1 {
		return empty, problem("仅能复查本人已发布的恢复目录")
	}
	row := rows[0]
	p, err := c.archivePlan(s, row[0], row[1])
	if err != nil {
		return empty, err
	}
	p.bindWarning()
	valid := row[3] == c.reviewBinding(p, row[2])
	if row[3] == "" {
		valid = row[4] == scopeBinding(p.binding, row[2])
	}
	if row[5] != "" {
		p.ID = id
		valid = valid && row[5] == p.selectionBinding(row[2])
	}
	if !valid || json.Unmarshal([]byte(row[2]), &p.Scope) != nil || p.Scope == nil && row[2] != "null" || p.Scope != nil && !backup.ValidArchivePaths(p.Scope.Paths) {
		return empty, problem("无法确认原隔离目标或恢复范围")
	}
	return p, nil
}

func (c *Console) startReview(s session, id string, previous *string) (record, error) {
	p, err := c.reviewSource(s, id)
	if err != nil {
		return nil, err
	}
	rows, err := c.db.Query("SELECT 1 FROM restore_reviews WHERE run=? AND state IN ('queued','running','canceling')", id)
	if err != nil {
		return nil, err
	}
	if len(rows) > 0 {
		return nil, problem("该恢复目录已有复查任务")
	}
	// The detail view and this transaction must agree on the latest review,
	// even if it already finished. An empty ID means the view showed none.
	if previous != nil {
		latest, err := c.db.Query("SELECT id FROM restore_reviews WHERE run=? ORDER BY rowid DESC LIMIT 1", id)
		if err != nil {
			return nil, err
		}
		var last string
		if len(latest) > 0 {
			last = latest[0][0]
		}
		if last != *previous {
			return nil, problem("目录复查记录已变化，请刷新恢复详情后核对")
		}
	}
	key := token()
	if err = c.db.Exec(`INSERT INTO restore_reviews(id,run,revision,state,created,phase) VALUES(?,?,?,'queued',unixepoch(),'等待副本队列及维护窗口')`, key, id, s.archiveRevision()); err != nil {
		return nil, err
	}
	return record{"id": key}, audit(c.db, s.Name, "提交隔离目录复查 "+key+" · "+id, p.Origin)
}

type reviewReport struct {
	FileStates map[int]string  `json:",omitempty"`
	Coverage   *repairCoverage `json:",omitempty"`
	Repairs    []record        `json:",omitempty"`
	Next       string          `json:",omitempty"`
	Truncated  bool            `json:",omitempty"`
	Stored     int
	Run        record
	Result     *backup.RestoreReview
}

func (c *Console) reviewReport(s session, key string) (reviewReport, error) {
	var out reviewReport
	if s.Role != "restorer" && s.Role != "admin" {
		return out, problem("无恢复权限")
	}
	rows, err := c.records("id run copy origin pool destination state phase created ended body", `SELECT v.id,z.id,z.copy,c.origin,r.target,z.destination,v.state,v.phase,v.created,v.ended,v.body
 FROM restore_reviews v JOIN replica_restores z ON z.id=v.run JOIN copies c ON c.id=z.copy
 JOIN replicas r ON r.id=c.replica JOIN plans p ON p.id=r.job
 WHERE v.id=? AND `+archiveVisible, key, s.Name, s.Scope, c.archiveAccess(s))
	if err != nil {
		return out, err
	}
	if len(rows) != 1 {
		return out, problem("复查记录不存在或无权查看")
	}
	out.Run = rows[0]
	raw := out.Run["body"]
	delete(out.Run, "body")
	if raw != "" && json.Unmarshal([]byte(raw), &out.Result) != nil {
		return out, problem("复查明细异常")
	}
	if x := out.Result; x != nil {
		out.Stored = x.Differences
		if !x.Indexed {
			out.Stored = len(x.Issues)
			out.Truncated = out.Stored < x.Differences
			for i := range x.Issues {
				x.Issues[i].Index = i
			}
		}
	}
	return out, nil
}

func (c *Console) cancelReview(s session, key string) (func(), error) {
	report, err := c.reviewReport(s, key)
	if err != nil {
		return nil, err
	}
	var after func()
	var state string
	switch report.Run["state"] {
	case "queued":
		state = "canceled"
		err = c.db.Exec("UPDATE restore_reviews SET state=?,phase='已取消排队',ended=unixepoch() WHERE id=?", state, key)
	case "running":
		cancel := c.reviewCancels[key]
		if cancel == nil {
			return nil, problem("复查已结束")
		}
		state = "canceling"
		err = c.db.Exec("UPDATE restore_reviews SET state=?,phase='正在停止复查' WHERE id=?", state, key)
		after = cancel
	default:
		return nil, problem("仅可取消排队或执行中的复查")
	}
	if err != nil {
		return nil, err
	}
	return after, auditResult(c.db, s.Name, "取消隔离目录复查 "+key, report.Run["origin"], state)
}

func (c *Console) reviewOne(parent context.Context) (bool, error) {
	c.mu.Lock()
	filter, args, err := c.maintenanceFilter(now(), false, true)
	if err != nil {
		c.mu.Unlock()
		return false, err
	}
	rows, err := c.db.Query(`SELECT v.id,z.id,z.actor,v.revision,c.origin FROM restore_reviews v JOIN replica_restores z ON z.id=v.run
 JOIN copies c ON z.copy=c.id JOIN replicas r ON r.id=c.replica WHERE v.state='queued'`+filter+" ORDER BY v.rowid LIMIT 1", args...)
	if err != nil || len(rows) == 0 {
		c.mu.Unlock()
		return false, err
	}
	row := rows[0]
	key, id, actor := row[0], row[1], row[2]
	authorize := func() (archivePreview, error) {
		active, e := c.workSession(actor, row[3])
		if e != nil {
			return archivePreview{}, e
		}
		return c.reviewSource(active, id)
	}
	finish := func(state, phase, body string) error {
		return c.saveArchiveOutcome(archiveReviewWork, key, func() error {
			if body == "" {
				if e := c.db.Exec("DELETE FROM restore_review_issues WHERE review=?", key); e != nil {
					return e
				}
			}
			if e := c.db.Exec("UPDATE restore_reviews SET state=?,phase=?,body=?,ended=unixepoch() WHERE id=?", state, phase, body, key); e != nil {
				return e
			}
			return auditResult(c.db, actor, "隔离目录复查 "+key+" · "+phase, row[4], state)
		})
	}
	p, err := authorize()
	if err != nil {
		err = finish("failed", "授权、隔离目标或副本已变化", "")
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
	if err = c.db.Exec("UPDATE restore_reviews SET state='running',phase='核对签名清单' WHERE id=?", key); err != nil {
		c.mu.Unlock()
		return false, err
	}
	ctx, cancel := context.WithTimeout(parent, time.Duration(settings.CopyHours)*time.Hour)
	defer cancel()
	if c.reviewCancels == nil {
		c.reviewCancels = map[string]context.CancelFunc{}
	}
	c.reviewCancels[key] = cancel
	target, dest := c.targets[p.Pool], c.destinations[p.Destination]
	c.mu.Unlock()

	var paths []string
	if p.Scope != nil {
		paths = p.Scope.Paths
	}
	var last time.Time
	var progressErr error
	result, runErr := c.store.ReviewRestore(ctx, p.replicaPoint(target), dest, id, paths, func(n, total int) {
		if progressErr != nil || time.Since(last) < time.Second {
			return
		}
		last = time.Now()
		c.mu.Lock()
		progressErr = c.db.Exec("UPDATE restore_reviews SET phase=? WHERE id=? AND state='running'", fmt.Sprintf("复查条目 %d%% · %d/%d", 100*n/total, n, total), key)
		c.mu.Unlock()
		if progressErr != nil {
			cancel()
		}
	}, func(batch []backup.ReviewIssue) error {
		c.mu.Lock()
		defer c.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		return c.saveIssues(key, batch)
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.reviewCancels, key)
	current, err := c.db.Query("SELECT state FROM restore_reviews WHERE id=?", key)
	if err != nil {
		return true, err
	}
	if len(current) != 1 {
		return true, errArchiveChanged
	}
	if current[0][0] == "canceling" {
		return true, finish("canceled", "用户取消复查", "")
	}
	if progressErr != nil || ctx.Err() != nil {
		return true, finish("interrupted", "复查中断或超时", "")
	}
	live, err := authorize()
	if err != nil || live.binding != p.binding {
		return true, finish("failed", "授权、隔离目标或副本已变化", "")
	}
	if runErr == backup.ErrArchiveDestination || runErr == backup.ErrReviewChanged {
		return true, finish("failed", runErr.Error(), "")
	}
	if runErr != nil {
		return true, finish("failed", "请核对签名清单、隔离目录、读取权限及扫描中是否有修改", "")
	}
	state, msg := "succeeded", "所选条目复查通过"
	if result.Differences > 0 || result.Skipped > 0 {
		state = "partial"
		msg = fmt.Sprintf("发现 %d 项差异，跳过 %d 个不安全链接", result.Differences, result.Skipped)
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return true, err
	}
	return true, finish(state, msg, string(raw))
}
