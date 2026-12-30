package console

// Called in the startup transaction. Queued requests remain eligible for
// dispatch. A lost publication acknowledgement is never proof of success.
func (c *Console) recoverArchiveWork() error {
	if err := c.db.Exec(`DELETE FROM restore_review_issues WHERE review IN
 (SELECT id FROM restore_reviews WHERE state IN ('running','canceling'))`); err != nil {
		return err
	}
	for _, op := range []struct {
		table, label, phase, source string
	}{
		{"archive_checks", "副本批量读回", "服务中断，保留已完成明细", "z.actor,c.origin FROM archive_checks z JOIN copies c ON c.id=z.copy"},
		{"restore_reviews", "隔离目录复查", "服务中断，请重新复查", "r.actor,c.origin FROM restore_reviews z JOIN replica_restores r ON r.id=z.run JOIN copies c ON c.id=r.copy"},
		{"replica_restores", "副本隔离恢复", "服务中断，请核对隔离目录", "z.actor,c.origin FROM replica_restores z JOIN copies c ON c.id=z.copy"},
	} {
		const active = "state IN ('running','canceling')"
		rows, err := c.db.Query("SELECT z.id," + op.source + " WHERE z." + active + " ORDER BY z.rowid")
		if err != nil {
			return err
		}
		for _, row := range rows {
			if err := auditResult(c.db, row[1], op.label+" "+row[0]+" · "+op.phase, row[2], "interrupted"); err != nil {
				return err
			}
		}
		if err := c.db.Exec("UPDATE "+op.table+" SET state='interrupted',phase=?,ended=unixepoch() WHERE "+active, op.phase); err != nil {
			return err
		}
	}
	return nil
}
