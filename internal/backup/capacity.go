package backup

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

var (
	ErrCapacity = errors.New("主池或控制目录空间或 inode 使用率达到 95%，已暂停新备份")
	ErrBudget   = errors.New("预计本次写入会触及主池 95% 上限，已暂停传输")
	ErrMeasure  = errors.New("无法核对主池、控制目录或传输容量，已暂停新备份")
	ErrQuota    = errors.New("存储配额已用尽，请检查服务账号或项目的空间和 inode 配额")
)

type Volume struct {
	Total, Free, Inodes, FreeInodes uint64
	Status, Message                 string
	Filesystem                      string `json:"-"`
}

func CapacityError(err error) error {
	// A user or project can run out of quota while statfs still reports space.
	if errors.Is(err, unix.EDQUOT) {
		return ErrQuota
	}
	for _, e := range []error{ErrCapacity, ErrBudget, ErrMeasure, ErrQuota} {
		if errors.Is(err, e) {
			return e
		}
	}
	return nil
}

type Capacity struct {
	Pool, Control Volume
}
type Health struct {
	Repo            string
	Capacity        Capacity
	Primaries       map[string]Volume `json:",omitempty"`
	WorkDirectories int
	Rsync           bool
	Status          string
}

// Block counts use the filesystem fragment size. Older filesystems may
// report only the preferred I/O size, in which case it is also the unit.
func volumeBytes(st unix.Statfs_t) (total, free uint64, ok bool) {
	unit := int64(st.Frsize)
	if unit == 0 {
		unit = int64(st.Bsize)
	}
	if st.Blocks == 0 || st.Bsize <= 0 || unit <= 0 || st.Blocks > math.MaxUint64/uint64(unit) || st.Bavail > st.Blocks {
		return 0, 0, false
	}
	return st.Blocks * uint64(unit), st.Bavail * uint64(unit), true
}

// At exactly 95% there is no room for another write. Integer division of
// the total avoids multiplying very large filesystems by a percentage.
func volume(st unix.Statfs_t) Volume {
	total, free, ok := volumeBytes(st)
	if !ok || st.Files > 0 && st.Ffree > st.Files {
		return Volume{Status: "unknown", Message: ErrMeasure.Error()}
	}
	v := Volume{Filesystem: fmt.Sprintf("%x-%x-%x", st.Type, st.Fsid.Val[0], st.Fsid.Val[1]), Total: total, Free: free, Inodes: st.Files, FreeInodes: st.Ffree, Status: "ok"}
	var reasons []string
	check := func(label string, free, total uint64) {
		if free <= total/20 {
			v.Status = "blocked"
			reasons = append(reasons, label+"使用率达到 95%")
		} else if free <= total/5 {
			if v.Status == "ok" {
				v.Status = "warning"
			}
			reasons = append(reasons, label+"使用率达到 80%")
		}
	}
	check("空间", v.Free, v.Total)
	if v.Inodes > 0 {
		check("inode ", v.FreeInodes, v.Inodes)
	}
	if v.Status == "blocked" {
		reasons = append(reasons, "暂停新备份")
	}
	v.Message = strings.Join(reasons, "，")
	return v
}

func (s *Store) Capacity() Capacity { return s.PrimaryCapacity(s.writing) }

func (s *Store) PrimaryCapacity(name string) Capacity {
	c := Capacity{Control: s.readVolume(s.state), Pool: volume(unix.Statfs_t{})}
	if s.root(name) != "" && s.checkPrimary(name) == nil {
		c.Pool = s.readVolume(s.root(name))
	}
	return c
}

func (s *Store) AdditionalCapacity() map[string]Volume {
	volumes := make(map[string]Volume, len(s.Primaries))
	for name, p := range s.Primaries {
		if name == "" || name == "default" || s.checkPrimary(name) != nil {
			volumes[name] = volume(unix.Statfs_t{})
			continue
		}
		volumes[name] = s.readVolume(p.Root)
	}
	return volumes
}

func (s *Store) readVolume(path string) Volume {
	var st unix.Statfs_t
	measure := s.statfs
	if measure == nil {
		measure = unix.Statfs
	}
	if measure(path, &st) != nil {
		return volume(unix.Statfs_t{})
	}
	return volume(st)
}

func (c Capacity) Check(bytes, inodes uint64) error {
	for _, v := range []Volume{c.Pool, c.Control} {
		switch v.Status {
		case "ok", "warning":
		case "blocked":
			return ErrCapacity
		default:
			return ErrMeasure
		}
	}
	p := c.Pool
	if bytes >= p.Free-p.Total/20 || p.Inodes > 0 && inodes >= p.FreeInodes-p.Inodes/20 {
		return ErrBudget
	}
	return nil
}

