package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

type policyTemplate struct {
	Cron, Zone             string
	Enabled                bool
	Policy                 backup.Policy
	Target, Pool, CopyCron string
	Recheck                bool
	Routes                 []string
}

func (p policyTemplate) job(host, name string) action {
	return action{Host: host, Name: name, Cron: p.Cron, Zone: p.Zone, Enabled: p.Enabled, Policy: &p.Policy, Setup: &jobSetup{CopyCron: p.CopyCron, Routes: p.Routes}, Target: p.Target, Token: p.Pool, Recheck: p.Recheck}
}

type batchItem struct{ ID, Name string }
type templateInput struct {
	ID, Revision, Name, Mode, Ticket string
	Rules                            *policyTemplate
	Items                            []batchItem
}
type batchRow struct {
	ID, Name, Host, Cron, Zone, Next string
	fingerprint                      string
}
type batchPreview struct {
	Ticket, Mode, Name string
	Expires            int64
	Rules              *policyTemplate
	Rows               []batchRow
	input              templateInput
}

func (c *Console) templateAction(w http.ResponseWriter, r *http.Request) {
	var in templateInput
	if !decodeLimit(w, r, &in, 32768) {
		return
	}
	c.mu.Lock()
	s, ok := c.current(r)
	if !ok || s.Role != "admin" || s.CSRF != r.Header.Get("X-CSRF-Token") {
		c.mu.Unlock()
		fail(w, 403, "仅管理员可管理策略模板和批量任务")
		return
	}
	op := r.PathValue("op")
	var out any
	err := c.db.Transaction(func() error {
		var e error
		switch op {
		case "save", "delete":
			out, e = c.saveTemplate(s, in, op)
		case "preview":
			var v batchPreview
			v, e = c.previewBatch(s, in)
			if e == nil {
				out = v
			}
		case "apply":
			out, e = c.applyBatch(s, in.Ticket)
		default:
			e = problem("未知模板操作")
		}
		return e
	})
	if err == nil {
		if c.batches == nil {
			c.batches = map[string]batchPreview{}
		}
		for ref, b := range c.batches {
			if b.Expires <= now() {
				delete(c.batches, ref)
			}
		}
		if op == "preview" {
			c.batches[s.ref] = out.(batchPreview)
		}
		if op == "apply" {
			delete(c.batches, s.ref)
			c.notify()
		}
	}
	c.mu.Unlock()
	var bad problem
	switch {
	case err == nil:
		send(w, out)
	case errors.As(err, &bad), errors.Is(err, errPlan), errors.Is(err, backup.ErrPolicy):
		fail(w, 409, err.Error())
	case strings.Contains(err.Error(), "UNIQUE constraint"):
		fail(w, 409, "模板或任务名已存在")
	default:
		internal(w, err)
	}
}
func (c *Console) loadTemplate(id, revision string) (string, policyTemplate, error) {
	var p policyTemplate
	rows, err := c.db.Query("SELECT name,body FROM policy_templates WHERE id=? AND revision=?", id, revision)
	if err != nil {
		return "", p, err
	}
	if len(rows) != 1 {
		return "", p, problem("模板已更新或删除，请刷新后重试")
	}
	err = json.Unmarshal([]byte(rows[0][1]), &p)
	return rows[0][0], p, err
}
func (c *Console) saveTemplate(s session, in templateInput, op string) (record, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" || len(name) > 128 || strings.ContainsAny(name, "\r\n\x00") {
		return nil, problem("请填写有效的模板名")
	}
	if in.ID != "" || op == "delete" {
		old, _, err := c.loadTemplate(in.ID, in.Revision)
		if err != nil {
			return nil, err
		}
		if op == "delete" {
			if name != old {
				return nil, problem("请输入完整的模板名")
			}
			if err = c.db.Exec("DELETE FROM policy_templates WHERE id=?", in.ID); err != nil {
				return nil, err
			}
			return record{"id": in.ID}, audit(c.db, s.Name, "删除策略模板 "+name, in.ID)
		}
	} else {
		in.ID = token()
	}
	p := in.Rules
	if p == nil {
		return nil, problem("缺少模板规则")
	}
	if _, err := planTimes(p.Cron, p.Zone, time.Now()); err != nil {
		return nil, err
	}
	p.Policy.Zone = p.Zone
	if _, err := c.checkJobOptions(s, p.job("", name), time.Now()); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	rev := token()
	err = c.db.Exec(`INSERT INTO policy_templates(id,name,revision,body,actor,updated) VALUES(?,?,?,?,?,unixepoch())
 ON CONFLICT(id) DO UPDATE SET name=excluded.name,revision=excluded.revision,body=excluded.body,actor=excluded.actor,updated=excluded.updated`, in.ID, name, rev, string(raw), s.Name)
	if err != nil {
		return nil, err
	}
	return record{"id": in.ID, "revision": rev}, audit(c.db, s.Name, "保存策略模板 "+name, in.ID)
}

