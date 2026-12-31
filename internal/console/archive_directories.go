package console

import (
	"maps"
	"math"
	"net/url"
	"strconv"
	"strings"
)

const directoryLimit = 20

// Count each published location once, even when two runs selected the same
// files. The latest submission supersedes all older results for that location.
const directoryQuery = repairChain + `, locations AS (
 SELECT z.rowid seq,z.id,z.copy,z.state published,r.target pool,z.destination,z.ended,
 json_extract(d.scope,'$.Files') files,json_extract(d.scope,'$.Bytes') bytes,
 v.id review,v.state state,v.phase phase,v.ended reviewed,
 CASE WHEN v.id IS NULL THEN 'unchecked'
 WHEN v.state IN ('queued','running','canceling') THEN 'active'
 WHEN v.state='succeeded' THEN 'passed'
 WHEN v.state='partial' THEN 'different'
 ELSE 'incomplete' END status
 FROM chain a JOIN replica_restores z ON z.id=a.run
 JOIN copies c ON c.id=z.copy JOIN replicas r ON r.id=c.replica JOIN plans p ON p.id=r.job
 JOIN replica_restore_details d ON d.run=z.id
 LEFT JOIN restore_reviews v ON v.rowid=(SELECT rowid FROM restore_reviews WHERE run=z.id ORDER BY rowid DESC LIMIT 1)
 WHERE ` + archiveVisible + ` AND z.state IN ('succeeded','partial')
) `

const directoryFields = "seq id copy published pool destination ended files bytes review state phase reviewed status"

type directoryPage struct {
	Review, Filter string
	Counts         map[string]int
	Items          []record
	Next           string `json:",omitempty"`
}

func (c *Console) repairDirectories(s session, key string, q url.Values) (directoryPage, error) {
	var out directoryPage
	if _, err := c.reviewReport(s, key); err != nil {
		return out, err
	}
	before, err := backfillCursor(q.Get("before"))
	if err != nil {
		return out, err
	}
	out.Review, out.Filter = key, q.Get("filter")
	switch out.Filter {
	case "":
		out.Filter = "pending"
	case "all", "pending", "active", "passed", "different", "unchecked", "incomplete":
	default:
		return out, problem("请选择有效的目录复查状态")
	}
	rows, err := c.db.Query(directoryQuery+"SELECT status,count(*) FROM locations GROUP BY status", key, s.Name, s.Scope, c.archiveAccess(s))
	if err != nil {
		return out, err
	}
	out.Counts = map[string]int{}
	for _, row := range rows {
		n, err := strconv.Atoi(row[1])
		if err != nil {
			return out, err
		}
		out.Counts[row[0]] = n
		out.Counts["all"] += n
	}
	out.Counts["pending"] = out.Counts["unchecked"] + out.Counts["incomplete"]
	out.Items, err = c.records(directoryFields, directoryQuery+`SELECT * FROM locations WHERE seq<?5
 AND (?6='all' OR status=?6 OR (?6='pending' AND status IN ('unchecked','incomplete')))
 ORDER BY seq DESC LIMIT ?7`, key, s.Name, s.Scope, c.archiveAccess(s), before, out.Filter, strconv.Itoa(directoryLimit+1))
	if err != nil {
		return out, err
	}
	if len(out.Items) > directoryLimit {
		out.Items = out.Items[:directoryLimit]
		out.Next = out.Items[directoryLimit-1]["seq"]
	}
	for _, row := range out.Items {
		delete(row, "seq")
		if row["status"] != "active" {
			if _, err := c.reviewSource(s, row["id"]); err != nil {
				if reason, ok := err.(problem); ok {
					row["blocked"] = reason.Error()
				} else {
					return out, err
				}
			}
		}
	}
	return out, nil
}

type directoryPreview struct {
	Review, Token  string
	Expires, Bytes int64
	Files          int
	Items          []record
}

func (c *Console) directorySelection(s session, key string, ids []string) ([]record, error) {
	args := append([]string{key, s.Name, s.Scope, c.archiveAccess(s)}, ids...)
	query := "SELECT * FROM locations WHERE id IN (?" + strings.Repeat(",?", len(ids)-1) + ") ORDER BY seq DESC"
	rows, err := c.records(directoryFields, directoryQuery+query, args...)
	if err != nil {
		return nil, err
	}
	if len(rows) != len(ids) {
		return nil, problem("目录不属于当前报告或无权复查")
	}
	for _, row := range rows {
		delete(row, "seq")
	}
	return rows, nil
}

func (c *Console) previewDirectoryReviews(s session, key string, ids []string) (directoryPreview, error) {
	var out directoryPreview
	if _, err := c.reviewReport(s, key); err != nil {
		return out, err
	}
	if len(ids) == 0 || len(ids) > directoryLimit {
		return out, problem("每次请选择 1 至 20 个已发布目录")
	}
	out.Review = key
	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" || seen[id] {
			return out, problem("目录编号为空或重复")
		}
		seen[id] = true
	}
	// Resolve membership server-side, including retries from other pools.
	rows, err := c.directorySelection(s, key, ids)
	if err != nil {
		return out, err
	}
	for _, row := range rows {
		if row["status"] == "active" {
			return out, problem("目录已有复查任务，请刷新列表")
		}
		p, err := c.reviewSource(s, row["id"])
		if err != nil {
			return out, err
		}
		if p.Scope == nil || p.Scope.Files <= 0 || p.Scope.Files != len(p.Scope.Paths) || p.Scope.Bytes < 0 || p.Scope.Bytes > math.MaxInt64-out.Bytes {
			return out, problem("无法核对目录范围或大小")
		}
		out.Files += p.Scope.Files
		out.Bytes += p.Scope.Bytes
	}
	out.Items = rows
	out.Token, out.Expires = token(), now()+300
	if c.dirPreviews == nil {
		c.dirPreviews = map[string]directoryPreview{}
	}
	for k, p := range c.dirPreviews {
		if now() >= p.Expires {
			delete(c.dirPreviews, k)
		}
	}
	c.dirPreviews[s.CSRF] = out
	return out, nil
}

// Caller holds the API transaction. Reject the whole batch if any observation
// changed during confirmation, including a new review that already finished.
func (c *Console) applyDirectoryReviews(s session, key, secret string) ([]record, error) {
	plan, ok := c.dirPreviews[s.CSRF]
	if !ok || key != plan.Review || secret == "" || secret != plan.Token || now() >= plan.Expires {
		return nil, problem("批量复查预览已失效，请重新预览")
	}
	if _, err := c.reviewReport(s, key); err != nil {
		return nil, err
	}
	ids := make([]string, len(plan.Items))
	for i, row := range plan.Items {
		ids[i] = row["id"]
	}
	latest, err := c.directorySelection(s, key, ids)
	if err != nil {
		return nil, err
	}
	var created []record
	for i, row := range plan.Items {
		if !maps.Equal(row, latest[i]) {
			return nil, problem("目录复查记录已变化，请刷新并重新预览")
		}
		item, err := c.startReview(s, row["id"], nil)
		if err != nil {
			return nil, err
		}
		item["run"] = row["id"]
		created = append(created, item)
	}
	return created, nil
}
