package console

import (
	"alinkbackup/internal/backup"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// An unqualified account retains the original per-account behavior.
// A role suffix narrows the grant to that active role.
func (s session) destinationGrant(accounts []string) bool {
	return (s.Role == "restorer" || s.Role == "admin") && (slices.Contains(accounts, s.Name) || slices.Contains(accounts, s.Name+":"+s.Role))
}

func validDestinationGrants(d backup.Destination) bool {
	for _, list := range [][]string{d.Allow, d.Replace} {
		for _, entry := range list {
			name, role, scoped := strings.Cut(entry, ":")
			if !key.MatchString(name) || scoped && role != "admin" && role != "restorer" {
				return false
			}
		}
	}
	return true
}

// Keep authorization metadata in the catalog only. The receiving agent
// still consumes the original signed delivery envelope.
type deliveryRecord struct {
	backup.Delivery
	Role  string
	Grant string
}

func deliveryRequest(s session, q backup.Delivery) string {
	raw, _ := json.Marshal(deliveryRecord{Delivery: q, Role: s.Role, Grant: s.workRevision()})
	return string(raw)
}

// Called in the startup transaction. A lost acknowledgement leaves the
// receiver's actual state unknown, even if it completed the exchange.
func (c *Console) recoverDeliveries() error {
	rows, err := c.db.Query(`SELECT id,origin,actor,CASE state
		WHEN 'running' THEN 'apply' WHEN 'reverting' THEN 'rollback'
		WHEN 'previewing' THEN 'preview' WHEN 'downloading' THEN 'download' END
		FROM deliveries WHERE state IN ('running','reverting','previewing','downloading')
		ORDER BY rowid`)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := auditResult(c.db, row[2], "恢复 "+row[3]+" interrupted", row[0]+" "+row[1], "interrupted"); err != nil {
			return err
		}
	}
	// Completed previews also expire on restart, but have no unfinished operation.
	return c.db.Exec(`UPDATE deliveries SET state='interrupted',phase=CASE
		WHEN state IN ('preview','previewing') THEN '服务重启，请重新预览'
		WHEN state='downloading' THEN '服务中断，请核对下载文件'
		ELSE '服务中断，未确认结果，请核对恢复目标' END
		WHERE state IN ('running','previewing','downloading','reverting','preview')`)
}

// The receiver may have completed an exchange before the final transaction
// failed. Never resend the operation. If the catalog is writable again, release
// only this request and record the uncertain outcome in the same transaction.
func (c *Console) interruptDelivery(q backup.Delivery, actor string) (string, error) {
	active, notice := "running", "恢复结果未能保存，请核对恢复目标和回退记录，勿重复提交"
	switch q.Operation {
	case "rollback":
		active, notice = "reverting", "回退结果未能保存，请核对恢复目标和回退记录"
	case "preview":
		active, notice = "previewing", "预览结果未能保存，请重新预览"
	case "download":
		active, notice = "downloading", "下载结果未能保存，请核对下载文件"
	}
	err := c.db.Transaction(func() error {
		if err := c.db.Exec(`UPDATE deliveries SET state='interrupted',phase=?,result=''
			WHERE id=? AND origin=? AND actor=? AND state=?`, notice, q.ID, q.Version, actor, active); err != nil {
			return err
		}
		// A failed COMMIT can have an uncertain outcome. Leave any
		// already committed result and its audit event intact.
		count, err := c.db.Query("SELECT changes()")
		if err != nil || count[0][0] == "0" {
			return err
		}
		return auditResult(c.db, actor, "恢复 "+q.Operation+" interrupted", q.ID+" "+q.Version, "interrupted")
	})
	return notice, err
}

