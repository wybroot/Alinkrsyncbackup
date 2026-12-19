package console

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
)

type runtimeSettings struct {
	Concurrency int
	RsyncKiB    int
	CopyKiB     int
	BackupHours int
	CopyHours   int
	EventDays   int
}

func (v *runtimeSettings) UnmarshalJSON(raw []byte) error {
	var fields map[string]*int
	if json.Unmarshal(raw, &fields) != nil || len(fields) != 6 {
		return errors.New("配置字段不完整")
	}
	for name, dst := range map[string]*int{"Concurrency": &v.Concurrency, "RsyncKiB": &v.RsyncKiB, "CopyKiB": &v.CopyKiB, "BackupHours": &v.BackupHours, "CopyHours": &v.CopyHours, "EventDays": &v.EventDays} {
		if fields[name] == nil {
			return errors.New("配置字段缺失")
		}
		*dst = *fields[name]
	}
	return nil
}

func (v runtimeSettings) check() error {
	switch {
	case v.Concurrency != 1 && v.Concurrency != 2:
		return problem("并发数只能选 1 或 2")
	case v.BackupHours < 1 || v.BackupHours > 168 || v.CopyHours < 1 || v.CopyHours > 168:
		return problem("任务超时应为 1 至 168 小时")
	case v.RsyncKiB < 0 || v.RsyncKiB > 1048576 || v.CopyKiB < 0 || v.CopyKiB > 1048576:
		return problem("限速应为 0 至 1048576 KiB/s")
	case v.EventDays < 0 || v.EventDays > 3650:
		return problem("日志保留应为 0 至 3650 天")
	}
	return nil
}

type settingsVersion struct {
	ID, At, Origin int64
	Actor          string
	Values         runtimeSettings
}

func (c *Console) settingsHistory() ([]settingsVersion, error) {
	rows, err := c.db.Query("SELECT id,at,actor,body,origin FROM runtime_settings ORDER BY id DESC LIMIT 20")
	if err != nil {
		return nil, err
	}
	history := make([]settingsVersion, 0, len(rows))
	for _, r := range rows {
		v := settingsVersion{Actor: r[2]}
		v.ID, _ = strconv.ParseInt(r[0], 10, 64)
		v.At, _ = strconv.ParseInt(r[1], 10, 64)
		v.Origin, _ = strconv.ParseInt(r[4], 10, 64)
		if json.Unmarshal([]byte(r[3]), &v.Values) != nil || v.Values.check() != nil {
			return nil, errors.New("控制库运行配置无效")
		}
		history = append(history, v)
	}
	return history, nil
}

func (c *Console) loadSettings() (settingsVersion, error) {
	defaults, _ := json.Marshal(runtimeSettings{Concurrency: 2, BackupHours: 6, CopyHours: 12})
	if err := c.db.Exec("INSERT OR IGNORE INTO runtime_settings VALUES(1,unixepoch(),'@system',?,0)", string(defaults)); err != nil {
		return settingsVersion{}, err
	}
	versions, err := c.settingsHistory()
	if err != nil {
		return settingsVersion{}, err
	}
	return versions[0], nil
}

const eligibleEvents = ` FROM queue q JOIN events e ON e.run=q.id WHERE q.ended<? AND q.state IN ('succeeded','failed','canceled')`

// Only finished-run details expire. Never change snapshots, audit, or queue history.
func (c *Console) trimEvents(at int64) error {
	days := c.settings.Values.EventDays
	if days == 0 || at < c.nextTrim || at < c.settings.At+3600 {
		return nil
	}
	c.nextTrim = at + 60
	return c.db.Exec("DELETE FROM events WHERE seq IN (SELECT e.seq"+eligibleEvents+" LIMIT 1000)", stamp(at-int64(days)*86400))
}

type settingsRequest struct {
	Base, Origin int64
	Values       *runtimeSettings
	Current      string
}

var errSettingsConflict = errors.New("运行配置已变更，请刷新后重新检查")

