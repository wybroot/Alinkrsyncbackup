package console

import (
	"alinkbackup/internal/backup"
	"alinkbackup/internal/catalog"
	"errors"
	"maps"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

var errReportFilter = errors.New("请选择授权任务和有效日期，统计范围最多 366 天，截止日期不能晚于今天")
var reportZone = time.FixedZone("UTC+8", 8*3600)

type reportStats struct {
	Success, Failed, Canceled, Interrupted int64
	Bytes, UnknownSize, Covered            int64
	Primary, Replica                       drillCounts
}
type drillCounts struct{ Success, Partial, Failed, Interrupted int64 }
type reportRow struct {
	ID, Label string
	reportStats
}
type backupReport struct {
	Start, End, Zone, Job string
	At                    int64
	Total                 reportStats
	Daily, Jobs           []reportRow
	Forecast              *capacityForecast           `json:",omitempty"`
	PrimaryForecasts      map[string]capacityForecast `json:",omitempty"`
}

func (m *reportStats) add(kind, state string, count, size, unknown, covered int64) {
	if kind == "backup" {
		switch state {
		case "succeeded":
			m.Success += count
			m.Bytes += size
			m.UnknownSize += unknown
			m.Covered += covered
		case "failed":
			m.Failed += count
		case "canceled":
			m.Canceled += count
		case "interrupted":
			m.Interrupted += count
		}
		return
	}
	d := &m.Primary
	if kind == "replica" {
		d = &m.Replica
	}
	switch state {
	case "succeeded":
		d.Success += count
	case "partial":
		d.Partial += count
	case "failed":
		d.Failed += count
	case "interrupted":
		d.Interrupted += count
	}
}

// Keep the three event streams independent. Multiple verified targets for
// one successful publication still count as one covered version.
// Join only valid sizes so a malformed entry counts as unknown without
// dropping the publication or distorting the totals for other versions.
//
// Select rowids with the covering queue_ended index first. Visiting the
// matching runs in rowid order keeps related copy lookups local even when
// completion times interleave. The authorized job join still applies.
const reportQuery = `WITH selected AS (
 SELECT id FROM plans WHERE (?1 IN ('*',host,'job:'||id)) AND (?2='' OR id=?2)
), configured AS (` + configuredReplicas + `), events AS (
 SELECT q.job,q.ended,'backup' kind,q.state,z.bytes,
 CASE WHEN q.state='succeeded' THEN EXISTS(
 SELECT 1 FROM copies c JOIN replicas r ON r.id=c.replica
 WHERE c.origin=q.id AND r.job=q.job AND r.id IN (SELECT id FROM configured) AND ` + eligibleDrillCopy + `) ELSE 0 END covered
 FROM queue q JOIN selected p ON p.id=q.job
 LEFT JOIN report_sizes z ON z.id=q.id AND typeof(z.bytes)='integer' AND z.bytes>=0
 WHERE q.rowid IN (SELECT rowid FROM queue WHERE ended>=?4 AND ended<?5)
 UNION ALL
 SELECT d.job,d.ended,'primary',d.state,0,0 FROM drills d JOIN selected p ON p.id=d.job
 WHERE d.ended>=?4 AND d.ended<?5
 UNION ALL
 SELECT r.job,d.ended,'replica',d.state,0,0 FROM replica_drills d JOIN replicas r ON r.id=d.replica JOIN selected p ON p.id=r.job
 WHERE d.ended>=?4 AND d.ended<?5
)
SELECT job,date(ended,'unixepoch','+8 hours'),kind,state,count(*),coalesce(sum(bytes),0),sum(bytes IS NULL),sum(covered)
FROM events GROUP BY 1,2,3,4`

// Only immutable primary configuration and a snapshot of target bindings
// are used outside the control lock. Never pass target paths to the query.
type reportSource struct {
	store   *backup.Store
	targets map[string]backup.Target
}

func (c *Console) reportSource() reportSource {
	return reportSource{store: c.store, targets: maps.Clone(c.targets)}
}

func (c *Console) authorizedReport(r *http.Request, s session, q url.Values) (backupReport, error) {
	var result backupReport
	if !s.canRun() && s.Role != "auditor" {
		return result, problem("无统计报表权限")
	}
	source := c.reportSource()
	err := c.authorizedRead(r, s, func(db *catalog.DB) error {
		// Keep job names, counts and capacity forecasts on one WAL snapshot.
		if err := db.Exec("BEGIN"); err != nil {
			return err
		}
		defer db.Exec("ROLLBACK")
		var err error
		result, err = source.build(db, s, q, time.Now())
		return err
	})
	if err != nil {
		return backupReport{}, err
	}
	if !maps.Equal(c.targets, source.targets) {
		return backupReport{}, problem("存储池配置已更新，请重新生成报表")
	}
	return result, nil
}

func (src reportSource) build(db *catalog.DB, s session, q url.Values, at time.Time) (backupReport, error) {
	result := backupReport{At: at.Unix(), Zone: "UTC+08:00", Job: q.Get("reportJob"), Jobs: []reportRow{}}
	today := at.In(reportZone).Format(time.DateOnly)
	start, end := q.Get("reportStart"), q.Get("reportEnd")
	if start == "" && end == "" {
		start = at.In(reportZone).AddDate(0, 0, -6).Format(time.DateOnly)
		end = today
	}
	from, e1 := time.ParseInLocation(time.DateOnly, start, reportZone)
	through, e2 := time.ParseInLocation(time.DateOnly, end, reportZone)
	if e1 != nil || e2 != nil || from.After(through) || through.Sub(from) > 365*24*time.Hour || end > today || from.Year() < 1970 || result.Job != "" && !key.MatchString(result.Job) {
		return result, errReportFilter
	}
	result.Start, result.End = start, end
	dates := map[string]int{}
	for day := from; !day.After(through); day = day.AddDate(0, 0, 1) {
		label := day.Format(time.DateOnly)
		dates[label] = len(result.Daily)
		result.Daily = append(result.Daily, reportRow{ID: label, Label: label})
	}
	jobs, err := db.Query("SELECT id,name FROM plans WHERE (?1 IN ('*',host,'job:'||id)) AND (?2='' OR id=?2) ORDER BY name,id", s.Scope, result.Job)
	if err != nil {
		return result, err
	}
	if result.Job != "" && len(jobs) == 0 {
		return result, errReportFilter
	}
	ids := map[string]int{}
	for _, j := range jobs {
		ids[j[0]] = len(result.Jobs)
		result.Jobs = append(result.Jobs, reportRow{ID: j[0], Label: j[1]})
	}
	until := min(through.AddDate(0, 0, 1).Unix(), at.Unix()+1)
	bindings, err := targetBindings(src.targets)
	if err != nil {
		return result, err
	}
	rows, err := db.Query(reportQuery, s.Scope, result.Job, bindings, stamp(from.Unix()), stamp(until))
	if err != nil {
		return result, err
	}
	for _, r := range rows {
		job, ok := ids[r[0]]
		day, valid := dates[r[1]]
		if !ok || !valid {
			return result, errors.New("统计记录范围不一致")
		}
		var n [4]int64
		for i := range n {
			n[i], err = strconv.ParseInt(r[4+i], 10, 64)
			if err != nil {
				return result, err
			}
		}
		for _, m := range []*reportStats{&result.Total, &result.Jobs[job].reportStats, &result.Daily[day].reportStats} {
			m.add(r[2], r[3], n[0], n[1], n[2], n[3])
		}
	}
	if s.Scope == "*" && result.Job == "" {
		names := []string{""}
		if s.Role == "admin" {
			names = append(names, src.store.PrimaryNames()...)
			result.PrimaryForecasts = make(map[string]capacityForecast)
		}
		for _, name := range names {
			id := src.store.Repo
			if name != "" {
				id = src.store.Primaries[name].ID
			}
			samples, e := db.Query("SELECT at,total,free,filesystem FROM primary_volume_history WHERE name=? AND pool=? AND hour>? AND hour<=? AND at<=? ORDER BY hour", name, id, stamp(result.At/3600-historyHours), stamp(result.At/3600), stamp(result.At))
			if e != nil {
				return result, e
			}
			f := poolForecast(samples, result.At)
			if name == "" {
				result.Forecast = &f
			} else {
				result.PrimaryForecasts[name] = f
			}
		}
	}
	return result, nil
}

type capacityForecast struct {
	Samples     int
	First, Last int64
	Total, Free uint64
	DailyGrowth float64
	Days        *int
	Status      string
	ResetReason string `json:",omitempty"`
}

// Fit used bytes against elapsed days for the latest contiguous span on
// a volume of constant size. Never extrapolate through gaps or a resize.
func poolForecast(rows [][]string, now int64) capacityForecast {
	var f capacityForecast
	var sumX, sumY, sumXX, sumXY, baseline float64
	var filesystem string
	for _, r := range rows {
		at, e1 := strconv.ParseInt(r[0], 10, 64)
		total, e2 := strconv.ParseUint(r[1], 10, 64)
		free, e3 := strconv.ParseUint(r[2], 10, 64)
		valid := e1 == nil && e2 == nil && e3 == nil && total > 0 && free <= total
		current := ""
		if len(r) > 3 {
			current = r[3]
		}
		if !valid || at <= 0 || at > now {
			f = capacityForecast{ResetReason: "采样不可用"}
			continue
		}
		reason := ""
		switch {
		case f.Samples == 0:
			reason = f.ResetReason
		case current != filesystem:
			reason = "文件系统已变更"
		case total != f.Total:
			reason = "磁盘容量已变化"
		case at <= f.Last:
			reason = "采样时间异常"
		case at-f.Last > 3*3600:
			reason = "采样中断超过 3 小时"
		}
		if f.Samples == 0 || reason != "" {
			filesystem = current
			f = capacityForecast{First: at, ResetReason: reason}
			sumX, sumY, sumXX, sumXY = 0, 0, 0, 0
		}
		f.Last, f.Total, f.Free = at, total, free
		if f.Samples == 0 {
			baseline = float64(total - free)
		}
		f.Samples++
		x, y := float64(at-f.First)/86400, float64(total-free)-baseline
		sumX += x
		sumY += y
		sumXX += x * x
		sumXY += x * y
	}
	switch {
	case f.Samples == 0 || now-f.Last > 2*3600:
		f.Status = "无近期有效采样"
	case f.Free <= f.Total/20:
		f.Status = "最近采样已达到 95%"
		f.Days = new(int)
	case f.Samples < 20 || f.Last-f.First < 86400:
		f.Status = "连续采样不足"
	default:
		n := float64(f.Samples)
		f.DailyGrowth = math.Round((n*sumXY - sumX*sumY) / (n*sumXX - sumX*sumX))
		if f.DailyGrowth < 1 {
			f.Status = "未观察到持续增长"
			return f
		}
		days := math.Ceil(float64(f.Free-f.Total/20) / f.DailyGrowth)
		if days > 365 {
			f.Status = "预计超过一年"
			return f
		}
		f.Status = "按近期趋势估算"
		value := int(days)
		f.Days = &value
	}
	return f
}
