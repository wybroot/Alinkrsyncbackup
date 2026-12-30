package console

import (
	"alinkbackup/internal/backup"
	"context"
	"encoding/json"
	"net/http"
	"path"
	"time"
)

func (c *Console) archiveBases(s session, id, dest, before string) (any, error) {
	p, err := c.availableArchive(s, id, dest)
	if err != nil {
		return nil, err
	}
	cursor, err := backfillCursor(before)
	if err != nil {
		return nil, err
	}
	bindings, err := targetBindings(c.targets)
	if err != nil {
		return nil, err
	}
	rows, err := c.records("id pool origin time bytes warningSince", `SELECT c.id,r.target,c.origin,c.data_time,c.bytes,(SELECT opened FROM readback_warnings WHERE copy=c.id)`+archiveCandidates+`
 AND r.job=? AND c.origin<>? AND c.id<?
 AND NOT EXISTS(SELECT 1 FROM replica_restores z WHERE z.copy=c.id AND z.state IN ('queued','running'))
 ORDER BY c.id DESC LIMIT 51`, s.Scope, bindings, p.version.Job, p.Origin, cursor)
	if err != nil {
		return nil, err
	}
	next := ""
	if len(rows) > 50 {
		rows = rows[:50]
		next = rows[49]["id"]
	}
	return map[string]any{"Items": rows, "Next": next, "Current": p}, nil
}

