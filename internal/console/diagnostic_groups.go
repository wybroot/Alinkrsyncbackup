package console

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type diagnosticGroup struct {
	Window                 maintenanceWindow
	WindowStart, WindowEnd int64
	location               *time.Location
	ID, Token, Name        string
	Minutes                int
	Due, Start, End        int64
	Members                []string
}

func (c *Console) diagnosticObjects() ([]record, error) {
	rows, err := c.records("id name", "SELECT id,name FROM hosts ORDER BY name")
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		r["category"] = "source"
		r["kind"] = diagnosticKind("source", r["id"])
	}
	for _, id := range slices.Sorted(maps.Keys(c.targets)) {
		if c.targets[id].ID != "" {
			rows = append(rows, record{"id": id, "name": id, "category": "target", "kind": diagnosticKind("target", id)})
		}
	}
	return rows, nil
}

func (c *Console) diagnosticGroups() ([]diagnosticGroup, error) {
	rows, err := c.db.Query(`SELECT g.id,g.revision,g.name,g.minutes,g.due,g.starts,g.ends,m.kind,w.body
 FROM diagnostic_groups g JOIN diagnostic_members m ON g.id=m.group_id LEFT JOIN maintenance_windows w ON w.group_id=g.id ORDER BY g.name,m.kind`)
	if err != nil {
		return nil, err
	}
	groups := []diagnosticGroup{}
	for _, row := range rows {
		if len(groups) == 0 || groups[len(groups)-1].ID != row[0] {
			g := diagnosticGroup{ID: row[0], Token: row[1], Name: row[2]}
			if g.Minutes, err = strconv.Atoi(row[3]); err != nil {
				return nil, err
			}
			for i, n := range []*int64{&g.Due, &g.Start, &g.End} {
				if *n, err = strconv.ParseInt(row[4+i], 10, 64); err != nil {
					return nil, err
				}
			}
			if err = g.loadWindow(row[8]); err != nil {
				return nil, err
			}
			groups = append(groups, g)
		}
		g := &groups[len(groups)-1]
		g.Members = append(g.Members, row[7])
	}
	return groups, nil
}

