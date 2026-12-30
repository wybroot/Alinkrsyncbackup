package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type Source struct {
	Local, Host, User, Identity, KnownHosts string
	Port                                    int
	Export                                  bool      `json:",omitempty"`
	Database                                *Database `json:",omitempty"`
	Windows                                 string    `json:",omitempty"`
	SMB                                     string    `json:",omitempty"`
	VM                                      string    `json:",omitempty"`
}

var sshName = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9._-]*$")
var sshFile = regexp.MustCompile("^/[a-zA-Z0-9_./-]+$")

// Keep a silent but responsive peer connected while detecting a lost host
// even after the payload has been sent and only the receipt is outstanding.
func sshOptions(identity, knownHosts string) []string {
	return []string{
		"-F", "/dev/null", "-i", identity,
		"-oBatchMode=yes", "-oIdentitiesOnly=yes", "-oIdentityAgent=none",
		"-oStrictHostKeyChecking=yes", "-oUpdateHostKeys=no", "-oGlobalKnownHostsFile=/dev/null",
		"-oUserKnownHostsFile=" + knownHosts, "-oClearAllForwardings=yes",
		"-oConnectTimeout=10", "-oServerAliveInterval=15", "-oServerAliveCountMax=3",
	}
}

func sshCommand(user string, port int, identity, knownHosts string) []string {
	return append(sshOptions(identity, knownHosts), "-p", strconv.Itoa(port), "-l", user)
}

func (s *Store) source(src Source) (string, []string, error) {
	if err := src.ValidateVM(); err != nil {
		return "", nil, err
	}
	if err := src.ValidateWindows(); err != nil {
		return "", nil, err
	}
	if d := src.Database; d != nil {
		if err := s.validateDatabase(src); err != nil {
			return "", nil, err
		}
		return fmt.Sprintf("database:%s:%s:%d/%s", d.Engine, d.Host, d.Port, d.Name), nil, nil
	}
	if src.Local != "" {
		if src.Host != "" || src.User != "" || src.Identity != "" || src.KnownHosts != "" {
			return "", nil, errors.New("请只指定一种数据源")
		}
		p, err := canonical(src.Local)
		if err != nil {
			return "", nil, err
		}
		st, err := os.Stat(p)
		if err != nil {
			return "", nil, err
		}
		if !st.IsDir() || s.overlapsPrimary(p) || overlap(p, s.state) {
			return "", nil, errors.New("源必须是独立于控制目录和存储池的目录")
		}
		if src.VM != "" {
			if p != src.Local {
				return "", nil, ErrVM
			}
			return p + "/", []string{"--sparse", "--no-owner", "--no-group", "--chmod=Du=rwx,Dgo=,Fu=rw,Fgo="}, nil
		}
		if src.Windows != "" {
			if p != src.Local {
				return "", nil, ErrWinUnsafe
			}
			if src.SMB != "" {
				if _, err = src.mountID(); err != nil {
					return "", nil, err
				}
			}
			return p + "/", []string{"--no-owner", "--no-group", "--chmod=Du=rwx,Dgo=,Fu=rw,Fgo="}, nil
		}
		return p + "/", nil, nil
	}
	if !sshName.MatchString(src.Host) || !sshName.MatchString(src.User) || src.Port < 1 || src.Port > 65535 {
		return "", nil, errors.New("SSH 主机、用户或端口无效")
	}
	for _, p := range []string{src.Identity, src.KnownHosts} {
		if !sshFile.MatchString(p) {
			return "", nil, errors.New("SSH 密钥及 known_hosts 需要不含空格的绝对路径")
		}
		info, err := os.Lstat(p)
		if err != nil {
			return "", nil, err
		}
		if !info.Mode().IsRegular() || info.Size() == 0 {
			return "", nil, errors.New("无效 SSH 文件")
		}
	}
	args := append([]string{"/usr/bin/ssh"}, sshCommand(src.User, src.Port, src.Identity, src.KnownHosts)...)
	shell := strings.Join(args, " ")
	return src.Host + ":./", []string{"--fake-super", "-e", shell}, nil
}

func (s *Store) ValidateSource(src Source) error {
	_, _, err := s.source(src)
	return err
}

