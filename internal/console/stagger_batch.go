package console

import (
	"encoding/json"
	"maps"
	"strconv"
	"time"
)

type scheduleRef struct{ Job, Target string }

// Exclude due and runtime statistics so ordinary successful runs do not
// invalidate rollback. Include the revision even for edits later undone.
type scheduleGuard struct {
	Plan, Replica string
	Binding       [32]byte
}

type staggerBatch struct {
	Token, Reason      string
	At, Until, Expires int64
	Changed            int
	Items              []staggerPreview
}

func (c *Console) batchInputs(s session, refs []scheduleRef, at int64) ([]staggerInput, error) {
	if s.Role != "admin" {
		return nil, problem("仅管理员可批量错峰")
	}
	if len(refs) < 2 || len(refs) > 10 {
		return nil, problem("请选择 2 至 10 个定时计划")
	}
	seen := map[scheduleRef]bool{}
	for _, r := range refs {
		if r.Job == "" || seen[r] {
			return nil, problem("请选择不同的定时计划")
		}
		seen[r] = true
	}
	calendar, err := c.staggerCalendar(at)
	if err != nil {
		return nil, err
	}
	inputs := make([]staggerInput, len(refs))
	for i, r := range refs {
		inputs[i], err = c.staggerFrom(s, r.Job, r.Target, at, &calendar)
		if err != nil {
			return nil, err
		}
	}
	return inputs, nil
}

// Each search sees previous choices in the same private calendar. Rescore
// against both complete calendars, never present intermediate scores.
func recommendBatch(inputs []staggerInput) staggerBatch {
	tasks := inputs[0].tasks
	base := tasks.project()
	b := staggerBatch{At: base.At, Until: base.Until, Expires: base.At + 300}
	if base.Truncated {
		b.Reason = "未来 7 天超过 5000 次触发，无法完整比较"
		return b
	}
	for _, in := range inputs {
		p := in.recommend()
		p.Token = ""
		p.Expires = 0
		if p.Shift != 0 {
			r := maps.Clone(tasks.plans[in.index])
			r["cron"], r["due"] = p.After.Cron, stamp(p.After.Next)
			tasks.plans[in.index] = r
			b.Changed++
		} else {
			p.After = p.Before
		}
		b.Expires = min(b.Expires, p.Before.Next, p.After.Next)
		b.Items = append(b.Items, p)
	}
	final := tasks.project()
	for i := range b.Items {
		p := &b.Items[i]
		before, _ := scoreStagger(base, p.Job, p.Target)
		after, _ := scoreStagger(final, p.Job, p.Target)
		before.Cron, before.Next = p.Before.Cron, p.Before.Next
		after.Cron, after.Next = p.After.Cron, p.After.Next
		p.Before, p.After = before, after
		if before.Runs != after.Runs || after.Conflicts > before.Conflicts || after.Maintenance > before.Maintenance || after.TotalConflicts > before.TotalConflicts {
			b.Reason = "联合调整可能增加风险，建议缩小选择范围"
		}
	}
	if len(b.Items) > 0 && b.Items[0].After.TotalConflicts == b.Items[0].Before.TotalConflicts {
		avoided := false
		for _, p := range b.Items {
			if p.Before.Maintenance > p.After.Maintenance {
				avoided = true
				break
			}
		}
		if !avoided {
			b.Reason = "联合调整无法减少全局排队或维护暂停次数"
		}
	}
	if b.Changed == 0 {
		b.Reason = "未找到可降低风险的调整"
	}
	if b.Reason == "" {
		b.Token = token()
	}
	return b
}

func (c *Console) rememberBatch(s session, b staggerBatch) {
	if c.staggerBatches == nil {
		c.staggerBatches = map[string]staggerBatch{}
	}
	for key, v := range c.staggerBatches {
		if v.Expires <= now() || key == s.CSRF {
			delete(c.staggerBatches, key)
		}
	}
	if b.Token != "" {
		c.staggerBatches[s.CSRF] = b
	}
}

func (b staggerBatch) refs() []scheduleRef {
	refs := make([]scheduleRef, len(b.Items))
	for i, p := range b.Items {
		refs[i] = scheduleRef{p.Job, p.Target}
	}
	return refs
}

