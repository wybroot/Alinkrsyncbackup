package console

import (
	"alinkbackup/internal/backup"
	"context"
	"fmt"
	"time"
)

// A replica recheck has both an inspection and a copy attempt. As in the
// live worker, record a single outcome for that operation before requeueing.
func (c *Console) recoverInspectionsAndCopies() error {
	const msg = "服务中断，未确认结果"
	rows, err := c.db.Query(`SELECT id,origin,replica,target FROM inspections i
 WHERE state='running' AND (replica='' OR NOT EXISTS (
 SELECT 1 FROM copies c JOIN copy_attempts a ON a.copy=c.id
 WHERE c.replica=i.replica AND c.origin=i.origin AND a.kind='verify' AND a.state='running'))`)
	if err != nil {
		return err
	}
	for _, row := range rows {
		actor, action := "@worker", "主池巡检 "
		if row[2] != "" {
			actor, action = "@replica", row[3]+" 副本复核 "
		}
		if err := auditResult(c.db, actor, action+row[0]+" · "+msg, row[1], "interrupted"); err != nil {
			return err
		}
	}
	rows, err = c.db.Query(`SELECT r.target,c.origin,a.kind,a.copy,a.attempt
 FROM copy_attempts a JOIN copies c ON c.id=a.copy JOIN replicas r ON r.id=c.replica WHERE a.state='running'`)
	if err != nil {
		return err
	}
	for _, row := range rows {
		kind := "复制"
		if row[2] == "verify" {
			kind = "复核"
		}
		action := fmt.Sprintf("%s 副本%s中断 · %s 第 %s 次，未确认结果", row[0], kind, row[3], row[4])
		if err := auditResult(c.db, "@replica", action, row[1], "interrupted"); err != nil {
			return err
		}
	}
	if err := c.db.Exec("UPDATE inspections SET state='interrupted',phase=?,ended=unixepoch() WHERE state='running'", msg); err != nil {
		return err
	}
	return c.db.Exec(`UPDATE copy_attempts SET state='interrupted',result=?,
 phase=coalesce((SELECT phase FROM copies WHERE id=copy_attempts.copy AND state='running'), phase)
 WHERE state='running'`, msg)
}

// The primary and replica workers keep ownership of reads and verification.
// These records describe full inspection attempts, separate from publication.
func (c *Console) startInspection(id, job, origin, replica, target, digest, size, reason string) error {
	return c.db.Exec("INSERT INTO inspections(id,job,origin,replica,target,digest,bytes,reason,started) VALUES(?,?,?,?,?,?,?,?,unixepoch())", id, job, origin, replica, target, digest, size, reason)
}
func (c *Console) finishInspection(id, state, msg string, read int64) error {
	// Live updates are throttled. Commit the final byte count with the
	// outcome even if the last progress event was never shown.
	return c.db.Exec(`UPDATE inspections SET state=?,phase=?,ended=unixepoch(),
 done=CASE WHEN ?='succeeded' THEN bytes ELSE max(done,CAST(? AS INTEGER)) END WHERE id=?`, state, msg, state, stamp(read), id)
}
func (c *Console) inspectionProgress(id string, p backup.CopyProgress) error {
	// A phase-only update (e.g. Object Lock confirmation) carries no
	// measurement of bytes read during this inspection.
	if p.Done == 0 && p.Total == 0 {
		return c.db.Exec("UPDATE inspections SET phase=? WHERE id=?", p.Phase, id)
	}
	return c.db.Exec("UPDATE inspections SET phase=?,done=? WHERE id=?", p.Phase, stamp(p.Done), id)
}

