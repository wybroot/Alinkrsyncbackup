package console

import (
	"alinkbackup/internal/backup"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

type checkPreview struct {
	Copy, Origin, Name, Pool, Destination, Token string
	Expires, Bytes                               int64
	Items                                        []backup.ArchiveCheckItem
	binding                                      string
}

func (c *Console) previewCheck(r *http.Request, s session, id string, in action) (any, error) {
	var paths []string
	if json.Unmarshal(in.Paths, &paths) != nil || len(paths) == 0 || !(backup.Delivery{Paths: paths}).ValidSelection() {
		return nil, problem("请选择 1 至 100 个普通文件")
	}
	p, err := c.archivePlan(s, id, in.Target)
	if err != nil {
		return nil, err
	}
	t := c.targets[p.Pool]
	ctx, cancel := context.WithTimeout(backup.WithBandwidth(r.Context(), c.settings.Values.CopyKiB), 5*time.Minute)
	defer cancel()
	c.mu.Unlock()
	items, err := c.store.PreviewReplicaCheck(ctx, t, p.version, paths)
	c.mu.Lock()
	current, ok := c.current(r)
	if !ok || current.CSRF != s.CSRF {
		return nil, problem("会话已变化")
	}
	live, e := c.archivePlan(current, id, in.Target)
	if e != nil || live.binding != p.binding {
		return nil, problem("副本或权限已变化，请重新预览")
	}
	if err != nil || ctx.Err() != nil {
		return nil, problem("无法核对签名清单，请检查副本并选择互不重复的普通文件")
	}
	if c.checkPreviews == nil {
		c.checkPreviews = map[string]checkPreview{}
	}
	for k, v := range c.checkPreviews {
		if v.Expires <= now() {
			delete(c.checkPreviews, k)
		}
	}
	preview := checkPreview{Copy: id, Name: p.Name, Pool: p.Pool, Origin: p.Origin, Destination: p.Destination, Token: token(), Expires: now() + 300, Items: items, binding: p.binding}
	for _, item := range items {
		preview.Bytes += item.Bytes
	}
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
	id := token()
	if err = c.db.Exec(`INSERT INTO archive_checks(id,copy,actor,revision,destination,binding,created,state,phase,items,total)
 VALUES(?,?,?,?,?,?,unixepoch(),'queued','等待副本队列及维护窗口',?,?)`, id, copyID, s.Name, s.revision, p.Destination, scopeBinding(p.binding, string(raw)), string(raw), strconv.Itoa(len(p.Items))); err != nil {
		return nil, err
	}
	return record{"id": id}, audit(c.db, s.Name, fmt.Sprintf("提交副本批量读回 %s · %d 个文件", id, len(p.Items)), p.Origin)
}

const checkFields = "seq id copy name origin pool destination created ended state phase total passed failed"
const checkColumns = `SELECT z.rowid,z.id,z.copy,p.name,c.origin,r.target,z.destination,z.created,z.ended,z.state,z.phase,z.total,z.passed,z.failed`
const checkFrom = ` FROM archive_checks z JOIN copies c ON z.copy=c.id JOIN replicas r ON r.id=c.replica JOIN plans p ON r.job=p.id
 WHERE z.actor=? AND (?='*' OR p.host=?)`

func (c *Console) checkHistory(s session, before string) (any, error) {
	if s.Role != "admin" && s.Role != "restorer" {
		return nil, problem("无读回权限")
	}
	cursor, err := backfillCursor(before)
	if err != nil {
		return nil, err
	}
	rows, err := c.records(checkFields, checkColumns+checkFrom+" AND z.rowid<? ORDER BY z.rowid DESC LIMIT 51", s.Name, s.Scope, s.Scope, cursor)
	next := ""
	if len(rows) > 50 {
		rows = rows[:50]
		next = rows[49]["seq"]
	}
	return map[string]any{"Items": rows, "Next": next}, err
}

type archiveCheckReport struct {
	Run   record
	Items []backup.ArchiveCheckItem
}

func (c *Console) checkReport(s session, id string) (archiveCheckReport, error) {
	var report archiveCheckReport
	if s.Role != "admin" && s.Role != "restorer" {
		return report, problem("无读回权限")
	}
	rows, err := c.records(checkFields+" items", checkColumns+",z.items"+checkFrom+" AND z.id=?", s.Name, s.Scope, s.Scope, id)
	if err != nil {
		return report, err
	}
	if len(rows) != 1 {
		return report, problem("读回记录不可用")
	}
	report.Run = rows[0]
	err = json.Unmarshal([]byte(report.Run["items"]), &report.Items)
	delete(report.Run, "items")
	return report, err
}

func (c *Console) cancelCheck(s session, id string) error {
	report, err := c.checkReport(s, id)
	if err != nil {
		return err
	}
	switch report.Run["state"] {
	case "queued":
		err = c.db.Exec("UPDATE archive_checks SET state='canceled',phase='用户取消',ended=unixepoch() WHERE id=?", id)
	case "running":
		err = c.db.Exec("UPDATE archive_checks SET state='canceling',phase='正在停止读回' WHERE id=?", id)
	default:
		return problem("仅能取消排队或执行中的读回任务")
	}
	if err != nil {
		return err
	}
	return audit(c.db, s.Name, "取消副本批量读回 "+id, report.Run["origin"])
}
