package console

import (
	"alinkbackup/internal/backup"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

type replicaPolicy struct {
	Enabled      bool
	Recent, Days int
	WarnMiB      int64
}

type replicaPoint struct {
	Cleanup, Ticket, Detail                  string
	Due                                      int64
	Origin, State, DataTime, Reason          string
	Bytes, Published, Checked, LockedThrough int64
	ProtectedUntil                           int64 `json:",omitempty"`
	Candidate, ReadbackWarning               bool
	Retrying                                 bool   `json:",omitempty"`
	Keeper                                   string `json:",omitempty"`
}

type replicaPreview struct {
	Driver                        string
	Policy                        replicaPolicy
	Token, Target, Mode           string
	Used, Pending, CandidateBytes int64
	Candidates                    int
	TimeInvalid                   bool `json:",omitempty"`
	ProtectionInvalid             bool `json:",omitempty"`
	Versions                      []replicaPoint
	keeper                        string // Newest verified point not scheduled for removal, even if no candidate remains.
}

// This is a forecast over the copy ledger, never a deletion authorization.
// Budget alerts are separate from primary retention freezes.
func (c *Console) replicaBudget(id string) error {
	rows, err := c.db.Query(`SELECT r.job,p.warn_mib>0 AND
 (SELECT coalesce(sum(bytes),0) FROM copies WHERE replica=r.id AND checked>0)>=p.warn_mib*1048576
 FROM replicas r JOIN replica_retention p ON p.replica=r.id WHERE r.id=?`, id)
	if err != nil || len(rows) == 0 {
		return err
	}
	kind := "replica-budget-" + id
	if rows[0][1] == "1" {
		return c.db.Exec("INSERT OR IGNORE INTO incidents(job,kind,opened) VALUES(?,?,unixepoch())", rows[0][0], kind)
	}
	return c.db.Exec("UPDATE incidents SET closed=unixepoch() WHERE job=? AND kind=? AND closed IS NULL", rows[0][0], kind)
}

// Source version IDs and manifest digests are stored as lowercase hex. Intermediate
// points that count towards Recent are not read by PrepareRemoval.
func validCopyHex(value string, size int) bool {
	if len(value) != size {
		return false
	}
	for _, ch := range value {
		if !(ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f') {
			return false
		}
	}
	return true
}

func (c *Console) replicaRetention(s session, id string, in action) (any, error) {
	if s.Role != "admin" {
		return nil, problem("仅管理员可管理副本保留规则")
	}
	rows, err := c.db.Query(`SELECT r.target,r.config,r.job,coalesce(p.enabled,0),coalesce(p.recent,7),coalesce(p.days,30),coalesce(p.warn_mib,0),coalesce(p.revision,''),
 EXISTS(SELECT 1 FROM alarms WHERE job=r.job) OR EXISTS(SELECT 1 FROM replica_differences WHERE replica=r.id),
 EXISTS(SELECT 1 FROM replica_drills WHERE replica=r.id AND state IN ('queued','running')),
 coalesce((SELECT version FROM replica_drills WHERE replica=r.id AND state='succeeded' ORDER BY ended DESC,rowid DESC LIMIT 1),''),
 EXISTS(SELECT 1 FROM plan_archives WHERE job=r.job),r.pool
 FROM replicas r LEFT JOIN replica_retention p ON p.replica=r.id WHERE r.id=?`, id)
	if err != nil {
		return nil, err
	}
	if len(rows) != 1 {
		return nil, problem("复制任务不存在")
	}
	r := rows[0]
	target, ok := c.targets[r[0]]
	if !ok || target.ID == "" || target.ID != r[12] || target.Fingerprint() != r[1] {
		return nil, problem("目标配置已变化，请先核对存储池")
	}
	p := replicaPolicy{Enabled: r[3] == "1"}
	if p.Recent, err = strconv.Atoi(r[4]); err != nil {
		return nil, err
	}
	if p.Days, err = strconv.Atoi(r[5]); err != nil {
		return nil, err
	}
	if p.WarnMiB, err = strconv.ParseInt(r[6], 10, 64); err != nil {
		return nil, err
	}
	if in.ReplicaPolicy != nil {
		p = *in.ReplicaPolicy
	}
	if p.Recent < 1 || p.Recent > 9999 || p.Days < 0 || p.Days > 3650 || p.WarnMiB < 0 || p.WarnMiB > 1<<40 {
		return nil, problem("请检查保留份数、天数与容量预警阈值")
	}
	view := replicaPreview{Driver: target.Driver, Target: r[0], Policy: p, Mode: target.ObjectLockMode, Versions: []replicaPoint{}}
	copies, err := c.db.Query(`SELECT c.origin,c.state,c.data_time,c.bytes,c.checked,coalesce(g.published,c.checked),coalesce(g.locked_through,0),
 coalesce(k.locked,0),coalesce(k.requested,0),coalesce(b.status,''),
 EXISTS(SELECT 1 FROM deliveries WHERE origin=c.origin AND state IN ('running','previewing','downloading'))
 OR `+replicaInUse+`,x.state,x.ticket,x.detail,coalesce(x.due,0),EXISTS(SELECT 1 FROM readback_warnings WHERE copy=c.id),coalesce(l.protected_until,0),c.digest,
 b.id IS NULL OR `+backup.ValidProtectionSQL+`
 FROM copies c LEFT JOIN replica_cleanup x ON x.copy=c.id LEFT JOIN replica_copy_facts g ON g.copy=c.id
 LEFT JOIN replica_lock_checks l ON l.copy=c.id AND l.checked=c.checked LEFT JOIN protection k ON k.id=c.origin
 LEFT JOIN snapshots b ON b.id=c.origin WHERE c.replica=? AND c.state<>'expired' ORDER BY `+dataTimeKey("c.data_time")+` DESC,c.id DESC`, id)
	if err != nil {
		return nil, err
	}
	instant := time.Now()
	at := instant.Unix()
	// Unknown chronology must not displace a healthy keeper, even when
	// the primary is gone and its catalog record can no longer be compared.
	times := make([]time.Time, len(copies))
	for i, v := range copies {
		if v[1] == "abandoned" {
			continue
		}
		// Primary expiry removes both rows. A surviving snapshot without
		// consistent protection must not authorize any removal in this set.
		if v[18] != "1" {
			view.ProtectionInvalid = true
		}
		times[i], err = time.Parse(time.RFC3339Nano, v[2])
		if err != nil || times[i].After(instant) {
			view.TimeInvalid = true
		}
	}
	healthy := 0
	var keeper string
	var keeperAt, cutoff time.Time
	for pos, v := range copies {
		d := replicaPoint{Origin: v[0], State: v[1], DataTime: v[2], Cleanup: v[11], Ticket: v[12], Detail: v[13]}
		d.Retrying = d.Cleanup == "deleting" && d.Detail != cleanupStarted && d.Detail != ""
		if d.Due, err = strconv.ParseInt(v[14], 10, 64); err != nil {
			return nil, err
		}
		for i, n := range []*int64{&d.Bytes, &d.Checked, &d.Published, &d.LockedThrough} {
			if *n, err = strconv.ParseInt(v[i+3], 10, 64); err != nil {
				return nil, err
			}
		}
		if d.ProtectedUntil, err = strconv.ParseInt(v[16], 10, 64); err != nil {
			return nil, err
		}
		if d.Bytes >= 0 {
			if d.Checked > 0 {
				view.Used += d.Bytes
			} else if d.State != "abandoned" {
				view.Pending += d.Bytes
			}
		}
		reasons := []string{}
		if view.TimeInvalid {
			reasons = append(reasons, "副本数据时间异常，清理冻结")
		}
		if view.ProtectionInvalid {
			if v[18] != "1" {
				reasons = append(reasons, "主池保护记录异常，清理冻结")
			} else {
				reasons = append(reasons, "其他版本的主池保护记录异常，清理冻结")
			}
		}
		if !p.Enabled {
			reasons = append(reasons, "保留全部")
		}
		d.ReadbackWarning = v[15] == "1"
		valid := d.Bytes >= 0 && validCopyHex(d.Origin, 32) && validCopyHex(v[17], sha256.Size*2)
		checkTimeInvalid := d.Checked > at || d.Checked > 0 && d.Checked < times[pos].Unix()
		// The first successful publication starts the retention period.
		// A later readback does not correct an impossible start time.
		publishTimeInvalid := d.Checked > 0 && (d.Published <= 0 || d.Published < times[pos].Unix() || d.Published > d.Checked)
		verified := valid && d.State == "succeeded" && d.Checked > 0 && !checkTimeInvalid && !publishTimeInvalid
		if !valid {
			reasons = append(reasons, "副本版本、摘要或字节数异常")
		}
		if d.ReadbackWarning {
			reasons = append(reasons, "文件读回失败，待整版复核")
		} else if checkTimeInvalid {
			reasons = append(reasons, "读回校验时间异常，请核对时钟并复核")
		} else if publishTimeInvalid {
			reasons = append(reasons, "副本发布时间异常，请核对时钟和首次发布记录")
		} else if !verified {
			reasons = append(reasons, "未完成或待核对")
		} else {
			healthy++
			if healthy == p.Recent {
				cutoff = times[pos]
			}
			if healthy <= p.Recent || times[pos].Equal(cutoff) {
				reasons = append(reasons, "最近份数")
			}
			if at-d.Published < int64(p.Days)*86400 {
				reasons = append(reasons, "保留期内")
			}
		}
		if r[8] == "1" || r[11] == "1" {
			reasons = append(reasons, "任务告警或归档")
		}
		if r[9] == "1" || d.Origin == r[10] || v[10] == "1" {
			reasons = append(reasons, "演练或恢复保护")
		}
		if v[7] == "1" || v[8] == "1" || v[9] == "suspect" {
			reasons = append(reasons, "主池保护或待核验")
		}
		switch {
		case view.Mode != "" && (d.ProtectedUntil <= 0 || d.ProtectedUntil > d.LockedThrough):
			d.ProtectedUntil = 0
			reasons = append(reasons, "整份副本的对象锁期限未知，请复核")
		case d.LockedThrough > at && (!verified || d.ReadbackWarning):
			reasons = append(reasons, "上次核验记录的对象锁期限尚未结束，当前保护待复核")
		case d.ProtectedUntil > at:
			reasons = append(reasons, "对象锁保护期内")
		case d.LockedThrough > at:
			reasons = append(reasons, "部分对象锁期限尚未结束")
		}
		when := times[pos]
		// A tie is not evidence of a newer recovery point. Never count a
		// point awaiting removal or with uncertain verification as the keeper.
		if len(reasons) == 0 && (keeper == "" || !keeperAt.After(when)) {
			reasons = append(reasons, "没有时间更晚的健康保留副本")
		}
		if len(reasons) == 0 {
			d.Keeper = keeper
			d.Candidate = true
			reasons = append(reasons, "超出保留范围")
			view.Candidates++
			view.CandidateBytes += d.Bytes
		}
		if keeper == "" && !d.Candidate && !view.TimeInvalid && !view.ProtectionInvalid && !d.ReadbackWarning && verified && d.Cleanup != "waiting" && d.Cleanup != "deleting" {
			keeper, keeperAt = d.Origin, when
		}
		d.Reason = strings.Join(reasons, " · ")
		view.Versions = append(view.Versions, d)
	}
	view.keeper = keeper
	body, e := json.Marshal([]any{id, r, view})
	if e != nil {
		return nil, e
	}
	view.Token = fmt.Sprintf("%x", sha256.Sum256(body))
	if in.Token == "" {
		return view, nil
	}
	if in.ReplicaPolicy == nil || in.Token != view.Token {
		return nil, problem("预览已变化，请重新核对副本保留规则")
	}
	enabled := "0"
	if p.Enabled {
		enabled = "1"
	}
	if err = c.db.Exec(`INSERT INTO replica_retention(replica,enabled,recent,days,warn_mib,revision) VALUES(?,?,?,?,?,?)
 ON CONFLICT(replica) DO UPDATE SET enabled=excluded.enabled,recent=excluded.recent,days=excluded.days,warn_mib=excluded.warn_mib,revision=excluded.revision`,
		id, enabled, strconv.Itoa(p.Recent), strconv.Itoa(p.Days), stamp(p.WarnMiB), token()); err != nil {
		return nil, err
	}
	if err = c.db.Exec("UPDATE replica_cleanup SET state='blocked',detail='规则已重新保存，请重新申请' WHERE state='waiting' AND copy IN (SELECT id FROM copies WHERE replica=?)", id); err != nil {
		return nil, err
	}
	if err = c.replicaBudget(id); err != nil {
		return nil, err
	}
	label := fmt.Sprintf("保存副本保留预览规则 %s · 启用 %t · %d 份 · %d 天 · 预警 %d MiB", view.Target, p.Enabled, p.Recent, p.Days, p.WarnMiB)
	return record{"id": id}, audit(c.db, s.Name, label, id)
}