// Validate the entire selection before any plan is changed. Keep the
// confirmation server-side so apply cannot substitute different rows.
func (c *Console) previewBatch(s session, in templateInput) (batchPreview, error) {
	view := batchPreview{Ticket: token(), Expires: now() + 600, Mode: in.Mode, input: in}
	if len(in.Items) < 1 || len(in.Items) > 50 {
		return view, problem("每批请选择 1 至 50 项")
	}
	switch in.Mode {
	case "create":
		name, p, err := c.loadTemplate(in.ID, in.Revision)
		if err != nil {
			return view, err
		}
		view.Name, view.Rules = name, &p
	case "pause", "resume":
	default:
		return view, problem("请选择创建、暂停或恢复计划")
	}
	seen, names := map[string]bool{}, map[string]bool{}
	at := time.Now()
	for _, item := range in.Items {
		if !key.MatchString(item.ID) || seen[item.ID] {
			return view, problem("选择项无效或重复")
		}
		seen[item.ID] = true
		r := batchRow{ID: item.ID, Name: strings.TrimSpace(item.Name)}
		if p := view.Rules; p != nil {
			if names[r.Name] {
				return view, problem("本批任务名称重复，请修改")
			}
			names[r.Name] = true
			exists, err := c.db.Query("SELECT 1 FROM plans WHERE name=?", r.Name)
			if err != nil {
				return view, err
			}
			if len(exists) > 0 {
				return view, problem("任务名已存在 · " + r.Name)
			}
			if _, err = c.previewPlan(s, p.job(item.ID, r.Name), at); err != nil {
				return view, err
			}
			r.Host, r.Cron, r.Zone = item.ID, p.Cron, p.Zone
			r.fingerprint = fingerprint(c.sources[item.ID])
		} else {
			current, err := c.inspectPlan(s, item.ID)
			if err != nil {
				return view, err
			}
			cfg := current.Config
			if cfg.Archived || cfg.Enabled != (in.Mode == "pause") {
				return view, problem("计划状态已变化 · " + cfg.Name)
			}
			r.Name, r.Host, r.Cron, r.Zone = cfg.Name, cfg.Host, cfg.Cron, cfg.Zone
			r.fingerprint = current.Token
			if in.Mode == "resume" {
				if _, err = c.previewPlan(s, action{Host: cfg.Host, Cron: cfg.Cron, Zone: cfg.Zone}, at); err != nil {
					return view, err
				}
			}
		}
		if in.Mode == "resume" || view.Rules != nil && view.Rules.Enabled {
			times, err := planTimes(r.Cron, r.Zone, at)
			if err != nil {
				return view, err
			}
			r.Next = times[0]
		}
		view.Rows = append(view.Rows, r)
	}
	return view, nil
}
func (c *Console) applyBatch(s session, ticket string) (any, error) {
	v, ok := c.batches[s.ref]
	if !ok || v.Ticket != ticket || v.Expires <= now() {
		return nil, problem("预览失效，请重新核对")
	}
	current, err := c.previewBatch(s, v.input)
	if err != nil {
		return nil, err
	}
	for i, r := range current.Rows {
		if r != v.Rows[i] {
			return nil, problem("任务配置或下次执行时间已变化，请重新预览")
		}
	}
	ids := []string{}
	for _, r := range current.Rows {
		if p := current.Rules; p != nil {
			out, _, e := c.change(s, "POST /api/v1/jobs", "", "", p.job(r.Host, r.Name))
			if e != nil {
				return nil, e
			}
			ids = append(ids, out.(map[string]string)["id"])
		} else {
			if _, e := c.lifecycleAction(s, r.ID, v.Mode, action{Token: r.fingerprint}); e != nil {
				return nil, e
			}
			ids = append(ids, r.ID)
		}
	}
	label := map[string]string{"create": "创建", "pause": "暂停", "resume": "恢复"}[v.Mode]
	return map[string]any{"ids": ids}, audit(c.db, s.Name, fmt.Sprintf("批量%s %d 项 %s", label, len(ids), v.Name), strings.Join(ids, ","))
}