func (c *Console) ConfigureDestinations(path string) error {
	if path == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	var ds map[string]backup.Destination
	if dec.Decode(&ds) != nil || dec.Decode(new(any)) != io.EOF || len(ds) == 0 {
		return errors.New("恢复目标配置无效")
	}
	for name, d := range ds {
		if !key.MatchString(name) || len(d.Allow) == 0 {
			return errors.New("恢复目标缺少名称或账号授权")
		}
		if !validDestinationGrants(d) {
			return fmt.Errorf("恢复目标 %s 的授权须填写账号名或账号名加 :admin 或 :restorer", name)
		}
		if err = c.store.ValidateDestination(d); err != nil {
			return err
		}
		if d.Isolated && (d.Original != "" || len(d.Replace) > 0) {
			return errors.New("隔离目标不能作为原机或覆盖目标")
		}
		if d.Original != "" {
			src, ok := c.sources[d.Original]
			if !ok || src.Database != nil || src.Windows != "" || src.VM != "" || src.Local != d.Root || src.Host != d.Host || src.Host != "" && (src.Port != d.Port || src.KnownHosts != d.KnownHosts) {
				return errors.New("原机与来源身份不一致")
			}
		}
		if d.Host != "" {
			for _, s := range c.sources {
				if s.Identity == d.Identity {
					return errors.New("恢复必须使用独立 SSH 身份")
				}
			}
		} else {
			for otherName, other := range ds {
				if name == otherName || other.Host != "" {
					continue
				}
				for _, path := range []string{other.Root, other.Work} {
					if err = (backup.Target{Driver: "local", Root: path}).CheckPaths(d.Root, d.Work); err != nil {
						return errors.New("不同恢复目标的根目录和工作目录必须互相隔离")
					}
				}
			}
			for _, t := range c.targets {
				if err = t.CheckPaths(d.Root, d.Work); err != nil {
					return err
				}
			}
			for id, s := range c.sources {
				if s.Local == "" {
					continue
				}
				t := backup.Target{Driver: "local", Root: s.Local}
				if err = t.CheckPaths(d.Work); err != nil {
					return err
				}
				if d.Original == "" || (id != d.Original && s.Local != d.Root) {
					if err = t.CheckPaths(d.Root); err != nil {
						return err
					}
				}
			}
		}
	}
	c.destinations = ds
	return nil
}
func configDigest(d backup.Destination) string {
	raw, _ := json.Marshal(d)
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

func rollbackCandidate(operation, policy, state, before, result string) bool {
	if (operation != "apply" && operation != "rollback") || policy != "replace" || before == "" ||
		!slices.Contains([]string{"succeeded", "partial", "interrupted", "failed"}, state) {
		return false
	}
	// Lost acknowledgements and older receivers may have no replacement
	// count. Keep recovery available unless a completed apply ruled it out.
	if operation == "apply" && (state == "succeeded" || state == "partial") {
		var report struct{ Replacements, Conflicts *int }
		if json.Unmarshal([]byte(result), &report) == nil {
			if report.Replacements != nil {
				return *report.Replacements != 0
			}
			return report.Conflicts == nil || *report.Conflicts != 0
		}
	}
	return true
}

var errDeliveryCursor = errors.New("恢复记录游标无效")

func (c *Console) deliveryView(s session, out map[string]any, before string) error {
	if s.Role != "restorer" && s.Role != "admin" {
		return nil
	}
	scope, err := c.scopeHost(s)
	if err != nil {
		return err
	}
	ds := []record{}
	var denied []string
	replace := make(map[string]string)
	for name, d := range c.destinations {
		if !s.destinationGrant(d.Allow) || d.Original != "" && scope != "*" && scope != d.Original {
			denied = append(denied, name)
			continue
		}
		kind := "指定服务器"
		if d.Isolated {
			kind = "隔离目录"
		} else if d.Original != "" {
			kind = "原服务器"
		}
		allowed := s.destinationGrant(d.Replace)
		if allowed {
			replace[name] = configDigest(d)
		}
		ds = append(ds, record{"id": name, "type": kind, "original": d.Original, "replace": fmt.Sprint(allowed), "owners": fmt.Sprint(d.Owners)})
	}
	out["destinations"] = ds
	rawDenied, _ := json.Marshal(denied)
	args := []string{s.Name, s.Scope, s.Scope, s.Scope, string(rawDenied), s.Role, s.Role}
	query := `SELECT rowid,id,origin,target,state,phase,result,created,
 json_extract(request,'$.Policy'),json_extract(request,'$.Operation'),config,json_extract(request,'$.Before')
 FROM deliveries WHERE actor=? AND ` + deliveryScopeSQL + ` AND target<>'' AND target NOT IN (SELECT value FROM json_each(?) WHERE value IS NOT NULL) AND coalesce(json_extract(request,'$.Role'),?)=?`
	if before != "" {
		n, err := strconv.ParseInt(before, 10, 64)
		if err != nil || n <= 0 || stamp(n) != before {
			return errDeliveryCursor
		}
		query += " AND rowid<?"
		args = append(args, before)
	}
	rows, err := c.records("cursor id origin target state phase result created policy operation config before", query+" ORDER BY rowid DESC LIMIT 101", args...)
	if err != nil {
		return err
	}
	if len(rows) > 100 {
		rows = rows[:100]
		out["nextDelivery"] = rows[99]["cursor"]
	}
	// A read-only recovery node has no signing key. Check metadata at most
	// once, leaving key validation and receiver checks to the actual request.
	var checked, canSign bool
	for _, row := range rows {
		cfg, allowed := replace[row["target"]]
		candidate := allowed && cfg == row["config"] && rollbackCandidate(row["operation"], row["policy"], row["state"], row["before"], row["result"])
		if candidate && !checked {
			info, e := os.Lstat(filepath.Join(filepath.Dir(c.catalogPath), "signing.key"))
			canSign = e == nil && info.Mode().IsRegular() && info.Size() == ed25519.SeedSize
			checked = true
		}
		row["canRollback"] = fmt.Sprint(candidate && canSign)
		delete(row, "cursor")
		delete(row, "config")
		delete(row, "before")
	}
	out["deliveries"] = rows
	return nil
}

type deliveryInput struct {
	Paths                                      json.RawMessage
	Exact                                      bool
	Dir, Compare, Filter, BeforeVersion        string
	Version, Target, Policy, Path, Confirm, ID string
	Offset                                     int
}

func (c *Console) beginDelivery(s session, in deliveryInput, op string) (q backup.Delivery, d backup.Destination, err error) {
	denied := problem("无恢复权限或计划已失效")
	if s.Role != "admin" && s.Role != "restorer" {
		return q, d, denied
	}
	if in.Exact && (op != "explore" || in.Path == "" || in.Dir != "" || in.Offset != 0 || in.Compare != "") {
		return q, d, problem("精确路径查询参数无效")
	}
	if in.BeforeVersion != "" && (op != "bases" || !key.MatchString(in.BeforeVersion)) {
		return q, d, problem("比较基准游标无效")
	}
	if in.Filter != "" && (in.Compare == "" || !backup.ValidChangeFilter(in.Filter)) {
		return q, d, problem("请选择基准版本和有效的变化类型")
	}
	if op != "explore" && (in.Dir != "" || in.Compare != "") || op != "preview" && in.Paths != nil || in.Offset < 0 {
		return q, d, problem("恢复参数无效")
	}
	const expiredMessage = "恢复预览已过期，请重新预览"
	expired := false
	err = c.db.Transaction(func() error {
		var host string
		state := "previewing"
		switch op {
		case "preview", "download", "browse", "explore", "bases":
			rows, err := c.db.Query(`SELECT p.host,p.id,b.digest,h.fingerprint FROM snapshots b JOIN runs r ON r.id=b.id JOIN plans p ON p.id=r.job JOIN hosts h ON h.id=p.host WHERE b.id=? AND `+primaryScopeSQL+` AND b.status='ready' AND b.id NOT IN (SELECT id FROM removals)`, in.Version, s.Scope)
			if err != nil {
				return err
			}
			if len(rows) != 1 {
				return denied
			}
			host = rows[0][0]
			if in.Policy == "" {
				in.Policy = "skip"
			}
			q = backup.Delivery{ID: token(), Actor: s.Name, Version: in.Version, Job: rows[0][1], Digest: rows[0][2], Target: in.Target, Path: in.Path, Policy: in.Policy, Expires: now() + 600}
			if op == "preview" {
				if in.Paths != nil && (json.Unmarshal(in.Paths, &q.Paths) != nil || len(q.Paths) == 0) || !q.ValidSelection() {
					return problem("请选择 1 到 100 个有效的相对路径")
				}
			}
			d = c.destinations[q.Target]
			if op == "download" || op == "browse" || op == "explore" || op == "bases" {
				if op == "download" && in.Path == "" || in.Target != "" {
					return denied
				}
				if s.Role == "admin" {
					allowed := false
					for _, dest := range c.destinations {
						if s.destinationGrant(dest.Allow) && (dest.Original == "" || dest.Original == host) {
							allowed = true
						}
					}
					if !allowed {
						return denied
					}
				}
				if op != "download" {
					return nil
				}
				state = "downloading"
			} else if d.Original != "" && (host != d.Original || fingerprint(c.sources[host]) != rows[0][3]) {
				return denied
			}
		case "apply", "rollback":
			rows, err := c.db.Query(`SELECT request,state,host,config,result FROM deliveries WHERE id=? AND actor=? AND `+deliveryScopeSQL, in.ID, s.Name, s.Scope, s.Scope, s.Scope)
			if err != nil {
				return err
			}
			var stored deliveryRecord
			if len(rows) != 1 || json.Unmarshal([]byte(rows[0][0]), &stored) != nil || stored.Role != "" && stored.Role != s.Role {
				return denied
			}
			q = stored.Delivery
			d = c.destinations[q.Target]
			if configDigest(d) != rows[0][3] {
				return denied
			}
			if op == "apply" {
				if stored.Grant != s.workRevision() || stored.Role != s.Role || rows[0][1] != "preview" {
					return denied
				}
				active, err := c.db.Query("SELECT 1 FROM snapshots WHERE id=? AND status='ready' AND digest=? AND id NOT IN(SELECT id FROM removals)", q.Version, q.Digest)
				if err != nil {
					return err
				}
				if len(active) != 1 {
					return denied
				}
				state = "running"
			} else {
				if !rollbackCandidate(q.Operation, q.Policy, rows[0][1], q.Before, rows[0][4]) {
					return denied
				}
				q.Expires = now() + 600
				state = "reverting"
			}
			if q.Policy == "replace" && in.Confirm != q.Target {
				return problem("覆盖或回退需要输入完整目标名称")
			}
		default:
			return denied
		}
		if op != "download" && (!s.destinationGrant(d.Allow) || q.Policy == "replace" && !s.destinationGrant(d.Replace) || !slices.Contains([]string{"skip", "replace", "rename"}, q.Policy)) {
			return denied
		}
		if op == "apply" && q.Expires <= now() {
			// Keep the operation as preview. No receiver was contacted and
			// the failed attempt must never qualify for rollback.
			expired = true
			if err := c.db.Exec("UPDATE deliveries SET state='failed',phase=?,result='' WHERE id=?", expiredMessage, q.ID); err != nil {
				return err
			}
			return auditResult(c.db, s.Name, "恢复 apply 预览已过期", q.ID+" "+q.Version, "failed")
		}
		q.Operation = op
		raw := deliveryRequest(s, q)
		if state == "previewing" || state == "downloading" {
			// Restart the grace period even if the read finishes between two maintenance runs.
			if err := c.db.Exec("UPDATE protection SET expires=0 WHERE id=? AND expires<>0", q.Version); err != nil {
				return err
			}
			if err := c.db.Exec("INSERT INTO deliveries(id,origin,actor,host,target,config,request,state) VALUES(?,?,?,?,?,?,?,?)", q.ID, q.Version, s.Name, host, q.Target, configDigest(d), raw, state); err != nil {
				return err
			}
		} else if err := c.db.Exec("UPDATE deliveries SET state=?,phase='',result='',request=? WHERE id=?", state, raw, q.ID); err != nil {
			return err
		}
		return audit(c.db, s.Name, "恢复 "+op+" "+q.Target+" "+q.Policy, q.ID+" "+q.Version)
	})
	if err == nil && expired {
		err = problem(expiredMessage)
	}
	return
}

const availableBase = ` FROM snapshots b JOIN runs r USING(id) JOIN protection k USING(id) JOIN plans p ON p.id=r.job WHERE r.job=? AND ` + primaryScopeSQL + ` AND b.status='ready' AND b.id NOT IN(SELECT id FROM removals)`

type comparisonBases struct {
	Versions []record
	NextBase string
}

// Keyset pagination keeps the current position when a newer backup arrives.
// Normalize UTC timestamps so whole seconds sort before fractional seconds.
func (c *Console) comparisonBases(s session, q backup.Delivery, before string) (comparisonBases, error) {
	var result comparisonBases
	const ordered = `SELECT b.id,k.data_time,rtrim(k.data_time,'Z') AS stamp,b.bytes` + availableBase + ` AND b.id<>?`
	sql := "WITH available AS (" + ordered + ") SELECT id,data_time,bytes FROM available"
	args := []string{q.Job, s.Scope, q.Version}
	if before != "" {
		sql += " WHERE (stamp,id)<(SELECT stamp,id FROM available WHERE id=?)"
		args = append(args, before)
	}
	rows, err := c.records("id time bytes", sql+" ORDER BY stamp DESC,id DESC LIMIT 101", args...)
	if err != nil {
		return result, err
	}
	if len(rows) > 100 {
		rows = rows[:100]
		result.NextBase = rows[99]["id"]
	}
	result.Versions = rows
	return result, nil
}

// Recheck after slow filesystem work. Never hold the console lock while
// writing to a client. Previously transferred bytes cannot be recalled.
func (c *Console) stillAuthorized(r *http.Request, s session) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	active, ok := c.current(r)
	return ok && active == s
}

