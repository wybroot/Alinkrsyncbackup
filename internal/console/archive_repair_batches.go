package console

import (
	"alinkbackup/internal/backup"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

type repairCoverage struct {
	Total, Completed, Partial, Active, Pending int
}

type repairBatch struct {
	Filter, Query  string
	Limit, Pending int
}

// Include retries from any pool. The 20 most recent attempts shown in the
// UI are only a view, and never define which paths have been restored.
const repairChain = `WITH RECURSIVE chain(run) AS (
 SELECT run FROM restore_repairs WHERE review=?1
 UNION SELECT t.run FROM replica_restore_retries t JOIN chain ON chain.run=t.parent
) `

// A successful publication takes precedence over later attempts on the same
// path. Partial means the payload was published with metadata warnings.
const repairStatus = repairChain + `, coverage AS (
 SELECT j.value path,MAX(CASE z.state WHEN 'succeeded' THEN 3 WHEN 'partial' THEN 2 ELSE 1 END) result
 FROM chain JOIN replica_restores z ON z.id=chain.run
 JOIN copies c ON c.id=z.copy JOIN replicas r ON r.id=c.replica JOIN plans p ON p.id=r.job
 JOIN replica_restore_details d ON d.run=z.id JOIN json_each(d.scope,'$.Paths') j
 WHERE ` + archiveVisible + `
 AND z.state IN ('succeeded','partial','queued','running')
 GROUP BY j.value
), matched AS (
 SELECT i.seq,i.path,i.kinds,coalesce(v.result,0) result
 FROM restore_review_issues i LEFT JOIN coverage v ON v.path=i.path
 WHERE i.review=?1 AND i.recoverable=1
 AND (?5='' OR instr(','||i.kinds||',',','||?5||',')>0)
 AND (?6='' OR instr(i.path,?6)>0)
) `

func (c *Console) repairCounts(s session, key, kind, query string) (*repairCoverage, error) {
	rows, err := c.db.Query(repairStatus+"SELECT result,count(*) FROM matched GROUP BY result", key, s.Name, s.Scope, c.archiveAccess(s), kind, query)
	if err != nil {
		return nil, err
	}
	var out repairCoverage
	fields := []*int{&out.Pending, &out.Active, &out.Partial, &out.Completed}
	for _, row := range rows {
		i, _ := strconv.Atoi(row[0])
		n, e := strconv.Atoi(row[1])
		if e != nil {
			return nil, e
		}
		*fields[i] = n
		out.Total += n
	}
	return &out, nil
}

func (c *Console) pendingIssues(s session, key, kind, query string, from, limit int) ([]backup.ReviewIssue, error) {
	rows, err := c.db.Query(repairStatus+"SELECT seq,path,kinds FROM matched WHERE result=0 AND seq>=?7 ORDER BY seq LIMIT ?8", key, s.Name, s.Scope, c.archiveAccess(s), kind, query, strconv.Itoa(from), strconv.Itoa(limit))
	if err != nil {
		return nil, err
	}
	items := []backup.ReviewIssue{}
	for _, row := range rows {
		idx, err := strconv.Atoi(row[0])
		if err != nil {
			return nil, err
		}
		items = append(items, backup.ReviewIssue{Index: idx, Path: row[1], Kinds: strings.Split(row[2], ","), Recoverable: true})
	}
	return items, nil
}

func (c *Console) nextRepair(s session, key string, in action) (*repairBatch, []int, error) {
	if in.Issues != nil || in.Limit < 1 || in.Limit > backup.MaxRepairFiles {
		return nil, nil, problem("每批请选择 1 至 1000 个文件")
	}
	kind, query, err := reviewFilter(url.Values{"kind": {in.Filter}, "q": {in.Query}})
	if err != nil {
		return nil, nil, err
	}
	counts, err := c.repairCounts(s, key, kind, query)
	if err != nil {
		return nil, nil, err
	}
	if counts.Pending == 0 {
		return nil, nil, problem("当前筛选范围内没有待恢复文件，请刷新报告")
	}
	items, err := c.pendingIssues(s, key, kind, query, 0, in.Limit)
	if err != nil {
		return nil, nil, err
	}
	ids := make([]int, len(items))
	for i, item := range items {
		ids[i] = item.Index
	}
	return &repairBatch{kind, query, in.Limit, counts.Pending}, ids, nil
}

// Re-evaluate after remote I/O and again in the enqueue transaction.
func (c *Console) validateRepairBatch(s session, p archivePreview) error {
	b := p.Batch
	if b == nil {
		return nil
	}
	items, err := c.pendingIssues(s, p.Review, b.Filter, b.Query, 0, b.Limit)
	if err != nil {
		return err
	}
	paths := make([]string, len(items))
	for i, item := range items {
		paths[i] = item.Path
	}
	if p.Scope == nil || !slices.Equal(paths, p.Scope.Paths) {
		return problem("本批待恢复文件已变化，请刷新报告并重新预览")
	}
	return nil
}
