package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const reviewPageSize = 100

// Rows are staged until the worker publishes the summary. A canceled,
// interrupted or failed review never exposes its unfinished batches.
func (c *Console) saveIssues(key string, batch []backup.ReviewIssue) error {
	return c.db.Transaction(func() error {
		for _, item := range batch {
			recoverable := "0"
			if item.Recoverable {
				recoverable = "1"
			}
			if err := c.db.Exec("INSERT INTO restore_review_issues(review,seq,path,kinds,recoverable) VALUES(?,?,?,?,?)",
				key, strconv.Itoa(item.Index), item.Path, strings.Join(item.Kinds, ","), recoverable); err != nil {
				return err
			}
		}
		return nil
	})
}

// The caller has already scoped the report to the current actor and host.
func (c *Console) reviewIssues(report reviewReport, from, limit int, kind, query string) ([]backup.ReviewIssue, error) {
	items := []backup.ReviewIssue{}
	if report.Result == nil || from >= report.Stored {
		return items, nil
	}
	if !report.Result.Indexed {
		for _, item := range report.Result.Issues[from:] {
			if (kind == "" || slices.Contains(item.Kinds, kind)) && strings.Contains(item.Path, query) {
				items = append(items, item)
				if len(items) == limit {
					break
				}
			}
		}
		return items, nil
	}
	rows, err := c.db.Query(`SELECT seq,path,kinds,recoverable FROM restore_review_issues WHERE review=? AND seq>=?
 AND (?='' OR instr(','||kinds||',',','||?||',')>0) AND (?='' OR instr(path,?)>0) ORDER BY seq LIMIT ?`,
		report.Run["id"], strconv.Itoa(from), kind, kind, query, query, strconv.Itoa(limit))
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		idx, e := strconv.Atoi(row[0])
		if e != nil || idx >= report.Stored {
			return nil, problem("复查明细编号异常")
		}
		items = append(items, backup.ReviewIssue{Index: idx, Path: row[1], Kinds: strings.Split(row[2], ","), Recoverable: row[3] == "1"})
	}
	return items, nil
}

func reviewFilter(q url.Values) (string, string, error) {
	kind, query := q.Get("kind"), q.Get("q")
	switch kind {
	case "all":
		kind = ""
	case "", "missing", "extra", "size", "content", "type", "link", "mode", "owner", "mtime":
	default:
		return "", "", problem("请选择有效差异分类")
	}
	if len(query) > 4096 || strings.ContainsRune(query, 0) {
		return "", "", problem("复查查询范围无效")
	}
	return kind, query, nil
}

func (c *Console) reviewPage(s session, key string, q url.Values) (reviewReport, error) {
	out, err := c.reviewReport(s, key)
	if err != nil {
		return out, err
	}
	kind, query, err := reviewFilter(q)
	if err != nil {
		return out, err
	}
	from := 0
	if q.Get("from") != "" {
		from, err = strconv.Atoi(q.Get("from"))
	}
	if err != nil || from < 0 || from > out.Stored {
		return out, problem("复查查询范围无效")
	}
	if out.Result == nil {
		return out, nil
	}
	if out.Result.Indexed && out.Run["state"] == "partial" {
		out.Coverage, err = c.repairCounts(s, key, kind, query)
		if err != nil {
			return out, err
		}
	}
	var items []backup.ReviewIssue
	switch q.Get("pending") {
	case "1":
		if out.Coverage == nil {
			return out, problem("当前报告无法检查待恢复文件")
		}
		items, err = c.pendingIssues(s, key, kind, query, from, reviewPageSize+1)
	case "", "0":
		items, err = c.reviewIssues(out, from, reviewPageSize+1, kind, query)
	default:
		return out, problem("请选择有效的恢复进度筛选")
	}
	if err != nil {
		return out, err
	}
	if len(items) > reviewPageSize {
		out.Next = strconv.Itoa(items[reviewPageSize].Index)
		items = items[:reviewPageSize]
	}
	if out.Coverage != nil && len(items) > 0 && q.Get("pending") != "1" && out.Coverage.Total > out.Coverage.Pending {
		out.FileStates, err = c.repairFileStates(s, key, kind, query, items[0].Index, items[len(items)-1].Index)
		if err != nil {
			return out, err
		}
	}
	out.Repairs, err = c.records("id created ended state phase restored destination pool", repairChain+`SELECT z.id,z.created,z.ended,z.state,z.phase,z.restored,z.destination,r.target
 FROM chain a JOIN replica_restores z ON z.id=a.run JOIN copies c ON c.id=z.copy
 JOIN replicas r ON r.id=c.replica JOIN plans p ON p.id=r.job
 WHERE `+archiveVisible+` ORDER BY z.rowid DESC LIMIT 20`, key, s.Name, s.Scope, c.archiveAccess(s))
	if err != nil {
		return out, err
	}
	for _, row := range out.Repairs {
		if run := c.archiveRuns[row["id"]]; run != nil {
			run.describe(row)
		}
	}
	out.Result.Issues = items
	return out, nil
}

// Stream one immutable report. Do not hold the console lock across writes.
// On revocation or an incomplete batch abort the transfer instead of returning
// a valid-looking partial JSON document.
func (c *Console) exportReview(w http.ResponseWriter, r *http.Request, s session, key string) {
	c.mu.Lock()
	report, err := c.reviewReport(s, key)
	c.mu.Unlock()
	if err != nil {
		fail(w, 403, "复查记录不存在或无权查看")
		return
	}
	switch report.Run["state"] {
	case "queued", "running", "canceling":
		fail(w, 409, "请等待复查结束")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Disposition", `attachment; filename="restore-review-`+key+`.json"`)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if report.Result == nil || !report.Result.Indexed {
		send(w, report)
		return
	}
	// Build the fixed header separately so only one page is in memory.
	raw, _ := json.Marshal(report.Result)
	var summary map[string]json.RawMessage
	if json.Unmarshal(raw, &summary) != nil {
		fail(w, 500, "复查统计异常")
		return
	}
	delete(summary, "Issues")
	raw, _ = json.Marshal(summary)
	run, _ := json.Marshal(report.Run)
	if _, err = fmt.Fprintf(w, `{"Run":%s,"Stored":%d,"Result":%s,"Issues":[`, run, report.Stored, raw[:len(raw)-1]); err != nil {
		return
	}
	controller := http.NewResponseController(w)
	for from := 0; from < report.Stored; {
		if r.Context().Err() != nil {
			return
		}
		c.mu.Lock()
		current, ok := c.current(r)
		if !ok || current != s {
			c.mu.Unlock()
			panic(http.ErrAbortHandler)
		}
		items, e := c.reviewIssues(report, from, reviewPageSize, "", "")
		c.mu.Unlock()
		if e != nil || len(items) == 0 {
			panic(http.ErrAbortHandler)
		}
		for i, item := range items {
			if item.Index != from+i {
				panic(http.ErrAbortHandler)
			}
		}
		data, _ := json.Marshal(items)
		_ = controller.SetWriteDeadline(time.Now().Add(35 * time.Second))
		if from > 0 {
			if _, err = w.Write([]byte(",")); err != nil {
				return
			}
		}
		if _, err = w.Write(data[1 : len(data)-1]); err != nil {
			return
		}
		from += len(items)
	}
	_, _ = w.Write([]byte("]}}"))
}
