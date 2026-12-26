package backup

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

type Primary struct{ Root, ID string }

var (
	errWritePrimary    = errors.New("备份目标主池不可用，请检查挂载、权限和存储池标识")
	errBaselinePrimary = errors.New("上一份可用版本所在主池不可用，请恢复该池后再备份")
	errReconcilePools  = errors.New("存在待核对的发布或清理记录，请确认全部主池在线并检查核对结果")
)

// PrimaryFailure exposes only fixed messages, never mount paths or markers.
func PrimaryFailure(err error) error {
	for _, e := range []error{errWritePrimary, errBaselinePrimary, errReconcilePools} {
		if errors.Is(err, e) {
			return e
		}
	}
	return nil
}

func (c Config) overlapsPrimary(path string) bool {
	if overlap(path, c.Pool) {
		return true
	}
	for _, p := range c.Primaries {
		if overlap(path, p.Root) {
			return true
		}
	}
	return false
}

func (s *Store) PrimaryNames() []string {
	names := []string{}
	for name := range s.Primaries {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (s *Store) root(name string) string {
	if name == "" {
		return s.Pool
	}
	return s.Primaries[name].Root
}

func (s *Store) location(id string) string {
	if s.locations != nil {
		if name, ok := s.locations.Load(id); ok {
			return name.(string)
		}
	}
	return ""
}

func (s *Store) checkPrimary(name string) error {
	root := s.root(name)
	want := s.Repo
	lock := s.lock
	if name != "" {
		p, ok := s.Primaries[name]
		if !ok || !jobPattern.MatchString(name) || !idPattern.MatchString(p.ID) || !filepath.IsAbs(root) || overlap(root, s.state) || overlap(root, s.Pool) {
			return errors.New("主池未登记或配置无效")
		}
		for other, v := range s.Primaries {
			if other != name && (v.ID == p.ID || overlap(v.Root, root)) {
				return errors.New("主池重复或目录重叠")
			}
		}
		want = s.Repo + " " + p.ID
		lock = s.primaryLocks[name]
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil || real != root {
		return errors.New("主池路径不可用或含符号链接")
	}
	for _, path := range []string{root, filepath.Join(root, "work"), filepath.Join(root, "snapshots")} {
		if err := checkDir(path); err != nil {
			return err
		}
	}
	marker, err := readRegular(filepath.Join(root, "repository.id"))
	if err != nil || string(marker) != want {
		return errors.New("存储池标识不匹配")
	}
	if lock != nil {
		prior, err := lock.Stat()
		if err != nil {
			return err
		}
		current, err := os.Stat(root)
		if err != nil {
			return err
		}
		if !os.SameFile(prior, current) {
			return errors.New("运行期间存储池已变更")
		}
	}
	return nil
}

func (s *Store) checkPool() error {
	if err := s.checkPrimary(""); err != nil {
		return err
	}
	for name := range s.Primaries {
		if name == "" || name == "default" {
			return errors.New("无效主池名称")
		}
		if err := s.checkPrimary(name); err != nil {
			return fmt.Errorf("主池 %s: %w", name, err)
		}
	}
	return nil
}

func (s *Store) closeLocks() {
	for _, lock := range s.primaryLocks {
		lock.Close()
	}
	s.lock.Close()
}

func (s *Store) loadPrimaries() error {
	s.primaryLocks = map[string]*os.File{}
	for _, name := range s.PrimaryNames() {
		f, err := os.Open(s.root(name))
		if err != nil {
			return err
		}
		s.primaryLocks[name] = f
		if err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			return fmt.Errorf("主池 %s 无法独占加锁: %w", name, err)
		}
	}
	if err := s.checkPool(); err != nil {
		return err
	}
	rows, err := s.db.Query("SELECT id,name,pool FROM primary_locations")
	if err != nil {
		return err
	}
	s.locations = &sync.Map{}
	for _, r := range rows {
		p, ok := s.Primaries[r[1]]
		if !ok || p.ID != r[2] {
			return errors.New("历史主池配置缺失或已被替换")
		}
		s.locations.Store(r[0], r[1])
	}
	return nil
}

// Local batch jobs store a typed identity. Only strip the fixed prefix,
// since colons are legal in the local path itself.
func localJobRoot(identity string) string {
	switch {
	case strings.HasPrefix(identity, "export:"):
		identity = strings.TrimPrefix(identity, "export:")
	case strings.HasPrefix(identity, "vm:"):
		_, identity, _ = strings.Cut(strings.TrimPrefix(identity, "vm:"), ":")
	case strings.HasPrefix(identity, "windows:"):
		_, rest, _ := strings.Cut(strings.TrimPrefix(identity, "windows:"), ":")
		// The share component may contain a colon. Its last slash is
		// the share separator, followed by the local path delimiter.
		if strings.HasPrefix(rest, "//") {
			_, rest, _ = strings.Cut(rest[2:], "/")
		}
		_, path, ok := strings.Cut(rest, ":/")
		if !ok {
			return ""
		}
		identity = "/" + path
	}
	if filepath.IsAbs(identity) {
		return filepath.Clean(identity)
	}
	return ""
}

// AddPrimary is an offline operation. The existing pool lock serializes
// configuration changes. A partially initialized root is never reused.
func AddPrimary(state, name, root string) error {
	return AddPrimaryChecked(state, name, root, nil)
}

// AddPrimaryChecked also checks service configuration under the pool lock,
// before writing anything into the proposed pool.
func AddPrimaryChecked(state, name, root string, check func(*Store) error) error {
	s, err := Open(state)
	if err != nil {
		return err
	}
	defer s.Close()
	if _, err = s.signer(); err != nil {
		return err
	}
	if !jobPattern.MatchString(name) || name == "default" || s.root(name) != "" {
		return errors.New("请使用新的主池名称，default 为保留名称")
	}
	real, err := canonical(root)
	if err != nil || real != root || !filepath.IsAbs(root) || s.overlapsPrimary(root) || overlap(root, s.state) {
		return errors.New("主池需要独立的规范绝对路径")
	}
	rows, err := s.db.Query("SELECT DISTINCT source FROM jobs")
	if err != nil {
		return err
	}
	for _, row := range rows {
		if source := localJobRoot(row[0]); source != "" && overlap(root, source) {
			return errors.New("主池不能与已登记的备份源重叠")
		}
	}
	if check != nil {
		if err = check(s); err != nil {
			return err
		}
	}
	if err = os.Mkdir(root, 0700); err != nil {
		return fmt.Errorf("请提供尚不存在的主池目录: %w", err)
	}
	for _, d := range []string{"work", "snapshots"} {
		if err = os.Mkdir(filepath.Join(root, d), 0700); err != nil {
			return err
		}
	}
	p := Primary{root, newID()}
	if err = writeNew(filepath.Join(root, "repository.id"), []byte(s.Repo+" "+p.ID)); err != nil {
		return err
	}
	if err = syncDir(root); err != nil {
		return err
	}
	if err = syncDir(filepath.Dir(root)); err != nil {
		return err
	}
	if s.Primaries == nil {
		s.Primaries = map[string]Primary{}
	}
	s.Primaries[name] = p
	if err = s.checkPool(); err != nil {
		return err
	}
	raw, err := json.Marshal(s.Config)
	if err != nil {
		return err
	}
	tmp := filepath.Join(s.state, ".config-"+newID())
	if err = writeNew(tmp, raw); err != nil {
		return err
	}
	if err = os.Rename(tmp, filepath.Join(s.state, "config.json")); err != nil {
		return err
	}
	return syncDir(s.state)
}