// Probe checks the configured root with the same SSH policy as a backup.
func (s *Store) Probe(ctx context.Context, src Source) error {
	source, flags, err := s.source(src)
	if err != nil {
		return err
	}
	if src.Database != nil {
		_, err = s.inspectDB(ctx, *src.Database)
		return err
	}
	args := append([]string{"--list-only", "--no-recursive", "--timeout=15"}, flags...)
	return runRsync(ctx, append(args, "--", source), nil)
}

// Avoid returning untrusted filenames and remote banners to the terminal.
type progressWriter struct {
	pending []byte
	total   int64
	meter   StageProgress
	emit    func(string)
}

// --no-human-readable and LC_ALL=C keep the byte counter numeric.
var progressLine = regexp.MustCompile(`^[[:space:]]*([0-9]+)B?[[:space:]]+[0-9]{1,3}%[[:space:]]`)

func (w *progressWriter) Write(p []byte) (int, error) {
	for _, b := range p {
		if b == '\r' || b == '\n' {
			w.pending = w.pending[:0]
			continue
		}
		if len(w.pending) >= 256 {
			continue
		}
		w.pending = append(w.pending, b)
		// rsync starts a line with CR but may not terminate it until the
		// next update. Publish as soon as the numeric prefix is complete.
		if (b != ' ' && b != '\t') || len(w.pending) < 2 || w.pending[len(w.pending)-2] != '%' {
			continue
		}
		m := progressLine.FindSubmatch(w.pending)
		if m == nil {
			continue
		}
		n, err := strconv.ParseInt(string(m[1]), 10, 64)
		if err != nil {
			continue
		}
		line := w.meter.Update(CopyProgress{Phase: "传输", Done: n, Total: w.total}, time.Now())
		if line != "" {
			w.emit(line)
		}
	}
	return len(p), nil
}

// Keep only fixed diagnostics used by the transfer and retry classifiers.
// Remote banners and filenames must not be copied to errors or the catalog.
var transferMarkers = []string{
	"Host key verification failed", "REMOTE HOST IDENTIFICATION HAS CHANGED",
	"Permission denied (publickey", "Permission denied", "Load key ", "Bad permissions",
	"UNPROTECTED PRIVATE KEY FILE", "invalid format", "read-only",
	"timeout in data send/receive", "Connection timed out", "Connection timeout",
	"Timeout, server", "timed out during banner exchange", "Could not resolve hostname",
	"Name or service not known", "Temporary failure in name resolution", "No route to host",
	"Connection refused", "Network is unreachable", "Connection reset by peer",
	"rsync: not found", "rsync: command not found", "protocol version mismatch",
	"unknown option", "unrecognized option", "change_dir", "unable to chdir to restricted dir",
	"opendir", "link_stat",
}

var quotaSuffix = ": Disk quota exceeded (" + strconv.Itoa(int(syscall.EDQUOT)) + ")"

// Do not embed bytes.Buffer: io.Copy can use its promoted ReadFrom and
// bypass Write. Keep a bounded window even for a single unterminated line.
type limitedError struct {
	window                        [4096]byte
	n                             int
	continued, destination, quota bool
	markers                       []string
	missing                       string
	notFound                      bool
}

func (b *limitedError) scan(end bool) {
	line := string(b.window[:b.n])
	if !b.continued {
		b.destination = strings.HasPrefix(line, "rsync: [receiver] ") || strings.HasPrefix(line, "rsync: [generator] ")
	}
	if end && b.destination && strings.HasSuffix(line, quotaSuffix) {
		b.quota = true
	}
	if b.missing != "" && strings.Contains(line, b.missing) {
		b.notFound = true
	}
	for _, marker := range transferMarkers {
		if strings.Contains(line, marker) && !slices.Contains(b.markers, marker) {
			b.markers = append(b.markers, marker)
		}
	}
}

func (b *limitedError) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		if b.n == len(b.window) {
			b.scan(false)
			// Preserve markers split across chunks, without joining lines.
			overlap := 64
			// A long SFTP object name should not turn every subsequent
			// byte into a full scan. Carry only a possible partial match.
			if len(b.missing) > overlap && !b.notFound {
				if start := bytes.LastIndex(b.window[:], []byte(`File "`)); start > 0 && strings.HasPrefix(b.missing, string(b.window[start:])) {
					overlap = max(overlap, b.n-start)
				}
			}
			b.n = copy(b.window[:], b.window[b.n-overlap:])
			b.continued = true
		}
		part := p[:min(len(p), len(b.window)-b.n)]
		end := bytes.IndexByte(part, '\n')
		if end >= 0 {
			part = part[:end]
		}
		b.n += copy(b.window[b.n:], part)
		p = p[len(part):]
		if end >= 0 {
			b.scan(true)
			b.n, b.continued = 0, false
			p = p[1:]
		}
	}
	return total, nil
}

