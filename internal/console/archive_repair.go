package console

import (
	"alinkbackup/internal/backup"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

type repairFile struct {
	Index int
	Path  string
}

func (c *Console) selectReviewFiles(s session, key string, q url.Values) ([]repairFile, error) {
	report, err := c.reviewReport(s, key)
	if err != nil {
		return nil, err
	}
	if report.Result == nil || report.Run["state"] != "partial" {
		return nil, problem("请选择有差异的复查报告")
	}
	if report.Truncated {
		return nil, problem("旧报告明细不完整，请重新复查或逐项选择")
	}
	kind, query, err := reviewFilter(q)
	if err != nil {
		return nil, err
	}
	files := []repairFile{}
	if report.Result.Indexed {
		rows, e := c.db.Query(`SELECT seq,path FROM restore_review_issues WHERE review=? AND recoverable=1
 AND (?='' OR instr(','||kinds||',',','||?||',')>0) AND (?='' OR instr(path,?)>0) ORDER BY seq LIMIT ?`,
			key, kind, kind, query, query, strconv.Itoa(backup.MaxRepairFiles+1))
		if e != nil {
			return nil, e
		}
		for _, row := range rows {
			i, e := strconv.Atoi(row[0])
			if e != nil || i < 0 || i >= report.Stored {
				return nil, problem("复查明细异常")
			}
			files = append(files, repairFile{i, row[1]})
		}
	} else {
		for _, item := range report.Result.Issues {
			if item.Recoverable && (kind == "" || slices.Contains(item.Kinds, kind)) && strings.Contains(item.Path, query) {
				files = append(files, repairFile{item.Index, item.Path})
			}
		}
	}
	if len(files) > backup.MaxRepairFiles {
		return nil, problem("匹配超过 1000 个普通文件，请缩小筛选范围")
	}
	return files, nil
}

// Resolve only the IDs recorded in the actor's immutable report. Split
// lookups to stay below SQLite parameter limits and retain selection order.
func (c *Console) repairPaths(report reviewReport, ids []int) ([]string, error) {
	const invalid = problem("差异条目不可恢复")
	if len(ids) == 0 || len(ids) > backup.MaxRepairFiles || report.Result == nil {
		return nil, invalid
	}
	pos := make(map[int]int, len(ids))
	paths := make([]string, len(ids))
	for i, id := range ids {
		if _, ok := pos[id]; ok || id < 0 || id >= report.Stored {
			return nil, invalid
		}
		pos[id] = i
		if !report.Result.Indexed {
			item := report.Result.Issues[id]
			if !item.Recoverable {
				return nil, invalid
			}
			paths[i] = item.Path
		}
	}
	if report.Result.Indexed {
		for batch := range slices.Chunk(ids, 200) {
			args := []string{report.Run["id"]}
			for _, id := range batch {
				args = append(args, strconv.Itoa(id))
			}
			marks := strings.Repeat("?,", len(batch)-1) + "?"
			rows, err := c.db.Query("SELECT seq,path FROM restore_review_issues WHERE review=? AND recoverable=1 AND seq IN ("+marks+")", args...)
			if err != nil {
				return nil, err
			}
			if len(rows) != len(batch) {
				return nil, invalid
			}
			for _, row := range rows {
				id, err := strconv.Atoi(row[0])
				idx, ok := pos[id]
				if err != nil || !ok {
					return nil, invalid
				}
				paths[idx] = row[1]
			}
		}
	}
	return paths, nil
}