// The API holds c.mu and an immediate transaction for the entire edit.
func (c *Console) editDiagnosticGroup(s session, op string, in action) error {
	if s.Role != "admin" || in.DiagnosticGroup == nil || (op != "save" && op != "delete") {
		return problem("仅管理员可管理巡检分组")
	}
	if c.diagnostics.progress.Running {
		return problem("请等待当前巡检结束")
	}
	g := *in.DiagnosticGroup
	groups, err := c.diagnosticGroups()
	if err != nil {
		return err
	}
	var old diagnosticGroup
	occupied := map[string]bool{}
	for _, other := range groups {
		if other.ID == g.ID {
			old = other
			continue
		}
		for _, k := range other.Members {
			occupied[k] = true
		}
	}
	if old.ID != g.ID || old.Token != g.Token {
		return problem("分组已变化，请刷新后核对")
	}
	if op == "delete" {
		if old.ID == "" {
			return problem("分组不存在")
		}
		if err = c.db.Exec("DELETE FROM diagnostic_groups WHERE id=?", old.ID); err != nil {
			return err
		}
		if err = c.retireMaintenance(now()); err != nil {
			return err
		}
		return audit(c.db, s.Name, "删除巡检分组", old.Name)
	}
	g.Name = strings.TrimSpace(g.Name)
	if g.Name == "" || utf8.RuneCountInString(g.Name) > 48 || strings.IndexFunc(g.Name, unicode.IsControl) >= 0 {
		return problem("分组名称应为 1 至 48 个字符")
	}
	if g.Minutes != -1 && g.Minutes != 0 && (g.Minutes < 15 || g.Minutes > 10080) {
		return problem("分组间隔应为 15 至 10080 分钟，0 仅手动，-1 继承全局")
	}
	at := now()
	if err = g.validateWindow(old, at); err != nil {
		return err
	}
	objects, err := c.diagnosticObjects()
	if err != nil {
		return err
	}
	valid := map[string]bool{}
	for _, r := range objects {
		valid[r["kind"]] = true
	}
	if len(g.Members) == 0 {
		return problem("请至少选择一个来源或目标池")
	}
	for _, k := range g.Members {
		if !valid[k] || occupied[k] {
			return problem("成员已移除、重复或已有分组，请刷新后核对")
		}
		occupied[k] = true
	}
	if g.ID == "" {
		g.ID = token()
	}
	due := int64(0)
	if g.Minutes > 0 {
		due = at + int64(g.Minutes)*60
		if old.Minutes == g.Minutes {
			due = old.Due
		}
	}
	if err = c.db.Exec(`INSERT INTO diagnostic_groups(id,revision,name,minutes,due,starts,ends) VALUES(?,?,?,?,?,?,?)
 ON CONFLICT(id) DO UPDATE SET revision=excluded.revision,name=excluded.name,minutes=excluded.minutes,due=excluded.due,starts=excluded.starts,ends=excluded.ends`,
		g.ID, token(), g.Name, strconv.Itoa(g.Minutes), stamp(due), stamp(g.Start), stamp(g.End)); err != nil {
		return err
	}
	body, err := json.Marshal(g.Window)
	if err != nil {
		return err
	}
	if err = c.db.Exec("INSERT OR REPLACE INTO maintenance_windows VALUES(?,?)", g.ID, string(body)); err != nil {
		return err
	}
	if err = c.db.Exec("DELETE FROM diagnostic_members WHERE group_id=?", g.ID); err != nil {
		return err
	}
	for _, k := range g.Members {
		if err = c.db.Exec("INSERT INTO diagnostic_members VALUES(?,?)", k, g.ID); err != nil {
			return err
		}
	}
	if err = c.retireMaintenance(at); err != nil {
		return err
	}
	return audit(c.db, s.Name, "保存巡检分组", fmt.Sprintf("%s，%d 个成员，间隔 %d 分钟，维护 %d 至 %d", g.Name, len(g.Members), g.Minutes, g.Start, g.End)+" "+string(body))
}

// Reserve all due schedules together before network I/O. The empty key
// denotes the global connection interval. Group-only runs leave it untouched.
type diagnosticSlots map[string]int

func (c *Console) moveDiagnosticSlots(slots diagnosticSlots, at int64) error {
	for id, minutes := range slots {
		due := stamp(at + int64(minutes)*60)
		if id == "" {
			if err := c.db.Exec("UPDATE diagnostic_policy SET due=? WHERE id=1", due); err != nil {
				return err
			}
		} else if err := c.db.Exec("UPDATE diagnostic_groups SET due=? WHERE id=?", due, id); err != nil {
			return err
		}
	}
	return nil
}

func (c *Console) reserveDiagnostics(v diagnosticSchedule, at int64) (diagnosticSlots, error) {
	slots := diagnosticSlots{}
	if v.Policy.ConnectionMinutes > 0 && v.NextConnections > 0 && at >= v.NextConnections {
		slots[""] = v.Policy.ConnectionMinutes
	}
	groups, err := c.diagnosticGroups()
	if err != nil {
		return nil, err
	}
	for _, g := range groups {
		if g.Minutes > 0 && g.Due <= at && !g.paused(at) {
			slots[g.ID] = g.Minutes
		}
	}
	if len(slots) == 0 {
		return nil, nil
	}
	return slots, c.db.Transaction(func() error { return c.moveDiagnosticSlots(slots, at) })
}

func (p diagnosticProgress) includes(g diagnosticGroup, at int64) bool {
	if g.paused(at) {
		return false
	}
	if p.Mode != "auto-connections" {
		return true
	}
	if g.Minutes == -1 || g.ID == "" {
		return p.slots[""] > 0
	}
	return p.slots[g.ID] > 0
}
