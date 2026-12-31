package console

import (
	"alinkbackup/internal/backup"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
)

type checkPreview struct {
	ID, Copy, Origin, Name, Pool, Destination, Token string
	Expires                                          int64
	backup.ArchiveCheckPlan
	BatchSize, Batches  int
	RetryOf             string `json:",omitempty"`
	binding, retryStamp string
}

func (c *Console) previewCheck(r *http.Request, s session, id string, in action) (any, error) {
	var paths []string
	if json.Unmarshal(in.Paths, &paths) != nil || len(paths) == 0 || !(backup.Delivery{Paths: paths}).ValidSelection() {
		return nil, problem("请选择 1 至 100 个有效路径")
	}
	return c.prepareCheck(r, s, id, in.Target, paths, in.Recursive, nil)
}

// Rebuild a retry from the complete report, independent of the visible page.
// Only terminal runs have a stable set of unresolved paths.
func (c *Console) retryCheckPreview(r *http.Request, s session, id string, in action) (any, error) {
	if in.Paths != nil || in.Target != "" || in.Recursive || (in.Filter != "" && in.Filter != "failed" && in.Filter != "pending") {
		return nil, problem("重试仅支持按失败或未完成状态选择")
	}
	report, err := c.checkReport(s, id)
	if err != nil {
		return nil, err
	}
	switch report.Run["state"] {
	case "failed", "interrupted", "canceled":
	default:
		return nil, problem("仅可重试已结束且有未通过项的读回任务")
	}
	var paths []string
	for _, item := range report.Items {
		if (item.State == "failed" || item.State == "pending") && (in.Filter == "" || item.State == in.Filter) {
			paths = append(paths, item.Path)
		}
	}
	if len(paths) == 0 {
		return nil, problem("没有符合条件的重试文件")
	}
	return c.prepareCheck(r, s, report.Run["copy"], report.Run["destination"], paths, false, &report)
}

func (c *Console) prepareCheck(r *http.Request, s session, id, target string, paths []string, recursive bool, parent *archiveCheckReport) (any, error) {
	p, err := c.archivePlan(s, id, target)
	if err != nil {
		return nil, err
	}
	var retryOf, retryStamp string
	if parent != nil {
		retryOf = parent.Run["id"]
		retryStamp = parent.retryStamp(p)
		if retryStamp == "" {
			return nil, problem("原读回明细无法核对，请重新选择文件")
		}
	}
	t := c.targets[p.Pool]
	ctx, cancel := context.WithTimeout(backup.WithBandwidth(r.Context(), c.settings.Values.CopyKiB), archiveReadTimeout)
	defer cancel()
	finish := c.startPreviewRead(s, "check")
	c.mu.Unlock()
	plan, err := c.store.PreviewReplicaCheck(ctx, p.replicaPoint(t), paths, recursive)
	c.mu.Lock()
	if !finish() {
		return nil, problem("已有更新的读回预览请求，请核对当前选择")
	}
	current, ok := c.current(r)
	if !ok || current.CSRF != s.CSRF {
		return nil, problem("会话已变化")
	}
	live, e := c.archivePlan(current, id, target)
	if e != nil || live.binding != p.binding {
		return nil, problem("副本或权限已变化，请重新预览")
	}
	if ctx.Err() != nil {
		return nil, problem("读取超时或已取消，请重试")
	}
	switch err {
	case backup.ErrCheckTooLarge, backup.ErrCheckPath, backup.ErrCheckEmpty:
		return nil, problem(err.Error())
	}
	if err != nil {
		return nil, problem("无法核对签名清单，请检查副本、重复路径及文件类型")
	}
	if c.checkPreviews == nil {
		c.checkPreviews = map[string]checkPreview{}
	}
	for k, v := range c.checkPreviews {
		if v.Expires <= now() {
			delete(c.checkPreviews, k)
		}
	}
	preview := checkPreview{ID: token(), Copy: id, Name: p.Name, Pool: p.Pool, Origin: p.Origin, Destination: p.Destination, Token: token(), Expires: now() + 300, ArchiveCheckPlan: plan, binding: p.binding, RetryOf: retryOf, retryStamp: retryStamp,
		BatchSize: backup.ArchiveCheckBatchSize, Batches: (len(plan.Items) + backup.ArchiveCheckBatchSize - 1) / backup.ArchiveCheckBatchSize}
	c.checkPreviews[s.CSRF] = preview
	return preview, nil
}

