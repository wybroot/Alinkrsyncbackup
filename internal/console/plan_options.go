package console

import (
	"alinkbackup/internal/backup"
	"context"
	"encoding/json"
	"net/http"
	"time"
)

func (c *Console) readOptions(query, id string) (backup.PlanOptions, error) {
	var o backup.PlanOptions
	rows, err := c.db.Query(query, id)
	if err != nil || len(rows) == 0 {
		return o, err
	}
	err = json.Unmarshal([]byte(rows[0][0]), &o)
	return o, err
}

func (c *Console) planOptions(id string) (backup.PlanOptions, error) {
	return c.readOptions("SELECT body FROM plan_options WHERE job=?", id)
}

func (c *Console) checkPlanOptions(s session, host string, o backup.PlanOptions) error {
	if s.Role != "admin" {
		return problem("仅管理员可修改主池和采集规则")
	}
	src, ok := c.sources[host]
	if !ok {
		return problem("来源不可用")
	}
	if err := c.store.ValidatePlan(src, o); err != nil {
		return problem(err.Error())
	}
	if c.store.PrimaryCapacity(o.Primary).Check(0, 0) != nil {
		return problem("主池标识或容量检查未通过")
	}
	return nil
}

func (c *Console) writePlanOptions(id string, o backup.PlanOptions) error {
	raw, err := json.Marshal(o)
	if err != nil {
		return err
	}
	return c.db.Exec("INSERT INTO plan_options(job,body) VALUES(?,?) ON CONFLICT(job) DO UPDATE SET body=excluded.body", id, string(raw))
}

func (c *Console) setPlanOptions(s session, id string, in action) error {
	if s.Role != "admin" || in.Options == nil {
		return problem("需要管理员提交采集设置")
	}
	v, err := c.inspectPlan(s, id)
	if err != nil {
		return err
	}
	if v.Busy || v.Config.Archived || v.Token != in.Token {
		return problem("请等待任务结束并重新核对当前配置")
	}
	if err = c.checkPlanOptions(s, v.Config.Host, *in.Options); err != nil {
		return err
	}
	if err = c.writePlanOptions(id, *in.Options); err != nil {
		return err
	}
	if err = c.recordPlan(s.Name, id, "修改主池与采集规则"); err != nil {
		return err
	}
	return audit(c.db, s.Name, "修改主池与采集规则", id)
}

func (c *Console) samplePlan(r *http.Request, s session, in action) (any, error) {
	if in.Options == nil || s.Role != "admin" || !s.allowed(in.Host) {
		return nil, problem("需要管理员预览采集规则")
	}
	if err := c.checkPlanOptions(s, in.Host, *in.Options); err != nil {
		return nil, err
	}
	rows, err := c.db.Query("SELECT fingerprint FROM hosts WHERE id=?", in.Host)
	if err != nil {
		return nil, err
	}
	if len(rows) != 1 {
		return nil, problem("请先登记来源")
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	c.mu.Unlock()
	src, err := c.source(in.Host, rows[0][0])
	var sample backup.RuleSample
	if err == nil {
		sample, err = c.store.SampleRules(ctx, src, *in.Options)
	}
	c.mu.Lock()
	if err != nil {
		return nil, problem("无法预览，请确认是本机普通文件目录且可在 20 秒内扫描")
	}
	current, ok := c.current(r)
	if !ok || current.CSRF != s.CSRF || fingerprint(c.sources[in.Host]) != rows[0][0] {
		return nil, problem("登录或来源已变化")
	}
	return sample, audit(c.db, s.Name, "预览采集规则", in.Host)
}

func effectivePlanSettings(settings runtimeSettings, opts backup.PlanOptions) runtimeSettings {
	if opts.BackupHours > 0 {
		settings.BackupHours = opts.BackupHours
	}
	if opts.RsyncKiB > 0 && (settings.RsyncKiB == 0 || opts.RsyncKiB < settings.RsyncKiB) {
		settings.RsyncKiB = opts.RsyncKiB
	}
	return settings
}
