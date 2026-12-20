package console

import (
	"alinkbackup/internal/backup"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// Preserve M54 whole-archive queue entries. A missing selection record
// must fail the binding check instead of silently expanding to all files.
func scopeBinding(binding, scope string) string {
	if scope == "null" {
		return binding
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(binding+"\n"+scope)))
}

// Called with the console locked. Release it during remote reads, then
// recheck session and source identity before exposing any manifest data.
func (c *Console) archiveFiles(r *http.Request, s session, id string, in action) (any, error) {
	p, err := c.availableArchive(s, id, in.Target)
	if err != nil {
		return nil, err
	}
	selecting := strings.HasSuffix(r.Pattern, "/selection")
	var paths []string
	if selecting {
		if json.Unmarshal(in.Paths, &paths) != nil || len(paths) == 0 || !(backup.Delivery{Paths: paths}).ValidSelection() {
			return nil, problem("请选择 1 至 100 个有效相对路径")
		}
	} else if in.Paths != nil {
		return nil, problem("浏览请求包含无效参数")
	}
	target := c.targets[p.Pool]
	ctx := backup.WithBandwidth(r.Context(), c.settings.Values.CopyKiB)
	var page backup.FilePage
	var scope backup.ArchiveScope
	c.mu.Unlock()
	if selecting {
		scope, err = c.store.PreviewReplica(ctx, target, p.version, paths)
	} else {
		page, err = c.store.ExploreReplica(ctx, target, p.version, in.Dir, in.Query, in.Offset)
	}
	c.mu.Lock()
	if err != nil {
		return nil, problem("无法核对副本清单或选择范围，请检查存储池和版本")
	}
	current, ok := c.current(r)
	if !ok || current.CSRF != s.CSRF {
		return nil, problem("会话已变化")
	}
	live, e := c.availableArchive(current, id, in.Target)
	if e != nil || live.binding != p.binding {
		return nil, problem("副本或恢复授权已变化，请刷新")
	}
	if !selecting {
		return page, nil
	}
	p.Scope = &scope
	return c.rememberArchive(s, p), nil
}

type archiveReceipt struct {
	VerifiedBytes int64
	VerifiedFiles int
	Notes         []string
}

// A metadata error can include private staging paths. Keep only the
// manifest-relative quoted name and the class of warning in the report.
func (c *Console) saveArchiveResult(id string, result backup.ArchiveResult, runErr error) error {
	if runErr != nil {
		return nil
	}
	report := archiveReceipt{VerifiedBytes: result.VerifiedBytes, VerifiedFiles: result.VerifiedFiles, Notes: []string{}}
	for _, warning := range result.Warnings[:min(len(result.Warnings), 100)] {
		name, err := strconv.QuotedPrefix(warning)
		if err != nil {
			continue
		}
		note := "属性未完全还原"
		if strings.HasSuffix(warning, " 跳过不安全链接") {
			note = "已跳过不安全链接"
		}
		report.Notes = append(report.Notes, name+" · "+note)
	}
	raw, err := json.Marshal(report)
	if err != nil {
		return err
	}
	return c.db.Exec(`INSERT INTO replica_restore_details(run,scope,report) VALUES(?,'null',?)
 ON CONFLICT(run) DO UPDATE SET report=excluded.report`, id, string(raw))
}

func (c *Console) archiveReport(s session, id string) (any, error) {
	if s.Role != "admin" && s.Role != "restorer" {
		return nil, problem("无恢复权限")
	}
	rows, err := c.records("id name origin pool destination created ended state phase restored warnings scope report", `SELECT z.id,p.name,c.origin,r.target,z.destination,z.created,z.ended,z.state,z.phase,z.restored,z.warnings,d.scope,d.report
 FROM replica_restores z JOIN copies c ON z.copy=c.id JOIN replicas r ON r.id=c.replica JOIN plans p ON r.job=p.id
 LEFT JOIN replica_restore_details d ON d.run=z.id
 WHERE z.id=? AND z.actor=? AND (?='*' OR p.host=?)`, id, s.Name, s.Scope, s.Scope)
	if err != nil {
		return nil, err
	}
	if len(rows) != 1 {
		return nil, problem("恢复记录不存在或无权查看")
	}
	row := rows[0]
	var scope *backup.ArchiveScope
	var report *archiveReceipt
	if row["scope"] != "" && json.Unmarshal([]byte(row["scope"]), &scope) != nil {
		return nil, problem("选择范围记录异常")
	}
	if row["report"] != "" && json.Unmarshal([]byte(row["report"]), &report) != nil {
		return nil, problem("恢复报告异常")
	}
	delete(row, "scope")
	delete(row, "report")
	return map[string]any{"Run": row, "Scope": scope, "Result": report}, nil
}
