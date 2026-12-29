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

type limitedError struct{ bytes.Buffer }

func (b *limitedError) Write(p []byte) (int, error) {
	if n := 4096 - b.Len(); n > 0 {
		b.Buffer.Write(p[:min(n, len(p))])
	}
	return len(p), nil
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

func rsyncFailure(err error, stderr string) error {
	// Only classify complete C-locale destination diagnostics. A source name
	// or an SSH banner containing the same phrase is not a quota error.
	quota := ": Disk quota exceeded (" + strconv.Itoa(int(syscall.EDQUOT)) + ")"
	for _, line := range strings.Split(stderr, "\n") {
		if (strings.HasPrefix(line, "rsync: [receiver] ") || strings.HasPrefix(line, "rsync: [generator] ")) &&
			strings.HasSuffix(line, quota) {
			return fmt.Errorf("rsync %w: %w", err, ErrQuota)
		}
	}
	return fmt.Errorf("rsync %w %q", err, stderr)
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
		return rsyncFailure(err, stderr.String())
	}
	return nil
}
