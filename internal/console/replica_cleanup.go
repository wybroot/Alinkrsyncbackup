package console

import (
	"alinkbackup/internal/backup"
	"context"
	"errors"
	"strconv"
	"strings"
	"time"
)

// Manual locks, holds and automatic baseline locks can all start and end
// between worker checks. Invalidate waiting applications in the same write.
// A committed removal (deleting) must still follow its original journal.
const stopCleanupOnLock = `CREATE TRIGGER IF NOT EXISTS stop_cleanup_on_lock
 AFTER UPDATE OF locked ON protection WHEN NEW.locked=1
 BEGIN
 INSERT INTO activity(at,actor,action,target)
 SELECT unixepoch(),'@replica','清理已停止 '||r.target||' · 主版本已锁定',NEW.id
 FROM copies c JOIN replicas r ON r.id=c.replica JOIN replica_cleanup x ON x.copy=c.id
 WHERE c.origin=NEW.id AND x.state='waiting';
 UPDATE replica_cleanup SET state='blocked',detail='主版本已锁定，解锁后请重新申请'
 WHERE state='waiting' AND copy IN (SELECT id FROM copies WHERE origin=NEW.id);
 END`

func (c *Console) cleanupAction(s session, id, op string, in action) error {
	if s.Role != "admin" {
		return problem("仅管理员可申请或撤销清理")
	}
	rows, e := c.db.Query(`SELECT c.id,r.target,x.state,x.ticket,r.enabled FROM copies c JOIN replicas r ON r.id=c.replica
 LEFT JOIN replica_cleanup x ON x.copy=c.id WHERE c.replica=? AND c.origin=?`, id, in.Origin)
	if e != nil {
		return e
	}
	if len(rows) != 1 {
		return problem("副本不存在")
	}
	r := rows[0]
	label := "撤销副本清理 · " + r[1]
	outcome := "recorded"
	if op == "cancel-cleanup" {
		if (r[2] != "waiting" && r[2] != "blocked") || r[3] != in.Token {
			return problem("申请已变化或已进入执行阶段")
		}
		e = c.db.Exec("UPDATE replica_cleanup SET state='canceled',detail='管理员已撤销' WHERE copy=?", r[0])
		outcome = "canceled"
	} else {
		raw, err := c.replicaRetention(s, id, action{})
		if err != nil {
			return err
		}
		v := raw.(replicaPreview)
		reason := strings.TrimSpace(in.Reason)
		if (v.Driver != "local" && v.Driver != "nas") || v.Mode != "" || r[4] != "1" {
			return problem("仅支持已启用的本地盘或 NAS 复制任务")
		}
		if in.Token != v.Token || in.Name != in.Origin || reason == "" || len(reason) > 300 || strings.ContainsAny(reason, "\r\n\x00") {
			return problem("请刷新预览，核对完整版本 ID 并填写原因")
		}
		if _, ok := cleanupCandidate(v, in.Origin); !ok || r[2] == "waiting" || r[2] == "deleting" {
			return problem("副本未超出保留范围或已有清理申请")
		}
		label = "申请清理副本 · " + r[1] + " · " + reason
		e = c.db.Exec(`INSERT INTO replica_cleanup(copy,ticket,state,due) VALUES(?,?,'waiting',?)
 ON CONFLICT(copy) DO UPDATE SET ticket=excluded.ticket,state='waiting',due=excluded.due,manifest='',detail=''`, r[0], token(), stamp(backup.CleanupDeadline(time.Now())))
	}
	if e != nil {
		return e
	}
	return auditResult(c.db, s.Name, label, in.Origin, outcome)
}

// Require a newer successful copy in this same pool that is not queued for removal.
func cleanupCandidate(v replicaPreview, origin string) (string, bool) {
	for _, d := range v.Versions {
		if d.Origin == origin {
			return d.Keeper, d.Candidate && d.Keeper != ""
		}
	}
	return "", false
}

// The existing journal stores this marker until a deletion first fails.
// Keep it stable so upgrades can distinguish retries from fresh work.
const cleanupStarted = "执行中"

type cleanupWork struct {
	copy, replica, ticket, origin, job, sum, manifest string
	preview                                           string
	candidate, keeper                                 backup.CopyPoint
	target                                            backup.Target
}

