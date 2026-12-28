package backup

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

//go:embed s3.py
var s3Helper string

var (
	ErrSFTPUpload    = errors.New("SFTP 上传失败，请检查连接、写入权限、可用空间和账号配额")
	ErrSFTPPending   = errors.New("SFTP 上传失败，未能确认临时文件已清理，请检查远端连接及可用空间")
	ErrSFTPHostKey   = errors.New("SFTP 主机密钥核对失败")
	ErrS3Throttle    = errors.New("S3 请求受限，请降低并发或稍后重试")
	ErrS3Denied      = errors.New("S3 拒绝访问，请检查凭证和桶授权")
	ErrS3Unavailable = errors.New("S3 服务暂时不可用，请稍后重试")
	ErrS3Transport   = errors.New("S3 客户端请求失败，请检查连接、证书及数据传输")
)

// RemoteFailure returns a public message without paths or vendor diagnostics.
func RemoteFailure(err error) error {
	for _, kind := range []error{ErrSFTPHostKey, ErrSFTPPending, ErrSFTPSync, ErrS3Throttle, ErrS3Denied, ErrS3Unavailable, ErrS3Transport} {
		if errors.Is(err, kind) {
			return kind
		}
	}
	var message error
	switch {
	case errors.Is(err, ErrSFTPUpload):
		message = ErrSFTPUpload
	case CapacityError(err) == ErrQuota:
		message = ErrQuota
	case errors.Is(err, syscall.ENOSPC):
		message = errors.New("目标空间或 inode 不足")
	default:
		return nil
	}
	var part *partWriteError
	if errors.As(err, &part) {
		return fmt.Errorf("分卷 %d 写入失败，%w", part.number, message)
	}
	return message
}

var prefixPattern = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_./-]*$")

// ValidSSH checks the syntax of a server-side SSH connection without opening it.
func ValidSSH(host string, port int, user, identity, knownHosts string) bool {
	return sshName.MatchString(host) && sshName.MatchString(user) && port > 0 && port <= 65535 && sshFile.MatchString(identity) && sshFile.MatchString(knownHosts)
}

func (t Target) validateRemote() error {
	if t.Driver == "sftp" && ValidSSH(t.Host, t.Port, t.User, t.Identity, t.KnownHosts) && sshFile.MatchString(t.Root) && t.Root != "/" && filepath.Clean(t.Root) == t.Root {
		return nil
	}
	if t.Driver == "s3" {
		u, err := url.Parse(t.Endpoint)
		if err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.RawQuery == "" && u.Fragment == "" && u.Path == "" && sshName.MatchString(t.Bucket) && prefixPattern.MatchString(t.Root) && filepath.Clean(t.Root) == t.Root && sshName.MatchString(t.Region) && filepath.IsAbs(t.Credentials) {
			return nil
		}
	}
	return errors.New("远程池配置无效")
}

type remoteObjects struct {
	until  int64
	proof  *lockProof
	ctx    context.Context
	target Target
	args   []string
}

func (t Target) remote(ctx context.Context) (objects, error) {
	if err := t.validateRemote(); err != nil {
		return nil, err
	}
	r := &remoteObjects{ctx: ctx, target: t}
	if t.ObjectLockMode != "" {
		r.until = time.Now().Unix() + int64(t.ObjectLockDays)*86400
	}
	if t.Driver == "sftp" {
		// Preserve SSH errors in the bounded private buffer for classification.
		r.args = append(sshOptions(t.Identity, t.KnownHosts), "-N", "-oLogLevel=ERROR", "-b", "-", "-P", strconv.Itoa(t.Port), t.User+"@"+t.Host)
	}
	return r, nil
}
func (r *remoteObjects) close() {}
func (r *remoteObjects) dropProbe(key string) error {
	if !strings.HasPrefix(key, "probe-") {
		return errors.New("仅允许删除探测对象")
	}
	_, err := r.run("delete", key, nil, 0)
	return err
}
func (r *remoteObjects) get(key string, max int64) ([]byte, error) {
	if r.proof != nil && key != marker {
		raw, err := r.run("get-locked", key, nil, max)
		if err != nil {
			return nil, err
		}
		if len(raw) < 8 {
			return nil, ErrObjectLock
		}
		r.proof.observe(int64(binary.BigEndian.Uint64(raw)))
		return raw[8:], nil
	}
	return r.run("get", key, nil, max)
}
func (r *remoteObjects) put(key string, data []byte) error {
	_, err := r.run("put", key, data, 0)
	return err
}

