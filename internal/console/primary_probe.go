package console

import "net/http"

func (c *Console) probePrimary(r *http.Request, s session, id string) (any, error) {
	if s.Role != "admin" {
		return nil, problem("仅管理员可以检测主池")
	}
	if _, ok := c.store.Primaries[id]; !ok && id != "default" {
		return nil, problem("主池未登记")
	}
	if c.primaryBusy == nil {
		c.primaryBusy = map[string]bool{}
	}
	if c.primaryBusy[id] {
		return nil, problem("主池正在检测")
	}
	c.primaryBusy[id] = true
	c.mu.Unlock()
	p, probeErr := c.store.ProbePrimary(id)
	c.mu.Lock()
	delete(c.primaryBusy, id)
	state := "succeeded"
	if probeErr != nil {
		state = "failed"
	}
	flag := func(b bool) string {
		if b {
			return "1"
		}
		return "0"
	}
	err := c.db.Transaction(func() error {
		if err := c.db.Exec("INSERT OR REPLACE INTO primary_checks VALUES(?,unixepoch(),?,?,?,?,?,?)", id, p.Message, flag(p.Identity), flag(p.Written), flag(p.ReadBack), flag(p.HardLink), flag(p.Cleaned)); err != nil {
			return err
		}
		return auditResult(c.db, s.Name, "主池检测 "+p.Message, id, state)
	})
	if err != nil {
		return nil, err
	}
	if current, ok := c.current(r); !ok || current != s {
		return nil, problem("会话已变更，请重新登录")
	}
	return p, nil
}
