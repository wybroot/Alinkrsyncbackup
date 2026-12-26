package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
)

// Only fetch non-pending states for the visible range of a filtered issue page.
func (c *Console) repairFileStates(s session, key, kind, query string, first, last int) (map[int]string, error) {
	rows, err := c.db.Query(repairStatus+"SELECT seq,result FROM matched WHERE result>0 AND seq BETWEEN ?7 AND ?8", key, s.Name, s.Scope, c.archiveAccess(s), kind, query, strconv.Itoa(first), strconv.Itoa(last))
	if err != nil {
		return nil, err
	}
	states := map[int]string{}
	names := map[string]string{"1": "active", "2": "partial", "3": "succeeded"}
	for _, row := range rows {
		idx, err := strconv.Atoi(row[0])
		if err != nil {
			return nil, err
		}
		states[idx] = names[row[1]]
	}
	return states, nil
}

type repairHistory struct {
	Review, Path string
	Index        int
	Published    bool
	Items        []record
	Next         string `json:",omitempty"`
}

const repairHistorySize = 20

func (c *Console) repairFileHistory(s session, key, raw string, q url.Values) (repairHistory, error) {
	var out repairHistory
	report, err := c.reviewReport(s, key)
	if err != nil {
		return out, err
	}
	idx, err := strconv.Atoi(raw)
	if err != nil || idx < 0 || strconv.Itoa(idx) != raw || report.Run["state"] != "partial" || idx >= report.Stored {
		return out, problem("无效的复查条目")
	}
	items, err := c.reviewIssues(report, idx, 1, "", "")
	if err != nil {
		return out, err
	}
	if len(items) != 1 || items[0].Index != idx || !items[0].Recoverable {
		return out, problem("仅支持可恢复的普通文件")
	}
	before, err := backfillCursor(q.Get("before"))
	if err != nil {
		return out, err
	}
	switch q.Get("published") {
	case "", "0":
	case "1":
		out.Published = true
	default:
		return out, problem("无效的发布状态筛选")
	}
	out.Review, out.Path, out.Index = key, items[0].Path, idx
	// Resolve the path from the authorized issue. Match the exact selection of
	// each attempt, including retries that changed pool or destination.
	rows, err := c.records("seq id copy pool destination created ended state phase retryOf review reviewState reviewed body kinds", repairChain+`
 SELECT z.rowid,z.id,z.copy,r.target,z.destination,z.created,z.ended,z.state,z.phase,`+archiveParent+`,
 v.id,v.state,v.ended,v.body,i.kinds
 FROM chain a JOIN replica_restores z ON z.id=a.run
 JOIN copies c ON c.id=z.copy JOIN replicas r ON r.id=c.replica JOIN plans p ON p.id=r.job
 JOIN replica_restore_details d ON d.run=z.id
 LEFT JOIN replica_restore_retries t ON t.run=z.id
 LEFT JOIN restore_reviews v ON v.rowid=(SELECT rowid FROM restore_reviews WHERE run=z.id ORDER BY rowid DESC LIMIT 1)
 LEFT JOIN restore_review_issues i ON i.review=v.id AND i.path=?5 AND i.recoverable=1
 WHERE `+archiveVisible+` AND z.rowid<?6
 AND (?7='false' OR z.state IN ('succeeded','partial'))
 AND EXISTS (SELECT 1 FROM json_each(d.scope,'$.Paths') j WHERE j.value=?5)
 ORDER BY z.rowid DESC LIMIT ?8`, key, s.Name, s.Scope, c.archiveAccess(s), out.Path, before, strconv.FormatBool(out.Published), strconv.Itoa(repairHistorySize+1))
	if err != nil {
		return out, err
	}
	if len(rows) > repairHistorySize {
		rows = rows[:repairHistorySize]
		out.Next = rows[len(rows)-1]["seq"]
	}
	for _, row := range rows {
		delete(row, "seq")
		if run := c.archiveRuns[row["id"]]; run != nil {
			run.describe(row)
		}
		if row["state"] == "succeeded" || row["state"] == "partial" {
			row["relative"] = "archive-" + row["id"] + "/" + out.Path
		}
		describeFileCheck(row, out.Path)
	}
	out.Items = rows
	return out, nil
}

// The newest review supersedes previous observations, even if canceled.
// A truncated legacy report can confirm a listed difference only.
func describeFileCheck(row record, path string) {
	raw, kinds := row["body"], row["kinds"]
	delete(row, "body")
	delete(row, "kinds")
	row["check"] = "unknown"
	switch row["reviewState"] {
	case "":
		row["check"] = "unchecked"
	case "succeeded":
		row["check"] = "matched"
	case "partial":
		var x backup.RestoreReview
		if json.Unmarshal([]byte(raw), &x) != nil || x.Differences <= 0 {
			return
		}
		if !x.Indexed {
			kinds = ""
			for _, item := range x.Issues {
				if item.Path == path && item.Recoverable {
					kinds = strings.Join(item.Kinds, ",")
					break
				}
			}
			if kinds == "" && len(x.Issues) < x.Differences {
				return
			}
		}
		if kinds != "" {
			row["check"], row["kinds"] = "different", kinds
		} else {
			row["check"] = "matched"
		}
	}
}
