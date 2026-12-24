package backup

import (
	"alinkbackup/internal/winbatch"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

var ErrSMB = errors.New("Windows 共享未只读挂载、来源不符或挂载已变化")
var ErrWinTicket = winbatch.ErrTicket
var ErrWinManifest = winbatch.ErrManifest
var ErrWinChanged = winbatch.ErrChanged
var ErrWinUnsafe = winbatch.ErrUnsafe

func (src Source) ValidateWindows() error {
	if src.Windows == "" && src.SMB == "" {
		return nil
	}
	if !winbatch.ValidName(src.Windows) || src.Export || src.Database != nil || !filepath.IsAbs(src.Local) || filepath.Clean(src.Local) != src.Local || src.Host != "" || src.User != "" || src.Identity != "" || src.KnownHosts != "" {
		return errors.New("Windows 来源需单独配置主机名与本地绝对路径")
	}
	if src.SMB != "" {
		pair := strings.Split(strings.TrimPrefix(src.SMB, "//"), "/")
		if !strings.HasPrefix(src.SMB, "//") || len(pair) != 2 || !strings.EqualFold(pair[0], src.Windows) || pair[1] == "" || strings.ContainsAny(src.SMB+src.Local, " \t\n\\") {
			return ErrSMB
		}
	}
	return nil
}

func readonlySMB(data, mount, share, id string) bool {
	if !matchesMount(data, mount, share, id) {
		return false
	}
	for _, line := range strings.Split(data, "\n") {
		pre, post, ok := strings.Cut(line, " - ")
		a, b := strings.Fields(pre), strings.Fields(post)
		if ok && len(a) >= 6 && len(b) >= 2 && a[0] == id && a[3] == "/" && a[4] == mount &&
			(b[0] == "cifs" || b[0] == "smb3") && strings.Contains(","+a[5]+",", ",ro,") {
			return true
		}
	}
	return false
}

func (src Source) mountID() (string, error) {
	var st unix.Statx_t
	if unix.Statx(unix.AT_FDCWD, src.Local, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID, &st) != nil || st.Mask&unix.STATX_MNT_ID == 0 {
		return "", ErrSMB
	}
	data, err := os.ReadFile("/proc/self/mountinfo")
	id := strconv.FormatUint(st.Mnt_id, 10)
	if err != nil || !readonlySMB(string(data), src.Local, src.SMB, id) {
		return "", ErrSMB
	}
	return id, nil
}

func grantPath(state, job string) string { return filepath.Join(state, "win-grant-"+job+".json") }

// Issuance replaces only a public grant. It can run while serve holds the pool lock.
func IssueWindowsTicket(state, job, host, to string) (winbatch.Grant, error) {
	var empty winbatch.Grant
	ticket, err := winbatch.Issue(job, host, time.Now())
	if err != nil {
		return empty, err
	}
	p, err := canonical(state)
	if err != nil || checkDir(p) != nil {
		return empty, ErrWinTicket
	}
	raw, err := readRegular(filepath.Join(p, "config.json"))
	var cfg Config
	if err != nil || json.Unmarshal(raw, &cfg) != nil || !idPattern.MatchString(cfg.Repo) || !filepath.IsAbs(cfg.Pool) {
		return empty, ErrWinTicket
	}
	dst, err := canonical(to)
	if err != nil || !filepath.IsAbs(to) || to != dst || overlap(dst, p) || cfg.overlapsPrimary(dst) || checkDir(filepath.Dir(dst)) != nil {
		return empty, errors.New("凭证需写入控制目录和存储池之外的私有目录，使用新的绝对路径")
	}
	secret, err := json.Marshal(ticket)
	if err != nil {
		return empty, err
	}
	pub, err := json.Marshal(ticket.Grant)
	if err != nil {
		return empty, err
	}
	tmp := filepath.Join(p, ".grant-"+ticket.ID)
	if err = writeNew(tmp, pub); err != nil {
		return empty, err
	}
	defer os.Remove(tmp)
	if err = writeNew(dst, secret); err != nil {
		return empty, err
	}
	if err = os.Rename(tmp, grantPath(p, job)); err != nil {
		return empty, err
	}
	return ticket.Grant, syncDir(p)
}

func (s *Store) pullSMB(ctx context.Context, src Source, job, id, tree, basis string, mountID func() (string, error)) (winbatch.Manifest, error) {
	mount, err := mountID()
	if err != nil {
		return winbatch.Manifest{}, err
	}
	s.Progress("核对 SMB 源文件")
	m, err := winbatch.Inspect(ctx, src.Local, job, src.Windows, id)
	if err != nil {
		return m, err
	}
	if err = os.Mkdir(tree, 0700); err != nil {
		return m, err
	}
	if basis != "" {
		basis = filepath.Join(basis, "files")
	}
	flags := []string{"--no-owner", "--no-group", "--chmod=Du=rwx,Dgo=,Fu=rw,Fgo="}
	if err = s.transfer(ctx, src.Local+"/", flags, basis, filepath.Join(tree, "files")); err != nil {
		return m, err
	}
	s.Progress("复核 SMB 源文件")
	if err = m.Check(ctx, src.Local); err != nil {
		return m, err
	}
	if current, err := mountID(); err != nil || current != mount {
		return m, ErrSMB
	}
	_, err = m.Write(tree)
	return m, err
}

func (s *Store) checkWindows(tree, job string, src Source, entries []Entry, m winbatch.Manifest) (*Batch, error) {
	byName := make(map[string]Entry, len(entries))
	for _, e := range entries {
		byName[string(e.Path)] = e
	}
	ready := byName["ready.json"]
	if ready.Mode&unix.S_IFMT != unix.S_IFREG || ready.Size > winbatch.MaxManifest || byName["files"].Mode&unix.S_IFMT != unix.S_IFDIR {
		return nil, ErrIncomplete
	}
	data, err := readRegular(filepath.Join(tree, "ready.json"))
	if err != nil || digest(data) != ready.SHA256 {
		return nil, ErrIncomplete
	}
	now := time.Now()
	tool := "alinkwindows"
	if src.SMB == "" {
		raw, err := readRegular(grantPath(s.state, job))
		var g winbatch.Grant
		if err != nil || json.Unmarshal(raw, &g) != nil {
			return nil, ErrWinTicket
		}
		m, err = winbatch.Authenticate(data, g, job, src.Windows, now)
		if err != nil {
			return nil, err
		}
	} else {
		tool = "rsync-smb"
		expected, err := json.Marshal(m)
		if err != nil || digest(expected) != ready.SHA256 {
			return nil, ErrMismatch
		}
	}
	if len(entries) != len(m.Items)+2 {
		return nil, ErrMismatch
	}
	for _, item := range m.Items {
		e, ok := byName["files/"+item.Path]
		if !ok {
			return nil, ErrMismatch
		}
		if item.Directory {
			if e.Mode&unix.S_IFMT != unix.S_IFDIR {
				return nil, ErrMismatch
			}
		} else if e.Mode&unix.S_IFMT != unix.S_IFREG || item.Bytes != e.Size || item.SHA256 != e.SHA256 {
			return nil, ErrMismatch
		}
	}
	if m.Started.After(now) || now.Sub(m.Started) > 26*time.Hour {
		return nil, ErrExpired
	}
	b := Batch{ID: m.ID, Tool: tool, Windows: m.Host, ManifestSHA256: ready.SHA256}
	return s.freshBatch(job, b, m.Started)
}

func (src Source) windowsIdentity() string {
	return fmt.Sprintf("windows:%s:%s:%s", src.Windows, src.SMB, src.Local)
}
