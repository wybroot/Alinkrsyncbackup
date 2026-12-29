package console

import (
	"alinkbackup/internal/backup"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"
)

type drillPlan struct{ Days, Samples, MiB int }

var errDrillPlan = errors.New("演练间隔为 0 至 365 天，抽样 1 至 100 个文件，总量上限为 1 至 4096 MiB")

// Table names are fixed here. Queue keys are job IDs for primary drills
// and replica IDs for independent destination drills.
type drillTables struct{ plans, runs, key, source, wait string }

var primaryDrills = drillTables{"drill_plans", "drills", "job", "plans", "等待主备份空闲"}
var replicaDrills = drillTables{"replica_drill_plans", "replica_drills", "replica", "replicas", "等待副本队列空闲"}

func (c *Console) drillAction(s session, job, op string, in *drillPlan, replica bool) (any, error) {
	tables := primaryDrills
	sql := "SELECT host,id FROM plans WHERE id=?"
	if replica {
		tables = replicaDrills
		sql = "SELECT p.host,p.id FROM plans p JOIN replicas r ON p.id=r.job WHERE r.id=?"
	}
	rows, err := c.db.Query(sql, job)
	if err != nil {
		return nil, err
	}
	if !s.canRun() || len(rows) != 1 || !s.allowsJob(rows[0][0], rows[0][1]) {
		return nil, problem("无权执行演练")
	}
	switch op {
	case "plan":
		if s.Role != "admin" {
			return nil, problem("仅管理员可修改演练计划")
		}
		if in == nil || in.Days < 0 || in.Days > 365 || in.Samples < 1 || in.Samples > 100 || in.MiB < 1 || in.MiB > 4096 {
			return nil, errDrillPlan
		}
		due := int64(0)
		if in.Days > 0 {
			due = now() + int64(in.Days)*86400
		}
		if err = c.db.Exec("INSERT OR REPLACE INTO "+tables.plans+" VALUES(?,?,?,?,?)", job, strconv.Itoa(in.Days), strconv.Itoa(in.Samples), strconv.Itoa(in.MiB), stamp(due)); err != nil {
			return nil, err
		}
		return record{"id": job}, audit(c.db, s.Name, fmt.Sprintf("演练计划 %d 天 / %d 项 / %d MiB", in.Days, in.Samples, in.MiB), job)
	case "run":
		id, err := c.enqueueDrill(tables, job, s.Name)
		return record{"id": id}, err
	default:
		return nil, problem("演练操作无效")
	}
}

// Called inside the same transaction as the schedule cursor update.
func (c *Console) enqueueDrill(t drillTables, job, actor string) (string, error) {
	rows, err := c.db.Query("SELECT id FROM "+t.runs+" WHERE "+t.key+"=? AND state IN ('queued','running')", job)
	if err != nil {
		return "", err
	}
	if len(rows) > 0 {
		return rows[0][0], nil
	}
	id := token()
	err = c.db.Exec(`INSERT INTO `+t.runs+`(id,`+t.key+`,actor,created,samples,mib,state,phase)
 SELECT ?,p.id,?,unixepoch(),coalesce(d.samples,5),coalesce(d.mib,256),'queued',?
 FROM `+t.source+` p LEFT JOIN `+t.plans+` d ON d.`+t.key+`=p.id WHERE p.id=?`, id, actor, t.wait, job)
	if err != nil {
		return "", err
	}
	return id, audit(c.db, actor, "提交恢复演练", id)
}

func (c *Console) scheduleDrills(at int64) error {
	for _, t := range []drillTables{primaryDrills, replicaDrills} {
		rows, err := c.db.Query("SELECT "+t.key+" FROM "+t.plans+" WHERE days>0 AND due>0 AND due<=?", stamp(at))
		if err != nil {
			return err
		}
		for _, r := range rows {
			if _, err = c.enqueueDrill(t, r[0], "@timer"); err != nil {
				return err
			}
			if err = c.db.Exec("UPDATE "+t.plans+" SET due=?+days*86400 WHERE "+t.key+"=?", stamp(at), r[0]); err != nil {
				return err
			}
		}
		if len(rows) > 0 {
			c.notify()
		}
	}
	return nil
}

