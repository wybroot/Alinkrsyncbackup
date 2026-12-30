package backup

import (
	"alinkbackup/internal/catalog"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

// Destination is configured by the operator. Remote paths are resolved only
// by the forced command on the receiving host.
type Destination struct {
	Root, Work, Original             string
	Host, User, Identity, KnownHosts string
	Port                             int
	Allow, Replace                   []string
	Owners, Isolated                 bool
}
type AgentPolicy struct {
	Name, Root, Work, Trust string
	Replace, Owners         bool
}
type Delivery struct {
	Paths                                                                    []string `json:",omitempty"`
	ID, Version, Job, Digest, Target, Policy, Path, Actor, Operation, Before string
	Expires                                                                  int64
	Isolated, Owners                                                         bool
}
type DeliveryReport struct {
	State, Before, Rollback, Error     string
	Bytes                              int64
	Free                               uint64
	Conflicts, Skipped, Written, Items int
	Replacements                       *int `json:",omitempty"`
	Unchanged                          int
	Details                            []string
}

const deliveryDetailLimit = 100

func (r *DeliveryReport) note(s string) {
	if len(r.Details) < deliveryDetailLimit {
		r.Details = append(r.Details, s)
	}
}

type envelope struct {
	Request   Delivery
	Entries   []Entry
	Signature []byte
}

func (e envelope) message() []byte {
	e.Signature = nil
	b, _ := json.Marshal(e)
	return append([]byte("alinkbackup/delivery/v1\x00"), b...)
}

func (s *Store) ValidateDestination(d Destination) error {
	if d.Host != "" {
		if d.Root != "" || d.Work != "" || !sshName.MatchString(d.Host) || !sshName.MatchString(d.User) || !sshFile.MatchString(d.KnownHosts) || !sshFile.MatchString(d.Identity) || d.Port <= 0 || d.Port > 65535 || d.Isolated {
			return errors.New("远程恢复目标无效")
		}
		return nil
	}
	for _, path := range []string{d.Root, d.Work} {
		if !filepath.IsAbs(path) || s.overlapsPrimary(path) || overlap(path, s.state) {
			return errors.New("恢复路径和仓库或控制目录重叠")
		}
	}
	return (AgentPolicy{Root: d.Root, Work: d.Work}).validate()
}
func (p AgentPolicy) validate() error {
	if overlap(p.Root, p.Work) {
		return errors.New("恢复根与回退目录必须独立")
	}
	var dev uint64
	for _, path := range []string{p.Root, p.Work} {
		real, err := filepath.EvalSymlinks(path)
		if err != nil || !filepath.IsAbs(path) || real != path {
			return errors.New("恢复路径缺失或含链接")
		}
		var st unix.Stat_t
		if unix.Stat(path, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR || dev != 0 && dev != uint64(st.Dev) {
			return errors.New("恢复目录与回退目录必须位于同一文件系统")
		}
		dev = uint64(st.Dev)
	}
	return checkDir(p.Work)
}

// Web reads run alongside the worker. Use a separate connection so they
// cannot see the worker's uncommitted changes or alter verification state.
// When comparing versions, check both against one committed catalog snapshot.
func (s *Store) checkDeliveryIndex(ctx context.Context, versions ...Version) error {
	ready := false
	err := catalog.ReadOnly(ctx, filepath.Join(s.state, "catalog.db"), func(db *catalog.DB) error {
		if len(versions) > 1 {
			if err := db.Exec("BEGIN"); err != nil {
				return err
			}
			defer db.Exec("ROLLBACK")
		}
		for _, v := range versions {
			status, err := s.indexStatus(db, v)
			if err != nil || status != "ready" {
				return err
			}
		}
		ready = true
		return nil
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return errors.New("无法读取版本索引，请稍后重试")
	}
	if !ready {
		return errors.New("版本未就绪或与索引不一致，请重新校验")
	}
	return nil
}

func (s *Store) selected(ctx context.Context, q Delivery) ([]Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !idPattern.MatchString(q.Version) || !q.ValidSelection() {
		return nil, errors.New("无效版本或相对路径")
	}
	if err := s.checkPrimary(s.location(q.Version)); err != nil {
		return nil, err
	}
	v, entries, err := s.verifyTree(ctx, s.version(q.Version), q.Version)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || v.Digest != q.Digest || v.Job != q.Job {
		return nil, errors.New("源版本校验失败")
	}
	if err = s.checkPrimary(v.Primary); err != nil {
		return nil, err
	}
	if err = s.checkDeliveryIndex(ctx, v); err != nil {
		return nil, err
	}
	return selectEntries(entries, q.Path, q.Paths)
}

// DownloadFile keeps the signed expectations with the open file so the
// sender can check the actual bytes read after the initial verification.
type DownloadFile struct {
	*os.File
	Size   int64
	SHA256 string
}

func (s *Store) Download(ctx context.Context, q Delivery) (*DownloadFile, error) {
	entries, err := s.selected(ctx, q)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if string(e.Path) != q.Path || e.Mode&unix.S_IFMT != unix.S_IFREG {
			continue
		}
		tree, err := os.OpenRoot(filepath.Join(s.version(q.Version), "tree"))
		if err != nil {
			return nil, err
		}
		defer tree.Close()
		f, err := tree.OpenFile(q.Path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if err != nil {
			return nil, err
		}
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() != e.Size {
			f.Close()
			return nil, errors.Join(errors.New("下载对象已变化"), err)
		}
		return &DownloadFile{File: f, Size: e.Size, SHA256: e.SHA256}, nil
	}
	return nil, errors.New("请选择一个普通文件")
}

func (s *Store) Deliver(ctx context.Context, d Destination, q Delivery, progress func(string)) (DeliveryReport, error) {
	return s.DeliverAuthorized(ctx, d, q, progress, nil)
}

// DeliverAuthorized checks the caller's grant after the potentially long
// verification pass and before signing a request or opening a receiver.
func (s *Store) DeliverAuthorized(ctx context.Context, d Destination, q Delivery, progress func(string), authorize func() error) (DeliveryReport, error) {
	var report DeliveryReport
	if err := s.ValidateDestination(d); err != nil {
		return report, err
	}
	if progress == nil {
		progress = func(string) {}
	}
	if q.Expires <= time.Now().Unix() {
		return report, errors.New("预览已过期，请重新预览")
	}
	q.Isolated = d.Isolated
	q.Owners = d.Owners
	env := envelope{Request: q}
	// Only send the expanded signed entries to the receiving agent.
	env.Request.Paths = nil
	var err error
	if q.Operation != "rollback" {
		progress("校验源版本")
		env.Entries, err = s.selected(ctx, q)
		if err != nil {
			return report, err
		}
		// The receiver's journal stores names as JSON strings. A directory
		// selection may include byte paths hidden by the web browser.
		for _, entry := range env.Entries {
			if !utf8.Valid(entry.Path) {
				return report, errors.New("所选范围包含非 UTF-8 路径，主池在线恢复不支持。请单选可见文件，或联系管理员用命令行隔离恢复")
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return report, err
	}
	if authorize != nil {
		if err := authorize(); err != nil {
			return report, err
		}
	}
	priv, err := s.signer()
	if err != nil {
		return report, err
	}
	// The preview was accepted at submission. Give the receiver a fresh
	// short-lived authorization after potentially lengthy local verification.
	env.Request.Expires = time.Now().Unix() + 600
	env.Signature = ed25519.Sign(priv, env.message())
	raw, err := json.Marshal(env)
	if err != nil || len(raw) > indexLimit {
		return report, errors.New("恢复清单过大")
	}
	rd, wr := io.Pipe()
	sent := make(chan error, 1)
	progress("核对恢复目标")
	go func() {
		err := s.stream(ctx, wr, raw, env, progress)
		wr.CloseWithError(err)
		sent <- err
	}()
	if d.Host == "" {
		p := AgentPolicy{Name: q.Target, Root: d.Root, Work: d.Work, Replace: len(d.Replace) > 0, Owners: d.Owners}
		report, err = receive(ctx, p, s.Public, rd)
	} else {
		args := sshCommand(d.User, d.Port, d.Identity, d.KnownHosts)
		cmd := exec.CommandContext(ctx, "/usr/bin/ssh", append(args, "-T", d.Host, "alink-restore-v1")...)
		cmd.Stdin = rd
		var buf agentResponse
		cmd.Stdout = &buf
		cmd.WaitDelay = 5 * time.Second
		if err = cmd.Run(); err != nil || json.Unmarshal(buf.Bytes(), &report) != nil {
			err = errors.New("远程恢复响应不完整，请核对目标回退记录")
		}
	}
	rd.Close()
	streamErr := <-sent
	if err == nil && report.Error != "" {
		err = errors.New(report.Error)
	}
	if err == nil {
		err = streamErr
	}
	if err == nil && report.State != "succeeded" && report.State != "partial" && !(q.Operation == "preview" && report.State == "preview") {
		err = errors.New("无效的恢复响应")
	}
	return report, err
}

type agentResponse struct{ buf bytes.Buffer }

func (b *agentResponse) Bytes() []byte { return b.buf.Bytes() }
func (b *agentResponse) Write(data []byte) (int, error) {
	if b.buf.Len()+len(data) > 4<<20 {
		return 0, errors.New("恢复响应过大")
	}
	return b.buf.Write(data)
}

func (s *Store) stream(ctx context.Context, w io.Writer, raw []byte, env envelope, progress func(string)) error {
	if err := binary.Write(w, binary.BigEndian, uint32(len(raw))); err != nil {
		return err
	}
	if _, err := w.Write(raw); err != nil {
		return err
	}
	if env.Request.Operation != "apply" {
		return nil
	}
	tree, err := os.OpenRoot(filepath.Join(s.version(env.Request.Version), "tree"))
	if err != nil {
		return err
	}
	defer tree.Close()
	var total, done int64
	for _, e := range env.Entries {
		if e.Mode&unix.S_IFMT == unix.S_IFREG {
			total += e.Size
		}
	}
	last := time.Time{}
	for i, e := range env.Entries {
		if err = ctx.Err(); err != nil {
			return err
		}
		if e.Mode&unix.S_IFMT != unix.S_IFREG {
			continue
		}
		f, err := tree.OpenFile(string(e.Path), os.O_RDONLY|unix.O_NOFOLLOW, 0)
		if err != nil {
			return err
		}
		for remaining := e.Size; remaining > 0; {
			if err = ctx.Err(); err != nil {
				break
			}
			var n int64
			n, err = io.CopyN(w, f, min(remaining, 4<<20))
			if err != nil {
				break
			}
			done += n
			remaining -= n
			if time.Since(last) >= time.Second || done == total {
				progress(fmt.Sprintf("传输 %d%% · %d/%d B · 第 %d/%d 项", int(100*float64(done)/float64(total)), done, total, i+1, len(env.Entries)))
				last = time.Now()
			}
		}
		f.Close()
		if err != nil {
			return err
		}
	}
	progress("校验与安装")
	return nil
}

func RunAgent(ctx context.Context, path string, in io.Reader, out io.Writer) error {
	raw, err := readRegular(path)
	if err != nil {
		return err
	}
	var p AgentPolicy
	if json.Unmarshal(raw, &p) != nil || !jobPattern.MatchString(p.Name) {
		return errors.New("恢复策略无效")
	}
	raw, err = readRegular(p.Trust)
	if err != nil {
		return err
	}
	var c Config
	if json.Unmarshal(raw, &c) != nil {
		return errors.New("信任配置无效")
	}
	result, err := receive(ctx, p, c.Public, in)
	if err != nil {
		result.State = "failed"
		result.Error = err.Error()
	}
	return json.NewEncoder(out).Encode(result)
}

func receive(ctx context.Context, p AgentPolicy, pub ed25519.PublicKey, in io.Reader) (result DeliveryReport, err error) {
	var n uint32
	if binary.Read(in, binary.BigEndian, &n) != nil || n == 0 || n > indexLimit {
		return result, errors.New("无效的恢复帧")
	}
	raw := make([]byte, n)
	if _, err = io.ReadFull(in, raw); err != nil {
		return result, err
	}
	var e envelope
	if json.Unmarshal(raw, &e) != nil || len(pub) != ed25519.PublicKeySize || !ed25519.Verify(pub, e.message(), e.Signature) {
		return result, errors.New("恢复指令签名无效")
	}
	q := e.Request
	now := time.Now().Unix()
	if !idPattern.MatchString(q.ID) || !idPattern.MatchString(q.Version) || q.Target != p.Name || q.Expires <= now || q.Expires > now+660 || q.Owners && !p.Owners {
		return result, errors.New("计划过期或目标身份不符")
	}
	if q.Policy != "skip" && q.Policy != "rename" && !(q.Policy == "replace" && p.Replace) || q.Operation == "rollback" && q.Policy != "replace" {
		return result, errors.New("无冲突处理权限")
	}
	if err = p.validate(); err != nil {
		return result, err
	}
	work, err := os.Open(p.Work)
	if err != nil {
		return result, err
	}
	defer work.Close()
	if unix.Flock(int(work.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		return result, errors.New("恢复目标忙")
	}
	root, err := os.Open(p.Root)
	if err != nil {
		return result, err
	}
	defer root.Close()
	op := installation{AgentPolicy: p, Delivery: q, root: int(root.Fd()), work: int(work.Fd()), dir: filepath.Join(p.Work, q.ID), result: &result}
	if q.Operation == "rollback" {
		err = op.rollback(ctx)
		return result, err
	}
	if q.Operation != "preview" && q.Operation != "apply" {
		return result, errors.New("未知恢复操作")
	}
	if err = op.plan(ctx, e.Entries); err != nil {
		return result, err
	}
	if q.Operation == "preview" {
		result.State = "preview"
		return result, nil
	}
	if q.Before == "" || q.Before != result.Before {
		return result, errors.New("目标已变化，请重新预览")
	}
	err = op.apply(ctx, in)
	return result, err
}
