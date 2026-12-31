package console

import (
	"errors"
	"log"
)

type archiveWork struct {
	table, label, advice, source string
}

var (
	archiveCheckWork   = archiveWork{"archive_checks", "副本批量读回", "保留已完成明细", "z.actor,c.origin FROM archive_checks z JOIN copies c ON c.id=z.copy"}
	archiveReviewWork  = archiveWork{"restore_reviews", "隔离目录复查", "请重新复查", "r.actor,c.origin FROM restore_reviews z JOIN replica_restores r ON r.id=z.run JOIN copies c ON c.id=r.copy"}
	archiveRestoreWork = archiveWork{"replica_restores", "副本隔离恢复", "请核对隔离目录", "z.actor,c.origin FROM replica_restores z JOIN copies c ON c.id=z.copy"}
)

// Called in the startup transaction. Queued requests remain eligible for
// dispatch. A lost publication acknowledgement is never proof of success.
func (c *Console) recoverArchiveWork() error {
	for _, op := range []archiveWork{archiveCheckWork, archiveReviewWork, archiveRestoreWork} {
		if err := c.interruptArchiveWork(op, nil); err != nil {
			return err
		}
	}
	return nil
}

// Only startup may reconcile all active rows. A live worker must match its
// own unfinished operation before changing any results or audit records.
func (c *Console) interruptArchiveWork(op archiveWork, only *string) error {
	active := "state IN ('running','canceling')"
	query := "SELECT z.id," + op.source + " WHERE z." + active
	phase := "服务中断，" + op.advice
	var args []string
	if only != nil {
		active += " AND id=?"
		query += " AND z.id=?"
		args = []string{*only}
		phase = "结果未能保存，" + op.advice
	}
	rows, err := c.db.Query(query+" ORDER BY z.rowid", args...)
	if err != nil {
		return err
	}
	if only != nil && len(rows) != 1 {
		return errArchiveChanged
	}
	if op == archiveReviewWork {
		if err := c.db.Exec("DELETE FROM restore_review_issues WHERE review IN (SELECT id FROM restore_reviews WHERE "+active+")", args...); err != nil {
			return err
		}
	}
	for _, row := range rows {
		if err := auditResult(c.db, row[1], op.label+" "+row[0]+" · "+phase, row[2], "interrupted"); err != nil {
			return err
		}
	}
	return c.db.Exec("UPDATE "+op.table+" SET state='interrupted',phase=?,ended=unixepoch() WHERE "+active, append([]string{phase}, args...)...)
}

// Do not replay filesystem work after a failed result commit. Keep serving
// only if both the interruption and its audit record can be committed.
func (c *Console) saveArchiveOutcome(op archiveWork, id string, save func() error) error {
	cause := c.db.Transaction(save)
	if cause == nil {
		return nil
	}
	if err := c.db.Transaction(func() error { return c.interruptArchiveWork(op, &id) }); err != nil {
		return errors.Join(cause, err)
	}
	log.Printf("%s结果提交失败，已记录中断: %v", op.label, cause)
	return nil
}