func (c Capacity) Warning() string {
	var msgs []string
	if c.Pool.Message != "" {
		msgs = append(msgs, "主池 · "+c.Pool.Message)
	}
	if c.Control.Message != "" {
		msgs = append(msgs, "控制目录 · "+c.Control.Message)
	}
	return strings.Join(msgs, " / ")
}

// HealthCheck only reads the current paths. It does not open/migrate the
// catalog, acquire the worker lock, repair versions or start a listener.
func HealthCheck(state string) (Health, error) {
	s, err := configuredStore(state)
	if err != nil {
		return Health{}, err
	}
	h := Health{Repo: s.Repo, Capacity: s.Capacity(), Primaries: s.AdditionalCapacity(), Status: "ok"}
	info, err := os.Lstat(filepath.Join(s.state, "catalog.db"))
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return Health{}, errors.New("控制数据库缺失或不可用")
	}
	if h.Capacity.Warning() != "" {
		h.Status = "warning"
	}
	h.Rsync = unix.Access("/usr/bin/rsync", unix.X_OK) == nil
	for _, name := range append(s.PrimaryNames(), "") {
		if name != "" {
			v := h.Primaries[name]
			if v.Status == "warning" {
				h.Status = "warning"
			}
			if err = (Capacity{Pool: v, Control: h.Capacity.Control}).Check(0, 0); err != nil {
				h.Status = "blocked"
				return h, fmt.Errorf("主池 %s: %w", name, err)
			}
		}
		items, err := os.ReadDir(filepath.Join(s.root(name), "work"))
		if err != nil {
			return Health{}, err
		}
		for _, item := range items {
			if item.IsDir() && idPattern.MatchString(item.Name()) {
				h.WorkDirectories++
			}
		}
	}
	if err = h.Capacity.Check(0, 0); err != nil {
		h.Status = "blocked"
		return h, err
	}
	if !h.Rsync {
		h.Status = "blocked"
		return h, errors.New("缺少可执行的 /usr/bin/rsync")
	}
	return h, nil
}

var countPattern = regexp.MustCompile(`(?m)^Number of files: ([0-9]+)(?: \([^\n]*\))?$`)
var bytesPattern = regexp.MustCompile(`(?m)^Total transferred file size: ([0-9]+) bytes$`)

// With --link-dest the transfer size excludes unchanged content. File
// count is a conservative upper bound for new inodes, including links.
func estimate(stats string) (size, files uint64, payload int64, err error) {
	parse := func(re *regexp.Regexp) (uint64, error) {
		m := re.FindAllStringSubmatch(stats, 2)
		if len(m) != 1 {
			return 0, ErrMeasure
		}
		return strconv.ParseUint(m[0][1], 10, 64)
	}
	n, err := parse(countPattern)
	if err != nil || n > (math.MaxUint64-8)/4096 {
		return 0, 0, 0, ErrMeasure
	}
	size, err = parse(bytesPattern)
	if err != nil || size > math.MaxInt64 || size > math.MaxUint64-n*4096 {
		return 0, 0, 0, ErrMeasure
	}
	return size + n*4096, n + 8, int64(size), nil
}

// A metadata-only change can require a local copy of the basis file
// (rsync item code cf) without contributing any transferred bytes.
// Keep only the summary and one bounded line, never a list of paths.
type rsyncEstimate struct {
	pending []byte
	summary bytes.Buffer
	copied  uint64
	invalid bool
}

func (w *rsyncEstimate) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) != 0 && !w.invalid {
		line, rest, complete := bytes.Cut(p, []byte{'\n'})
		if len(w.pending)+len(line) > 4096 {
			w.invalid = true
			break
		}
		w.pending = append(w.pending, line...)
		if !complete {
			break
		}
		line = w.pending
		w.pending = w.pending[:0]
		p = rest
		switch {
		case bytes.HasPrefix(line, []byte("item:cf")):
			code, length, ok := bytes.Cut(line[len("item:"):], []byte{':'})
			size, err := strconv.ParseUint(string(length), 10, 64)
			if !ok || len(code) != 11 || err != nil || size > math.MaxUint64-w.copied {
				w.invalid = true
				break
			}
			w.copied += size
		case bytes.HasPrefix(line, []byte("Number of files:")), bytes.HasPrefix(line, []byte("Total transferred file size:")):
			if w.summary.Len()+len(line)+1 > 4096 {
				w.invalid = true
				break
			}
			w.summary.Write(line)
			w.summary.WriteByte('\n')
		}
	}
	return n, nil
}

func (s *Store) checkEstimate(stats *rsyncEstimate) (int64, error) {
	size, files, payload, err := estimate(stats.summary.String())
	if err != nil || stats.invalid || len(stats.pending) != 0 || stats.copied > math.MaxUint64-size {
		return 0, ErrMeasure
	}
	size += stats.copied
	s.Progress(fmt.Sprintf("预估写入 %d 字节 · 最多约 %d 个 inode", size, files))
	return payload, s.Capacity().Check(size, files)
}
