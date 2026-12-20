package console

import (
	"encoding/json"
	"strings"
	"time"
)

type maintenanceWindow struct {
	LeadMinutes             int
	Repeat, Zone            string
	Backups, Copies, Drills bool
}

func (g diagnosticGroup) validateWindow(old diagnosticGroup, at int64) error {
	w := g.Window
	if w.LeadMinutes < 0 || w.LeadMinutes > 10080 {
		return problem("提前提醒时间应为 0 至 10080 分钟")
	}
	if g.Start == 0 && g.End == 0 {
		if w != (maintenanceWindow{}) {
			return problem("暂停任务或周期维护需要设置起止时间")
		}
		return nil
	}
	if g.Start <= 0 || g.End <= g.Start || g.End > 253402300799 {
		return problem("请填写有效的维护起止时间，或同时清空")
	}
	if w.Repeat == "" {
		if w.Zone != "" || g.End <= at && (g.Start != old.Start || g.End != old.End || old.Window.Repeat != "") {
			return problem("一次性维护需在当前时间之后结束")
		}
		return nil
	}
	if w.Repeat != "weekly" && w.Repeat != "monthly" {
		return problem("维护周期应为每周或每月")
	}
	if w.Zone == "" || w.Zone == "Local" || len(w.Zone) > 64 {
		return problem("请指定维护时区")
	}
	if _, e := time.LoadLocation(w.Zone); e != nil {
		return problem("维护时区无效")
	}
	limit := int64(7 * 86400)
	if w.Repeat == "monthly" {
		limit = 28 * 86400
	}
	if g.End-g.Start >= limit {
		return problem("每周维护须短于 7 天，每月维护须短于 28 天")
	}
	return nil
}

// Return the active or next occurrence. Preserve the local wall-clock
// start and elapsed duration. Missing calendar dates and DST gaps are skipped.
func (g diagnosticGroup) occurrence(at int64) (int64, int64) {
	if g.Window.Repeat == "" || at < g.End {
		return g.Start, g.End
	}
	loc := g.location
	if loc == nil {
		return 0, 0
	}
	anchor := time.Unix(g.Start, 0).In(loc)
	current := time.Unix(at, 0).In(loc)
	h, m, s := anchor.Clock()
	duration := g.End - g.Start
	// Calendar arithmetic is done at UTC midnight before resolving the
	// desired local time, so a skipped hour cannot shift subsequent dates.
	date := time.Date(current.Year(), current.Month(), current.Day(), 0, 0, 0, 0, time.UTC)
	delta := (int(current.Weekday()) - int(anchor.Weekday()) + 7) % 7
	for i := -1; i <= 4; i++ {
		var d time.Time
		if g.Window.Repeat == "weekly" {
			d = date.AddDate(0, 0, 7*i-delta)
		} else {
			d = time.Date(date.Year(), date.Month()+time.Month(i), anchor.Day(), 0, 0, 0, 0, time.UTC)
			if d.Day() != anchor.Day() {
				continue
			}
		}
		y, mo, day := d.Date()
		start := time.Date(y, mo, day, h, m, s, 0, loc)
		if start.Day() != day || start.Hour() != h || start.Minute() != m || start.Second() != s {
			continue
		}
		t := start.Unix()
		if t >= g.Start && t+duration > at {
			return t, t + duration
		}
	}
	return 0, 0
}

func (g diagnosticGroup) paused(at int64) bool {
	start, end := g.occurrence(at)
	return start <= at && at < end
}

func (g *diagnosticGroup) loadWindow(body string) error {
	if body == "" {
		return nil
	}
	if err := json.Unmarshal([]byte(body), &g.Window); err != nil {
		return err
	}
	if g.Window.Repeat != "" {
		loc, e := time.LoadLocation(g.Window.Zone)
		if e != nil {
			return e
		}
		g.location = loc
	}
	return nil
}

func (c *Console) activeMaintenance(at int64) (map[string]maintenanceWindow, error) {
	groups, err := c.diagnosticGroups()
	if err != nil {
		return nil, err
	}
	active := map[string]maintenanceWindow{}
	for _, g := range groups {
		if !g.paused(at) {
			continue
		}
		for _, k := range g.Members {
			active[k] = g.Window
		}
	}
	return active, nil
}

// Notification kinds are generated internally. Delimit them to avoid
// partial matches and pass a single bound parameter even for large groups.
func (c *Console) mutedDiagnostics(at int64) (string, error) {
	active, err := c.activeMaintenance(at)
	if err != nil {
		return "", err
	}
	var kinds strings.Builder
	for kind := range active {
		kinds.WriteString("\n" + kind + "\n")
	}
	return kinds.String(), nil
}

// Job selection must skip paused rows before LIMIT 1, otherwise a paused
// target can block all other copy or drill work.
func (c *Console) maintenanceFilter(at int64, drill, replica bool) (string, []string, error) {
	active, err := c.activeMaintenance(at)
	if err != nil || len(active) == 0 {
		return "", nil, err
	}
	query, category, column := "SELECT id FROM hosts", "source", "p.host"
	if replica {
		query, category, column = "SELECT DISTINCT target FROM replicas", "target", "r.target"
	}
	rows, err := c.db.Query(query)
	if err != nil {
		return "", nil, err
	}
	var args []string
	for _, r := range rows {
		w := active[diagnosticKind(category, r[0])]
		if drill && w.Drills || !drill && w.Copies {
			args = append(args, r[0])
		}
	}
	if len(args) == 0 {
		return "", nil, nil
	}
	return " AND " + column + " NOT IN (?" + strings.Repeat(",?", len(args)-1) + ")", args, nil
}

// Only annotate rows already visible to this session. Do not expose
// group names or other members to scoped operators.
func (c *Console) showMaintenance(data map[string]any, at int64) error {
	var active map[string]maintenanceWindow
	var hosts map[string]string
	for _, key := range []string{"runs", "copies", "drills"} {
		rows, _ := data[key].([]record)
		for _, r := range rows {
			if r["state"] != "queued" {
				continue
			}
			if active == nil {
				var err error
				active, err = c.activeMaintenance(at)
				if err != nil || len(active) == 0 {
					return err
				}
				hosts = map[string]string{}
				jobs, _ := data["jobs"].([]record)
				for _, j := range jobs {
					hosts[j["id"]] = j["host"]
				}
			}
			kind := diagnosticKind("source", hosts[r["job"]])
			if r["target"] != "" {
				kind = diagnosticKind("target", r["target"])
			}
			w := active[kind]
			if key == "runs" && w.Backups || key == "copies" && w.Copies || key == "drills" && w.Drills {
				r["phase"] = "维护中，等待窗口结束"
			}
		}
	}
	return nil
}