func (c *Console) enqueueCheck(s session, copyID, key string) (record, error) {
	p, ok := c.checkPreviews[s.CSRF]
	if !ok || key == "" || key != p.Token || p.Copy != copyID || p.Expires <= now() {
		return nil, problem("读回预览已失效，请重新核对")
	}
	live, err := c.archivePlan(s, copyID, p.Destination)
	if err != nil || live.binding != p.binding {
		return nil, problem("副本或权限已变化，请重新预览")
	}
	if p.RetryOf != "" {
		parent, e := c.checkReport(s, p.RetryOf)
		if e != nil || p.retryStamp == "" || parent.retryStamp(live) != p.retryStamp {
			return nil, problem("原读回记录已变化，请重新预览")
		}
	}
	busy, err := c.db.Query("SELECT 1 FROM archive_checks WHERE copy=? AND state IN ('queued','running','canceling')", copyID)
	if err != nil {
		return nil, err
	}
	if len(busy) > 0 {
		return nil, problem("该副本已有批量读回任务")
	}
	raw, err := json.Marshal(p.Items)
	if err != nil {
		return nil, err
	}
	id := p.ID
	if err = c.db.Exec(`INSERT INTO archive_checks(id,copy,actor,revision,destination,binding,created,state,phase,items,total,receipt)
 VALUES(?,?,?,?,?,?,unixepoch(),'queued','等待副本队列及维护窗口',?,?,?)`, id, copyID, s.Name, s.archiveRevision(), p.Destination, scopeBinding(p.binding, string(raw)), string(raw), strconv.Itoa(len(p.Items)), live.checkReceipt(id, string(raw))); err != nil {
		return nil, err
	}
	if err = c.db.Exec("INSERT INTO archive_check_stats(run,logical,parts,planned,dirs,links) VALUES(?,?,?,?,?,?)", id, stamp(p.Bytes), stamp(p.Parts), stamp(p.ReadBytes), strconv.Itoa(p.Directories), strconv.Itoa(p.SkippedLinks)); err != nil {
		return nil, err
	}
	label := fmt.Sprintf("提交副本批量读回 %s · %d 个文件 · %d 批", id, len(p.Items), p.Batches)
	if p.RetryOf != "" {
		if err = c.db.Exec("INSERT INTO archive_check_retries(run,parent) VALUES(?,?)", id, p.RetryOf); err != nil {
			return nil, err
		}
		label += " · 重试自 " + p.RetryOf
	}
	return record{"id": id}, audit(c.db, s.Name, label, p.Origin)
}

const checkFields = "seq id copy name origin pool destination created ended state phase total passed failed logicalBytes parts plannedBytes directories skippedLinks readParts readBytes retryOf warningSince copyState enabled"
const checkColumns = `SELECT z.rowid,z.id,z.copy,p.name,c.origin,r.target,z.destination,z.created,z.ended,z.state,z.phase,z.total,z.passed,z.failed,b.logical,b.parts,b.planned,b.dirs,b.links,b.read_parts,b.read_bytes,t.parent,(SELECT opened FROM readback_warnings WHERE copy=c.id),c.state,r.enabled`
const checkFrom = ` FROM archive_checks z LEFT JOIN archive_check_retries t ON t.run=z.id LEFT JOIN archive_check_stats b ON b.run=z.id JOIN copies c ON z.copy=c.id JOIN replicas r ON r.id=c.replica JOIN plans p ON r.job=p.id
 WHERE ` + archiveVisible