func (c *Console) inspectPrimary(ctx context.Context, at time.Time) error {
	c.mu.Lock()
	rows, err := c.db.Query(`SELECT b.id,r.job,b.digest,b.bytes,p.requested
 FROM protection p JOIN snapshots b USING(id) JOIN runs r USING(id)
 LEFT JOIN inspection_plans i ON i.job=r.job AND i.replica=''
 WHERE (p.requested=1 OR p.checked+coalesce(i.days,30)*86400<=CAST(? AS INTEGER))
 AND p.id NOT IN (SELECT id FROM removals)
 AND NOT EXISTS(SELECT 1 FROM inspections h WHERE h.origin=p.id AND h.replica='' AND h.state='blocked' AND h.ended>unixepoch()-60)
 ORDER BY p.requested DESC,p.checked,p.id LIMIT 1`, stamp(at.Unix()))
	if err != nil || len(rows) == 0 {
		c.mu.Unlock()
		return err
	}
	r := rows[0]
	id := token()
	reason := "定期"
	if r[4] == "1" {
		reason = "申请或关联复核"
	}
	err = c.startInspection(id, r[1], r[0], "", "", r[2], r[3], reason)
	c.mu.Unlock()
	if err != nil {
		return err
	}
	var last time.Time
	var read int64
	var progressErr error
	progress := func(p backup.CopyProgress) {
		read = p.Done
		if progressErr != nil || time.Since(last) < time.Second {
			return
		}
		last = time.Now()
		c.mu.Lock()
		progressErr = c.inspectionProgress(id, p)
		c.mu.Unlock()
	}
	_, _, verifyErr := c.store.VerifyWithProgress(ctx, r[0], progress)
	c.mu.Lock()
	defer c.mu.Unlock()
	err = c.db.Transaction(func() error {
		state, msg := "succeeded", "主池读回校验通过"
		if ctx.Err() != nil {
			state, msg = "interrupted", "巡检中断，未确认结果"
		} else if verifyErr != nil {
			status, e := c.db.Query("SELECT status FROM snapshots WHERE id=?", r[0])
			if e != nil {
				return e
			}
			state, msg = "blocked", "未能完成校验，请检查主池和控制库"
			if len(status) > 0 && status[0][0] == "suspect" {
				state, msg = "failed", "版本疑似损坏，已冻结清理"
			} else {
				if e = backup.Alarm(c.db, r[1], "inspection", "主池巡检未完成，请检查存储和控制库"); e != nil {
					return e
				}
			}
		}
		if state == "succeeded" {
			if e := backup.Alarm(c.db, r[1], "inspection", ""); e != nil {
				return e
			}
		}
		if e := c.finishInspection(id, state, msg, read); e != nil {
			return e
		}
		return auditResult(c.db, "@worker", msg, r[0], state)
	})
	if err != nil {
		return err
	}
	return progressErr
}

func (c *Console) inspectionAction(s session, id, op string, days *int, copyPlan bool) (any, error) {
	if !s.canRun() {
		return nil, problem("无巡检权限")
	}
	sql := "SELECT id,host,1 FROM plans WHERE id=?"
	replica := ""
	if copyPlan {
		replica = id
		sql = "SELECT p.id,p.host,r.enabled FROM replicas r JOIN plans p ON p.id=r.job WHERE r.id=?"
	}
	rows, err := c.db.Query(sql, id)
	if err != nil {
		return nil, err
	}
	if len(rows) != 1 || !s.allowsJob(rows[0][1], rows[0][0]) {
		return nil, problem("无权巡检该位置")
	}
	job := rows[0][0]
	label := ""
	switch op {
	case "plan":
		if s.Role != "admin" || days == nil || *days < 0 || *days > 365 || !copyPlan && *days == 0 {
			return nil, problem("仅管理员可设置 1 至 365 天的周期，副本可设为 0 关闭定期复核")
		}
		if err = c.db.Exec("INSERT OR REPLACE INTO inspection_plans(job,replica,days) VALUES(?,?,?)", job, replica, fmt.Sprint(*days)); err != nil {
			return nil, err
		}
		if copyPlan {
			flag := "0"
			if *days > 0 {
				flag = "1"
			}
			if err = c.db.Exec("UPDATE replicas SET recheck=? WHERE id=?", flag, replica); err != nil {
				return nil, err
			}
		}
		label = fmt.Sprintf("巡检周期 %d 天", *days)
	case "run":
		if rows[0][2] != "1" {
			return nil, problem("复制计划已暂停，请先恢复复制")
		}
		skipped := "0"
		if copyPlan {
			const eligible = `c.replica=? AND c.checked>0 AND c.state='succeeded'`
			busy, e := c.db.Query("SELECT count(*) FROM copies c WHERE "+eligible+" AND "+replicaCheckBusy, id)
			if e != nil {
				return nil, e
			}
			skipped = busy[0][0]
			err = c.db.Exec("UPDATE copies AS c SET state='queued',phase='已申请副本复核' WHERE "+eligible+" AND NOT "+replicaCheckBusy, id)
		} else {
			err = c.db.Exec(`UPDATE protection SET requested=1,expires=0 WHERE requested=0
 AND id IN (SELECT id FROM runs WHERE job=?) AND id NOT IN (SELECT id FROM removals)
 AND id NOT IN (SELECT origin FROM inspections WHERE replica='' AND state='running')`, job)
		}
		if err != nil {
			return nil, err
		}
		count, e := c.db.Query("SELECT changes()")
		if e != nil {
			return nil, e
		}
		label = "申请全量巡检 " + count[0][0] + " 个版本"
		if skipped != "0" {
			label += "，跳过占用中的副本 " + skipped + " 份"
		}
		if e = audit(c.db, s.Name, label, id); e != nil {
			return nil, e
		}
		return record{"id": id, "count": count[0][0], "skipped": skipped}, nil
	default:
		return nil, problem("未知巡检操作")
	}
	return record{"id": id}, audit(c.db, s.Name, label, id)
}