var errReadRevoked = errors.New("登录已失效或读取权限已撤销")

const downloadChunk = 256 << 10

func (c *Console) streamDownload(w http.ResponseWriter, r *http.Request, s session, f *backup.DownloadFile, name string) (bool, error) {
	left := f.Size
	sum := sha256.New()
	buf := make([]byte, min(left, downloadChunk))
	sent := false
	for {
		if err := r.Context().Err(); err != nil {
			return sent, err
		}
		block := buf[:min(left, int64(len(buf)))]
		if _, err := io.ReadFull(f, block); err != nil {
			return sent, fmt.Errorf("下载文件读取不完整: %w", err)
		}
		sum.Write(block)
		// Withhold the last block until the transmitted bytes match the
		// manifest. Once the full Content-Length is sent we cannot fail it.
		if int64(len(block)) == left {
			info, err := f.Stat()
			if err != nil || info.Size() != f.Size || fmt.Sprintf("%x", sum.Sum(nil)) != f.SHA256 {
				return sent, errors.Join(errors.New("下载内容或长度与签名清单不一致，请重新校验版本"), err)
			}
		}
		if !c.stillAuthorized(r, s) {
			return sent, errReadRevoked
		}
		if !sent {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filepath.Base(name)}))
			// Clients must reject a truncated response if access changes mid-stream.
			w.Header().Set("Content-Length", fmt.Sprint(left))
			sent = true
		}
		n, err := w.Write(block)
		if err != nil {
			return sent, err
		}
		if n != len(block) {
			return sent, io.ErrShortWrite
		}
		left -= int64(n)
		if left == 0 {
			return sent, nil
		}
	}
}

