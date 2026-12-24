package backup

import (
	"crypto/ed25519"
	"errors"
	"os"
	"path/filepath"
)

func (s *Store) tombstone(id string) string {
	return filepath.Join(s.root(s.location(id)), "tombstones", id)
}
func (s *Store) deletionMessage(id string) []byte {
	return []byte("alinkbackup/delete/v1\x00" + s.Repo + ":" + id)
}
func (s *Store) removed(id string) (bool, error) {
	if !idPattern.MatchString(id) {
		return false, errors.New("无效清理标识")
	}
	path := s.tombstone(id)
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	data, err := readRegular(path)
	if err != nil {
		return false, err
	}
	if !ed25519.Verify(s.Public, s.deletionMessage(id), data) {
		return false, errors.New("删除记录签名错误")
	}
	return true, nil
}
func (s *Store) resumeRemovals() error {
	rows, err := s.db.Query("SELECT id FROM removals WHERE deleted=0")
	if err != nil {
		return err
	}
	for _, r := range rows {
		marked, err := s.removed(r[0])
		if err != nil {
			return err
		}
		if !marked {
			// A claim alone is reversible. Force a fresh grace period.
			err = s.db.Transaction(func() error {
				if err := s.db.Exec("UPDATE protection SET expires=0 WHERE id=?", r[0]); err != nil {
					return err
				}
				return s.db.Exec("DELETE FROM removals WHERE id=?", r[0])
			})
		} else {
			err = s.finalizeRemoval(r[0])
		}
		if err != nil {
			return err
		}
	}
	return nil
}
func (s *Store) remove(id string) error {
	if err := s.checkPool(); err != nil {
		return err
	}
	if !idPattern.MatchString(id) {
		return errors.New("无效清理标识")
	}
	for _, dir := range []string{"trash", "tombstones"} {
		path := filepath.Join(s.root(s.location(id)), dir)
		if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if err := checkDir(path); err != nil {
			return err
		}
	}
	if err := syncDir(s.root(s.location(id))); err != nil {
		return err
	}
	if _, err := s.record(s.version(id), id); err != nil {
		return err
	}
	priv, err := s.signer()
	if err != nil {
		return err
	}
	tmp := filepath.Join(s.root(s.location(id)), "tombstones", ".pending-"+newID())
	if err = writeNew(tmp, ed25519.Sign(priv, s.deletionMessage(id))); err != nil {
		return err
	}
	if err = renameNew(tmp, s.tombstone(id)); err != nil {
		return err
	}
	return s.finalizeRemoval(id)
}

// A signed tombstone commits deletion before any directory can disappear.
func (s *Store) finalizeRemoval(id string) error {
	if err := s.checkPool(); err != nil {
		return err
	}
	for _, name := range []string{"trash", "tombstones"} {
		if err := checkDir(filepath.Join(s.root(s.location(id)), name)); err != nil {
			return err
		}
	}
	marked, err := s.removed(id)
	if err != nil {
		return err
	}
	if !marked {
		return errors.New("缺少已签名删除记录")
	}
	trash := filepath.Join(s.root(s.location(id)), "trash", id)
	if _, err := os.Lstat(s.version(id)); err == nil {
		if _, err = s.record(s.version(id), id); err != nil {
			return err
		}
		if err = renameNew(s.version(id), trash); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.RemoveAll(trash); err != nil {
		return err
	}
	if err := syncDir(filepath.Dir(trash)); err != nil {
		return err
	}
	return s.db.Transaction(func() error {
		if err := s.db.Exec("DELETE FROM snapshots WHERE id=?", id); err != nil {
			return err
		}
		if err := s.db.Exec("UPDATE removals SET deleted=unixepoch() WHERE id=?", id); err != nil {
			return err
		}
		return s.db.Exec("INSERT INTO audit(action,version,result) VALUES('expire',?,'deleted')", id)
	})
}