func (c *Console) finishDrill(id, job, target, state, msg string, elapsed int64, r backup.DrillResult) error {
	table, kind := "drills", "drill"
	if target != "" {
		table = "replica_drills"
		kind = "drill-" + target
		msg = "副本 " + target + " · " + msg
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err = c.db.Exec("UPDATE "+table+" SET state=?,phase=?,ended=unixepoch(),elapsed=?,report=? WHERE id=?", state, msg, stamp(elapsed), string(raw), id); err != nil {
		return err
	}
	alarm := ""
	if state != "succeeded" {
		alarm = "恢复演练未通过，" + msg
	}
	if err = backup.Alarm(c.db, job, kind, alarm); err != nil {
		return err
	}
	return auditResult(c.db, "@worker", "恢复演练 "+msg, id, state)
}

func (c *Console) recoverDrills() error {
	rows, err := c.db.Query("SELECT id,job,'' FROM drills WHERE state='running' UNION ALL SELECT d.id,r.job,r.target FROM replica_drills d JOIN replicas r ON d.replica=r.id WHERE d.state='running'")
	if err != nil {
		return err
	}
	for _, r := range rows {
		msg := "服务中断，请重新演练"
		cleanup := c.store.CleanupDrill
		if r[2] != "" {
			cleanup = c.store.CleanupReplicaDrill
		}
		if cleanup(r[0]) != nil {
			msg = "服务中断，演练临时目录清理失败"
		}
		if err = c.finishDrill(r[0], r[1], r[2], "interrupted", msg, 0, backup.DrillResult{}); err != nil {
			return err
		}
	}
	return nil
}

// Runs only on the primary worker, between backups and retention passes.
func (c *Console) runDrill(parent context.Context) (bool, error) {
	return c.runDrillLane(parent, primaryLane)
}

// Run in the same transaction that records the result and updates the alarm.
func (c *Console) drillCurrent(lane int, row record, report backup.DrillResult) (bool, error) {
	if lane == primaryLane {
		return c.store.PrimaryDrillCurrent(c.db, row["job"], row["version"], report)
	}
	dst := c.targets[row["target"]]
	if dst.ID != row["pool"] || dst.Fingerprint() != row["config"] {
		return false, nil
	}
	valid, err := c.db.Query(`SELECT 1 FROM copies c JOIN replicas r ON r.id=c.replica
 WHERE c.id=? AND c.replica=? AND c.origin=? AND c.digest=? AND c.data_time=? AND c.bytes=?
 AND r.job=? AND r.target=? AND r.config=? AND r.pool=? AND `+eligibleDrillCopy,
		row["copy"], row["replica"], row["version"], row["digest"], row["dataTime"], row["bytes"],
		row["job"], row["target"], row["config"], row["pool"])
	return len(valid) == 1, err
}

func (c *Console) runDrillLane(parent context.Context, lane int) (bool, error) {
	c.mu.Lock()
	columns := "id job samples mib version"
	query := `SELECT d.id,d.job,d.samples,d.mib,
 (SELECT r.id FROM runs r JOIN snapshots b USING(id) WHERE r.job=d.job AND b.status='ready'
 AND r.id NOT IN(SELECT id FROM removals) ORDER BY r.rowid DESC LIMIT 1)
 FROM drills d JOIN plans p ON p.id=d.job WHERE d.state='queued'`
	table, firstPhase, hours := "drills", "全量校验主池版本", c.settings.Values.BackupHours
	if lane == copyLane {
		table, firstPhase, hours = "replica_drills", "全量校验副本版本", c.settings.Values.CopyHours
		columns += " target config digest pool dataTime bytes copy replica"
		query = `SELECT d.id,r.job,d.samples,d.mib,v.origin,r.target,r.config,v.digest,r.pool,v.data_time,v.bytes,v.id,r.id
 FROM replica_drills d JOIN replicas r ON r.id=d.replica
 LEFT JOIN copies v ON v.id=(SELECT c.id FROM copies c WHERE c.replica=r.id AND ` + eligibleDrillCopy + `
 ORDER BY ` + dataTimeKey("c.data_time") + ` DESC,c.id DESC LIMIT 1)
 WHERE d.state='queued'`
	}
	filter, args, err := c.maintenanceFilter(now(), true, lane == copyLane)
	if err != nil {
		c.mu.Unlock()
		return false, err
	}
	rows, err := c.records(columns, query+filter+" ORDER BY d.rowid LIMIT 1", args...)
	if err != nil || len(rows) == 0 {
		c.mu.Unlock()
		return false, err
	}
	settings := c.settings.Values
	if !c.transfers.claim(lane, settings.Concurrency) {
		c.mu.Unlock()
		return false, nil
	}
	defer c.releaseTransfer(lane)
	row := rows[0]
	id, job, version := row["id"], row["job"], row["version"]
	count, _ := strconv.Atoi(row["samples"])
	mib, _ := strconv.ParseInt(row["mib"], 10, 64)
	target := row["target"]
	var dst backup.Target
	if lane == copyLane {
		dst = c.targets[target]
	}
	err = c.db.Exec("UPDATE "+table+" SET state='running',started=unixepoch(),version=?,phase=? WHERE id=?", version, firstPhase, id)
	c.mu.Unlock()
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(parent, time.Duration(hours)*time.Hour)
	defer cancel()
	start := time.Now()
	var report backup.DrillResult
	state, msg := "failed", "没有可用主池版本"
	if lane == copyLane {
		msg = "没有已发布并通过校验的副本"
	}
	if version != "" {
		progress := func(phase string) {
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.db.Exec("UPDATE "+table+" SET phase=? WHERE id=?", phase, id) != nil {
				cancel()
			}
		}
		if lane == primaryLane {
			report, err = c.store.Drill(ctx, id, version, count, mib<<20, progress)
		} else if dst.ID == "" || dst.ID != row["pool"] || dst.Fingerprint() != row["config"] {
			err = errors.New("副本池配置已变更")
		} else if size, e := strconv.ParseInt(row["bytes"], 10, 64); e != nil || size < 0 {
			err = backup.ErrReplicaVerify
		} else {
			point := backup.ReplicaPoint{Target: dst, Job: job, CopyPoint: backup.CopyPoint{
				ID: version, Digest: row["digest"], DataTime: row["dataTime"], Bytes: size,
			}}
			report, err = c.store.DrillReplica(backup.WithBandwidth(ctx, settings.CopyKiB), point, id, count, mib<<20, progress)
		}
		switch {
		case errors.Is(err, backup.ErrDrillCleanup):
			msg = err.Error()
		case parent.Err() != nil:
			state, msg = "interrupted", "服务停止，请重新演练"
		case ctx.Err() != nil:
			msg = "演练超时或中断"
		case err != nil:
			msg = err.Error()
		case report.Warnings > 0:
			state, msg = "partial", "内容一致，权限、属主或时间存在差异"
		default:
			state, msg = "succeeded", "样本恢复和读回校验通过"
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return true, c.db.Transaction(func() error {
		if state == "succeeded" || state == "partial" {
			current, err := c.drillCurrent(lane, row, report)
			if err != nil {
				return err
			}
			if !current {
				state, msg = "failed", "演练期间版本记录或可用状态发生变化，请核对后重新演练"
			}
		}
		return c.finishDrill(id, job, target, state, msg, time.Since(start).Milliseconds(), report)
	})
}

func (c *Console) drillPlans(s session) ([]record, error) {
	plans, err := c.records("job days samples mib due active", `SELECT p.id,coalesce(d.days,0),coalesce(d.samples,5),coalesce(d.mib,256),coalesce(d.due,0),
 (SELECT state FROM drills WHERE job=p.id AND state IN ('queued','running')) FROM plans p LEFT JOIN drill_plans d ON d.job=p.id WHERE `+jobScopeSQL, s.Scope)
	if err != nil {
		return nil, err
	}
	replicas, err := c.records("job days samples mib due active replica target lastDrill", `SELECT p.id,coalesce(d.days,0),coalesce(d.samples,5),coalesce(d.mib,256),coalesce(d.due,0),
 (SELECT state FROM replica_drills WHERE replica=r.id AND state IN ('queued','running')),r.id,r.target,
 (SELECT max(ended) FROM replica_drills WHERE replica=r.id AND state='succeeded')
 FROM replicas r JOIN plans p ON p.id=r.job LEFT JOIN replica_drill_plans d ON d.replica=r.id WHERE `+jobScopeSQL, s.Scope)
	if err != nil {
		return nil, err
	}
	return append(plans, replicas...), nil
}

func (c *Console) drillView(s session, result map[string]any) error {
	if !s.canRun() && s.Role != "auditor" {
		return problem("无权查看演练报告")
	}
	plans, err := c.drillPlans(s)
	if err != nil {
		return err
	}
	result["drillPlans"] = plans
	result["drills"], err = c.records("id job name actor created samples mib state phase version started ended elapsed report replica target", `SELECT * FROM (
 SELECT d.id,p.id,p.name,d.actor,d.created,d.samples,d.mib,d.state,d.phase,d.version,d.started,d.ended,d.elapsed,d.report,'','',d.rowid AS seq
 FROM drills d JOIN plans p ON p.id=d.job WHERE `+jobScopeSQL+`
 UNION ALL SELECT d.id,p.id,p.name,d.actor,d.created,d.samples,d.mib,d.state,d.phase,d.version,d.started,d.ended,d.elapsed,d.report,r.id,r.target,d.rowid
 FROM replica_drills d JOIN replicas r ON r.id=d.replica JOIN plans p ON p.id=r.job WHERE `+jobScopeSQL+`)
 ORDER BY ended IS NULL DESC,created DESC,seq DESC,id DESC LIMIT 100`, s.Scope, s.Scope)
	return err
}
