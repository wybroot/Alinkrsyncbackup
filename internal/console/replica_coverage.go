package console

import "strconv"

type coverageReport struct {
	Replica, Name, Target, Cron, Zone, Blocked, Next string
	Due                                              string
	Counts                                           map[string]int
	Items                                            []record
}

type backfillTarget struct {
	Replica, Name, Target, Job, Pool, Config, Cron, Zone, Due, Blocked string
}

func (c *Console) backfillTarget(s session, id string) (backfillTarget, error) {
	var v backfillTarget
	if s.Role != "admin" {
		return v, problem("仅管理员可管理历史补复制")
	}
	rows, err := c.db.Query(`SELECT r.id,p.name,r.target,r.job,r.pool,r.config,r.cron,r.zone,r.due,r.enabled,p.host,
 EXISTS(SELECT 1 FROM plan_archives WHERE job=r.job),
 EXISTS(SELECT 1 FROM replica_differences WHERE replica=r.id)
 FROM replicas r JOIN plans p ON p.id=r.job WHERE r.id=?`, id)
	if err != nil {
		return v, err
	}
	if len(rows) != 1 || !s.allowed(rows[0][10]) {
		return v, problem("复制任务不存在或无权访问")
	}
	r := rows[0]
	v = backfillTarget{Replica: r[0], Name: r[1], Target: r[2], Job: r[3], Pool: r[4], Config: r[5], Cron: r[6], Zone: r[7], Due: r[8]}
	t, ok := c.targets[v.Target]
	switch {
	case r[11] == "1":
		v.Blocked = "主任务已归档"
	case r[9] != "1":
		v.Blocked = "复制任务已暂停"
	case !ok || t.ID != v.Pool || t.Fingerprint() != v.Config:
		v.Blocked = "目标池配置已变化，请先核对"
	case r[12] == "1":
		v.Blocked = "主副本记录存在差异，请先核对"
	}
	return v, nil
}

// Classify retained primary points. Even abandoned and expired rows occupy
// their (replica, origin) identity and must never be recreated by backfill.
const coverageSQL = `WITH points AS (
 SELECT a.rowid AS seq,a.id AS origin,k.data_time,b.bytes,b.digest,c.checked,c.id AS copy,
 CASE
 WHEN c.id IS NULL AND (b.status<>'ready' OR unixepoch(k.data_time) IS NULL OR k.requested<>0 OR k.expires<>0) THEN 'blocked'
 WHEN c.id IS NULL THEN 'missing'
 WHEN EXISTS(SELECT 1 FROM replica_differences d WHERE d.id=c.id) THEN 'mismatch'
 WHEN c.state='succeeded' AND (c.checked<=0 OR NOT ` + validCopyMetadata + ` OR ` + invalidCopyCheck + ` OR EXISTS(SELECT 1 FROM readback_warnings w WHERE w.copy=c.id)) THEN 'unverified'
 ELSE c.state END AS status
 FROM runs a JOIN snapshots b USING(id) JOIN protection k USING(id)
 LEFT JOIN copies c ON c.replica=? AND c.origin=a.id
 WHERE a.job=? AND a.state='succeeded' AND NOT EXISTS(SELECT 1 FROM removals m WHERE m.id=a.id)
) `

func backfillCursor(before string) (string, error) {
	if before == "" {
		return "9223372036854775807", nil
	}
	n, err := strconv.ParseInt(before, 10, 64)
	if err != nil || n <= 0 || stamp(n) != before {
		return "", problem("无效的分页参数")
	}
	return before, nil
}

func (c *Console) replicaCoverage(s session, id, before, filter string) (coverageReport, error) {
	var v coverageReport
	t, err := c.backfillTarget(s, id)
	if err != nil {
		return v, err
	}
	cursor, err := backfillCursor(before)
	if err != nil {
		return v, err
	}
	if filter != "" && filter != "missing" {
		return v, problem("未知的覆盖筛选条件")
	}
	v = coverageReport{Replica: id, Name: t.Name, Target: t.Target, Cron: t.Cron, Zone: t.Zone, Due: t.Due, Blocked: t.Blocked, Counts: map[string]int{}}
	counts, err := c.db.Query(coverageSQL+`SELECT status,count(*) FROM points GROUP BY status`, id, t.Job)
	if err != nil {
		return v, err
	}
	for _, row := range counts {
		n, e := strconv.Atoi(row[1])
		if e != nil {
			return v, e
		}
		v.Counts[row[0]] = n
		v.Counts["total"] += n
	}
	v.Items, err = c.records("seq origin time bytes checked state", coverageSQL+`SELECT seq,origin,data_time,bytes,checked,status FROM points
 WHERE seq<? AND (?='' OR status=?) ORDER BY seq DESC LIMIT 51`, id, t.Job, cursor, filter, filter)
	if len(v.Items) > 50 {
		v.Next = v.Items[49]["seq"]
		v.Items = v.Items[:50]
	}
	return v, err
}