// The API wraps the complete operation in one writer transaction.
func (c *Console) applyStaggerBatch(s session, key string) (record, error) {
	b, ok := c.staggerBatches[s.CSRF]
	if s.Role != "admin" || !ok || key == "" || key != b.Token || now() >= b.Expires {
		return nil, problem("批量建议已失效，请重新分析")
	}
	current, err := c.batchInputs(s, b.refs(), b.At)
	if err != nil {
		return nil, err
	}
	for i, p := range b.Items {
		if p.fingerprint != current[i].fingerprint {
			return nil, problem("计划、维护窗口或运行记录已变化，请重新分析")
		}
	}
	for _, p := range b.Items {
		if p.Shift != 0 {
			if err = c.writeStagger(s, p, "批量"); err != nil {
				return nil, err
			}
		}
	}
	// Capture all guards after the last write. A backup and its replica
	// share a plan revision and may both have changed in this batch.
	updated, err := c.batchInputs(s, b.refs(), b.At)
	if err != nil {
		return nil, err
	}
	guards := make([]scheduleGuard, len(updated))
	for i, in := range updated {
		guards[i] = in.guard
	}
	b.Token = ""
	body, err := json.Marshal(b)
	if err != nil {
		return nil, err
	}
	guardData, err := json.Marshal(guards)
	if err != nil {
		return nil, err
	}
	at := now()
	if at >= b.Expires {
		return nil, problem("批量建议已过期，请重新分析")
	}
	err = c.db.Exec("INSERT INTO stagger_history(actor,applied,changed,body,guards) VALUES(?,?,?,?,?)", s.Name, stamp(at), strconv.Itoa(b.Changed), string(body), string(guardData))
	if err != nil {
		return nil, err
	}
	rows, err := c.db.Query("SELECT last_insert_rowid()")
	if err != nil {
		return nil, err
	}
	return record{"id": rows[0][0]}, nil
}

func (c *Console) batchHistory(s session, before string) ([]record, error) {
	if s.Role != "admin" {
		return nil, problem("仅管理员可查看错峰历史")
	}
	if before == "" {
		before = "9223372036854775807"
	}
	if n, e := strconv.ParseInt(before, 10, 64); e != nil || n < 1 {
		return nil, problem("无效的批次分页参数")
	}
	return c.records("id actor applied changed restored restorer", "SELECT id,actor,applied,changed,restored,restorer FROM stagger_history WHERE id<? ORDER BY id DESC LIMIT 30", before)
}

type batchEntry struct {
	ID, Actor, Restorer string
	Applied, Restored   int64
	Batch               staggerBatch
	guards              []scheduleGuard
}

func (c *Console) readBatch(s session, id string) (batchEntry, error) {
	var entry batchEntry
	if s.Role != "admin" {
		return entry, problem("仅管理员可查看或恢复错峰批次")
	}
	rows, err := c.db.Query("SELECT id,actor,applied,body,guards,restored,restorer FROM stagger_history WHERE id=?", id)
	if err != nil {
		return entry, err
	}
	if len(rows) != 1 || rows[0][0] != id {
		return entry, problem("错峰批次不存在")
	}
	row := rows[0]
	entry.ID, entry.Actor, entry.Restorer = id, row[1], row[6]
	entry.Applied, _ = strconv.ParseInt(row[2], 10, 64)
	entry.Restored, _ = strconv.ParseInt(row[5], 10, 64)
	if json.Unmarshal([]byte(row[3]), &entry.Batch) != nil || json.Unmarshal([]byte(row[4]), &entry.guards) != nil || len(entry.Batch.Items) != len(entry.guards) || len(entry.guards) < 2 {
		return entry, problem("错峰历史记录不完整")
	}
	return entry, nil
}

func (c *Console) restoreBatch(s session, id string) error {
	entry, err := c.readBatch(s, id)
	if err != nil {
		return err
	}
	if entry.Restored != 0 {
		return problem("该批次已恢复")
	}
	at := now()
	calendar, err := c.staggerCalendar(at)
	if err != nil {
		return err
	}
	var changes []staggerPreview
	var deadline int64
	for i, p := range entry.Batch.Items {
		if p.Shift == 0 {
			continue
		}
		in, e := c.staggerFrom(s, p.Job, p.Target, at, &calendar)
		if e != nil {
			return e
		}
		r := in.tasks.plans[in.index]
		if in.guard != entry.guards[i] || r["cron"] != p.After.Cron || r["zone"] != p.Zone {
			return problem("计划已另行修改，无法整批恢复")
		}
		p.Before, p.After = p.After, p.Before
		plan, e := parsePlan(p.After.Cron, p.Zone)
		if e != nil {
			return e
		}
		p.After.Next, e = plan.next(time.Unix(at, 0))
		if e != nil {
			return e
		}
		due, _ := strconv.ParseInt(r["due"], 10, 64)
		if deadline == 0 {
			deadline = due
		}
		deadline = min(deadline, due, p.After.Next)
		changes = append(changes, p)
	}
	if len(changes) != entry.Batch.Changed {
		return problem("批次变更数量不一致")
	}
	for _, p := range changes {
		if err = c.writeStagger(s, p, "恢复批次 #"+id+" "); err != nil {
			return err
		}
	}
	if now() >= deadline {
		return problem("计划已到期，请稍后重试")
	}
	return c.db.Exec("UPDATE stagger_history SET restored=?,restorer=? WHERE id=?", stamp(now()), s.Name, id)
}
