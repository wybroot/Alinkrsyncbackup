package console

import (
	"alinkbackup/internal/backup"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

// Only the alias and Kind may be returned to the browser.
type profile struct {
	ObjectLockMode string `json:",omitempty"`
	ObjectLockDays int    `json:",omitempty"`
	Kind           string
	Root           string `json:",omitempty"`
	Host           string `json:",omitempty"`
	Port           int    `json:",omitempty"`
	User           string `json:",omitempty"`
	Identity       string `json:",omitempty"`
	KnownHosts     string `json:",omitempty"`
	Credentials    string `json:",omitempty"`
	CA             string `json:",omitempty"`
	Share          string `json:",omitempty"`
	Mount          string `json:",omitempty"`
	Endpoint       string `json:",omitempty"`
	Bucket         string `json:",omitempty"`
	Region         string `json:",omitempty"`
}

type connectionInput struct {
	Profile, ID, Name, Path, Windows, Database string
	ReserveMiB                                 uint64
	DDLPaused                                  bool
}
type connection struct {
	src backup.Source
	dst backup.Target
}

func (v connection) digest() string {
	if v.dst.Driver != "" {
		return v.dst.Fingerprint()
	}
	return fingerprint(v.src)
}
func (p profile) target(root string) backup.Target {
	driver := p.Kind
	if driver == "local-target" {
		driver = "local"
	}
	return backup.Target{Driver: driver, ObjectLockMode: p.ObjectLockMode, ObjectLockDays: p.ObjectLockDays, Root: root, Host: p.Host, Port: p.Port, User: p.User, Identity: p.Identity, KnownHosts: p.KnownHosts, Mount: p.Mount, Share: p.Share, Endpoint: p.Endpoint, Bucket: p.Bucket, Region: p.Region, Credentials: p.Credentials, CA: p.CA}
}
func (p profile) valid() bool {
	root := filepath.IsAbs(p.Root) && filepath.Clean(p.Root) == p.Root && p.Root != "/"
	base := profile{Kind: p.Kind, Root: p.Root}
	switch p.Kind {
	case "smb":
		base.Share = p.Share
		return root && p == base && strings.HasPrefix(p.Share, "//") && strings.Count(p.Share, "/") == 3
	case "local", "export", "windows", "local-target":
		return root && p == base
	case "nas":
		base.Mount, base.Share = p.Mount, p.Share
		return p == base && p.target(p.Root).Validate() == nil
	case "s3":
		base.ObjectLockMode, base.ObjectLockDays = p.ObjectLockMode, p.ObjectLockDays
		base.Endpoint, base.Region, base.Bucket, base.Credentials, base.CA = p.Endpoint, p.Region, p.Bucket, p.Credentials, p.CA
		return p == base && (p.CA == "" || filepath.IsAbs(p.CA)) && p.target(p.Root).Validate() == nil
	case "ssh", "sftp":
		base.Host, base.User, base.Port, base.Identity, base.KnownHosts = p.Host, p.User, p.Port, p.Identity, p.KnownHosts
		if p.Kind == "ssh" {
			return p.Root == "" && p == base && backup.ValidSSH(p.Host, p.Port, p.User, p.Identity, p.KnownHosts)
		}
		return p == base && p.target(p.Root).Validate() == nil
	case "mysql", "postgresql":
		base.Host, base.User, base.Port, base.Credentials, base.CA = p.Host, p.User, p.Port, p.Credentials, p.CA
		d := backup.Database{Engine: p.Kind, Host: p.Host, Port: p.Port, User: p.User, Name: "check", Credentials: p.Credentials, CA: p.CA, DDLPaused: true}
		return p.Root == "" && p == base && d.Validate() == nil
	}
	return false
}

func (p profile) resolve(in connectionInput) (connection, error) {
	var v connection
	if !key.MatchString(in.ID) || in.Name == "" || len(in.Name) > 128 || strings.TrimSpace(in.Name) != in.Name || strings.IndexFunc(in.Name, unicode.IsControl) >= 0 {
		return v, problem("请检查标识及显示名称，名称最多 128 字节")
	}
	root := p.Root
	if in.Path != "" {
		if root == "" || p.Kind == "smb" || !filepath.IsLocal(in.Path) || in.Path == "." || filepath.Clean(in.Path) != in.Path || strings.Contains(in.Path, "\\") || strings.IndexFunc(in.Path, unicode.IsControl) >= 0 {
			return v, problem("请填写规范的相对子目录，不允许绝对路径、反斜线或上级目录")
		}
		root = filepath.Join(root, in.Path)
	}
	win := p.Kind == "windows" || p.Kind == "smb"
	db := p.Kind == "postgresql" || p.Kind == "mysql"
	if win != (in.Windows != "") || db != (in.Database != "") || !db && in.ReserveMiB != 0 || in.DDLPaused != (p.Kind == "mysql") {
		return v, problem("请核对模板所需的主机名、数据库参数及 MySQL 暂停 DDL 确认")
	}
	switch p.Kind {
	case "windows", "smb", "local", "export":
		v.src = backup.Source{Local: root, Export: p.Kind == "export", Windows: in.Windows, SMB: p.Share}
		if v.src.ValidateWindows() != nil {
			return v, problem("请核对 Windows 计算机名与共享名称")
		}
	case "ssh":
		v.src = backup.Source{Host: p.Host, Port: p.Port, User: p.User, Identity: p.Identity, KnownHosts: p.KnownHosts}
	case "mysql", "postgresql":
		v.src.Database = &backup.Database{Engine: p.Kind, Host: p.Host, Port: p.Port, User: p.User, Credentials: p.Credentials, CA: p.CA, Name: in.Database, ReserveMiB: in.ReserveMiB, DDLPaused: in.DDLPaused}
		if v.src.Database.Validate() != nil {
			return v, problem("数据库名称、连接模板或预留空间无效")
		}
	case "local-target", "nas", "sftp", "s3":
		v.dst = p.target(root)
		if v.dst.Validate() != nil {
			return v, problem("目标目录或前缀无效")
		}
	default:
		return v, problem("连接模板不可用")
	}
	return v, nil
}

func privateRegular(path string) bool {
	st, err := os.Lstat(path)
	return err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0077 == 0 && st.Size() > 0
}
func (c *Console) loadConnections(path string) error {
	c.connections = map[string]connectionInput{}
	c.profiles = map[string]profile{}
	if path != "" {
		if !privateRegular(path) {
			return errors.New("连接模板须为私有普通文件，请检查路径和 0600 权限")
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		dec := json.NewDecoder(f)
		dec.DisallowUnknownFields()
		if dec.Decode(&c.profiles) != nil || dec.Decode(new(any)) != io.EOF || len(c.profiles) == 0 {
			return errors.New("业务连接模板格式无效")
		}
		for name, p := range c.profiles {
			if !key.MatchString(name) || !p.valid() {
				return errors.New("业务连接模板名称、类型或参数无效")
			}
		}
		c.profilePath, err = filepath.Abs(path)
		if err != nil {
			return err
		}
	}
	if c.db == nil {
		return nil
	}
	tables, err := c.db.Query("SELECT name FROM sqlite_master WHERE type='table' AND name='web_connections'")
	if err != nil || len(tables) == 0 {
		return err
	}
	rows, err := c.db.Query("SELECT id,body,fingerprint FROM web_connections ORDER BY id")
	if err != nil {
		return err
	}
	for _, r := range rows {
		var in connectionInput
		if json.Unmarshal([]byte(r[1]), &in) != nil || in.ID != r[0] {
			return errors.New("业务连接记录损坏")
		}
		v, e := c.profiles[in.Profile].resolve(in)
		_, srcExists := c.sources[in.ID]
		_, dstExists := c.targets[in.ID]
		if e != nil || v.digest() != r[2] || srcExists || dstExists || c.checkBoundary(v) != nil {
			return fmt.Errorf("业务连接 %s 的模板缺失、配置已变化或标识冲突，请恢复原配置", in.ID)
		}
		c.attach(in, v)
	}
	return nil
}

func (c *Console) attach(in connectionInput, v connection) {
	c.connections[in.ID] = in
	if v.dst.Driver == "" {
		c.sources[in.ID] = v.src
	} else {
		c.targets[in.ID] = v.dst
		c.poolLabels[in.ID] = in.Name
	}
}

func (c *Console) checkBoundary(v connection) error {
	invalid := problem("目录重叠或复用了恢复身份，请检查来源、存储池、凭据与恢复配置")
	t := v.dst
	if t.Driver != "" {
		if c.store.CheckTarget(t) != nil {
			return invalid
		}
		for _, s := range c.sources {
			if t.CheckPaths(s.Local) != nil {
				return invalid
			}
		}
	} else if v.src.Local != "" {
		t = backup.Target{Driver: "local", Root: v.src.Local}
		if c.store.CheckTarget(t) != nil {
			return invalid
		}
	}
	for _, other := range c.targets {
		if (other.Driver == "local" || other.Driver == "nas") && t.CheckPaths(other.Root) != nil {
			return invalid
		}
		if (t.Driver == "sftp" && other.Driver == "sftp" && t.Host == other.Host && t.Port == other.Port ||
			t.Driver == "s3" && other.Driver == "s3" && t.Endpoint == other.Endpoint && t.Bucket == other.Bucket) &&
			(backup.Target{Driver: "local", Root: t.Root}).CheckPaths(other.Root) != nil {
			return invalid
		}
	}
	for _, d := range c.destinations {
		if d.Host == "" && t.CheckPaths(d.Root, d.Work) != nil || d.Identity != "" && d.Identity == v.src.Identity {
			return invalid
		}
	}
	if t.CheckPaths(c.profilePath, c.control.dir, c.control.key) != nil {
		return invalid
	}
	for _, p := range c.profiles {
		if t.CheckPaths(p.Identity, p.Credentials, p.KnownHosts, p.CA) != nil {
			return invalid
		}
	}
	return nil
}

func (c *Console) connectionAction(w http.ResponseWriter, r *http.Request) {
	var in connectionInput
	if !decode(w, r, &in) {
		return
	}
	op := r.PathValue("op")
	if op != "preview" && op != "save" {
		fail(w, 404, "未知操作")
		return
	}
	c.mu.Lock()
	s, ok := c.current(r)
	if !ok || s.Role != "admin" || s.CSRF != r.Header.Get("X-CSRF-Token") {
		c.mu.Unlock()
		fail(w, 403, "需要管理员登录及请求校验")
		return
	}
	if c.connecting {
		c.mu.Unlock()
		fail(w, 409, "已有连接正在测试，请稍后重试")
		return
	}
	p := c.profiles[in.Profile]
	v, err := p.resolve(in)
	if err == nil {
		err = c.checkBoundary(v)
	}
	if err != nil {
		c.mu.Unlock()
		fail(w, 400, err.Error())
		return
	}
	_, a := c.sources[in.ID]
	_, b := c.targets[in.ID]
	rows, err := c.db.Query("SELECT 1 FROM hosts WHERE id=? OR name=? UNION ALL SELECT 1 FROM web_pools WHERE name=?", in.ID, in.Name, in.ID)
	if err != nil {
		c.mu.Unlock()
		internal(w, err)
		return
	}
	if a || b || len(rows) > 0 {
		c.mu.Unlock()
		fail(w, 409, "标识或主机名已使用，请换一个")
		return
	}
	c.connecting = true
	c.mu.Unlock()
	defer func() { c.mu.Lock(); c.connecting = false; c.mu.Unlock() }()
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	for _, file := range []string{p.Identity, p.Credentials} {
		if file != "" && !privateRegular(file) {
			fail(w, 422, "凭据文件不可用，请检查服务器文件及私有权限")
			return
		}
	}
	msg := "来源连接正常"
	if v.dst.Driver != "" {
		var report backup.ProbeResult
		report, err = v.dst.Preview(ctx, c.store.Pool)
		msg = "写入、读回与清理成功，" + report.Placement
	} else {
		if v.src.Local != "" {
			real, e := filepath.EvalSymlinks(v.src.Local)
			if e != nil || real != v.src.Local {
				fail(w, 422, "源目录不可用或包含符号链接")
				return
			}
		}
		err = c.store.Probe(ctx, v.src)
	}
	if err != nil || ctx.Err() != nil {
		message := "连接测试失败，请检查目录、挂载、服务及凭据权限。新本地池需使用空目录"
		if failure := backup.RemoteFailure(err); failure != nil {
			message = failure.Error()
		}
		if v.dst.Driver != "" {
			c.mu.Lock()
			auditErr := auditResult(c.db, s.Name, "目标连接测试 "+message, in.ID, "failed")
			c.mu.Unlock()
			if auditErr != nil {
				internal(w, auditErr)
				return
			}
		}
		fail(w, 422, message)
		return
	}
	c.mu.Lock()
	current, ok := c.current(r)
	if !ok || current.CSRF != s.CSRF || current.Role != "admin" {
		c.mu.Unlock()
		fail(w, 403, "登录状态已变化")
		return
	}
	if op == "save" {
		body, _ := json.Marshal(in)
		err = c.db.Transaction(func() error {
			if e := c.db.Exec("INSERT INTO web_connections(id,body,fingerprint) VALUES(?,?,?)", in.ID, string(body), v.digest()); e != nil {
				return e
			}
			if v.dst.Driver == "" {
				if e := c.db.Exec("INSERT INTO hosts(id,name,fingerprint,probe,checked) VALUES(?,?,?,'连接正常',unixepoch())", in.ID, in.Name, v.digest()); e != nil {
					return e
				}
			}
			return audit(c.db, s.Name, "新增业务连接", in.ID)
		})
		if err == nil {
			c.attach(in, v)
		}
	}
	c.mu.Unlock()
	if err != nil {
		internal(w, err)
		return
	}
	send(w, record{"id": in.ID, "message": msg})
}
