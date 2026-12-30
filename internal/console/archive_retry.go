package console

import (
	"alinkbackup/internal/backup"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strconv"
)

// The original destination or pool may no longer be online. Bind the
// approved source and selection independently of either configuration.
func (p archivePreview) selectionBinding(scope string) string {
	raw, _ := json.Marshal([]any{p.ID, p.Copy, p.version, p.Time, scope})
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

func (c *Console) archiveScopeConfirmed(s session, run record, scope string) (bool, error) {
	rows, err := c.db.Query(`SELECT z.binding,l.binding,l.selection,c.digest,c.data_time,c.bytes,r.job
 FROM replica_restores z JOIN copies c ON c.id=z.copy JOIN replicas r ON r.id=c.replica
 LEFT JOIN restore_locations l ON l.run=z.id WHERE z.id=? AND z.copy=? AND c.origin=?`, run["id"], run["copy"], run["origin"])
	if err != nil || len(rows) != 1 {
		return false, err
	}
	row := rows[0]
	size, err := strconv.ParseInt(row[5], 10, 64)
	if err != nil || size < 0 {
		return false, nil
	}
	p := archivePreview{ID: run["id"], Copy: run["copy"], Destination: run["destination"], Pool: run["pool"], Time: row[4],
		version: backup.Version{ID: run["origin"], Job: row[6], Digest: row[3], Bytes: size}}
	if row[2] != "" {
		return row[2] == p.selectionBinding(scope), nil
	}
	// Older approvals include location settings or the full queue binding.
	if row[1] != "" {
		return row[1] == c.reviewBinding(p, scope), nil
	}
	live, err := c.archivePlan(s, p.Copy, p.Destination)
	if err != nil {
		return false, nil
	}
	live.bindWarning()
	return row[0] == scopeBinding(live.binding, scope), nil
}

// Include the latest canceled attempt so a preview cannot be replayed after
// another session has submitted and then canceled its own retry.
func (c *Console) retrySource(s session, id string) (*archiveReportData, string, error) {
	parent, err := c.archiveReport(s, id)
	if err != nil {
		return nil, "", err
	}
	if !parent.RetryAvailable {
		return nil, "", problem("原记录不可重试或已有后续任务，请刷新恢复详情")
	}
	raw, err := json.Marshal([]any{parent.Run["copy"], parent.Run["origin"], parent.Run["state"], parent.Scope, parent.NextRetry["id"]})
	return parent, string(raw), err
}

func (c *Console) validateRetry(s session, p archivePreview) error {
	if p.RetryOf == "" {
		return nil
	}
	parent, stamp, err := c.retrySource(s, p.RetryOf)
	if err != nil {
		return err
	}
	source := p.Copy
	if p.Reference != "" {
		source = p.Reference
	}
	if stamp != p.retryStamp || source != parent.Run["copy"] || p.Origin != parent.Run["origin"] {
		return problem("原恢复任务或范围已变化，请重新预览")
	}
	return nil
}
