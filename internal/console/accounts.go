package console

import (
	"crypto/subtle"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"
)

type accountInput struct {
	Additional                  []roleGrant
	Name, Role, Scope, Revision string
	Current, Password, Ref      string
}

type accountSession struct {
	Name, Ref, Role  string
	Started, Expires int64
	Current          bool
}

// Only public session references are listed. They are unrelated to login cookies.
func (c *Console) accountView(actor session, out map[string]any) error {
	rows, err := c.records("name role scope revision", "SELECT name,role,scope,revision FROM accounts WHERE ?='admin' OR name=? ORDER BY name", actor.Role, actor.Name)
	if err != nil {
		return err
	}
	live := map[string]string{}
	for _, r := range rows {
		if r["role"] != "disabled" {
			live[r["name"]] = r["revision"]
		}
		if actor.Role != "admin" {
			delete(r, "revision")
		}
	}
	if actor.Role == "admin" {
		out["accounts"] = rows
		out["accountGrants"], err = c.records("name role scope", "SELECT name,role,scope FROM account_grants ORDER BY name,role")
		if err != nil {
			return err
		}
	}
	sessions := []accountSession{}
	for _, s := range c.sessions {
		if s.revision == "" || live[s.Name] != s.revision || !time.Now().Before(s.expiry) {
			continue
		}
		sessions = append(sessions, accountSession{s.Name, s.ref, s.Role, s.expiry.Add(-sessionLife).Unix(), s.expiry.Unix(), actor.ref == s.ref})
	}
	sort.Slice(sessions, func(i, j int) bool {
		a, b := sessions[i], sessions[j]
		if a.Current != b.Current {
			return a.Current
		}
		if a.Started != b.Started {
			return a.Started > b.Started
		}
		return a.Ref < b.Ref
	})
	out["sessions"] = sessions
	return nil
}

var errAccountChanged = errors.New("账号或会话已变更，请刷新后重试")

func (c *Console) accountAction(w http.ResponseWriter, r *http.Request) {
	var in accountInput
	if !decode(w, r, &in) {
		return
	}
	op := r.PathValue("op")
	c.mu.Lock()
	s, ok := c.current(r)
	c.mu.Unlock()
	if !ok {
		fail(w, 401, "请登录")
		return
	}
	if s.CSRF != r.Header.Get("X-CSRF-Token") {
		fail(w, 403, "请求校验失败")
		return
	}
	if !key.MatchString(in.Name) {
		fail(w, 400, "账号名无效")
		return
	}
	own := s.Name == in.Name
	switch op {
	case "password":
		if !own {
			fail(w, 403, "仅可修改本人的密码")
			return
		}
	case "revoke":
		if !own && s.Role != "admin" {
			fail(w, 403, "仅可结束本人的会话")
			return
		}
	case "create", "access", "reset", "disable", "enable":
		if s.Role != "admin" || own {
			fail(w, 403, "仅管理员可管理其他账号")
			return
		}
	default:
		fail(w, 400, "不支持的账号操作")
		return
	}
	setPassword := op == "password" || op == "create" || op == "reset" || op == "enable"
	if setPassword && (len(in.Password) < 12 || len(in.Password) > 256 || strings.ContainsAny(in.Password, "\r\n\x00") || own && in.Current == in.Password) {
		fail(w, 400, "新密码须为 12 到 256 字节的单行文本，且与本人原密码不同")
		return
	}
	var salt, digest string
	if op != "revoke" {
		select {
		case c.hashing <- struct{}{}:
			defer func() { <-c.hashing }()
		default:
			fail(w, 429, "请稍后重试")
			return
		}
		valid, err := c.confirmPassword(s, in.Current)
		if err != nil {
			internal(w, err)
			return
		}
		if !valid {
			fail(w, 403, "当前密码错误或验证过于频繁，请稍后重试")
			return
		}
		if setPassword {
			salt = token()
			digest = hash(in.Password, salt)
		}
	}

	// Password hashing does not hold the control lock. Recheck both parties
	// under the write transaction before changing credentials or sessions.
	c.mu.Lock()
	var revoke string
	err := c.db.Transaction(func() error {
		if fresh, ok := c.current(r); !ok || fresh != s {
			return errAccountChanged
		}
		if op == "revoke" {
			for id, target := range c.sessions {
				if target.Name == in.Name && target.ref == in.Ref && target.ref != s.ref && time.Now().Before(target.expiry) {
					revoke = id
					return audit(c.db, s.Name, "结束会话", in.Name)
				}
			}
			return errAccountChanged
		}
		return c.applyAccount(s, op, in, salt, digest)
	})
	if err == nil {
		if op == "revoke" {
			delete(c.sessions, revoke)
		} else {
			for id, t := range c.sessions {
				if t.Name == in.Name {
					delete(c.sessions, id)
				}
			}
		}
	}
	c.mu.Unlock()
	var bad problem
	switch {
	case errors.Is(err, errAccountChanged):
		fail(w, 409, err.Error())
	case errors.As(err, &bad):
		fail(w, 400, bad.Error())
	case err != nil:
		internal(w, err)
	default:
		if op == "password" {
			http.SetCookie(w, cookie(r, "", -1))
		}
		send(w, map[string]bool{"ok": true})
	}
}

