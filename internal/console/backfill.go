package console

import (
	"fmt"
	"math"
	"slices"
	"strconv"
)

type backfillPoint struct {
	Origin, Time string
	Bytes        int64
	digest       string
}

type backfillPreview struct {
	Replica, Name, Target, Token, Mode, Cron, Zone, Due string
	Expires, Bytes                                      int64
	Items                                               []backfillPoint
	binding                                             backfillTarget
}

// Resolve every requested identity from the retained catalog. Never accept
// file paths, manifest facts or target configuration supplied by a client.
func (c *Console) backfillPlan(s session, id string, origins []string, immediate bool) (backfillPreview, error) {
	var p backfillPreview
	t, err := c.backfillTarget(s, id)
	if err != nil {
		return p, err
	}
	if t.Blocked != "" {
		return p, problem(t.Blocked)
	}
	if len(origins) < 1 || len(origins) > 50 {
		return p, problem("请选择 1 至 50 个缺失版本")
	}
	p = backfillPreview{Replica: id, Name: t.Name, Target: t.Target, binding: t, Mode: "queued", Cron: t.Cron, Zone: t.Zone, Due: t.Due}
	if t.Cron != "" && !immediate {
		p.Mode = "waiting"
	}
	seen := map[string]bool{}
	for _, origin := range origins {
		if origin == "" || seen[origin] {
			return p, problem("版本为空或重复")
		}
		seen[origin] = true
		rows, e := c.db.Query(coverageSQL+"SELECT data_time,bytes,digest FROM points WHERE origin=? AND status='missing'", id, t.Job, origin)
		if e != nil {
			return p, e
		}
		if len(rows) != 1 {
			return p, problem("源版本已变化、已有记录或不可用，请刷新覆盖清单")
		}
		r := rows[0]
		n, e := strconv.ParseInt(r[1], 10, 64)
		if e != nil || n < 0 || n > math.MaxInt64-p.Bytes || r[2] == "" {
			return p, problem("版本大小或摘要异常")
		}
		p.Items = append(p.Items, backfillPoint{origin, r[0], n, r[2]})
		p.Bytes += n
	}
	return p, nil
}

func (c *Console) previewBackfill(s session, id string, in action) (backfillPreview, error) {
	p, err := c.backfillPlan(s, id, in.Origins, in.Immediate)
	if err != nil {
		return backfillPreview{}, err
	}
	if c.backfills == nil {
		c.backfills = map[string]backfillPreview{}
	}
	at := now()
	for k, v := range c.backfills {
		if v.Expires <= at {
			delete(c.backfills, k)
		}
	}
	p.Token, p.Expires = token(), at+300
	c.backfills[s.CSRF] = p
	return p, nil
}

// The API holds a writer transaction until all queue rows, references and
// audit records have committed. The ordinary copy worker handles verification.
func (c *Console) applyBackfill(s session, id, key string) (record, error) {
	p, ok := c.backfills[s.CSRF]
	if s.Role != "admin" || !ok || p.Replica != id || key == "" || p.Token != key || p.Expires <= now() {
		return nil, problem("补复制预览已失效，请重新核对")
	}
	origins := make([]string, len(p.Items))
	for i, v := range p.Items {
		origins[i] = v.Origin
	}
	current, err := c.backfillPlan(s, id, origins, p.Mode == "queued")
	if err != nil {
		return nil, err
	}
	if current.binding != p.binding || current.Mode != p.Mode || !slices.Equal(current.Items, p.Items) || now() >= p.Expires {
		return nil, problem("任务或版本已变化，请重新预览")
	}
	if err = c.db.Exec("INSERT INTO backfills(replica,actor,created,mode) VALUES(?,?,unixepoch(),?)", id, s.Name, p.Mode); err != nil {
		return nil, err
	}
	rows, err := c.db.Query("SELECT last_insert_rowid()")
	if err != nil {
		return nil, err
	}
	batch := rows[0][0]
	for _, v := range p.Items {
		if err = c.db.Exec("INSERT INTO copies(replica,origin,data_time,digest,bytes,state) VALUES(?,?,?,?,?,?)", id, v.Origin, v.Time, v.digest, stamp(v.Bytes), p.Mode); err != nil {
			return nil, err
		}
		if err = c.db.Exec("INSERT INTO backfill_items(batch,copy) VALUES(?,last_insert_rowid())", batch); err != nil {
			return nil, err
		}
	}
	if err = c.monitorReplicas(now(), id); err != nil {
		return nil, err
	}
	label := fmt.Sprintf("历史补复制 #%s · %d 份 · %s", batch, len(p.Items), p.Mode)
	return record{"id": batch}, audit(c.db, s.Name, label, id)
}
