package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"fmt"
	"strconv"
)

type replicaLimits struct {
	LagHours, MaxHours int
}

// Use the same ordering for the displayed primary, initial copy and manual catch-up.
var latestPrimary = `SELECT a.id FROM runs a JOIN snapshots b USING(id) JOIN protection k USING(id)
 WHERE a.job=r.job AND a.state='succeeded' AND b.status='ready'
 AND a.id NOT IN (SELECT id FROM removals) AND unixepoch(k.data_time) IS NOT NULL
 ORDER BY ` + dataTimeKey("k.data_time") + ` DESC,a.rowid DESC LIMIT 1`

func (c *Console) queueLatest(id, state string) error {
	return c.db.Exec(`INSERT INTO copies(replica,origin,data_time,digest,bytes,state)
 SELECT r.id,b.id,k.data_time,b.digest,b.bytes,? FROM replicas r
 JOIN snapshots b ON b.id=(`+latestPrimary+`) JOIN protection k ON k.id=b.id WHERE r.id=?`, state, id)
}

// A primary removed by retention is no longer comparable. Its verified replica
// remains usable independently. Compare only catalog facts, never remote files here.
const replicaDifferences = `CREATE VIEW IF NOT EXISTS replica_differences AS
 SELECT c.replica,c.id,c.origin FROM copies c JOIN replicas r ON r.id=c.replica
 JOIN snapshots b ON b.id=c.origin JOIN runs a ON a.id=b.id JOIN protection k ON k.id=b.id
 WHERE c.state NOT IN ('abandoned','expired','retiring') AND c.origin NOT IN (SELECT id FROM removals)
 AND (c.digest<>b.digest OR c.bytes<>b.bytes OR c.data_time<>k.data_time OR a.job<>r.job)`

// Compare only immutable bindings. Paths and connection settings never enter
// the query or the response. The configured replica IDs are computed once.
func targetBindings(targets map[string]backup.Target) (string, error) {
	type binding struct{ Pool, Config string }
	bindings := make(map[string]binding, len(targets))
	for name, t := range targets {
		if t.ID != "" {
			bindings[name] = binding{t.ID, t.Fingerprint()}
		}
	}
	raw, err := json.Marshal(bindings)
	return string(raw), err
}

const configuredReplicas = `SELECT r.id FROM json_each(?) t JOIN replicas r ON r.target=t.key
 WHERE r.pool=json_extract(t.value,'$.Pool') AND r.config=json_extract(t.value,'$.Config')`

// After primary expiry there may be no snapshot left for replica_differences
// to compare. Reject malformed catalog fields before ranking or paginating.
// The signed archive is still checked on read.
const validCopyBytes = "(typeof(c.bytes)='integer' AND c.bytes>=0)"
const validCopyMetadata = `(` + validCopyBytes + `
 AND typeof(c.origin)='text' AND length(c.origin)=32 AND c.origin NOT GLOB '*[^0-9a-f]*' AND instr(c.origin,char(0))=0
 AND typeof(c.digest)='text' AND length(c.digest)=64 AND c.digest NOT GLOB '*[^0-9a-f]*' AND instr(c.digest,char(0))=0)`

// A malformed size cannot offset space used by other copies or turn an
// integer total into a floating-point value in the health dashboard.
const copyByteSum = `coalesce(sum(c.bytes) FILTER (WHERE ` + validCopyBytes + `),0)`

// SQLite accepts impossible dates, hour 24 and whitespace in timestamps
// that the signed copy reader rejects. Normalize only the local whole second
// to validate the calendar without rounding a fraction or applying the zone.
const validCopyTime = `(unixepoch(c.data_time) IS NOT NULL
 AND strftime('%Y-%m-%dT%H:%M:%S',substr(c.data_time,1,19),'+0 seconds') IS substr(c.data_time,1,19)
 AND (substr(c.data_time,-1)='Z' OR substr(c.data_time,-6) GLOB '[-+]??:??')
 AND substr(c.data_time,20) NOT GLOB '*[^.0-9Z:+-]*')`

// c.checked stores whole seconds. Strip fractional data time before UTC
// conversion so SQLite cannot round .999999999 into the next second.
const invalidCopyCheck = `(typeof(c.checked)<>'integer' OR c.checked>unixepoch()
 OR NOT ` + validCopyTime + `
 OR coalesce(unixepoch(substr(c.data_time,1,19)||
 CASE WHEN substr(c.data_time,-1)='Z' THEN 'Z' ELSE substr(c.data_time,-6) END)>c.checked,1))`

