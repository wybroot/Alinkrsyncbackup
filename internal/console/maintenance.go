package console

import (
	"alinkbackup/internal/backup"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type controlSettings struct {
	dir, key, sources string
	checked           string
	nextCheck         time.Time
}

func (c *Console) ConfigureControl(dir, key, sources string) error {
	if dir == "" && key == "" {
		return nil
	}
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() || !filepath.IsAbs(dir) || key == "" {
		return errors.New("请同时指定已有的控制备份目录绝对路径和密钥文件")
	}
	c.control = controlSettings{dir: dir, key: key, sources: sources}
	return nil
}

func (c *Console) daily(at time.Time) error {
	if c.control.dir == "" {
		return nil
	}
	date := at.UTC().Format("2006-01-02")
	name := "control-" + c.store.Repo + "-" + date + ".alink"
	path := filepath.Join(c.control.dir, name)
	c.mu.Lock()
	rows, err := c.db.Query("SELECT d.digest FROM activity a LEFT JOIN control_publications d ON d.name=a.target WHERE a.actor='@worker' AND a.action='控制备份完成' AND a.target=? LIMIT 1", name)
	c.mu.Unlock()
	if err != nil {
		return err
	}
	var published string
	info, statErr := os.Lstat(path)
	action, message := "控制备份完成", ""
	switch {
	case os.IsNotExist(statErr):
		c.control.checked = ""
		if published, err = c.store.PublishControl(path, c.control.key, c.control.sources); err != nil {
			log.Print("控制备份失败 ", err)
			action, message = "控制备份失败", "控制备份失败，请检查目录、剩余空间和密钥"
		}
	case statErr != nil || len(rows) == 0 || !info.Mode().IsRegular() || info.Size() == 0:
		c.control.checked = ""
		action, message = "控制备份复核失败", "当日控制备份文件异常或缺少发布记录，请核对并保留原文件"
	default:
		if c.control.checked == name && at.Before(c.control.nextCheck) {
			return nil
		}
		action = "控制备份复核通过"
		if err = c.store.VerifyControl(path, c.control.key, rows[0][0]); err != nil {
			c.control.checked = ""
			action, message = "控制备份复核失败", "当日控制备份校验未通过，请核对文件版本和密钥并保留原文件"
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	err = c.db.Transaction(func() error {
		state := "succeeded"
		if message != "" {
			state = "failed"
			// Maintenance retries each minute. Record a recurring fault only once.
			same, err := c.db.Query("SELECT 1 FROM alarms WHERE job='@system' AND kind='control' AND message=?", message)
			if err != nil || len(same) > 0 {
				return err
			}
		}
		if err := backup.Alarm(c.db, "@system", "control", message); err != nil {
			return err
		}
		if state == "succeeded" && published != "" {
			if err := c.db.Exec("INSERT INTO control_publications(name,digest) VALUES(?,?) ON CONFLICT(name) DO UPDATE SET digest=excluded.digest", name, published); err != nil {
				return err
			}
		}
		return auditResult(c.db, "@worker", action, name, state)
	})
	if err == nil && action == "控制备份复核通过" {
		c.control.checked, c.control.nextCheck = name, at.Add(time.Hour)
	}
	return err
}

// Run between backups on the sole repository worker. Reads and authorization
// still use the independent console connection during full-file verification.
func (c *Console) maintenance(ctx context.Context, at time.Time) error {
	c.store.Progress = func(string) {}
	if !at.Before(c.nextMaintenance) {
		c.nextMaintenance = at.Add(time.Minute)
		if err := c.monitorSources(at); err != nil {
			return err
		}
		if err := c.daily(at); err != nil {
			return err
		}
		err := c.store.Maintain(ctx, at)
		if ctx.Err() != nil {
			return nil
		}
		msg := ""
		if err != nil {
			log.Print("保留维护失败 ", err)
			msg = "清理暂停，请检查存储与删除记录"
		}
		c.mu.Lock()
		err = backup.Alarm(c.db, "@system", "maintenance", msg)
		c.mu.Unlock()
		if err != nil {
			return err
		}
	}
	return c.inspectPrimary(ctx, at)
}

// Evaluate freshness even if a plan stopped running. Only a successful
// publication clears a failed-backup alarm.
func (c *Console) monitorSources(at time.Time) error {
	c.mu.Lock()
	rows, err := c.db.Query(`SELECT p.id,h.id,h.fingerprint,
 (SELECT max(exported) FROM batches WHERE job=p.id),EXISTS(SELECT 1 FROM batches WHERE job=p.id)
 FROM plans p JOIN hosts h ON h.id=p.host WHERE NOT EXISTS(SELECT 1 FROM plan_archives WHERE job=p.id)`)
	c.mu.Unlock()
	if err != nil {
		return err
	}
	for _, r := range rows {
		msg := ""
		src, err := c.source(r[1], r[2])
		if err != nil {
			msg = "来源不可用，已冻结清理"
		} else if (src.Export || src.Database != nil || src.Windows != "" || src.VM != "") && r[4] == "1" {
			exported, err := backup.ParseTimestamp(r[3])
			switch {
			case err != nil:
				msg = "导出批次时间格式无效，已冻结清理"
			case exported.After(at):
				msg = "导出批次时间晚于当前时间，请核对时钟，已冻结清理"
			case at.Sub(exported) > 26*time.Hour:
				msg = "导出批次超过 26 小时，已冻结清理"
			}
		}
		c.mu.Lock()
		var current [][]string
		current, err = c.db.Query("SELECT id FROM plans WHERE id=? AND id NOT IN (SELECT job FROM plan_archives)", r[0])
		if err == nil && len(current) > 0 {
			err = backup.Alarm(c.db, r[0], "source", msg)
		}
		c.mu.Unlock()
		if err != nil {
			return err
		}
	}
	return nil
}

func (c *Console) retention(s session, id string, in action) (any, func(), error) {
	if !s.canRun() {
		return nil, nil, problem("无保留策略权限")
	}
	rows, err := c.db.Query("SELECT host,zone FROM plans WHERE id=?", id)
	if err != nil {
		return nil, nil, err
	}
	if len(rows) == 0 || !s.allowsJob(rows[0][0], id) {
		return nil, nil, problem("无权访问该任务")
	}
	zone := rows[0][1]
	proposed := in.Policy != nil
	if in.Policy == nil {
		p, err := backup.Current(c.db, id, zone)
		if err != nil {
			return nil, nil, err
		}
		in.Policy = &p
	}
	// A schedule edit does not change the administrator's saved policy.
	// Only a proposed change or save uses the current schedule zone.
	if proposed || in.Token != "" {
		in.Policy.Zone = zone
	}
	if in.Token != "" {
		if s.Role != "admin" {
			return nil, nil, problem("仅管理员可保存保留策略")
		}
		if err := c.requireActive(id); err != nil {
			return nil, nil, err
		}
		if err := backup.Apply(c.db, id, *in.Policy, in.Token, time.Now()); err != nil {
			return nil, nil, err
		}
		return record{"id": id}, c.notify, audit(c.db, s.Name, "更新保留策略", id)
	}
	view, err := backup.Plan(c.db, id, *in.Policy, time.Now())
	return struct {
		backup.Preview
		ScheduleZone string
	}{view, zone}, nil, err
}

func (c *Console) protect(s session, id, op string, in action) (any, func(), error) {
	if !s.canRun() {
		return nil, nil, problem("无操作权限")
	}
	rows, err := c.db.Query("SELECT p.host,r.job,b.locked,coalesce(g.until_at,0),g.warning,coalesce(g.revision,b.id) FROM protection b LEFT JOIN version_guards g ON g.id=b.id JOIN runs r ON b.id=r.id LEFT JOIN plans p ON p.id=r.job WHERE b.id=? AND b.id NOT IN (SELECT id FROM removals)", id)
	if err != nil {
		return nil, nil, err
	}
	if len(rows) == 0 || !s.allowsJob(rows[0][0], rows[0][1]) {
		return nil, nil, problem("版本不可用或无操作权限")
	}
	r := rows[0]
	until, e := strconv.ParseInt(r[3], 10, 64)
	if e != nil {
		return nil, nil, e
	}
	reason := strings.TrimSpace(in.Reason)
	if op == "hold" || op == "review" || op == "unlock" {
		if s.Role != "admin" {
			return nil, nil, problem("需要管理员权限")
		}
		if in.Name != id || in.Token != r[5] || reason == "" || len(reason) > 300 || strings.ContainsAny(reason, "\r\n\x00") {
			return nil, nil, problem("请核对完整版本 ID、保护状态与操作原因，刷新后重试")
		}
	}
	var query, msg string
	switch op {
	case "lock", "hold":
		query, msg = "UPDATE protection SET locked=1,expires=0 WHERE id=?", "保护版本并撤销清理"
		if op == "hold" {
			if in.HoldDays < 1 || in.HoldDays > 3650 {
				return nil, nil, problem("最短保护期限为 1 至 3650 天")
			}
			deadline := backup.ProtectionDeadline(time.Now(), in.HoldDays)
			if deadline <= until {
				return nil, nil, problem("只能延长现有保护期")
			}
			until = deadline
			msg = fmt.Sprintf("设置最短保护期 %d 天 · %s", in.HoldDays, reason)
		} else if r[2] == "1" {
			return nil, nil, problem("版本已锁定")
		}
		if err = c.db.Exec(`INSERT INTO version_guards(id,until_at,revision) VALUES(?,?,?)
 ON CONFLICT(id) DO UPDATE SET until_at=excluded.until_at,revision=excluded.revision`, id, stamp(until), token()); err != nil {
			return nil, nil, err
		}
	case "review":
		if r[4] == "" {
			return nil, nil, problem("没有待复核的异常")
		}
		if err = c.db.Exec("UPDATE version_guards SET warning='',revision=? WHERE id=?", token(), id); err != nil {
			return nil, nil, err
		}
		if err = c.db.Exec(`DELETE FROM alarms WHERE job=? AND kind='anomaly' AND NOT EXISTS(
 SELECT 1 FROM version_guards JOIN runs USING(id) WHERE job=? AND warning<>'')`, r[1], r[1]); err != nil {
			return nil, nil, err
		}
		query, msg = "UPDATE protection SET locked=1,expires=0 WHERE id=?", "复核异常并保持锁定 · "+reason
	case "unlock":
		if r[2] != "1" || until > now() || r[4] != "" {
			return nil, nil, problem("请先复核异常，并等待最短保护期结束")
		}
		if err = c.db.Exec(`INSERT INTO version_guards(id,revision) VALUES(?,?) ON CONFLICT(id) DO UPDATE SET revision=excluded.revision,until_at=0`, id, token()); err != nil {
			return nil, nil, err
		}
		query, msg = "UPDATE protection SET locked=0,expires=0 WHERE id=?", "解除版本保护 · "+reason
	case "verify":
		query, msg = "UPDATE protection SET requested=1,expires=0 WHERE id=?", "申请读回校验"
	default:
		return nil, nil, problem("未知操作")
	}
	if err = c.db.Exec(query, id); err != nil {
		return nil, nil, err
	}
	return record{"id": id}, c.notify, audit(c.db, s.Name, msg, id)
}