func (c *Console) candidate(in settingsRequest) (runtimeSettings, error) {
	var v runtimeSettings
	if in.Base != c.settings.ID {
		return v, errSettingsConflict
	}
	if (in.Origin == 0) == (in.Values == nil) {
		return v, problem("请提交完整配置或历史版本号")
	}
	if in.Values != nil {
		v = *in.Values
	} else {
		rows, err := c.db.Query("SELECT body FROM runtime_settings WHERE id=?", stamp(in.Origin))
		if err != nil {
			return v, err
		}
		if len(rows) != 1 || json.Unmarshal([]byte(rows[0][0]), &v) != nil {
			return v, problem("历史配置不可用")
		}
	}
	if v == c.settings.Values {
		return v, problem("配置没有变化")
	}
	return v, v.check()
}

func (c *Console) settingsAction(w http.ResponseWriter, r *http.Request) {
	var in settingsRequest
	if !decode(w, r, &in) {
		return
	}
	c.mu.Lock()
	actor, ok := c.current(r)
	c.mu.Unlock()
	if !ok {
		fail(w, 401, "请登录")
		return
	}
	if actor.Role != "admin" || r.Header.Get("X-CSRF-Token") != actor.CSRF {
		fail(w, 403, "仅管理员可修改配置，请检查会话")
		return
	}
	op := r.PathValue("op")
	if op != "preview" && op != "apply" {
		fail(w, 400, "配置操作无效")
		return
	}
	if op == "apply" {
		select {
		case c.hashing <- struct{}{}:
			defer func() { <-c.hashing }()
		default:
			fail(w, 429, "请稍后重试")
			return
		}
		valid, err := c.confirmPassword(actor, in.Current)
		if err != nil {
			internal(w, err)
			return
		}
		if !valid {
			fail(w, 403, "当前密码错误或验证过于频繁")
			return
		}
	}
	c.mu.Lock()
	var next settingsVersion
	var affected string
	err := c.db.Transaction(func() error {
		if s, ok := c.current(r); !ok || s != actor {
			return problem("会话已变更")
		}
		v, err := c.candidate(in)
		if err != nil {
			return err
		}
		next = settingsVersion{ID: in.Base + 1, At: now(), Actor: actor.Name, Origin: in.Origin, Values: v}
		if op == "preview" {
			affected = "0"
			if v.EventDays > 0 {
				rows, e := c.db.Query("SELECT count(*)"+eligibleEvents, stamp(next.At-int64(v.EventDays)*86400))
				if e != nil {
					return e
				}
				affected = rows[0][0]
			}
			return nil
		}
		raw, _ := json.Marshal(v)
		if err := c.db.Exec("INSERT INTO runtime_settings VALUES(?,?,?,?,?)", stamp(next.ID), stamp(next.At), actor.Name, string(raw), stamp(next.Origin)); err != nil {
			return err
		}
		action := "保存运行配置"
		if next.Origin > 0 {
			action = fmt.Sprintf("回退运行配置至 #%d", next.Origin)
		}
		return audit(c.db, actor.Name, action, stamp(next.ID))
	})
	if err == nil && op == "apply" {
		c.settings = next
		c.nextTrim = 0
		c.notify()
	}
	c.mu.Unlock()
	var bad problem
	switch {
	case errors.Is(err, errSettingsConflict):
		fail(w, 409, err.Error())
	case errors.As(err, &bad):
		fail(w, 400, bad.Error())
	case err != nil:
		internal(w, err)
	default:
		send(w, map[string]any{"version": next, "eligible": affected})
	}
}

const (
	primaryLane = iota
	copyLane
)

// One worker per lane. In serial mode the waiting lane gets the next turn.
// All accesses use Console.mu. No lock is held during transfers.
type transferGate struct {
	active, waiting [2]bool
}

func (g *transferGate) claim(lane, limit int) bool {
	other := 1 - lane
	if g.active[lane] {
		return false
	}
	if limit == 1 && (g.active[other] || g.waiting[other]) {
		if g.active[other] {
			g.waiting[lane] = true
		}
		return false
	}
	g.active[lane] = true
	return true
}
func (c *Console) releaseTransfer(lane int) {
	c.mu.Lock()
	c.transfers.active[lane] = false
	if lane == copyLane {
		c.notify()
	}
	c.mu.Unlock()
}