// Scope before aggregation and limits. Published copies survive their original
// snapshot, so this query never requires a primary snapshot for a replica.
func (c *Console) inspectionView(s session, out map[string]any, job string) error {
	if !s.canRun() && s.Role != "auditor" {
		return problem("无巡检查看权限")
	}
	filter := ` WHERE ` + jobScopeSQL + ` AND (?='' OR p.id=?)`
	args := []string{s.Scope, job, job}
	var err error
	out["inspectionPlans"], err = c.records("job name replica target enabled days total pending failed bytes next",
		`WITH locations AS (
 SELECT p.id job,'' replica,'' target,1 enabled,30 days FROM plans p
 UNION ALL SELECT r.job,r.id,r.target,r.enabled,30*r.recheck FROM replicas r
 ), points AS (
 SELECT r.job,'' replica,b.id origin,k.checked,k.requested pending,b.status='suspect' failed,b.bytes
 FROM runs r JOIN snapshots b USING(id) JOIN protection k USING(id) WHERE b.id NOT IN(SELECT id FROM removals)
 UNION ALL SELECT r.job,c.replica,c.origin,c.checked,c.state IN ('queued','running'),c.state='failed',CASE WHEN `+validCopyBytes+` THEN c.bytes END
 FROM copies c JOIN replicas r ON r.id=c.replica WHERE c.checked>0 AND c.state NOT IN ('abandoned','expired','retiring')
 )
 SELECT p.id,p.name,l.replica,l.target,l.enabled,coalesce(i.days,l.days),
 count(x.origin),coalesce(sum(x.pending),0),coalesce(sum(x.failed),0),coalesce(sum(x.bytes),0),
 CASE WHEN l.enabled=1 AND coalesce(i.days,l.days)>0 THEN min(CASE WHEN x.failed=0 OR l.replica='' THEN x.checked END)+coalesce(i.days,l.days)*86400 END
 FROM plans p JOIN locations l ON l.job=p.id LEFT JOIN inspection_plans i ON i.job=l.job AND i.replica=l.replica
 LEFT JOIN points x ON x.job=l.job AND x.replica=l.replica`+filter+" GROUP BY p.id,l.replica ORDER BY p.name,l.target", args...)
	if err != nil {
		return err
	}
	out["inspectionIssues"], err = c.records("job name target origin copy checked message enabled",
		`WITH issues AS (
 SELECT r.job,'' target,b.id origin,'' copy,k.checked,'主池版本疑似损坏，清理已冻结' message,1 enabled
 FROM snapshots b JOIN runs r USING(id) JOIN protection k USING(id) WHERE b.status='suspect' AND b.id NOT IN(SELECT id FROM removals)
 UNION ALL SELECT r.job,r.target,c.origin,c.id,c.checked,c.phase,r.enabled FROM copies c JOIN replicas r ON r.id=c.replica WHERE c.checked>0 AND c.state='failed'
 )
 SELECT p.id,p.name,x.target,x.origin,x.copy,x.checked,x.message,x.enabled FROM issues x JOIN plans p ON p.id=x.job`+filter+" ORDER BY x.checked DESC,x.origin LIMIT 100", args...)
	if err != nil {
		return err
	}
	out["inspections"], err = c.records("id job name origin replica target digest bytes reason started ended state phase done",
		`SELECT i.id,i.job,p.name,i.origin,i.replica,i.target,i.digest,i.bytes,i.reason,i.started,i.ended,i.state,i.phase,i.done
 FROM inspections i JOIN plans p ON p.id=i.job`+filter+" ORDER BY i.state='running' DESC,i.rowid DESC LIMIT 100", args...)
	return err
}