// Alias the copies row as c. A completed transfer keeps its historical
// result even if the copy can no longer be selected for a drill.
const copyIssue = `CASE
 WHEN coalesce(c.checked,0)<=0 THEN '尚未通过整版读回'
 WHEN EXISTS(SELECT 1 FROM replica_cleanup WHERE copy=c.id AND state IN ('waiting','deleting')) THEN '副本已申请清理'
 WHEN EXISTS(SELECT 1 FROM readback_warnings WHERE copy=c.id) THEN '文件读回失败，待整版复核'
 WHEN EXISTS(SELECT 1 FROM replica_differences WHERE id=c.id) THEN '主副本记录不一致'
 WHEN NOT ` + validCopyMetadata + ` THEN '副本版本、摘要或字节数异常'
 WHEN ` + invalidCopyCheck + ` THEN '副本数据时间或读回校验时间异常，请核对时钟并复核'
 ELSE '' END`

const eligibleDrillCopy = `c.state='succeeded' AND c.checked>0 AND (` + copyIssue + `)=''`

const targetIssue = "目标池配置缺失或已变化"
const copyUnavailable = `CASE WHEN c.state='succeeded' THEN
 CASE WHEN r.id NOT IN (` + configuredReplicas + `) THEN '` + targetIssue + `' ELSE ` + copyIssue + ` END
 ELSE '' END`

func (c *Console) replicaOverview(scope, id string, at int64) ([]record, error) {
	bindings, err := targetBindings(c.targets)
	if err != nil {
		return nil, err
	}
	return c.replicaOverviewWithBindings(scope, id, at, bindings)
}

func (c *Console) replicaOverviewWithBindings(scope, id string, at int64, bindings string) ([]record, error) {
	// During a routine recheck the last readback still sets the freshness
	// deadline. Only recommend a drill if another copy is eligible right now.
	rows, err := c.records("id job name target enabled cron zone due recheck days pending bytes oldest latest used warnMiB lagHours maxHours revision sourceOrigin sourceState latestOrigin lastChecked mismatch primaryDue primaryCron primaryZone primaryHours graceMinutes readbackCount configured published sourceIssue latestState drillable",
		`SELECT r.id,r.job,p.name,r.target,r.enabled,r.cron,r.zone,r.due,r.recheck,coalesce((SELECT days FROM inspection_plans WHERE job=r.job AND replica=r.id),30*r.recheck),
 (SELECT count(*) FROM copies WHERE replica=r.id AND checked=0 AND state IN ('waiting','queued','running','failed')),
 (SELECT `+copyByteSum+` FROM copies c WHERE c.replica=r.id AND checked=0 AND state IN ('waiting','queued','running','failed')),
 (SELECT min(created) FROM copies WHERE replica=r.id AND checked=0 AND state IN ('waiting','queued','running','failed')),
 good.data_time,(SELECT `+copyByteSum+` FROM copies c WHERE c.replica=r.id AND checked>0),
 coalesce((SELECT warn_mib FROM replica_retention WHERE replica=r.id),0),
 coalesce(l.lag_hours,24),coalesce(l.max_hours,0),coalesce(l.revision,'initial'),
 src.id,CASE WHEN c.state='succeeded' AND EXISTS(SELECT 1 FROM readback_warnings WHERE copy=c.id) THEN 'unverified' ELSE c.state END,good.origin,good.checked,
 (SELECT origin FROM replica_differences WHERE replica=r.id ORDER BY id DESC LIMIT 1),
 p.due,p.cron,p.zone,f.max_hours,f.grace_minutes,(SELECT count(*) FROM readback_warnings w WHERE w.replica=r.id),
 r.id IN (`+configuredReplicas+`),EXISTS(SELECT 1 FROM copies WHERE replica=r.id AND state='succeeded'),
 CASE WHEN c.state='succeeded' THEN `+copyIssue+` ELSE '' END,good.state,
 CASE WHEN good.state='succeeded' THEN 1 WHEN good.id IS NULL THEN 0
 ELSE EXISTS(SELECT 1 FROM copies c WHERE c.replica=r.id AND `+eligibleDrillCopy+`) END
 FROM replicas r JOIN plans p ON p.id=r.job JOIN plan_freshness f ON f.job=r.job
 LEFT JOIN replica_freshness l ON l.replica=r.id
 LEFT JOIN snapshots src ON src.id=(`+latestPrimary+`)
 LEFT JOIN copies c ON c.replica=r.id AND c.origin=src.id
 LEFT JOIN copies good ON good.id=(SELECT c.id FROM copies c
 WHERE c.replica=r.id AND c.checked>0 AND (c.state='succeeded' OR
 (c.state IN ('queued','running') AND NOT EXISTS(SELECT 1 FROM incidents WHERE job=r.job AND kind='copy-'||c.id AND closed IS NULL)))
 AND (`+copyIssue+`)=''
 ORDER BY `+dataTimeKey("c.data_time")+` DESC,c.id DESC LIMIT 1)
 WHERE `+jobScopeSQL+` AND (?='' OR r.id=?) ORDER BY r.rowid DESC`, bindings, scope, id, id)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if err = replicaStatus(r, at); err != nil {
			return nil, err
		}
		delete(r, "configured")
		delete(r, "published")
	}
	return rows, nil
}