func (c *Console) checkHistory(s session, before string) (any, error) {
	if s.Role != "admin" && s.Role != "restorer" {
		return nil, problem("无读回权限")
	}
	cursor, err := backfillCursor(before)
	if err != nil {
		return nil, err
	}
	rows, err := c.records(checkFields, checkColumns+checkFrom+" AND z.rowid<?1 ORDER BY z.rowid DESC LIMIT 51", cursor, s.Name, s.Scope, c.archiveAccess(s))
	next := ""
	if len(rows) > 50 {
		rows = rows[:50]
		next = rows[49]["seq"]
	}
	return map[string]any{"Items": rows, "Next": next}, err
}

type archiveCheckReport struct {
	Run                   record
	Items                 []backup.ArchiveCheckItem
	raw, binding, receipt string
}

// Keep the checkpoint tied to the same copy and run even when a successful
// full verification advances the copy's checked time.
func (p archivePreview) checkReceipt(id, raw string) string {
	p.ID = id
	return scopeBinding(p.selectionBinding(p.Destination), raw)
}

func (r archiveCheckReport) retryStamp(p archivePreview) string {
	if r.Run["copy"] != p.Copy || r.Run["destination"] != p.Destination || len(r.Items) == 0 || r.Run["total"] != strconv.Itoa(len(r.Items)) {
		return ""
	}
	passed, failed := 0, 0
	for i, item := range r.Items {
		switch item.State {
		case "passed":
			passed++
		case "failed":
			failed++
		case "pending":
			continue
		default:
			return ""
		}
		if passed+failed != i+1 {
			return "" // Workers persist a completed prefix.
		}
	}
	if r.Run["passed"] != strconv.Itoa(passed) || r.Run["failed"] != strconv.Itoa(failed) {
		return ""
	}
	receipt := p.checkReceipt(r.Run["id"], r.raw)
	if r.receipt == "" {
		// Legacy workers only bound the original, all-pending selection.
		initial := append([]backup.ArchiveCheckItem(nil), r.Items...)
		for i := range initial {
			initial[i].State, initial[i].Detail = "pending", ""
		}
		raw, err := json.Marshal(initial)
		if err != nil || scopeBinding(p.binding, string(raw)) != r.binding {
			return ""
		}
	} else if r.receipt != receipt {
		return ""
	}
	return scopeBinding(receipt, r.Run["state"])
}

func (c *Console) checkReport(s session, id string) (archiveCheckReport, error) {
	var report archiveCheckReport
	if s.Role != "admin" && s.Role != "restorer" {
		return report, problem("无读回权限")
	}
	rows, err := c.records(checkFields+" items binding receipt", checkColumns+",z.items,z.binding,z.receipt"+checkFrom+" AND z.id=?1", id, s.Name, s.Scope, c.archiveAccess(s))
	if err != nil {
		return report, err
	}
	if len(rows) != 1 {
		return report, problem("读回记录不可用")
	}
	report.Run = rows[0]
	report.raw, report.binding, report.receipt = report.Run["items"], report.Run["binding"], report.Run["receipt"]
	err = json.Unmarshal([]byte(report.raw), &report.Items)
	delete(report.Run, "binding")
	delete(report.Run, "receipt")
	delete(report.Run, "items")
	return report, err
}

func (c *Console) cancelCheck(s session, id string) error {
	report, err := c.checkReport(s, id)
	if err != nil {
		return err
	}
	var state string
	switch report.Run["state"] {
	case "queued":
		state = "canceled"
		err = c.db.Exec("UPDATE archive_checks SET state=?,phase='用户取消',ended=unixepoch() WHERE id=?", state, id)
	case "running":
		state = "canceling"
		err = c.db.Exec("UPDATE archive_checks SET state=?,phase='正在停止读回' WHERE id=?", state, id)
	default:
		return problem("仅能取消排队或执行中的读回任务")
	}
	if err != nil {
		return err
	}
	return auditResult(c.db, s.Name, "取消副本批量读回 "+id, report.Run["origin"], state)
}