func (c *Console) validateCleanup(w *cleanupWork) error {
	raw, e := c.replicaRetention(session{Role: "admin"}, w.replica, action{})
	if e != nil {
		return e
	}
	v := raw.(replicaPreview)
	if v.TimeInvalid {
		return problem("副本数据时间异常，请核对时间后重新申请")
	}
	if v.ProtectionInvalid {
		return problem("主池保护记录异常，请核对版本保护后重新申请")
	}
	state := "waiting"
	keeper, ok := cleanupCandidate(v, w.origin)
	if w.manifest != "" {
		// A retiring point is no longer a preview candidate. Its committed
		// intent survives policy changes, but it still needs a healthy keeper.
		state, keeper, ok = "deleting", v.keeper, v.keeper != ""
	}
	if !ok || w.preview != "" && w.preview != v.Token {
		return problem("保留条件已变化")
	}
	rows, e := c.db.Query(`SELECT k.digest,k.data_time,c.data_time,k.bytes,c.bytes FROM copies k JOIN replicas r ON r.id=k.replica
 JOIN copies c ON c.id=? AND c.replica=k.replica AND c.origin=? AND c.digest=?
 JOIN replica_cleanup x ON x.copy=c.id WHERE k.replica=? AND k.origin=?
 AND x.ticket=? AND x.state=? AND x.due<=unixepoch() AND x.manifest=?
 AND ((x.state='waiting' AND r.enabled=1) OR (x.state='deleting' AND c.state='retiring'))`,
		w.copy, w.origin, w.sum, w.replica, keeper, w.ticket, state, w.manifest)
	if e != nil {
		return e
	}
	if len(rows) != 1 {
		return problem("清理申请已变化或复制任务暂停")
	}
	keepSize, e1 := strconv.ParseInt(rows[0][3], 10, 64)
	removeSize, e2 := strconv.ParseInt(rows[0][4], 10, 64)
	if e1 != nil || e2 != nil || keepSize < 0 || removeSize < 0 {
		return problem("副本字节数异常")
	}
	candidate := backup.CopyPoint{ID: w.origin, Digest: w.sum, DataTime: rows[0][2], Bytes: removeSize}
	retained := backup.CopyPoint{ID: keeper, Digest: rows[0][0], DataTime: rows[0][1], Bytes: keepSize}
	if w.preview != "" && (w.candidate != candidate || w.keeper != retained) {
		return problem("副本记录已变化")
	}
	w.preview, w.candidate, w.keeper = v.Token, candidate, retained
	return nil
}

// A failure before the first unlink (e.g. a read-only mount) can leave
// both receipts published for days. Rebuild the exact intent from signed
// data and check the ledger again after I/O, including for older journals.
func (c *Console) recheckRemoval(ctx context.Context, w *cleanupWork) error {
	validate := func() error {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.validateCleanup(w)
	}
	if err := validate(); err != nil {
		return err
	}
	manifest, err := w.target.PrepareRemoval(ctx, c.store.Config, w.job, w.candidate, w.keeper)
	if err != nil {
		return err
	}
	if manifest != w.manifest {
		return problem("副本清理清单已变化")
	}
	return validate()
}