func (c *Console) sendBrowseResult(w http.ResponseWriter, r *http.Request, s session, result any, err error, failure string) {
	if err == nil && !c.stillAuthorized(r, s) {
		fail(w, http.StatusForbidden, errReadRevoked.Error())
		return
	}
	switch {
	case r.Context().Err() != nil:
		fail(w, http.StatusConflict, "读取超时或已取消，请重试")
	case err != nil:
		fail(w, http.StatusConflict, failure)
	default:
		send(w, result)
	}
}

func (c *Console) delivery(w http.ResponseWriter, r *http.Request) {
	var in deliveryInput
	limit := int64(8192)
	if r.PathValue("op") == "preview" {
		limit = 128 << 10
	}
	if !decodeLimit(w, r, &in, limit) {
		return
	}
	c.mu.Lock()
	s, ok := c.current(r)
	if !ok || r.Header.Get("X-CSRF-Token") != s.CSRF {
		c.mu.Unlock()
		fail(w, 403, "请重新登录")
		return
	}
	q, d, err := c.beginDelivery(s, in, r.PathValue("op"))
	var base *backup.Delivery
	var choices comparisonBases
	if err == nil && (r.PathValue("op") == "explore" || r.PathValue("op") == "bases") {
		if in.Compare != "" {
			var rows [][]string
			rows, err = c.db.Query("SELECT b.digest"+availableBase+" AND b.id=?", q.Job, s.Scope, in.Compare)
			if err == nil {
				if len(rows) != 1 || in.Compare == q.Version {
					err = problem("请选择同一任务的另一个可用版本")
				} else {
					base = &backup.Delivery{Version: in.Compare, Job: q.Job, Digest: rows[0][0]}
				}
			}
		} else if r.PathValue("op") == "bases" || in.Exact || in.Offset == 0 && in.Dir == "" && in.Path == "" {
			choices, err = c.comparisonBases(s, q, in.BeforeVersion)
		}
	}
	c.mu.Unlock()
	if err != nil {
		var bad problem
		if errors.As(err, &bad) {
			fail(w, 403, err.Error())
		} else {
			internal(w, err)
		}
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(6 * time.Hour))
	switch r.PathValue("op") {
	case "bases":
		c.sendBrowseResult(w, r, s, choices, nil, "")
		return
	case "explore":
		var page backup.FilePage
		if in.Exact {
			page, err = c.store.Lookup(r.Context(), q)
		} else {
			page, err = c.store.ExploreFiltered(r.Context(), q, base, in.Dir, in.Filter, in.Offset)
		}
		c.sendBrowseResult(w, r, s, struct {
			backup.FilePage
			comparisonBases
		}{page, choices}, err, "无法读取签名清单，请检查目录与版本状态")
		return
	case "browse":
		names, e := c.store.Browse(r.Context(), q, in.Offset)
		c.sendBrowseResult(w, r, s, names, e, "读取签名清单失败")
		return
	}
	report := backup.DeliveryReport{}
	downloading := q.Operation == "download"
	sent := false
	if downloading {
		f, e := c.store.Download(r.Context(), q)
		err = e
		if e == nil {
			defer f.Close()
			sent, err = c.streamDownload(w, r, s, f, q.Path)
			report.State = "succeeded"
		}
	} else {
		report, err = c.store.DeliverAuthorized(r.Context(), d, q, func(msg string) {
			c.mu.Lock()
			defer c.mu.Unlock()
			_ = c.db.Exec("UPDATE deliveries SET phase=? WHERE id=?", msg, q.ID)
		}, func() error {
			c.mu.Lock()
			defer c.mu.Unlock()
			active, ok := c.current(r)
			if !ok || active != s || configDigest(c.destinations[q.Target]) != configDigest(d) {
				return errReadRevoked
			}
			return nil
		})
	}
	if q.Operation == "preview" {
		if !c.stillAuthorized(r, s) {
			report = backup.DeliveryReport{}
			err = errReadRevoked
		} else if err == nil && r.Context().Err() != nil {
			report = backup.DeliveryReport{}
			err = r.Context().Err()
		}
	}
	// A canceled read says nothing about snapshot integrity. Keep receiver
	// errors for apply/rollback because publication might already have occurred.
	if downloading || q.Operation == "preview" {
		switch {
		case errors.Is(err, context.Canceled):
			err = errors.New("读取已取消")
		case errors.Is(err, context.DeadlineExceeded):
			err = errors.New("读取超时，请重试")
		}
	}
	if err != nil {
		report.State = "failed"
		report.Error = err.Error()
	} else if q.Operation == "rollback" {
		report.State = "reverted"
	} else if q.Operation == "preview" {
		q.Before = report.Before
		q.Expires = now() + 600
	}
	payload, _ := json.Marshal(report)
	raw := deliveryRequest(s, q)
	c.mu.Lock()
	dbErr := c.db.Transaction(func() error {
		if e := c.db.Exec("UPDATE deliveries SET request=?,state=?,phase=?,result=? WHERE id=?", raw, report.State, report.Error, string(payload), q.ID); e != nil {
			return e
		}
		return auditResult(c.db, s.Name, "恢复 "+q.Operation+" "+report.State, q.ID+" "+q.Version, report.State)
	})
	var notice string
	if dbErr != nil {
		var fallbackErr error
		notice, fallbackErr = c.interruptDelivery(q, s.Name)
		if fallbackErr != nil {
			dbErr = errors.Join(dbErr, fallbackErr)
			notice = "控制库无法保存操作状态，请检查控制库并核对恢复目标，勿重复提交"
		}
	}
	c.mu.Unlock()
	if dbErr != nil {
		log.Print(dbErr)
		if !sent {
			fail(w, http.StatusInternalServerError, notice)
		}
		return
	}
	if sent {
		return
	}
	if err != nil {
		if errors.Is(err, errReadRevoked) {
			fail(w, 403, errReadRevoked.Error())
			return
		}
		fail(w, 409, report.Error)
		return
	}
	send(w, map[string]any{"id": q.ID, "expires": q.Expires, "report": report})
}