func replicaStatus(r record, at int64) error {
	if r["readbackCount"] != "" && r["readbackCount"] != "0" {
		r["readback"] = r["readbackCount"] + " 份副本有文件读回失败，待整版复核"
	}
	if r["mismatch"] != "" {
		r["difference"] = "主副本记录不一致，请核对源版本和摘要"
	}
	if r["configured"] == "0" {
		r["unavailable"] = targetIssue
		r["drillable"] = "0"
		r["latest"], r["latestOrigin"], r["lastChecked"], r["latestState"] = "", "", "", ""
	} else if r["latest"] == "" && r["published"] == "1" && r["readback"] == "" && r["difference"] == "" {
		r["unavailable"] = "当前没有可供演练的副本，请核对清理状态和校验记录"
	}
	if r["enabled"] != "1" {
		return nil
	}
	if r["sourceOrigin"] != "" && r["sourceState"] == "" {
		r["gap"] = "最新主版本没有复制记录"
	}
	if r["oldest"] != "" {
		created, e := strconv.ParseInt(r["oldest"], 10, 64)
		if e != nil {
			return e
		}
		hours, e := strconv.ParseInt(r["lagHours"], 10, 64)
		if e != nil {
			return e
		}
		deadline := created + hours*3600
		r["lagDeadline"] = stamp(deadline)
		if at > deadline {
			r["lag"] = "待复制版本积压超时"
		}
	}
	if r["latest"] == "" {
		return nil
	}
	hours := r["maxHours"]
	if hours == "0" {
		if r["primaryDue"] == "0" {
			return nil
		}
		hours = r["primaryHours"]
	}
	data, e := backup.ParseTimestamp(r["latest"])
	if e != nil {
		r["expired"] = "副本数据时间无效"
		return nil
	}
	grace, e := strconv.ParseInt(r["graceMinutes"], 10, 64)
	if e != nil {
		return e
	}
	deadline, e := dataDeadline(data, hours, r["primaryCron"], r["primaryZone"], grace*60)
	if e != nil {
		return e
	}
	r["dataDeadline"] = stamp(deadline)
	if at > deadline {
		r["expired"] = "最近可用副本的数据已过期"
	}
	return nil
}

// Replica notifications are independent of primary backup health. The copy
// queue already pins pending versions; aging copies must not pin the entire job.
func (c *Console) monitorReplicas(at int64, id string) error {
	rows, err := c.replicaOverview("*", id, at)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	open, err := c.db.Query("SELECT kind FROM incidents WHERE closed IS NULL AND kind LIKE 'replica-%'")
	if err != nil {
		return err
	}
	active := map[string]bool{}
	for _, i := range open {
		active[i[0]] = true
	}
	for _, r := range rows {
		for _, key := range []string{"lag", "expired", "gap", "difference"} {
			kind := "replica-" + key + "-" + r["id"]
			if (r[key] != "") == active[kind] {
				continue
			}
			if r[key] != "" {
				err = c.db.Exec("INSERT INTO incidents(job,kind,opened) VALUES(?,?,unixepoch())", r["job"], kind)
			} else {
				err = c.db.Exec("UPDATE incidents SET closed=unixepoch() WHERE job=? AND kind=? AND closed IS NULL", r["job"], kind)
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *Console) updateReplicaHealth(s session, id, op string, in action) error {
	if s.Role != "admin" {
		return problem("仅管理员可设置副本时效或补复制")
	}
	rows, err := c.replicaOverview(s.Scope, id, now())
	if err != nil {
		return err
	}
	if len(rows) != 1 {
		return problem("复制任务不存在或无权访问")
	}
	r := rows[0]
	var label string
	if op == "catch-up" {
		if r["gap"] == "" || in.Origin != r["sourceOrigin"] {
			return problem("最新版本已变化、已有复制记录或任务已暂停，请刷新")
		}
		if err = c.queueLatest(id, "queued"); err != nil {
			return err
		}
		label = "补复制最新版本 " + in.Origin
	} else {
		f := in.ReplicaLimits
		if f == nil || f.LagHours < 1 || f.LagHours > 8760 || f.MaxHours < 0 || f.MaxHours > 8760 {
			return problem("积压时限为 1 至 8760 小时，数据时限为 0 至 8760 小时")
		}
		if in.Token != r["revision"] {
			return problem("副本时效设置已变化，请刷新")
		}
		if err = c.db.Exec(`INSERT INTO replica_freshness(replica,lag_hours,max_hours,revision) VALUES(?,?,?,?)
 ON CONFLICT(replica) DO UPDATE SET lag_hours=excluded.lag_hours,max_hours=excluded.max_hours,revision=excluded.revision`, id, strconv.Itoa(f.LagHours), strconv.Itoa(f.MaxHours), token()); err != nil {
			return err
		}
		label = fmt.Sprintf("修改副本时效 积压 %d 小时 数据 %d 小时", f.LagHours, f.MaxHours)
	}
	if err = c.monitorReplicas(now(), id); err != nil {
		return err
	}
	return audit(c.db, s.Name, label, id)
}
