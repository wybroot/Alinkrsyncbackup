package console

import (
	"alinkbackup/internal/backup"
	"strings"
	"time"
)

// Setup is present only for the wizard. A nil route list inherits the
// configured channels. An explicit empty list keeps just the local incident.
type jobSetup struct {
	Options  *backup.PlanOptions
	CopyCron string
	Routes   []string
}

func (c *Console) checkRoutes(routes []string) error {
	seen := map[string]bool{}
	for _, id := range routes {
		if _, ok := c.channels[id]; !ok || id == "" || seen[id] {
			return problem("通知渠道不存在或重复，请重新选择")
		}
		seen[id] = true
	}
	return nil
}

func (c *Console) checkJobOptions(s session, in action, at time.Time) ([]string, error) {
	if strings.TrimSpace(in.Name) == "" || len(in.Name) > 128 || strings.ContainsAny(in.Name, "\r\n\x00") {
		return nil, problem("请填写有效任务名")
	}
	if s.Role != "admin" && (in.Policy != nil || in.Setup.Routes != nil || in.Target != "") {
		return nil, problem("只有管理员可设置清理、复制或通知渠道")
	}
	if o := in.Setup.Options; o != nil {
		if err := c.checkPlanOptions(s, in.Host, *o); err != nil {
			return nil, err
		}
	}
	if err := c.checkRoutes(in.Setup.Routes); err != nil {
		return nil, err
	}
	if in.Policy != nil {
		in.Policy.Zone = in.Zone
		if _, err := in.Policy.Validate(); err != nil {
			return nil, err
		}
	}
	if in.Target == "" {
		if in.Setup.CopyCron != "" || in.Recheck || in.Token != "" {
			return nil, problem("请先选择副本目标")
		}
		return nil, nil
	}
	if !c.selectable(in.Target) || in.Token != c.targets[in.Target].ID {
		return nil, problem("副本目标已变化或测试过期，请重新测试并选择")
	}
	if in.Setup.CopyCron != "" {
		return planTimes(in.Setup.CopyCron, in.Zone, at)
	}
	return nil, nil
}

// Called inside the same transaction as the plan, replica and audit records.
func (c *Console) saveJobOptions(s session, id string, in action) error {
	if o := in.Setup.Options; o != nil {
		if err := c.writePlanOptions(id, *o); err != nil {
			return err
		}
	}
	if in.Policy != nil {
		at := time.Now()
		view, err := backup.Plan(c.db, id, *in.Policy, at)
		if err != nil {
			return err
		}
		if err = backup.Apply(c.db, id, *in.Policy, view.Token, at); err != nil {
			return err
		}
		if err = audit(c.db, s.Name, "设置初始保留策略", id); err != nil {
			return err
		}
	}
	if in.Setup.Routes != nil {
		return c.updateJobRoutes(s, id, in.Setup)
	}
	return nil
}

func (c *Console) updateJobRoutes(s session, id string, setup *jobSetup) error {
	if s.Role != "admin" || setup == nil {
		return problem("请由管理员设置任务通知")
	}
	rows, err := c.db.Query("SELECT host FROM plans WHERE id=?", id)
	if err != nil {
		return err
	}
	if len(rows) != 1 || !s.allowed(rows[0][0]) {
		return problem("无权配置此任务")
	}
	if err = c.checkRoutes(setup.Routes); err != nil {
		return err
	}
	if err = c.db.Exec("DELETE FROM job_routes WHERE job=?", id); err != nil {
		return err
	}
	routes := setup.Routes
	mode := "跟随系统"
	if routes != nil {
		mode = strings.Join(routes, ",")
		if len(routes) == 0 {
			routes = []string{""}
			mode = "仅站内"
		}
		for _, route := range routes {
			if err = c.db.Exec("INSERT INTO job_routes(job,route) VALUES(?,?)", id, route); err != nil {
				return err
			}
		}
	}
	return audit(c.db, s.Name, "设置任务通知 "+mode, id)
}
