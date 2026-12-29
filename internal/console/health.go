package console

import (
	"alinkbackup/internal/backup"
	"sort"
	"strconv"
	"strings"
)

// The overview reuses the scoped dashboard snapshot. History pages and notification
// delivery lists are bounded, so they cannot supply the counts for open problems.
type healthView struct {
	Risks   []record
	Active  int
	Unacked *int `json:",omitempty"`
}

func (c *Console) health(s session, dashboard map[string]any, at int64) (healthView, error) {
	h := healthView{Risks: []record{}}
	if !s.canRun() && s.Role != "auditor" {
		return h, problem("无权查看风险中心")
	}
	jobs := dashboard["jobs"].([]record)
	replicas := dashboard["replicas"].([]record)
	alarms := dashboard["alarms"].([]record)
	capacity := dashboard["capacity"].(backup.Capacity)
	levels := map[string]int{"critical": 0, "warning": 1, "review": 2}
	// One row per affected object and area, even if multiple signals overlap.
	type key struct{ area, job, location string }
	items := map[key]record{}
	add := func(area, level, job, name, location, msg string) {
		if msg == "" {
			return
		}
		k := key{area, job, location}
		if r := items[k]; r != nil {
			r["message"] += " · " + msg
			if levels[level] < levels[r["level"]] {
				r["level"] = level
			}
			return
		}
		r := record{"area": area, "level": level, "job": job, "name": name, "location": location, "message": msg}
		items[k] = r
		h.Risks = append(h.Risks, r)
	}
	for _, v := range []struct {
		name   string
		volume backup.Volume
	}{{"主池", capacity.Pool}, {"控制目录", capacity.Control}} {
		if v.volume.Status == "ok" {
			continue
		}
		level := "critical"
		if v.volume.Status == "warning" {
			level = "warning"
		}
		msg := v.volume.Message
		if msg == "" {
			msg = "无法读取容量，请检查存储挂载"
		}
		add("storage", level, "", v.name, "", msg)
	}
	failure := map[string]bool{}
	for _, a := range alarms {
		area, location := "backup", ""
		switch kind := a["kind"]; {
		case strings.HasPrefix(kind, "diagnostic-"):
			area, location = "diagnostic", kind
		case kind == "capacity", kind == "freshness", kind == "missed":
			continue // evaluated live from the same data as the job and pool pages
		case kind == "drill" || strings.HasPrefix(kind, "drill-"):
			area = "drill"
			if kind != "drill" {
				location = strings.TrimPrefix(kind, "drill-")
			}
		case kind == "backup":
			failure[a["job"]] = true
		}
		add(area, "critical", a["job"], a["name"], location, a["message"])
	}
	type point struct{ latest, passed string }
	points := map[key]point{}
	for _, j := range jobs {
		id, name := j["id"], j["name"]
		switch j["lastState"] {
		case "queued", "running", "canceling":
			h.Active++
		}
		if j["archived"] == "1" {
			continue
		}
		if j["lastState"] == "failed" && !failure[id] {
			add("backup", "critical", id, name, "", "最近一次备份失败")
		}
		if j["latest"] == "" && j["stale"] == "" {
			add("backup", "review", id, name, "", "暂无可用版本")
		}
		add("backup", "critical", id, name, "", j["stale"])
		add("backup", "warning", id, name, "", j["missed"])
		points[key{"drill", id, ""}] = point{j["latest"], j["lastDrill"]}
	}
	failed, err := c.records("replica count", `SELECT c.replica,count(*) FROM copies c JOIN replicas r ON c.replica=r.id
 JOIN plans p ON p.id=r.job WHERE c.state='failed' AND `+jobScopeSQL+` GROUP BY c.replica`, s.Scope)
	if err != nil {
		return h, err
	}
	counts := map[string]string{}
	for _, row := range failed {
		counts[row["replica"]] = row["count"]
	}
	if s.Role == "admin" {
		cleanups, e := c.records("job name target state count", `SELECT p.id,p.name,r.target,x.state,count(*) FROM replica_cleanup x
 JOIN copies c ON c.id=x.copy JOIN replicas r ON r.id=c.replica JOIN plans p ON p.id=r.job
 WHERE (x.state='blocked' OR (x.state='deleting' AND x.detail NOT IN ('',?))) AND `+jobScopeSQL+`
 GROUP BY p.id,r.target,x.state ORDER BY p.id,r.target,x.state`, cleanupStarted, s.Scope)
		if e != nil {
			return h, e
		}
		for _, row := range cleanups {
			message := " 份副本清理已停止，请在安全清理中核对后撤销或重新申请"
			if row["state"] == "deleting" {
				message = " 份副本清理未完成，系统将自动重试，请在安全清理中核对目标与保留副本"
			}
			add("replica", "warning", row["job"], row["name"], row["target"], row["count"]+message)
		}
	}
	for _, r := range replicas {
		id, name, target := r["job"], r["name"], r["target"]
		if n := counts[r["id"]]; n != "" {
			add("replica", "critical", id, name, target, n+" 份副本复制或复核失败")
		}
		add("replica", "critical", id, name, target, r["unavailable"])
		add("replica", "critical", id, name, target, r["readback"])
		add("replica", "critical", id, name, target, r["difference"])
		add("replica", "critical", id, name, target, r["expired"])
		add("replica", "warning", id, name, target, r["gap"])
		add("replica", "warning", id, name, target, r["lag"])
		if r["enabled"] == "1" && r["latest"] == "" && r["sourceOrigin"] != "" && items[key{"replica", id, target}] == nil {
			add("replica", "review", id, name, target, "尚无读回通过的副本")
		}
		warn, e := strconv.ParseInt(r["warnMiB"], 10, 64)
		if e != nil {
			return h, e
		}
		used, e := strconv.ParseInt(r["used"], 10, 64)
		if e != nil {
			return h, e
		}
		if warn > 0 && used >= warn*1048576 {
			add("storage", "warning", id, name, target, "副本已达逻辑容量预警值")
		}
		if r["drillable"] == "1" {
			points[key{"drill", id, target}] = point{latest: r["latest"]}
		}
	}
	plans, err := c.drillPlans(s)
	if err != nil {
		return h, err
	}
	names := map[string]string{}
	for _, j := range jobs {
		names[j["id"]] = j["name"]
	}
	for _, p := range plans {
		k := key{"drill", p["job"], p["target"]}
		v := points[k]
		if v.latest == "" || items[k] != nil || p["active"] != "" {
			continue
		}
		if p["replica"] != "" {
			v.passed = p["lastDrill"]
		}
		if v.passed == "" {
			add(k.area, "review", k.job, names[k.job], k.location, "已有可用版本，尚无演练通过记录")
		} else if p["days"] != "0" {
			last, e := strconv.ParseInt(v.passed, 10, 64)
			if e != nil {
				return h, e
			}
			days, e := strconv.ParseInt(p["days"], 10, 64)
			if e != nil {
				return h, e
			}
			if at > last+days*86400 {
				add(k.area, "warning", k.job, names[k.job], k.location, "最近一次通过已超过演练周期")
			}
		}
	}
	if s.Role == "admin" {
		rows, e := c.db.Query(`SELECT (SELECT count(*) FROM incidents WHERE closed IS NULL AND ack=''),
 (SELECT count(*) FROM outbox o LEFT JOIN incidents i ON i.id=o.incident
 WHERE ` + failedNoticeSQL + `)`)
		if e != nil {
			return h, e
		}
		n, e := strconv.Atoi(rows[0][0])
		if e != nil {
			return h, e
		}
		h.Unacked = &n
		if rows[0][1] != "0" {
			add("delivery", "warning", "", "通知渠道", "", rows[0][1]+" 条通知投递失败，请检查渠道或补发")
		}
	}
	sort.SliceStable(h.Risks, func(i, j int) bool { return levels[h.Risks[i]["level"]] < levels[h.Risks[j]["level"]] })
	return h, nil
}
