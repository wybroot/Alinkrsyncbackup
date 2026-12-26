package console

import (
	"alinkbackup/internal/backup"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"
)

type session struct {
	Name, Role, Scope, CSRF string
	secondary               bool
	revision                string
	ref                     string
	expiry                  time.Time
}
type attempt struct {
	count int
	until time.Time
}

func (s session) canRun() bool           { return s.Role == "admin" || s.Role == "operator" }
func (s session) allowed(id string) bool { return s.Scope == "*" || s.Scope == id }
func (s session) allowsJob(host, job string) bool {
	return s.allowed(host) || s.Scope == "job:"+job
}

// Queries joining plans as p must distinguish two plans on the same host.
const jobScopeSQL = `(? IN ('*',p.host,'job:'||p.id))`

func hash(password, salt string) string {
	return hex.EncodeToString(argon2.IDKey([]byte(password), []byte(salt), 3, 64*1024, 2, 32))
}

func Account(state, name, role, scope, password string) error {
	if !key.MatchString(name) {
		return errors.New("账号名无效")
	}
	resource, scoped := resourceScope(scope)
	if strings.Contains(scope, ":") && (!scoped || !resource.supports(role)) {
		return errors.New("任务范围适用于运维和恢复员，主池和复制任务范围仅适用于恢复员")
	}
	switch role {
	case "admin", "auditor":
		scope = "*"
	case "operator", "restorer":
		if !scoped && scope != "*" && !key.MatchString(scope) {
			return errors.New("请指定 -scope 来源标识、* 或角色支持的任务范围")
		}
	case "disabled":
	default:
		return errors.New("角色无效")
	}
	salt, digest := token(), ""
	if role != "disabled" {
		if len(password) < 12 || len(password) > 256 {
			return errors.New("密码长度须为 12 到 256 字节")
		}
		digest = hash(password, salt)
	}
	db, err := openDB(state)
	if err != nil {
		return err
	}
	defer db.Close()
	return db.Transaction(func() error {
		if scoped {
			cfg, err := backup.RecoveryConfig(filepath.Join(state, "config.json"), "")
			if err != nil {
				return err
			}
			if err = validateResourceScope(db, cfg, resource); err != nil {
				return err
			}
		}
		if err := db.Exec("INSERT OR REPLACE INTO accounts VALUES(?,?,?,?,?,?)", name, role, scope, salt, digest, token()); err != nil {
			return err
		}
		return audit(db, "@cli", "设置账号 "+role+" "+scope, name)
	})
}

const cookieName = "alink_session"
const sessionLife = 8 * time.Hour

func cookie(r *http.Request, value string, age int) *http.Cookie {
	return &http.Cookie{Name: cookieName, Value: value, Path: "/", HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteStrictMode, MaxAge: age}
}

func (c *Console) login(w http.ResponseWriter, r *http.Request) {
	var in struct{ Name, Password, Role string }
	if !decode(w, r, &in) {
		return
	}
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	select {
	case c.hashing <- struct{}{}:
		defer func() { <-c.hashing }()
	default:
		fail(w, 429, "请稍后重试")
		return
	}
	c.mu.Lock()
	t := time.Now()
	for k, a := range c.attempts {
		if !t.Before(a.until) {
			delete(c.attempts, k)
		}
	}
	for k, s := range c.sessions {
		if !t.Before(s.expiry) {
			delete(c.sessions, k)
		}
	}
	a := c.attempts[ip]
	if a.count >= 8 || len(c.sessions) >= 2048 {
		c.mu.Unlock()
		fail(w, 429, "请求过多，请稍后重试")
		return
	}
	if a.count == 0 {
		a.until = t.Add(time.Minute)
	}
	a.count++
	c.attempts[ip] = a
	if !key.MatchString(in.Name) {
		in.Name = "@invalid"
	}
	rows, err := c.db.Query("SELECT role,scope,salt,hash,revision FROM accounts WHERE name=? AND role!='disabled'", in.Name)
	c.mu.Unlock()
	if err != nil {
		internal(w, err)
		return
	}
	row := []string{"", "", token(), "", ""}
	if len(rows) > 0 {
		row = rows[0]
	}
	valid := subtle.ConstantTimeCompare([]byte(hash(in.Password, row[2])), []byte(row[3])) == 1
	c.mu.Lock()
	if !valid {
		err = auditResult(c.db, in.Name, "登录失败", "", "failed")
		c.mu.Unlock()
		if err != nil {
			internal(w, err)
			return
		}
		fail(w, 401, "账号或密码错误")
		return
	}
	// A password or role may have changed while the password was being checked.
	current, err := c.accountGrant(in.Name, row[4], in.Role)
	if err != nil || len(current) != 1 {
		c.mu.Unlock()
		if err != nil {
			internal(w, err)
		} else {
			fail(w, 401, "账号已变更或未授权此角色，请重新登录")
		}
		return
	}
	sid := token()
	s := session{Name: in.Name, Role: current[0][0], Scope: current[0][1], secondary: current[0][2] == "1", CSRF: token(), revision: row[4], ref: token(), expiry: t.Add(sessionLife)}
	err = auditResult(c.db, s.Name, "登录", s.Role, "succeeded")
	if err == nil {
		delete(c.attempts, ip)
		if old, e := r.Cookie(cookieName); e == nil {
			delete(c.sessions, old.Value)
		}
		c.sessions[sid] = s
	}
	c.mu.Unlock()
	if err != nil {
		internal(w, err)
		return
	}
	http.SetCookie(w, cookie(r, sid, int(sessionLife.Seconds())))
	send(w, s)
}

// Called under mu. Recheck the persisted revision on every request, including log refreshes.
func (c *Console) current(r *http.Request) (session, bool) {
	ck, err := r.Cookie(cookieName)
	if err != nil {
		return session{}, false
	}
	s, ok := c.sessions[ck.Value]
	if !ok {
		return session{}, false
	}
	rows, err := c.accountGrant(s.Name, s.revision, s.Role)
	if err != nil || len(rows) != 1 || rows[0][1] != s.Scope || (rows[0][2] == "1") != s.secondary || !time.Now().Before(s.expiry) {
		delete(c.sessions, ck.Value)
		return session{}, false
	}
	return s, true
}