type listingBuffer struct {
	buf *bytes.Buffer
	max int64
}

func (w listingBuffer) Write(p []byte) (int, error) {
	if int64(w.buf.Len()+len(p)) > w.max {
		return 0, errors.New("副本目录列表超过上限")
	}
	return w.buf.Write(p)
}

func (r *remoteObjects) run(op, key string, data []byte, max int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(r.ctx, 5*time.Minute)
	defer cancel()
	var cmd *exec.Cmd
	var result bytes.Buffer
	var local, pending string
	if r.target.Driver == "s3" {
		config, _ := json.Marshal(struct {
			Target
			LockUntil int64
		}{r.target, r.until})
		cmd = exec.CommandContext(ctx, "/usr/bin/python3", "-I", "-c", s3Helper, op, key, strconv.FormatInt(max, 10))
		cmd.Stdin = bytes.NewReader(append(append(config, '\n'), data...))
		cmd.Stdout = &result
	} else {
		dir, err := os.MkdirTemp("", ".alink-sftp-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(dir)
		local = filepath.Join(dir, "data")
		if !sshFile.MatchString(local) {
			return nil, errors.New("SFTP 临时路径需使用简单绝对路径")
		}
		object := r.target.Root + "/" + key
		var batch string
		switch op {
		case "list":
			batch = "@cd " + r.target.Root + "\n@ls -1"
		case "put":
			if err := writeNew(local, data); err != nil {
				return nil, err
			}
			pending = ".pending-" + newID()
			tmp := r.target.Root + "/" + pending
			// The hardlink extension publishes without replacing any existing key.
			batch = "put -f " + local + " " + tmp + "\nln " + tmp + " " + object + "\nrm " + tmp
		case "get":
			batch = "get " + object + " " + local
		case "delete":
			batch = "rm " + object
		}
		cmd = exec.CommandContext(ctx, "/usr/bin/sftp", r.args...)
		cmd.Stdin = strings.NewReader(batch + "\n")
	}
	if op == "list" {
		cmd.Stdout = listingBuffer{&result, max}
	}
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "AWS_EC2_METADATA_DISABLED=true"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	var stderr limitedError
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if pending != "" && cmd.ProcessState != nil && ctx.Err() == nil && !strings.Contains(stderr.String(), "Host key verification failed") {
			// The failed batch may have stopped before its final rm. Only
			// remove this attempt's private name, never the published link.
			cleanup, stop := context.WithTimeout(ctx, 5*time.Second)
			retry := *r
			retry.ctx = cleanup
			_, cleanupErr := retry.run("delete", pending, nil, 0)
			clean := cleanupErr == nil || cleanup.Err() == nil && r.target.pendingAbsent(cleanup, pending)
			stop()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if !clean {
				return nil, errors.Join(ErrSFTPPending, err)
			}
			return nil, errors.Join(ErrSFTPUpload, err)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if op == "put" && r.target.Driver == "s3" && cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 45 {
			return nil, os.ErrExist
		}
		if r.target.Driver == "s3" && cmd.ProcessState != nil {
			switch cmd.ProcessState.ExitCode() {
			case 46:
				return nil, ErrObjectLock
			case 47:
				return nil, ErrS3Throttle
			case 48:
				return nil, ErrS3Denied
			case 49:
				return nil, ErrS3Unavailable
			case 50:
				return nil, ErrS3Transport
			}
		}
		if (op == "get" || op == "get-locked") && (r.target.Driver == "s3" && cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 44 || r.target.Driver == "sftp" && strings.Contains(stderr.String(), "File \""+r.target.Root+"/"+key+"\" not found.")) {
			return nil, os.ErrNotExist
		}
		if r.target.Driver == "sftp" && strings.Contains(stderr.String(), "Host key verification failed") {
			return nil, ErrSFTPHostKey
		}
		return nil, fmt.Errorf("%s %s 失败: %w", r.target.Driver, op, err)
	}
	if op == "get" && local != "" {
		f, err := os.Open(local)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		return readBounded(f, max)
	}
	return result.Bytes(), nil
}