// Run on the single copy worker. No network or disk reads under c.mu.
// The durable transition to deleting is the final cancellation boundary.
func (c *Console) cleanupOne(parent context.Context) (bool, error) {
	c.mu.Lock()
	rows, err := c.db.Query(`SELECT c.id,c.replica,x.ticket,c.origin,r.job,c.digest,x.manifest,r.target,r.config,r.pool,x.state,c.state
 FROM replica_cleanup x JOIN copies c ON c.id=x.copy JOIN replicas r ON r.id=c.replica
 WHERE x.state IN ('deleting','waiting') AND x.due<=unixepoch()
 ORDER BY x.state='deleting' DESC,x.due,x.copy LIMIT 1`)
	if err != nil || len(rows) == 0 {
		c.mu.Unlock()
		return false, err
	}
	settings := c.settings.Values
	if !c.transfers.claim(copyLane, settings.Concurrency) {
		c.mu.Unlock()
		return false, nil
	}
	defer c.releaseTransfer(copyLane)
	r := rows[0]
	w := cleanupWork{copy: r[0], replica: r[1], ticket: r[2], origin: r[3], job: r[4], sum: r[5], manifest: r[6], target: c.targets[r[7]]}
	if (r[10] == "deleting") != (w.manifest != "") || w.manifest != "" && r[11] != "retiring" {
		c.mu.Unlock()
		return false, errors.New("清理记录状态不一致")
	}
	if w.target.Fingerprint() != r[8] || w.target.ID != r[9] || (w.target.Driver != "local" && w.target.Driver != "nas") {
		err = problem("目标配置变化")
	} else if w.manifest == "" {
		err = c.validateCleanup(&w)
	}
	c.mu.Unlock()

	ctx, cancel := context.WithTimeout(parent, time.Duration(settings.CopyHours)*time.Hour)
	defer cancel()
	ctx = backup.WithBandwidth(ctx, settings.CopyKiB)
	var recheck func() error
	if w.manifest != "" {
		recheck = func() error { return c.recheckRemoval(ctx, &w) }
	} else if err == nil {
		var manifest string
		manifest, err = w.target.PrepareRemoval(ctx, c.store.Config, w.job, w.candidate, w.keeper)
		if err == nil && ctx.Err() == nil {
			c.mu.Lock()
			err = c.db.Transaction(func() error {
				if e := c.validateCleanup(&w); e != nil {
					return e
				}
				if e := c.db.Exec("UPDATE replica_cleanup SET state='deleting',manifest=?,detail=? WHERE copy=?", manifest, cleanupStarted, w.copy); e != nil {
					return e
				}
				if e := c.db.Exec("UPDATE copies SET state='retiring',phase='清理副本中' WHERE id=?", w.copy); e != nil {
					return e
				}
				return audit(c.db, "@replica", "清理前读回通过，开始清理 "+r[7], w.origin)
			})
			c.mu.Unlock()
			if err == nil {
				w.manifest = manifest
			}
		}
	}
	if w.manifest != "" && err == nil {
		err = w.target.FinishRemoval(ctx, w.origin, w.manifest, recheck)
	}
	if parent.Err() != nil {
		return false, nil
	}
	if err == nil && w.manifest == "" {
		err = ctx.Err()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return true, c.db.Transaction(func() error {
		var bad problem
		var storage string
		if errors.Is(err, backup.ErrRemovalListing) {
			storage = backup.ErrRemovalListing.Error()
		} else if failure := backup.RemoteFailure(err); failure != nil {
			storage = failure.Error()
		}
		if err != nil && w.manifest == "" {
			msg := "副本读回或目标校验失败，请检查后重新申请"
			if errors.Is(err, backup.ErrRemovalTime) || errors.Is(err, backup.ErrCopyTime) {
				msg = backup.ErrRemovalTime.Error()
			} else if storage != "" {
				msg = storage + "，请检查后重新申请"
			} else if errors.As(err, &bad) {
				msg = bad.Error()
			}
			active, e := c.db.Query("SELECT 1 FROM replica_cleanup WHERE copy=? AND ticket=? AND state='waiting'", w.copy, w.ticket)
			if e != nil || len(active) == 0 {
				return e
			}
			if e = c.db.Exec("UPDATE replica_cleanup SET state='blocked',detail=? WHERE copy=?", msg, w.copy); e != nil {
				return e
			}
			return auditResult(c.db, "@replica", "清理已停止 "+r[7]+" · "+msg, w.origin, "failed")
		}
		if err != nil {
			msg := "清理未完成，请核对目标、保留副本和待清理对象，5 分钟后重试"
			if storage != "" {
				msg = "清理未完成，" + storage + "，5 分钟后重试"
			}
			if e := c.db.Exec("UPDATE replica_cleanup SET due=?,detail=? WHERE copy=?", stamp(now()+300), msg, w.copy); e != nil {
				return e
			}
			if e := c.db.Exec("UPDATE copies SET phase=? WHERE id=?", msg, w.copy); e != nil {
				return e
			}
			return audit(c.db, "@replica", r[7]+" · "+msg, w.origin)
		}
		if e := c.db.Exec("UPDATE copies SET state='expired',phase='已按申请清理',checked=0 WHERE id=?", w.copy); e != nil {
			return e
		}
		if e := c.db.Exec("UPDATE replica_cleanup SET state='done',manifest='',detail='已清理' WHERE copy=?", w.copy); e != nil {
			return e
		}
		if e := c.db.Exec("INSERT INTO copy_history(copy,result) VALUES(?,'副本清理完成')", w.copy); e != nil {
			return e
		}
		if e := c.replicaBudget(w.replica); e != nil {
			return e
		}
		return auditResult(c.db, "@replica", "副本清理完成 "+r[7], w.origin, "succeeded")
	})
}
