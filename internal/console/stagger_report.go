package console

import "strconv"

type staggerStats struct {
	Created, Samples, MeanSeconds int64
}

type staggerOutcome struct {
	Job, Task, Target, Metric string
	Before, After             staggerStats
}

type staggerReport struct {
	batchEntry
	Generated, From, Until int64
	Outcomes               []staggerOutcome
}

// Keep creation and the measured milestone inside the same half-open
// interval. Do not assign zero wait to runs that have not started.
func (c *Console) staggerStats(job, replica string, from, until int64) (staggerStats, error) {
	var stats staggerStats
	source := `SELECT created,started AS milestone FROM queue WHERE job=? AND actor='@timer'`
	key := job
	if replica != "" {
		source = `SELECT c.created,f.published AS milestone FROM copies c LEFT JOIN replica_copy_facts f ON f.copy=c.id WHERE c.replica=?`
		key = replica
	}
	rows, err := c.db.Query(`WITH events AS (`+source+`), timed AS (
 SELECT CASE WHEN milestone>=created AND milestone<? THEN milestone-created END AS seconds
 FROM events WHERE created>=? AND created<?)
 SELECT count(*),count(seconds),coalesce(cast(round(avg(seconds)) AS INTEGER),0) FROM timed`, key, stamp(until), stamp(from), stamp(until))
	if err != nil {
		return stats, err
	}
	stats.Created, _ = strconv.ParseInt(rows[0][0], 10, 64)
	stats.Samples, _ = strconv.ParseInt(rows[0][1], 10, 64)
	stats.MeanSeconds, _ = strconv.ParseInt(rows[0][2], 10, 64)
	return stats, nil
}

func (c *Console) batchReport(s session, id string, at int64) (staggerReport, error) {
	var v staggerReport
	entry, err := c.readBatch(s, id)
	if err != nil {
		return v, err
	}
	v.batchEntry = entry
	v.Generated = at
	end := at
	if entry.Restored != 0 {
		end = min(end, entry.Restored)
	}
	span := max(int64(0), min(7*86400, end-entry.Applied))
	v.From, v.Until = entry.Applied-span, entry.Applied+span
	for i, p := range entry.Batch.Items {
		if p.Shift == 0 {
			continue
		}
		replica := entry.guards[i].Replica
		item := staggerOutcome{Job: p.Job, Task: p.Task, Target: p.Target, Metric: "定时备份入队至启动"}
		if replica != "" {
			item.Metric = "副本创建至首次发布"
		}
		item.Before, err = c.staggerStats(p.Job, replica, v.From, entry.Applied)
		if err != nil {
			return v, err
		}
		item.After, err = c.staggerStats(p.Job, replica, entry.Applied, v.Until)
		if err != nil {
			return v, err
		}
		v.Outcomes = append(v.Outcomes, item)
	}
	return v, nil
}