// Snapshot both identities under c.mu and check them again after remote
// reads. The selected old point becomes the sole source of a deleted restore.
func (c *Console) archiveFiles(r *http.Request, s session, id string, in action) (any, error) {
	op := path.Base(r.Pattern)
	var retryID, retryStamp, reviewID string
	var batch *repairBatch
	if op == "next-preview" || op == "repair-preview" {
		report, e := c.reviewReport(s, id)
		if e != nil {
			return nil, e
		}
		if report.Result == nil || report.Run["state"] != "partial" || in.Paths != nil || in.Target != "" || in.Copy != "" {
			return nil, problem("请选择复查报告中的普通文件")
		}
		if _, e = c.reviewSource(s, report.Run["run"]); e != nil {
			return nil, e
		}
		if op == "next-preview" {
			if !report.Result.Indexed || report.Truncated {
				return nil, problem("请重新复查后使用分批恢复")
			}
			batch, in.Issues, e = c.nextRepair(s, id, in)
			if e != nil {
				return nil, e
			}
		}
		paths, e := c.repairPaths(report, in.Issues)
		if e != nil {
			return nil, e
		}
		in.Paths, e = json.Marshal(paths)
		if e != nil {
			return nil, e
		}
		reviewID, id, in.Target, op = id, report.Run["copy"], report.Run["destination"], "selection"
	}
	if op == "retry-preview" {
		if in.Copy == "" || in.Paths != nil || in.Base != "" || in.Origin != "" {
			return nil, problem("重试仅需选择副本和隔离目标")
		}
		retryID, id = id, in.Copy
		parent, stamp, e := c.retrySource(s, retryID)
		if e != nil {
			return nil, e
		}
		retryStamp = stamp
		op = "preview"
		if parent.Scope != nil {
			in.Paths, e = json.Marshal(parent.Scope.Paths)
			if e != nil {
				return nil, e
			}
			op = "selection"
		}
		if parent.Run["copy"] != id {
			op = "alternative-preview"
			in.Base, in.Origin = parent.Run["copy"], parent.Run["origin"]
		}
	}
	checkOnly := op == "alternative-check"
	alternative := checkOnly || op == "alternative-preview"
	if alternative {
		op = "preview"
		if !checkOnly && in.Paths != nil {
			op = "selection"
		}
	}
	fromBase := op == "previous" || op == "deleted"
	compare := op == "compare" || fromBase
	selectPaths := fromBase || op == "selection"
	var paths []string
	if selectPaths {
		if json.Unmarshal(in.Paths, &paths) != nil || !backup.ValidArchivePaths(paths) || (reviewID == "" && retryID == "" && !(backup.Delivery{Paths: paths}).ValidSelection()) {
			return nil, problem("请选择 1 至 100 个有效相对路径")
		}
	} else if in.Paths != nil {
		return nil, problem("请求不能包含恢复路径")
	}
	if (alternative || compare) != (in.Base != "") {
		return nil, problem("请核对基准版本")
	}
	p, err := c.availableArchive(s, id, in.Target)
	if err != nil {
		return nil, err
	}
	if alternative {
		if in.Origin != p.Origin {
			return nil, problem("请选择相同源版本")
		}
		if e := c.validateAlternative(s, in.Base, p); e != nil {
			return nil, e
		}
		p.Reference = in.Base
	}
	source := p
	var base backup.ReplicaPoint
	if compare {
		old, e := c.availableArchive(s, in.Base, in.Target)
		if e != nil || old.version.Job != p.version.Job || old.Origin == p.Origin {
			return nil, problem("请选择同一任务的另一份可用版本")
		}
		base = old.replicaPoint(c.targets[old.Pool])
		source = old
	}
	point := p.replicaPoint(c.targets[p.Pool])
	dest := c.destinations[in.Target]
	ctx := backup.WithBandwidth(r.Context(), c.settings.Values.CopyKiB)
	if checkOnly {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 25*time.Second)
		defer cancel()
	}
	var page any
	var scope backup.ArchiveScope
	var budget backup.ArchiveBudget
	var checkErr error
	var finish func() bool
	if !checkOnly && (selectPaths || op == "preview") {
		finish = c.startPreviewRead(s, "restore")
	}
	c.mu.Unlock()
	switch op {
	case "compare":
		page, err = c.store.CompareReplicas(ctx, base, point, in.Query, in.Filter, in.Offset)
	case "explore":
		page, err = c.store.ExploreReplica(ctx, point, in.Dir, in.Query, in.Offset)
	case "previous":
		scope, err = c.store.PreviewPrevious(ctx, base, point, paths, false)
	case "deleted":
		scope, err = c.store.PreviewDeleted(ctx, base, point, paths)
	case "selection":
		scope, err = c.store.PreviewReplica(ctx, point, paths)
	case "preview":
		scope, err = c.store.ReplicaTotals(ctx, point)
	}
	if err == nil && reviewID != "" && scope.Files != len(paths) {
		err = backup.ErrReplicaVerify
	}
	if err == nil && finish != nil && ctx.Err() == nil {
		budget, checkErr = c.store.CheckArchiveDestination(dest, scope)
	}
	c.mu.Lock()
	if finish != nil && !finish() {
		return nil, problem("已有更新的恢复预览请求，请核对当前选择")
	}
	if ctx.Err() != nil {
		return nil, problem("读取超时或已取消，请重试")
	}
	if err != nil {
		return nil, problem("无法核对副本清单或所选范围，请检查版本与路径")
	}
	current, ok := c.current(r)
	if !ok || current.CSRF != s.CSRF {
		return nil, problem("会话已变化")
	}
	for _, snap := range []archivePreview{p, source} {
		live, e := c.availableArchive(current, snap.Copy, in.Target)
		if e != nil || live.binding != snap.binding {
			return nil, problem("副本或恢复授权已变化，请刷新")
		}
		if !compare {
			break
		}
	}
	if alternative {
		if e := c.validateAlternative(current, in.Base, source); e != nil {
			return nil, e
		}
	}
	if checkOnly {
		// A fresh manifest does not certify the payload or authorize a restore.
		return map[string]any{"Copy": p.Copy, "Pool": p.Pool, "Origin": p.Origin, "Reference": in.Base,
			"At": now(), "Entries": scope.Entries, "Files": scope.Files, "Bytes": scope.Bytes}, nil
	}
	if checkErr != nil {
		return nil, problem("隔离目录不可用，或预计写入会触及空间或 inode 的 95% 上限")
	}
	if !selectPaths && op != "preview" {
		return page, nil
	}
	if fromBase {
		source.againstID, source.againstBinding = p.Copy, p.binding
	}
	if selectPaths {
		source.Scope = &scope
	}
	source.RetryOf, source.retryStamp = retryID, retryStamp
	if err := c.validateRetry(current, source); err != nil {
		return nil, err
	}
	source.Review = reviewID
	source.Batch = batch
	if err := c.validateRepairBatch(current, source); err != nil {
		return nil, err
	}
	source.Budget = &budget
	return c.rememberArchive(current, source), nil
}
