package console

import (
	"alinkbackup/internal/backup"
	"context"
	"net/http"
	"strings"
	"time"
)

const archivePathLimit = 8

type archivePathRow struct {
	Copy, Origin, Time, Change string
	WarningSince               string `json:",omitempty"`
	backup.ArchivePath
}
type archiveTimeline struct {
	Name, Pool, Path, Next string
	Items                  []archivePathRow
}

// Read one extra point to classify the oldest visible row on this page.
// Use data time rather than insertion order because copies can be backfilled.
func (c *Console) pathPoints(s session, p archivePreview, before string) ([]archivePreview, error) {
	key := dataTimeKey("c.data_time")
	where := ""
	args := []string{s.Scope, p.replica}
	if before != "" {
		prev, e := c.archivePlan(s, before, p.Destination)
		if e != nil || prev.replica != p.replica {
			return nil, problem("路径历史分页已失效")
		}
		at, e := time.Parse(time.RFC3339Nano, prev.Time)
		if e != nil {
			return nil, problem("路径历史数据时间无效")
		}
		where = " AND (" + key + ",c.id)<(?,CAST(? AS INTEGER))"
		args = append(args, at.UTC().Format("2006-01-02T15:04:05.000000000Z"), before)
	}
	rows, err := c.db.Query("SELECT c.id"+archiveEligible+` AND c.replica=? AND julianday(c.data_time) IS NOT NULL`+where+
		" ORDER BY "+key+" DESC,c.id DESC LIMIT "+stamp(archivePathLimit+1), args...)
	if err != nil {
		return nil, err
	}
	points := make([]archivePreview, 0, len(rows))
	for _, row := range rows {
		item, e := c.archivePlan(s, row[0], p.Destination)
		if e != nil {
			return nil, e
		}
		points = append(points, item)
	}
	return points, nil
}

func (c *Console) archivePathRequest(r *http.Request, s session, id string, in action) (any, error) {
	if in.Path == "" || !(backup.Delivery{Path: in.Path}).ValidSelection() {
		return nil, problem("请输入有效相对路径")
	}
	p, err := c.archivePlan(s, id, in.Target)
	if err != nil {
		return nil, err
	}
	verify := strings.HasSuffix(r.Pattern, "/verify-file")
	points := []archivePreview{p}
	if !verify {
		points, err = c.pathPoints(s, p, in.Before)
		if err != nil {
			return nil, err
		}
	}
	target := c.targets[p.Pool]
	ctx, cancel := context.WithTimeout(backup.WithBandwidth(r.Context(), c.settings.Values.CopyKiB), archiveReadTimeout)
	defer cancel()
	v := archiveTimeline{Path: in.Path, Name: p.Name, Pool: p.Pool, Items: []archivePathRow{}}
	fileFailure := false
	c.mu.Unlock()
	for _, point := range points {
		result, e := c.store.InspectReplicaPath(ctx, point.replicaPoint(target), in.Path, verify)
		row := archivePathRow{Copy: point.Copy, Origin: point.Origin, Time: point.Time, ArchivePath: result, Change: "first"}
		if e != nil {
			row.Change = "unavailable"
			fileFailure = verify && e == backup.ErrReplicaFileRead
		}
		v.Items = append(v.Items, row)
		if ctx.Err() != nil {
			break
		}
	}
	c.mu.Lock()
	if ctx.Err() != nil {
		if verify {
			label, outcome := "副本单文件读回超时", "failed"
			if ctx.Err() == context.Canceled {
				label, outcome = "副本单文件读回已取消", "canceled"
			}
			if err := auditResult(c.db, s.Name, label+" · "+p.Pool, p.Origin, outcome); err != nil {
				return nil, err
			}
		}
		return nil, problem("读取超时或已取消，请重试")
	}
	current, ok := c.current(r)
	if !ok || current.CSRF != s.CSRF {
		return nil, problem("会话已变化")
	}
	for i, point := range append(points, p) {
		live, e := c.archivePlan(current, point.Copy, in.Target)
		if e != nil || live.binding != point.binding {
			return nil, problem("副本或授权已变化，请重新查询")
		}
		if i < len(v.Items) {
			v.Items[i].WarningSince = live.WarningSince
		}
	}
	if verify {
		row := v.Items[0]
		label, outcome := "副本单文件读回通过", "succeeded"
		if !row.Verified {
			label, outcome = "副本单文件读回未通过", "failed"
		}
		err = c.db.Transaction(func() error {
			if fileFailure {
				if e := c.raiseFileWarning(p); e != nil {
					return e
				}
				label = "副本单文件数据读回失败，待整版复核"
			}
			return auditResult(c.db, s.Name, label+" · "+p.Pool, p.Origin, outcome)
		})
		if err != nil {
			return nil, err
		}
		if fileFailure {
			return nil, problem("文件数据读回失败，副本 #" + id + " 待整版复核，请联系管理员或备份运维")
		}
		if !row.Verified {
			return nil, problem("文件读回未通过，请核对路径、文件类型、目标可用性和副本完整性")
		}
		return row, nil
	}
	for i := 0; i+1 < len(v.Items); i++ {
		row, older := &v.Items[i], v.Items[i+1]
		if row.Change == "unavailable" {
			continue
		}
		if older.Change == "unavailable" {
			row.Change = "unknown"
			continue
		}
		row.Change = row.ChangeFrom(older.ArchivePath)
	}
	if len(v.Items) > archivePathLimit {
		v.Items = v.Items[:archivePathLimit]
		v.Next = v.Items[archivePathLimit-1].Copy
	}
	return v, nil
}
