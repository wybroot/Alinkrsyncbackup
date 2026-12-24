package backup

import (
	"alinkbackup/internal/catalog"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

type Config struct {
	Pool      string
	Repo      string
	Public    []byte
	Primaries map[string]Primary `json:",omitempty"`
}

type Store struct {
	Config
	primaryLocks map[string]*os.File
	locations    *sync.Map
	writing      string
	clientDir    string
	browse       manifestIndex
	state        string
	lock         *os.File
	statfs       func(string, *unix.Statfs_t) error
	db           *catalog.DB
	Progress     func(string)
}

var idPattern = regexp.MustCompile("^[0-9a-f]{32}$")
var jobPattern = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$")

func newID() string { var b [16]byte; rand.Read(b[:]); return hex.EncodeToString(b[:]) }

func canonical(path string) (string, error) {
	if path == "" {
		return "", errors.New("路径不能为空")
	}
	p, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil && errors.Is(err, os.ErrNotExist) {
		parent, err := filepath.EvalSymlinks(filepath.Dir(p))
		if err != nil {
			return "", err
		}
		return filepath.Join(parent, filepath.Base(p)), nil
	}
	return real, err
}

func overlap(a, b string) bool {
	return a == b || a == "/" || b == "/" || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func writeNew(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

func syncDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func checkDir(p string) error {
	info, err := os.Lstat(p)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("需要私有目录 (0700) %s", p)
	}
	return nil
}

func Init(state, pool string) error {
	state, err := canonical(state)
	if err != nil {
		return err
	}
	pool, err = canonical(pool)
	if err != nil {
		return err
	}
	if overlap(state, pool) {
		return errors.New("控制目录与存储池必须互相独立")
	}
	for _, p := range []string{state, pool} {
		if err := os.Mkdir(p, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if err := checkDir(p); err != nil {
			return err
		}
		items, err := os.ReadDir(p)
		if err != nil {
			return err
		}
		if len(items) != 0 {
			return fmt.Errorf("目录必须为空 %s", p)
		}
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	cfg := Config{Pool: pool, Repo: newID(), Public: pub}
	data, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	if err = writeNew(filepath.Join(state, "signing.key"), priv.Seed()); err != nil {
		return err
	}
	for _, dir := range []string{"work", "snapshots"} {
		if err = os.Mkdir(filepath.Join(pool, dir), 0700); err != nil {
			return err
		}
	}
	if err = writeNew(filepath.Join(pool, "repository.id"), []byte(cfg.Repo)); err != nil {
		return err
	}
	db, err := catalog.Open(filepath.Join(state, "catalog.db"), true)
	if err != nil {
		return err
	}
	db.Close()
	if err = os.Chmod(filepath.Join(state, "catalog.db"), 0600); err != nil {
		return err
	}
	if err = syncDir(pool); err != nil {
		return err
	}
	if err = writeNew(filepath.Join(state, "config.json"), data); err != nil {
		return err
	}
	return syncDir(state)
}

func configuredStore(state string) (*Store, error) {
	p, err := canonical(state)
	if err != nil {
		return nil, err
	}
	if err = checkDir(p); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(p, "config.json"))
	if err != nil {
		return nil, err
	}
	s := &Store{state: p, Progress: func(string) {}}
	if err = json.Unmarshal(data, &s.Config); err != nil {
		return nil, err
	}
	if len(s.Public) != ed25519.PublicKeySize || !idPattern.MatchString(s.Repo) || !filepath.IsAbs(s.Pool) || overlap(p, s.Pool) {
		return nil, errors.New("无效的存储配置")
	}
	if err = s.checkPool(); err != nil {
		return nil, err
	}
	return s, nil
}

func Open(state string) (*Store, error) {
	s, err := configuredStore(state)
	if err != nil {
		return nil, err
	}
	s.lock, err = os.Open(s.Pool)
	if err != nil {
		return nil, err
	}
	if err = unix.Flock(int(s.lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		s.lock.Close()
		return nil, fmt.Errorf("存储池正在使用或不支持加锁 %w", err)
	}
	s.db, err = catalog.Open(filepath.Join(s.state, "catalog.db"), false)
	if err != nil {
		s.lock.Close()
		return nil, err
	}
	if err = s.loadPrimaries(); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() { s.db.Close(); s.closeLocks() }

// CheckPool checks that the locked repository is still mounted and intact.
func (s *Store) CheckPool() error { return s.checkPool() }

func (s *Store) version(id string) string {
	return filepath.Join(s.root(s.location(id)), "snapshots", id)
}
func renameNew(from, to string) error {
	if err := unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE); err != nil {
		return err
	}
	return errors.Join(syncDir(filepath.Dir(to)), syncDir(filepath.Dir(from)))
}
