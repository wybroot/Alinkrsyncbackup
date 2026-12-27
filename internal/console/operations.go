package console

import (
	"alinkbackup/internal/backup"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

const Version = "M312-preview"
const historyHours = 7 * 24

// Keep one observation per UTC hour, even across restarts. An unavailable
// volume has total=0 and must not be drawn as an empty disk. After a
// clock correction, replace a future observation in the same UTC hour.
func (c *Console) sampleCapacity(at int64, v backup.Capacity, volumes map[string]backup.Volume) error {
	hour := at / 3600
	if c.sampledAt != 0 && c.sampledAt <= at && c.sampledAt/3600 == hour && !c.sampleError {
		return nil
	}
	n := func(x uint64) string { return strconv.FormatUint(x, 10) }
	err := c.db.Transaction(func() error {
		if err := c.db.Exec(`INSERT INTO volume_history VALUES(?,?,?,?,?,?)
 ON CONFLICT(hour) DO UPDATE SET at=excluded.at,pool_total=excluded.pool_total,pool_free=excluded.pool_free,
 control_total=excluded.control_total,control_free=excluded.control_free WHERE excluded.at<volume_history.at`, stamp(hour), stamp(at), n(v.Pool.Total), n(v.Pool.Free), n(v.Control.Total), n(v.Control.Free)); err != nil {
			return err
		}
		for _, name := range append(c.store.PrimaryNames(), "") {
			id, vol := c.store.Repo, v.Pool
			if name != "" {
				id, vol = c.store.Primaries[name].ID, volumes[name]
			}
			if err := c.db.Exec(`INSERT INTO primary_volume_history VALUES(?,?,?,?,?,?,?)
 ON CONFLICT(name,pool,hour) DO UPDATE SET at=excluded.at,total=excluded.total,free=excluded.free,
 filesystem=excluded.filesystem WHERE excluded.at<primary_volume_history.at`, name, id, stamp(hour), stamp(at), n(vol.Total), n(vol.Free), vol.Filesystem); err != nil {
				return err
			}
		}
		if err := c.db.Exec("DELETE FROM primary_volume_history WHERE hour<=?", stamp(hour-historyHours)); err != nil {
			return err
		}
		return c.db.Exec("DELETE FROM volume_history WHERE hour<=?", stamp(hour-historyHours))
	})
	if err == nil {
		c.sampledAt = at
		c.sampleError = false
	}
	return err
}

func (c *Console) operations(s session, result map[string]any, at int64) error {
	ops := map[string]any{"at": at, "started": c.opened, "sampleError": c.sampleError}
	result["operations"] = ops
	var err error
	get := func(field, names, sql string, args ...string) {
		if err == nil {
			ops[field], err = c.records(names, sql, args...)
		}
	}
	get("trend", "at poolTotal poolFree controlTotal controlFree",
		"SELECT at,pool_total,pool_free,control_total,control_free FROM volume_history WHERE hour>? AND hour<=? AND at<=? ORDER BY hour", stamp(at/3600-historyHours), stamp(at/3600), stamp(at))
	get("runs", "state count", `SELECT q.state,count(*) FROM queue q JOIN plans p ON p.id=q.job
   WHERE `+jobScopeSQL+` AND (q.state IN ('queued','running','canceling') OR q.ended BETWEEN ? AND ?) GROUP BY q.state`, s.Scope, stamp(at-86400), stamp(at))
	get("failedCopies", "job count", `SELECT p.id,count(*) FROM copies c JOIN replicas r ON c.replica=r.id JOIN plans p ON p.id=r.job
   WHERE `+jobScopeSQL+` AND c.state='failed' GROUP BY p.id`, s.Scope)
	get("completed", "job state ended", `SELECT p.id,q.state,q.ended FROM plans p JOIN queue q ON q.rowid=(
   SELECT rowid FROM queue WHERE job=p.id AND ended IS NOT NULL ORDER BY rowid DESC LIMIT 1)
   WHERE `+jobScopeSQL, s.Scope)
	if s.Role == "admin" {
		if err != nil {
			return err
		}
		trends := map[string][]record{}
		for _, name := range c.store.PrimaryNames() {
			p := c.store.Primaries[name]
			rows, e := c.records("at poolTotal poolFree", "SELECT at,total,free FROM primary_volume_history WHERE name=? AND pool=? AND hour>? AND hour<=? AND at<=? ORDER BY hour", name, p.ID, stamp(at/3600-historyHours), stamp(at/3600), stamp(at))
			if e != nil {
				return e
			}
			trends[name] = rows
		}
		ops["primaryTrends"] = trends
		ops["config"] = map[string]any{"version": Version, "sources": len(c.sources), "targets": len(c.targets), "destinations": len(c.destinations), "channels": len(c.channels), "control": c.control.dir != ""}
		get("controlBackup", "at checked", `SELECT a.at,
			(SELECT at FROM activity WHERE actor='@worker' AND action='控制备份复核通过' AND target=a.target AND seq>a.seq ORDER BY seq DESC LIMIT 1)
			FROM activity a WHERE a.actor='@worker' AND a.action='控制备份完成' ORDER BY a.seq DESC LIMIT 1`)
	}
	return err
}

var errLogFilter = errors.New("日志查询条件或时间范围无效")

// A dependency can belong to another scope. Hide its attempt ID even in
// historical events and apply text search to exactly the displayed value.
// column is a fixed SQL expression supplied by the caller.
func (s session) runText(column string) string {
	if s.Scope == "*" {
		return column
	}
	return "CASE WHEN " + column + " GLOB '等待前置备份 · *' THEN '等待前置备份' WHEN " + column + " GLOB '前置备份未成功，已停止 · *' THEN '前置备份未成功，已停止' ELSE " + column + " END"
}

// Match only the same sanitized events and plan scope as the run detail API.
func (c *Console) searchEvents(s session, result map[string]any, q url.Values) error {
	sql := `SELECT e.seq,e.at,p.name,e.run,r.actor,r.state,` + s.runText("e.message") + ` FROM events e
 JOIN queue r ON r.id=e.run JOIN plans p ON p.id=r.job WHERE ` + jobScopeSQL
	args := []string{s.Scope}
	where, extra, err := s.activityFilter(q, false)
	if err != nil {
		return err
	}
	sql += where
	args = append(args, extra...)
	rows, err := c.records("seq at name run actor state message", sql+" ORDER BY e.seq DESC LIMIT 51", args...)
	if err != nil {
		return err
	}
	if len(rows) > 50 {
		rows = rows[:50]
		result["nextEvent"] = rows[49]["seq"]
	}
	result["events"] = rows
	return nil
}

// Keep the time and cursor columns fixed for the two independent feeds.
func (s session) activityFilter(q url.Values, runs bool) (string, []string, error) {
	var args []string
	sql := ""
	at, seq, message := "e.at", "e.seq", s.runText("e.message")
	if runs {
		at, seq, message = "r.created", "r.rowid", "coalesce("+s.runText("r.phase")+",'')||' '||p.name"
	}
	if id := q.Get("job"); id != "" {
		if !key.MatchString(id) {
			return "", nil, errLogFilter
		}
		sql += " AND p.id=?"
		args = append(args, id)
	}
	switch state := q.Get("status"); state {
	case "":
	case "active":
		if !runs {
			return "", nil, errLogFilter
		}
		sql += " AND r.state IN ('queued','running','canceling')"
	case "succeeded", "failed", "running", "queued", "canceling", "canceled":
		sql += " AND r.state=?"
		args = append(args, state)
	default:
		return "", nil, errLogFilter
	}
	if text := strings.TrimSpace(q.Get("q")); text != "" {
		if !utf8.ValidString(text) || len(text) > 256 || strings.ContainsRune(text, 0) {
			return "", nil, errLogFilter
		}
		sql += " AND (instr(lower(" + message + "),lower(?))>0 OR instr(lower(r.id),lower(?))>0 OR instr(lower(r.actor),lower(?))>0)"
		args = append(args, text, text, text)
	}
	var start int64
	for _, field := range []string{"from", "until", "before"} {
		raw := q.Get(field)
		if raw == "" {
			continue
		}
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 || field != "before" && n > 253402300799 {
			return "", nil, errLogFilter
		}
		switch field {
		case "from":
			start = n
			sql += " AND " + at + ">=?"
		case "until":
			if n <= start {
				return "", nil, errLogFilter
			}
			sql += " AND " + at + "<?"
		case "before":
			if n == 0 {
				return "", nil, errLogFilter
			}
			sql += " AND " + seq + "<?"
		}
		args = append(args, stamp(n))
	}

	return sql, args, nil
}

const runColumns = "cursor id job name actor created started ended state phase estimateExit transferExit entries bytes rate hours primary origin attempt retryDue"

func (s session) runSelect() string {
	return `SELECT r.rowid,r.id,r.job,p.name,r.actor,r.created,r.started,r.ended,r.state,` + s.runText("r.phase") + `,m.estimate_exit,m.transfer_exit,
 coalesce(m.entries,b.entries),coalesce(m.bytes,b.bytes),m.rate,m.hours,json_extract(o.body,'$.Primary'),t.origin,t.attempt,t.due
 FROM queue r JOIN plans p ON p.id=r.job LEFT JOIN run_metrics m ON m.run=r.id
 LEFT JOIN snapshots b ON b.id=r.id LEFT JOIN run_options o ON o.run=r.id
 LEFT JOIN backup_retries t ON t.run=r.id WHERE ` + jobScopeSQL
}

func (c *Console) runHistory(s session, result map[string]any, q url.Values) error {
	args := []string{s.Scope}
	suffix := " ORDER BY r.ended IS NULL DESC,r.rowid DESC LIMIT 200"
	paged := q.Get("runs") == "1"
	if paged {
		where, extra, err := s.activityFilter(q, true)
		if err != nil {
			return err
		}
		suffix = where + " ORDER BY r.rowid DESC LIMIT 51"
		args = append(args, extra...)
	}
	rows, err := c.records(runColumns, s.runSelect()+suffix, args...)
	if err != nil {
		return err
	}
	if paged && len(rows) > 50 {
		rows = rows[:50]
		result["nextRun"] = rows[49]["cursor"]
	}
	for _, row := range rows {
		delete(row, "cursor")
	}
	result["runs"] = rows
	return nil
}

// A long transfer can evict the initial events. Persist one row per
// known stage and preserve its original start time on progress updates.
func runStage(msg string) string {
	switch {
	case strings.HasPrefix(msg, "传输"):
		return "传输"
	case strings.HasPrefix(msg, "主池读回校验"):
		return "读回校验"
	case strings.HasPrefix(msg, "预估写入"):
		return "估算传输容量"
	case strings.HasPrefix(msg, "逻辑导出"):
		return "逻辑导出"
	}
	switch msg {
	case "预检", "读回校验", "估算传输容量", "生成清单", "发布", "核对虚拟机配置、磁盘及启动文件", "校验 Windows 文件批次", "核对 SMB 源文件", "复核 SMB 源文件", "数据库预检", "检查数据库导出文件":
		return msg
	}
	return ""
}

func (c *Console) runDetail(s session, id string) (any, error) {
	if !s.canRun() && s.Role != "auditor" {
		return nil, problem("无运行详情权限")
	}
	rows, err := c.records(runColumns, s.runSelect()+" AND r.id=?", s.Scope, id)
	if err != nil {
		return nil, err
	}
	if len(rows) != 1 {
		return nil, problem("运行不存在或无权查看")
	}
	run := rows[0]
	delete(run, "cursor")
	root := run["origin"]
	if root == "" {
		root = id
	}
	attempts, err := c.records("id state created ended attempt", "SELECT r.id,r.state,r.created,r.ended,coalesce(t.attempt,0) FROM queue r LEFT JOIN backup_retries t ON t.run=r.id WHERE r.job=? AND (r.id=? OR t.origin=?) ORDER BY r.rowid", run["job"], root, root)
	if err != nil {
		return nil, err
	}
	stages, err := c.records("stage started detail", "SELECT stage,started,detail FROM run_stages WHERE run=? ORDER BY rowid", id)
	if err != nil {
		return nil, err
	}
	result := map[string]any{"run": run, "attempts": attempts, "stages": stages}
	if run["state"] == "failed" || run["state"] == "canceled" {
		latest, e := c.records("id dataTime", "SELECT b.id,k.data_time"+availableBase+" ORDER BY r.rowid DESC LIMIT 1", run["job"], s.Scope)
		if e != nil {
			return nil, e
		}
		if len(latest) > 0 {
			result["latest"] = latest[0]
		}
	}
	return result, nil
}
