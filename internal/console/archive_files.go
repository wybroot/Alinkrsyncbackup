package console

import (
	"alinkbackup/internal/backup"
	"crypto/sha256"
	"encoding/json"
	"fmt"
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

type archiveReceipt struct {
	VerifiedBytes int64
	VerifiedFiles int
	Notes         []string
}

// RestoreResult warnings use manifest-relative names and sanitized
// attribute diagnostics. Never include the destination or a raw run error.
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
		note, ok := strings.CutPrefix(warning, name+" ")
		if !ok || note == "" {
			continue
		}
		if note == "跳过不安全链接" {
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

type archiveReportData struct {
	Reviews          []record         `json:",omitempty"`
	CanReview        bool             `json:",omitempty"`
	Progress         *archiveProgress `json:",omitempty"`
	Run              record
	Scope            *backup.ArchiveScope
	Result           *archiveReceipt
	ScopeUnconfirmed bool `json:",omitempty"`
	RetryAvailable   bool
	Destinations     []string `json:",omitempty"`
	NextRetry        record   `json:",omitempty"`
}

func (c *Console) archiveReport(s session, id string) (*archiveReportData, error) {
	if s.Role != "admin" && s.Role != "restorer" {
		return nil, problem("无恢复权限")
	}
	rows, err := c.records("id name origin pool destination created ended state phase restored warnings scope report copy reference retryOf review", `SELECT z.id,p.name,c.origin,r.target,z.destination,z.created,z.ended,z.state,z.phase,z.restored,z.warnings,d.scope,d.report,z.copy,(SELECT reference FROM replica_restore_sources WHERE run=z.id),(SELECT `+archiveParent+` FROM replica_restore_retries t WHERE t.run=z.id),(WITH RECURSIVE lineage(id) AS (SELECT z.id UNION SELECT t.parent FROM replica_restore_retries t JOIN lineage l ON t.run=l.id)
 SELECT a.review FROM restore_repairs a JOIN lineage l ON a.run=l.id
 JOIN restore_reviews v ON v.id=a.review JOIN replica_restores z ON z.id=v.run JOIN copies c ON c.id=z.copy
 JOIN replicas r ON r.id=c.replica JOIN plans p ON p.id=r.job WHERE `+archiveVisible+` LIMIT 1)
 FROM replica_restores z JOIN copies c ON z.copy=c.id JOIN replicas r ON r.id=c.replica JOIN plans p ON r.job=p.id
 LEFT JOIN replica_restore_details d ON d.run=z.id
 WHERE z.id=?1 AND `+archiveVisible, id, s.Name, s.Scope, c.archiveAccess(s))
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
	// Missing legacy detail rows cannot establish the original selection.
	knownScope := row["scope"] == "null" || (scope != nil && backup.ValidArchivePaths(scope.Paths))
	retry := row["state"] == "failed" || row["state"] == "interrupted" || row["state"] == "stopped"
	if knownScope {
		knownScope, err = c.archiveScopeConfirmed(s, row, row["scope"])
		if err != nil {
			return nil, err
		}
	}
	if !knownScope {
		scope = nil
	}
	delete(row, "scope")
	delete(row, "report")
	out := &archiveReportData{Run: row, Scope: scope, Result: report, ScopeUnconfirmed: !knownScope}
	if row["state"] == "succeeded" || row["state"] == "partial" {
		out.Reviews, err = c.records("id state created ended phase", "SELECT id,state,created,ended,phase FROM restore_reviews WHERE run=? ORDER BY rowid DESC LIMIT 20", id)
		if err != nil {
			return nil, err
		}
		if _, e := c.reviewSource(s, id); e == nil {
			out.CanReview = len(out.Reviews) == 0 || (out.Reviews[0]["state"] != "queued" && out.Reviews[0]["state"] != "running" && out.Reviews[0]["state"] != "canceling")
		}
	}
	if run := c.archiveRuns[id]; run != nil {
		run.describe(row)
		out.Progress = run.snapshot()
	} else {
		saved, e := c.db.Query("SELECT body FROM replica_restore_progress WHERE run=?", id)
		if e != nil {
			return nil, e
		}
		if len(saved) > 0 && json.Unmarshal([]byte(saved[0][0]), &out.Progress) != nil {
			return nil, problem("恢复统计异常")
		}
	}
	if retry {
		next, e := c.records("id state pool destination", `SELECT z.id,z.state,r.target,z.destination
 FROM replica_restore_retries t JOIN replica_restores z ON t.run=z.id JOIN copies c ON c.id=z.copy
 JOIN replicas r ON r.id=c.replica JOIN plans p ON p.id=r.job
 WHERE t.parent=?1 AND `+archiveVisible+` AND t.rowid=(SELECT max(rowid) FROM replica_restore_retries WHERE parent=?1)`, id, s.Name, s.Scope, c.archiveAccess(s))
		if e != nil {
			return nil, e
		}
		if len(next) > 0 {
			out.NextRetry = next[0]
		}
		// A hidden successor must still consume the retry slot.
		if len(next) == 0 {
			linked, e := c.db.Query("SELECT 1 FROM replica_restore_retries WHERE parent=? LIMIT 1", id)
			if e != nil {
				return nil, e
			}
			if len(linked) > 0 {
				return out, nil
			}
		}
		out.RetryAvailable = knownScope && (len(next) == 0 || out.NextRetry["state"] == "canceled")
		if out.RetryAvailable {
			out.Destinations = c.archiveDestinations(s)
		}
	}
	return out, nil
}
