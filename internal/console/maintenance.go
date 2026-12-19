package console

import (
	"alinkbackup/internal/backup"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"time"
)

type controlSettings struct{ dir, key, sources string }

func (c *Console) ConfigureControl(dir, key, sources string) error {
	if dir == "" && key == "" {
		return nil
	}
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() || !filepath.IsAbs(dir) || key == "" {
		return errors.New("请同时指定已有的控制备份目录绝对路径和密钥文件")
	}
	c.control = controlSettings{dir, key, sources}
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
	rows, err := c.db.Query("SELECT 1 FROM activity WHERE actor='@worker' AND action='控制备份完成' AND target=?", name)
	c.mu.Unlock()
	if err != nil {
		return err
	}
	if len(rows) > 0 {
		info, e := os.Lstat(path)
		if e == nil && info.Mode().IsRegular() && info.Size() > 0 {
			return nil
		}
	}
	err = c.store.SaveControl(path, c.control.key, c.control.sources)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		log.Print("控制备份失败 ", err)
		return backup.Alarm(c.db, "@system", "control", "控制备份失败，请检查目录、剩余空间和密钥")
	}
	return c.db.Transaction(func() error {
		if err := backup.Alarm(c.db, "@system", "control", ""); err != nil {
			return err
		}
		return audit(c.db, "@worker", "控制备份完成", name)
	})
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
	rows, err := c.db.Query("SELECT p.id,h.id,h.fingerprint,(SELECT max(exported) FROM batches WHERE job=p.id) FROM plans p JOIN hosts h ON h.id=p.host WHERE NOT EXISTS(SELECT 1 FROM plan_archives WHERE job=p.id)")
	c.mu.Unlock()
	if err != nil {
		return err
	}
	for _, r := range rows {
		msg := ""
		src, err := c.source(r[1], r[2])
		if err != nil {
			msg = "来源不可用，已冻结清理"
		} else if (src.Export || src.Database != nil || src.Windows != "" || src.VM != "") && r[3] != "" {
			exported, err := time.Parse(time.RFC3339Nano, r[3])
			if err != nil || at.Sub(exported) > 26*time.Hour {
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
	if len(rows) == 0 || !s.allowed(rows[0][0]) {
		return nil, nil, problem("无权访问该任务")
	}
	zone := rows[0][1]
	if in.Policy == nil {
		p, err := backup.Current(c.db, id, zone)
		if err != nil {
			return nil, nil, err
		}
		in.Policy = &p
	}
	in.Policy.Zone = zone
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
	return view, nil, err
}

func (c *Console) protect(s session, id, op string) (any, func(), error) {
	if !s.canRun() {
		return nil, nil, problem("无操作权限")
	}
	rows, err := c.db.Query("SELECT p.host FROM protection b JOIN runs r ON b.id=r.id LEFT JOIN plans p ON p.id=r.job WHERE b.id=? AND b.id NOT IN (SELECT id FROM removals)", id)
	if err != nil {
		return nil, nil, err
	}
	if len(rows) == 0 || !s.allowed(rows[0][0]) {
		return nil, nil, problem("版本不可用或无操作权限")
	}
	var query, msg string
	switch op {
	case "lock":
		query, msg = "UPDATE protection SET locked=1,expires=0 WHERE id=?", "保护版本并撤销清理"
	case "unlock":
		if s.Role != "admin" {
			return nil, nil, problem("仅管理员可解除保护")
		}
		query, msg = "UPDATE protection SET locked=0,expires=0 WHERE id=?", "解除版本保护"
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