func (c *Console) confirmPassword(s session, password string) (bool, error) {
	key := "confirm:" + s.Name
	c.mu.Lock()
	a := c.attempts[key]
	if !time.Now().Before(a.until) {
		a = attempt{until: time.Now().Add(time.Minute)}
	}
	if a.count >= 8 {
		c.mu.Unlock()
		return false, nil
	}
	a.count++
	c.attempts[key] = a
	rows, err := c.db.Query("SELECT salt,hash FROM accounts WHERE name=? AND revision=?", s.Name, s.revision)
	c.mu.Unlock()
	if err != nil || len(rows) != 1 {
		return false, err
	}
	valid := subtle.ConstantTimeCompare([]byte(hash(password, rows[0][0])), []byte(rows[0][1])) == 1
	c.mu.Lock()
	defer c.mu.Unlock()
	if !valid {
		return false, auditResult(c.db, s.Name, "账号操作验证失败", "", "failed")
	}
	delete(c.attempts, key)
	return true, nil
}

func (c *Console) applyAccount(s session, op string, in accountInput, salt, digest string) error {
	rows, err := c.db.Query("SELECT role,scope,revision FROM accounts WHERE name=?", in.Name)
	if err != nil {
		return err
	}
	if op == "create" {
		if len(rows) != 0 {
			return problem("账号已存在")
		}
	} else {
		if len(rows) != 1 {
			return errAccountChanged
		}
		old := rows[0]
		if (old[0] == "disabled") != (op == "enable") || op != "password" && old[2] != in.Revision {
			return errAccountChanged
		}
	}
	action := ""
	switch op {
	case "create", "enable", "access":
		extra, e := c.validateGrants(in)
		if e != nil {
			return e
		}
		if op == "access" {
			current, e := c.db.Query("SELECT role||':'||scope FROM account_grants WHERE name=? ORDER BY role", in.Name)
			if e != nil {
				return e
			}
			if len(current) > 0 && in.Additional == nil {
				return problem("请核对附加角色后提交完整授权")
			}
			var grants []string
			for _, r := range current {
				grants = append(grants, r[0])
			}
			if rows[0][0] == in.Role && rows[0][1] == in.Scope && strings.Join(grants, ",") == extra {
				return problem("权限未改变")
			}
		}
		action = map[string]string{"create": "创建账号", "enable": "启用账号", "access": "调整权限"}[op] + " " + in.Role + " " + in.Scope
		if extra != "" {
			action += " 附加角色 " + extra
		}
		switch op {
		case "create":
			err = c.db.Exec("INSERT INTO accounts VALUES(?,?,?,?,?,?)", in.Name, in.Role, in.Scope, salt, digest, token())
		case "access":
			err = c.db.Exec("UPDATE accounts SET role=?,scope=?,revision=? WHERE name=?", in.Role, in.Scope, token(), in.Name)
		case "enable":
			err = c.db.Exec("UPDATE accounts SET role=?,scope=?,salt=?,hash=?,revision=? WHERE name=?", in.Role, in.Scope, salt, digest, token(), in.Name)
		}
	case "disable":
		action = "停用账号"
		err = c.db.Exec("UPDATE accounts SET role='disabled',scope='',salt='',hash='',revision=? WHERE name=?", token(), in.Name)
	case "password", "reset":
		action = "修改本人密码"
		if op == "reset" {
			action = "重置账号密码"
		}
		err = c.db.Exec("UPDATE accounts SET salt=?,hash=?,revision=? WHERE name=?", salt, digest, token(), in.Name)
	default:
		return problem("账号操作无效")
	}
	if err != nil {
		return err
	}
	if op == "access" || op == "disable" || op == "enable" || op == "create" {
		if err = c.db.Exec("DELETE FROM account_grants WHERE name=?", in.Name); err != nil {
			return err
		}
		if op != "disable" {
			for _, g := range in.Additional {
				if err = c.db.Exec("INSERT INTO account_grants(name,role,scope) VALUES(?,?,?)", in.Name, g.Role, g.Scope); err != nil {
					return err
				}
			}
		}
	}
	return audit(c.db, s.Name, action, in.Name)
}
