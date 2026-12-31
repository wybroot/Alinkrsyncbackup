package backup

import (
	"alinkbackup/internal/catalog"
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// DrillResult is safe to report without disclosing names or file contents.
type DrillResult struct {
	Files, Eligible, Selected, Restored, Warnings int
	TotalBytes, Bytes, VerifyMS, RestoreMS        int64
	Digest                                        string
	// Retain the signed facts only until the worker commits the report.
	primary *Version
}

// PrimaryDrillCurrent checks the exact version sampled, using the transaction
// that records the outcome. The serialized report alone cannot authorize it.
func (s *Store) PrimaryDrillCurrent(db *catalog.DB, job, version string, r DrillResult) (bool, error) {
	if r.primary == nil || r.primary.ID != version || r.primary.Job != job {
		return false, nil
	}
	status, err := s.indexStatus(db, *r.primary)
	return status == "ready", err
}

var (
	ErrDrillSample  = errors.New("没有符合容量上限的非空普通文件")
	ErrDrillVerify  = errors.New("主池版本校验失败")
	ErrDrillCleanup = errors.New("演练临时目录清理失败")
	ErrDrillRestore = errors.New("样本写入或读回校验失败")
)

func (s *Store) CleanupDrill(run string) error {
	// All primary drill samples live on the default pool, even when
	// the source version is on a named primary.
	if !idPattern.MatchString(run) || s.checkPrimary("") != nil {
		return ErrDrillCleanup
	}
	if os.RemoveAll(filepath.Join(s.Pool, "work", "drill-"+run)) != nil {
		return ErrDrillCleanup
	}
	return nil
}

func (r *DrillResult) sample(v Version, entries []Entry, count int, limit int64) ([]Entry, uint64, error) {
	if count < 1 || count > 100 || limit < 1 || limit > 4<<30 {
		return nil, 0, ErrDrillSample
	}
	r.Digest = v.Digest
	r.TotalBytes = v.Bytes
	pool := make([]int, 0)
	for i, e := range entries {
		if e.Mode&unix.S_IFMT != unix.S_IFREG {
			continue
		}
		r.Files++
		if e.Size > 0 && e.Size <= limit {
			pool = append(pool, i)
		}
	}
	r.Eligible = len(pool)
	if r.Eligible == 0 {
		return nil, 0, ErrDrillSample
	}
	rand.Shuffle(len(pool), func(i, j int) { pool[i], pool[j] = pool[j], pool[i] })
	selected := make([]Entry, 0, count)
	var inodes uint64 = 2
	for _, i := range pool {
		e := entries[i]
		if e.Size > limit-r.Bytes {
			continue
		}
		r.Bytes += e.Size
		inodes += 1 + uint64(strings.Count(string(e.Path), "/"))
		selected = append(selected, e)
		if len(selected) == count {
			break
		}
	}
	r.Selected = len(selected)
	return selected, inodes, nil
}

// Drill shares the restore writer and its post-sync SHA-256 check. A sample
// never changes the full-restore retention marker.
func (s *Store) Drill(ctx context.Context, run, version string, count int, limit int64, phase func(string)) (r DrillResult, err error) {
	if !idPattern.MatchString(run) {
		return r, ErrDrillSample
	}
	started := time.Now()
	v, entries, err := s.Verify(ctx, version)
	r.VerifyMS = time.Since(started).Milliseconds()
	if err != nil {
		return r, ErrDrillVerify
	}
	selected, inodes, err := r.sample(v, entries, count, limit)
	if err != nil {
		return r, err
	}
	if err = s.Capacity().Check(uint64(r.Bytes)+4096*inodes, inodes); err != nil {
		return r, err
	}
	if phase != nil {
		phase("隔离恢复并读回校验")
	}
	// Recheck after reporting progress, before creating the sample.
	if status, e := s.indexStatus(s.db, v); e != nil || status != "ready" || s.checkPrimary(v.Primary) != nil {
		return r, ErrDrillVerify
	}
	if s.checkPrimary("") != nil {
		return r, ErrDrillRestore
	}
	started = time.Now()
	dir := filepath.Join(s.Pool, "work", "drill-"+run)
	if err = os.Mkdir(dir, 0700); err != nil {
		return r, ErrDrillRestore
	}
	defer func() {
		r.RestoreMS = time.Since(started).Milliseconds()
		if e := s.CleanupDrill(run); e != nil {
			err = e
		}
	}()
	root, err := os.OpenRoot(filepath.Join(s.version(version), "tree"))
	if err != nil {
		return r, ErrDrillRestore
	}
	defer root.Close()
	result, err := restoreTree(ctx, version, selected, "", filepath.Join(dir, "sample"), false, func(target string, e Entry, stamp *reviewStamp) error {
		in, e1 := root.OpenFile(string(e.Path), os.O_RDONLY|unix.O_NOFOLLOW, 0)
		if e1 != nil {
			return e1
		}
		defer in.Close()
		if e1 = writeFileContext(ctx, io.LimitReader(in, e.Size+1), target, e, stamp); e1 != nil {
			return e1
		}
		r.Restored++
		return nil
	})
	r.Warnings = len(result.Warnings)
	if err != nil || result.Restored != len(selected) || r.Restored != len(selected) {
		return r, ErrDrillRestore
	}
	r.primary = &v
	return r, nil
}
