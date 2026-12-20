package console

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
)

type backfillStatus struct {
	ID, Replica, Name, Target, Actor, Created, Mode, Blocked, Token string
	Items                                                           []record
	Passed, Published, Pending, Failed, Retryable                   int
}

func (c *Console) backfillHistory(s session, id, before string) ([]record, error) {
	if _, err := c.backfillTarget(s, id); err != nil {
		return nil, err
	}
	cursor, err := backfillCursor(before)
	if err != nil {
		return nil, err
	}
	return c.records("id actor created mode total published failed", `SELECT b.id,b.actor,b.created,b.mode,count(*),
 sum(coalesce(f.published,0)>0),sum(c.state='failed')
 FROM backfills b JOIN backfill_items i ON i.batch=b.id JOIN copies c ON c.id=i.copy
 LEFT JOIN replica_copy_facts f ON f.copy=c.id
 WHERE b.replica=? AND b.id<? GROUP BY b.id ORDER BY b.id DESC LIMIT 30`, id, cursor)
}

func (c *Console) backfillDetail(s session, id string) (backfillStatus, error) {
	var v backfillStatus
	if s.Role != "admin" {
		return v, problem("仅管理员可管理补复制批次")
	}
	rows, err := c.db.Query("SELECT id,replica,actor,created,mode FROM backfills WHERE id=?", id)
	if err != nil {
		return v, err
	}
	if len(rows) != 1 || rows[0][0] != id {
		return v, problem("补复制批次不存在")
	}
	r := rows[0]
	t, err := c.backfillTarget(s, r[1])
	if err != nil {
		return v, err
	}
	v = backfillStatus{ID: id, Replica: r[1], Name: t.Name, Target: t.Target, Actor: r[2], Created: r[3], Mode: r[4], Blocked: t.Blocked}
	v.Items, err = c.records("id origin time bytes state phase attempts checked published retry", `SELECT c.id,c.origin,c.data_time,c.bytes,
 CASE WHEN EXISTS(SELECT 1 FROM replica_differences d WHERE d.id=c.id) THEN 'mismatch' ELSE c.state END,
 c.phase,c.attempts,c.checked,f.published,
 c.state='failed' AND c.checked=0 AND f.copy IS NULL AND EXISTS(
 SELECT 1 FROM snapshots b JOIN protection k USING(id) JOIN runs a USING(id)
 WHERE b.id=c.origin AND a.job=? AND a.state='succeeded' AND b.status='ready'
 AND c.digest=b.digest AND c.bytes=b.bytes AND k.data_time=c.data_time
 AND NOT EXISTS(SELECT 1 FROM removals m WHERE m.id=b.id))
 FROM backfill_items i JOIN copies c ON i.copy=c.id
 LEFT JOIN replica_copy_facts f ON f.copy=c.id WHERE i.batch=? AND c.replica=? ORDER BY c.id`, t.Job, id, t.Replica)
	if err != nil {
		return v, err
	}
	var retry []record
	for _, item := range v.Items {
		if item["published"] != "" && item["published"] != "0" {
			v.Published++
		}
		switch item["state"] {
		case "waiting", "queued", "running":
			v.Pending++
		case "succeeded":
			if item["checked"] != "0" {
				v.Passed++
			}
		case "failed":
			v.Failed++
		}
		if t.Blocked != "" {
			item["retry"] = "0"
		}
		if item["retry"] == "1" {
			retry = append(retry, item)
		}
	}
	v.Retryable = len(retry)
	if len(retry) > 0 {
		data, e := json.Marshal([]any{s.CSRF, id, t, retry})
		if e != nil {
			return v, e
		}
		v.Token = fmt.Sprintf("%x", sha256.Sum256(data))
	}
	return v, nil
}

// Only retry failed initial transfers in the reviewed set. A later integrity
// check failure on an already published copy needs an explicit recheck.
func (c *Console) retryBackfill(s session, id, key string) error {
	v, err := c.backfillDetail(s, id)
	if err != nil {
		return err
	}
	if key == "" || v.Token != key {
		return problem("失败清单已变化或无法重试，请刷新批次")
	}
	for _, item := range v.Items {
		if item["retry"] != "1" {
			continue
		}
		if err = c.db.Exec("UPDATE copies SET state='queued',phase='补复制重试' WHERE id=? AND state='failed' AND checked=0", item["id"]); err != nil {
			return err
		}
	}
	if err = c.monitorReplicas(now(), v.Replica); err != nil {
		return err
	}
	return audit(c.db, s.Name, fmt.Sprintf("重试补复制 #%s · %d 份", id, v.Retryable), v.Replica)
}
