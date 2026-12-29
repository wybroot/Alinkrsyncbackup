package console

import (
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var errFilter = errors.New("版本查询条件或时间范围无效")

// Keep the original dashboard response for clients without history filters.
// A rowid cursor keeps subsequent pages stable when a new backup is published.
func (c *Console) versions(s session, q url.Values) ([]record, string, error) {
	const cols = "cursor id job name started status entries bytes checked locked expires requested dataTime batch holdUntil warning guardRevision primary"
	sql := `SELECT r.rowid,r.id,r.job,coalesce(p.name,r.job),r.started,b.status,b.entries,b.bytes,k.checked,k.locked,k.expires,k.requested,k.data_time,t.batch,coalesce(g.until_at,0),g.warning,coalesce(g.revision,r.id),(SELECT name FROM primary_locations WHERE id=r.id) FROM snapshots b JOIN runs r USING(id) JOIN protection k USING(id) LEFT JOIN version_guards g ON g.id=r.id LEFT JOIN batches t ON t.version=r.id LEFT JOIN plans p ON p.id=r.job WHERE ` + primaryScopeSQL + ` AND r.id NOT IN (SELECT id FROM removals)`
	args := []string{s.Scope}
	limit := 200
	if q.Get("history") == "1" {
		limit = 25
		if job := q.Get("job"); job != "" {
			if !key.MatchString(job) {
				return nil, "", errFilter
			}
			sql += " AND r.job=?"
			args = append(args, job)
		}
		if text := strings.TrimSpace(q.Get("q")); text != "" {
			if len(text) > 256 || strings.ContainsRune(text, 0) {
				return nil, "", errFilter
			}
			sql += " AND (instr(lower(coalesce(p.name,r.job)),lower(?))>0 OR instr(lower(r.id),lower(?))>0 OR instr(lower(t.batch),lower(?))>0)"
			args = append(args, text, text, text)
		}
		switch q.Get("status") {
		case "":
		case "ready", "suspect":
			sql += " AND b.status=?"
			args = append(args, q.Get("status"))
		case "warning":
			sql += " AND g.warning<>''"
		case "locked":
			sql += " AND k.locked=1"
		case "expiring":
			sql += " AND k.expires>0"
		default:
			return nil, "", errFilter
		}
		var start int64
		for _, field := range []string{"from", "until"} {
			if raw := q.Get(field); raw != "" {
				t, err := strconv.ParseInt(raw, 10, 64)
				if err != nil || t < 0 || t > 253402300799 || field == "until" && t <= start {
					return nil, "", errFilter
				}
				if field == "from" {
					start = t
					sql += " AND substr(k.data_time,1,19)>=?"
				} else {
					sql += " AND substr(k.data_time,1,19)<?"
				}
				args = append(args, time.Unix(t, 0).UTC().Format("2006-01-02T15:04:05"))
			}
		}
		if raw := q.Get("before"); raw != "" {
			before, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || before <= 0 {
				return nil, "", errFilter
			}
			sql += " AND r.rowid<CAST(? AS INTEGER)"
			args = append(args, raw)
		}
	}
	rows, err := c.records(cols, sql+" ORDER BY r.rowid DESC LIMIT "+strconv.Itoa(limit+1), args...)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(rows) > limit {
		rows = rows[:limit]
		next = rows[limit-1]["cursor"]
	}
	for _, row := range rows {
		delete(row, "cursor")
	}
	return rows, next, nil
}

func (c *Console) previewPlan(s session, in action, at time.Time) (any, error) {
	return c.previewPlanForJob(s, in, "", at)
}

func (c *Console) previewPlanForJob(s session, in action, job string, at time.Time) (any, error) {
	if !s.canRun() || in.Host == "" {
		return nil, problem("无权预览此来源")
	}
	primary := ""
	if job != "" {
		// Schedule edits don't carry storage options. Use the saved pool
		// only after checking both the job grant and its actual source.
		if in.Setup != nil || in.Options != nil || !s.allowsJob(in.Host, job) {
			return nil, problem("无权操作或任务来源已变化")
		}
		rows, err := c.db.Query("SELECT 1 FROM plans WHERE id=? AND host=?", job, in.Host)
		if err != nil {
			return nil, err
		}
		if len(rows) != 1 {
			return nil, problem("无权操作或任务来源已变化")
		}
		opts, err := c.planOptions(job)
		if err != nil {
			return nil, err
		}
		primary = opts.Primary
	} else if !s.allowed(in.Host) {
		host, err := c.scopeHost(s)
		if err != nil {
			return nil, err
		}
		if host != in.Host || in.Setup != nil {
			return nil, problem("无权预览此来源")
		}
	}
	rows, err := c.db.Query("SELECT fingerprint,probe,checked FROM hosts WHERE id=?", in.Host)
	if err != nil {
		return nil, err
	}
	if len(rows) != 1 {
		return nil, problem("请先登记来源")
	}
	src, ok := c.sources[in.Host]
	if !ok || fingerprint(src) != rows[0][0] {
		return nil, problem("来源已移除或变更，请重新登记")
	}
	times, err := planTimes(in.Cron, in.Zone, at)
	if err != nil {
		return nil, err
	}
	var copyTimes []string
	if in.Setup != nil {
		if in.Setup.Options != nil {
			primary = in.Setup.Options.Primary
		}
		copyTimes, err = c.checkJobOptions(s, in, at)
		if err != nil {
			return nil, err
		}
	}
	return map[string]any{"times": times, "copyTimes": copyTimes, "probe": rows[0][1], "checked": rows[0][2], "primary": primary, "capacity": c.store.PrimaryCapacity(primary), "repo": c.store.Repo}, nil
}

func planTimes(cron, zone string, at time.Time) ([]string, error) {
	p, err := parsePlan(cron, zone)
	if err != nil {
		return nil, err
	}
	var times []string
	for i := 0; i < 3; i++ {
		due, err := p.next(at)
		if err != nil {
			return nil, err
		}
		at = time.Unix(due, 0).In(p.zone)
		times = append(times, at.Format("2006-01-02 15:04 -07:00"))
	}
	return times, nil
}