func (b *limitedError) finish() {
	if b.n > 0 {
		b.scan(true)
		b.n = 0
	}
}

func (b *limitedError) hostKeyFailure() bool {
	b.finish()
	return slices.Contains(b.markers, "Host key verification failed") || slices.Contains(b.markers, "REMOTE HOST IDENTIFICATION HAS CHANGED")
}

func (s *Store) transfer(ctx context.Context, source string, flags []string, basis, tree string) error {
	args := []string{"-rlptog", "--numeric-ids", "--checksum", "--modify-window=-1", "--one-file-system", "--timeout=300", "--stats"}
	if strings.HasPrefix(source, "/") && !slices.Contains(flags, "--no-owner") {
		// Keep fake-super on the receiver only. In local mode rsync 3.2.8
		// can lose its destination argument with -M--fake-super. Start a
		// local sender over pipes instead. The fixed dummy host becomes
		// sh's $0. File names are sent over the pipe, never as shell code.
		source = "local:" + source
		args = append(args, "--whole-file", "--fake-super", "--secluded-args",
			"--rsync-path=/usr/bin/rsync", "-e", `/bin/sh -c 'exec "$@"'`)
	}
	args = append(args, flags...)
	if basis != "" {
		args = append(args, "--link-dest="+basis)
	}
	s.Progress("估算传输容量")
	var stats rsyncEstimate
	dry := append(args, "--dry-run", "--no-human-readable")
	if basis != "" {
		dry = append(dry, "--out-format=item:%i:%l")
	}
	if err := runRsync(ctx, append(dry, "--", source, tree+"/"), &stats); err != nil {
		return err
	}
	total, err := s.checkEstimate(&stats)
	if err != nil {
		return err
	}
	s.Progress("传输")
	if rate := bandwidth(ctx); rate > 0 {
		args = append(args, "--bwlimit="+strconv.Itoa(rate))
	}
	args = append(args, "--info=progress2", "--no-human-readable", "--", source, tree+"/")
	return runRsync(ctx, args, &progressWriter{emit: s.Progress, total: total, meter: StageProgress{phase: "传输", started: time.Now()}})
}

func CheckRsync(ctx context.Context) error {
	return runRsync(ctx, []string{"--version"}, nil)
}

type rsyncObserverKey struct{}

// ObserveRsync reports actual process exit codes. A signal, launch failure or
// cancellation without an exit code must never be presented as exit zero.
func ObserveRsync(ctx context.Context, emit func(stage string, code int)) context.Context {
	return context.WithValue(ctx, rsyncObserverKey{}, emit)
}

func (b *limitedError) rsyncFailure(err error) error {
	b.finish()
	if b.quota {
		return fmt.Errorf("rsync %w: %w", err, ErrQuota)
	}
	if len(b.markers) == 0 {
		return fmt.Errorf("rsync %w", err)
	}
	return fmt.Errorf("rsync %w: %s", err, strings.Join(b.markers, "; "))
}

func runRsync(ctx context.Context, args []string, progress io.Writer) error {
	cmd := exec.CommandContext(ctx, "/usr/bin/rsync", args...)
	cmd.Env = []string{"LC_ALL=C", "PATH=/usr/bin:/bin"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	if progress != nil {
		cmd.Stdout = progress
	}
	var stderr limitedError
	cmd.Stderr = &stderr
	err := cmd.Run()
	if emit, ok := ctx.Value(rsyncObserverKey{}).(func(string, int)); ok && emit != nil && cmd.ProcessState != nil && cmd.ProcessState.ExitCode() >= 0 {
		stage := "transfer"
		for _, arg := range args {
			if arg == "--" {
				break
			}
			if arg == "--dry-run" {
				stage = "estimate"
				break
			}
		}
		emit(stage, cmd.ProcessState.ExitCode())
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return stderr.rsyncFailure(err)
	}
	return nil
}
