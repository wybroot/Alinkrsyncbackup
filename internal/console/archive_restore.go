package console

import (
	"alinkbackup/internal/backup"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

type archivePreview struct {
	Batch                                                           *repairBatch `json:",omitempty"`
	Review                                                          string       `json:",omitempty"`
	RetryOf                                                         string       `json:",omitempty"`
	retryStamp                                                      string
	Reference                                                       string `json:",omitempty"`
	replica                                                         string
	Budget                                                          *backup.ArchiveBudget `json:",omitempty"`
	againstID, againstBinding                                       string
	Scope                                                           *backup.ArchiveScope `json:",omitempty"`
	ID, Copy, Name, Pool, Origin, Time, Checked, Destination, Token string
	Bytes, Expires                                                  int64
	Owners                                                          bool
	WarningSince                                                    string `json:",omitempty"`
	binding                                                         string
	version                                                         backup.Version
}

// Keep version in its original form for persisted restore location bindings.
// Replica reads also need the catalog data time, which may be an export time.
func (p archivePreview) replicaPoint(target backup.Target) backup.ReplicaPoint {
	return backup.ReplicaPoint{Target: target, Job: p.version.Job, CopyPoint: backup.CopyPoint{
		ID: p.Origin, Digest: p.version.Digest, DataTime: p.Time, Bytes: p.Bytes,
	}}
}

func (c *Console) archiveDestinations(s session) []string {
	var ds []string
	if s.Role != "admin" && s.Role != "restorer" {
		return ds
	}
	for id, d := range c.destinations {
		if d.Isolated && d.Host == "" && d.Original == "" && s.destinationGrant(d.Allow) {
			ds = append(ds, id)
		}
	}
	slices.Sort(ds)
	return ds
}

// The primary may have expired. A readback warning stays visible for
// selective recovery and is bound to the user's subsequent approval.
const archiveEligible = ` FROM copies c JOIN replicas r ON c.replica=r.id JOIN plans p ON p.id=r.job
 WHERE c.state='succeeded' AND c.checked>0 AND ? ` + replicaScopeSQL + `
 AND ` + validCopyTime + ` AND ` + validCopyMetadata + `
 AND NOT EXISTS(SELECT 1 FROM replica_differences d WHERE d.id=c.id)
 AND NOT EXISTS(SELECT 1 FROM replica_cleanup x WHERE x.copy=c.id AND x.state IN ('waiting','deleting'))`

// Filter all pools before pagination. Single-point reads recheck their
// specific target in archivePlan, including after a preview was issued.
const archiveCandidates = archiveEligible + ` AND r.id IN (` + configuredReplicas + `)`

func (c *Console) archivePoints(s session, before, search string) (any, error) {
	ds := c.archiveDestinations(s)
	if len(ds) == 0 {
		return nil, problem("未授权本地隔离恢复目录")
	}
	cursor, err := backfillCursor(before)
	if err != nil {
		return nil, err
	}
	search = strings.TrimSpace(search)
	if len(search) > 200 {
		return nil, problem("检索条件过长")
	}
	bindings, err := targetBindings(c.targets)
	if err != nil {
		return nil, err
	}
	rows, err := c.records("id name pool origin time bytes checked busy warningSince", `SELECT c.id,p.name,r.target,c.origin,c.data_time,c.bytes,c.checked,
 EXISTS(SELECT 1 FROM replica_restores z WHERE z.copy=c.id AND z.state IN ('queued','running')),(SELECT opened FROM readback_warnings WHERE copy=c.id)`+archiveCandidates+` AND c.id<?
 AND (instr(p.name,?)>0 OR instr(r.target,?)>0 OR instr(c.origin,?)>0)
 ORDER BY c.id DESC LIMIT 51`, s.Scope, bindings, cursor, search, search, search)
	if err != nil {
		return nil, err
	}
	next := ""
	if len(rows) > 50 {
		rows = rows[:50]
		next = rows[49]["id"]
	}
	return map[string]any{"Items": rows, "Next": next, "Destinations": ds}, nil
}

func (c *Console) archivePlan(s session, copyID, dest string) (archivePreview, error) {
	var p archivePreview
	if !slices.Contains(c.archiveDestinations(s), dest) {
		return p, problem("无权使用该隔离目录")
	}
	rows, err := c.db.Query(`SELECT c.id,p.name,r.target,c.origin,c.data_time,c.checked,c.bytes,r.job,c.digest,r.config,r.pool,p.host,r.id,(SELECT opened FROM readback_warnings WHERE copy=c.id)`+archiveEligible+" AND c.id=?", s.Scope, copyID)
	if err != nil {
		return p, err
	}
	if len(rows) != 1 || rows[0][0] != copyID {
		return p, problem("副本不可恢复，请检查来源授权、读回结果及清理申请")
	}
	r := rows[0]
	t, ok := c.targets[r[2]]
	if !ok || t.ID == "" || t.ID != r[10] || t.Fingerprint() != r[9] {
		return p, problem("副本池配置已变化，请联系管理员核对")
	}
	n, err := strconv.ParseInt(r[6], 10, 64)
	if err != nil || n < 0 {
		return p, problem("副本大小异常")
	}
	d := c.destinations[dest]
	// Keep existing queued check bindings stable. Only restore approvals
	// depend on the warning shown to the user.
	data, _ := json.Marshal([]any{r[:13], dest, configDigest(d)})
	p = archivePreview{replica: r[12], WarningSince: r[13], Copy: copyID, Name: r[1], Pool: r[2], Origin: r[3], Time: r[4], Checked: r[5], Bytes: n, Destination: dest, Owners: d.Owners,
		binding: fmt.Sprintf("%x", sha256.Sum256(data)), version: backup.Version{ID: r[3], Job: r[7], Digest: r[8], Bytes: n}}
	return p, nil
}

func (p *archivePreview) bindWarning() {
	if p.WarningSince != "" {
		p.binding = scopeBinding(p.binding, "readback-"+p.WarningSince)
	}
}

func (c *Console) availableArchive(s session, copyID, dest string) (archivePreview, error) {
	p, err := c.archivePlan(s, copyID, dest)
	if err != nil {
		return p, err
	}
	p.bindWarning()
	rows, err := c.db.Query("SELECT 1 FROM replica_restores WHERE copy=? AND state IN ('queued','running')", copyID)
	if err == nil && len(rows) > 0 {
		err = problem("该副本已有恢复任务")
	}
	return p, err
}

// Start and finish under c.mu. A slower read from the same session must
// not overwrite a newer preview, even if that preview was already used.
func (c *Console) startPreviewRead(s session, kind string) func() bool {
	if c.previewReads == nil {
		c.previewReads = map[string]string{}
	}
	key, id := kind+":"+s.CSRF, token()
	c.previewReads[key] = id
	return func() bool {
		if c.previewReads[key] != id {
			return false
		}
		delete(c.previewReads, key)
		return true
	}
}

func (c *Console) rememberArchive(s session, p archivePreview) archivePreview {
	if c.archivePreviews == nil {
		c.archivePreviews = map[string]archivePreview{}
	}
	for k, v := range c.archivePreviews {
		if v.Expires <= now() {
			delete(c.archivePreviews, k)
		}
	}
	p.ID, p.Token, p.Expires = token(), token(), now()+300
	c.archivePreviews[s.CSRF] = p
	return p
}

func (c *Console) enqueueArchive(s session, copyID, key string) (record, error) {
	p, ok := c.archivePreviews[s.CSRF]
	if !ok || key == "" || key != p.Token || copyID != p.Copy || now() >= p.Expires {
		return nil, problem("恢复预览已失效，请重新核对")
	}
	live, err := c.availableArchive(s, copyID, p.Destination)
	if err != nil {
		return nil, err
	}
	if live.binding != p.binding {
		return nil, problem("副本或隔离目标已变化，请重新预览")
	}
	if p.Reference != "" {
		if e := c.validateAlternative(s, p.Reference, live); e != nil {
			return nil, e
		}
	}
	if err := c.validateRepairBatch(s, p); err != nil {
		return nil, err
	}
	if err := c.validateRetry(s, p); err != nil {
		return nil, err
	}
	if p.againstID != "" {
		against, e := c.availableArchive(s, p.againstID, p.Destination)
		if e != nil || against.binding != p.againstBinding {
			return nil, problem("对比版本已变化，请重新预览")
		}
	}
	scope, err := json.Marshal(p.Scope)
	if err != nil {
		return nil, err
	}
	if err = c.db.Exec(`INSERT INTO replica_restores(id,copy,actor,revision,destination,binding,created,state,phase)
 VALUES(?,?,?,?,?,?,unixepoch(),'queued','等待副本队列及维护窗口')`, p.ID, p.Copy, s.Name, s.archiveRevision(), p.Destination, scopeBinding(p.binding, string(scope))); err != nil {
		return nil, err
	}
	if err = c.db.Exec("INSERT INTO replica_restore_details(run,scope) VALUES(?,?)", p.ID, string(scope)); err != nil {
		return nil, err
	}
	if err = c.db.Exec("INSERT INTO restore_locations(run,binding,selection) VALUES(?,?,?)", p.ID, c.reviewBinding(p, string(scope)), p.selectionBinding(string(scope))); err != nil {
		return nil, err
	}
	label := "提交整版副本隔离恢复 "
	if p.Scope != nil {
		label = fmt.Sprintf("提交副本隔离恢复 %d 个路径 ", len(p.Scope.Paths))
	}
	if p.Reference != "" {
		if err = c.db.Exec("INSERT INTO replica_restore_sources(run,reference) VALUES(?,?)", p.ID, p.Reference); err != nil {
			return nil, err
		}
		label += "原副本 #" + p.Reference + " 改用 #" + p.Copy + " "
	}
	if p.Review != "" {
		if err = c.db.Exec("INSERT INTO restore_repairs(run,review) VALUES(?,?)", p.ID, p.Review); err != nil {
			return nil, err
		}
		label += "来自复查 " + p.Review + " "
	}
	if p.RetryOf != "" {
		if err = c.db.Exec("INSERT INTO replica_restore_retries(run,parent) VALUES(?,?)", p.ID, p.RetryOf); err != nil {
			return nil, err
		}
		label += "重试自 " + p.RetryOf + " "
	}
	return record{"id": p.ID}, audit(c.db, s.Name, label+p.ID+" → "+p.Destination, p.Origin)
}

func (c *Console) archiveHistory(s session, before, filter string) (any, error) {
	if s.Role != "admin" && s.Role != "restorer" {
		return nil, problem("无恢复权限")
	}
	cursor, err := backfillCursor(before)
	if err != nil {
		return nil, err
	}
	var clause string
	switch filter {
	case "", "all":
	case "active":
		clause = " AND z.state IN ('queued','running')"
	case "failed":
		clause = " AND z.state IN ('failed','interrupted')"
	case "stopped":
		clause = " AND z.state IN ('stopped','canceled')"
	case "differences":
		clause = " AND (SELECT state FROM restore_reviews WHERE run=z.id ORDER BY rowid DESC LIMIT 1)='partial'"
	case "partial":
		clause = " AND z.state='partial'"
	case "retry":
		clause = " AND " + archiveParent + " IS NOT NULL"
	default:
		return nil, problem("无效的恢复记录筛选")
	}
	rows, err := c.records("seq id name origin pool destination created ended state phase restored warnings retryOf reviewState", `SELECT z.rowid,z.id,p.name,c.origin,r.target,z.destination,z.created,z.ended,z.state,z.phase,z.restored,z.warnings,`+archiveParent+`,(SELECT state FROM restore_reviews WHERE run=z.id ORDER BY rowid DESC LIMIT 1)
 FROM replica_restores z JOIN copies c ON z.copy=c.id JOIN replicas r ON r.id=c.replica JOIN plans p ON r.job=p.id
 LEFT JOIN replica_restore_retries t ON t.run=z.id
 WHERE `+archiveVisible+` AND z.rowid<?1`+clause+` ORDER BY z.rowid DESC LIMIT 51`, cursor, s.Name, s.Scope, c.archiveAccess(s))
	for _, row := range rows {
		if run := c.archiveRuns[row["id"]]; run != nil {
			run.describe(row)
		}
	}
	next := ""
	if len(rows) > 50 {
		rows = rows[:50]
		next = rows[49]["seq"]
	}
	return map[string]any{"Items": rows, "Next": next}, err
}

func (c *Console) cancelArchive(s session, id string) error {
	if s.Role != "admin" && s.Role != "restorer" {
		return problem("无恢复权限")
	}
	rows, err := c.db.Query(`SELECT c.origin FROM replica_restores z JOIN copies c ON z.copy=c.id JOIN replicas r ON r.id=c.replica JOIN plans p ON r.job=p.id
 WHERE z.id=?1 AND z.state='queued' AND `+archiveVisible, id, s.Name, s.Scope, c.archiveAccess(s))
	if err != nil {
		return err
	}
	if len(rows) != 1 {
		return problem("仅能取消本人仍在排队的恢复任务")
	}
	if err = c.db.Exec("UPDATE replica_restores SET state='canceled',phase='用户取消',ended=unixepoch() WHERE id=?", id); err != nil {
		return err
	}
	return auditResult(c.db, s.Name, "取消副本隔离恢复 "+id, rows[0][0], "canceled")
}
