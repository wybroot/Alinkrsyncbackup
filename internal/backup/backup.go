package backup

import (
	"alinkbackup/internal/catalog"
	"alinkbackup/internal/winbatch"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

type Item struct{ ID, Job, Started, State, Entries, Bytes, Error, Primary string }

func (s *Store) List(job string) ([]Item, error) {
	rows, err := s.db.Query("SELECT runs.id,job,started,CASE WHEN deleted>0 THEN 'expired' WHEN deleted=0 THEN 'deleting' ELSE coalesce(status,state) END,entries,bytes,error FROM runs LEFT JOIN snapshots USING(id) LEFT JOIN removals USING(id) WHERE (?='' OR job=?) ORDER BY runs.rowid DESC", job, job)
	items := make([]Item, 0, len(rows))
	for _, r := range rows {
		items = append(items, Item{r[0], r[1], r[2], r[3], r[4], r[5], r[6], s.location(r[0])})
	}
	return items, err
}

func (s *Store) begin(v Version, source string) error {
	return s.db.Transaction(func() error {
		if err := s.db.Exec("INSERT OR IGNORE INTO jobs VALUES(?,?)", v.Job, source); err != nil {
			return err
		}
		rows, err := s.db.Query("SELECT source FROM jobs WHERE id=?", v.Job)
		if err != nil {
			return err
		}
		if len(rows) != 1 || rows[0][0] != source {
			return errors.New("任务来源已变化，请使用新的任务名")
		}
		if err := s.db.Exec("INSERT INTO runs(id,job,started,state) VALUES(?,?,?,'running')", v.ID, v.Job, v.Started); err != nil {
			return err
		}
		if v.Primary != "" {
			return s.db.Exec("INSERT INTO primary_locations VALUES(?,?,?)", v.ID, v.Primary, s.Primaries[v.Primary].ID)
		}
		return nil
	})
}

func (s *Store) finish(v Version) error {
	return s.db.Transaction(func() error {
		if err := s.register(v); err != nil {
			return err
		}
		if err := s.db.Exec("UPDATE runs SET state='succeeded' WHERE id=?", v.ID); err != nil {
			return err
		}
		return s.db.Exec("INSERT INTO audit(action,version,result) VALUES('backup',?,'succeeded')", v.ID)
	})
}

func (v Version) dataTime() string {
	if v.Export != nil {
		return v.Export.Exported
	}
	return v.Started
}

// Both online verification and control recovery run this check inside the
// transaction that marks a version ready, after the slow filesystem read.
func (s *Store) matchesIndex(v Version) (bool, error) {
	status, err := s.indexStatus(s.db, v)
	return status != "", err
}

// Return the current status only when the catalog agrees with the signed version.
// Explicit verification can clear a suspect status. Delivery requires ready.
func (s *Store) indexStatus(db *catalog.DB, v Version) (string, error) {
	rows, err := db.Query(`SELECT p.data_time,b.version,b.job,b.batch,b.exported,s.status,l.id,l.name,l.pool
 FROM runs r JOIN snapshots s ON s.id=r.id JOIN protection p ON p.id=r.id
 LEFT JOIN batches b ON b.version=r.id
 LEFT JOIN primary_locations l ON l.id=r.id
 WHERE r.id=? AND r.job=? AND r.started=? AND r.state='succeeded'
 AND s.digest=? AND s.entries=? AND s.bytes=?
 AND NOT EXISTS (SELECT 1 FROM removals WHERE id=r.id)`,
		v.ID, v.Job, v.Started, v.Digest, strconv.Itoa(v.Entries), strconv.FormatInt(v.Bytes, 10))
	if err != nil || len(rows) != 1 {
		return "", err
	}
	row := rows[0]
	at, err := time.Parse(time.RFC3339Nano, v.dataTime())
	if err != nil || !matchesDataTime(at, row[0]) {
		return "", nil
	}
	if v.Primary == "" {
		if row[6] != "" {
			return "", nil
		}
	} else if pool, ok := s.Primaries[v.Primary]; !ok || row[7] != v.Primary || row[8] != pool.ID {
		return "", nil
	}
	if v.Export == nil {
		if row[1] != "" {
			return "", nil
		}
	} else if row[1] != v.ID || row[2] != v.Job || row[3] != v.Export.ID || row[4] != v.Export.Exported {
		return "", nil
	}
	return row[5], nil
}

func (s *Store) register(v Version) error {
	if err := s.db.Exec("INSERT INTO snapshots VALUES(?,?,?,?,'ready')", v.ID, v.Digest, strconv.Itoa(v.Entries), strconv.FormatInt(v.Bytes, 10)); err != nil {
		return err
	}
	dataTime := v.dataTime()
	if b := v.Export; b != nil {
		if err := s.db.Exec("INSERT INTO batches VALUES(?,?,?,?)", v.Job, b.ID, b.Exported, v.ID); err != nil {
			return err
		}
	}
	if err := s.db.Exec("INSERT INTO protection(id,data_time,checked) VALUES(?,?,unixepoch())", v.ID, dataTime); err != nil {
		return err
	}
	if err := s.db.Exec("INSERT OR IGNORE INTO copies(replica,origin,data_time,digest,bytes,state) SELECT id,?,?,?,?,CASE WHEN cron='' THEN 'queued' ELSE 'waiting' END FROM replicas WHERE job=? AND enabled=1", v.ID, dataTime, v.Digest, strconv.FormatInt(v.Bytes, 10), v.Job); err != nil {
		return err
	}
	return s.db.Exec("DELETE FROM alarms WHERE job=? AND kind IN ('backup','source')", v.Job)
}

func (s *Store) failed(id, reason, interruptedJob string) error {
	return s.db.Transaction(func() error {
		if err := s.db.Exec("UPDATE runs SET state='failed',error=? WHERE id=? AND state='running'", reason, id); err != nil {
			return err
		}
		if interruptedJob != "" {
			// A full catalog or process death can prevent the original alarm
			// from being recorded. Freeze retention with the failed run.
			if err := Alarm(s.db, interruptedJob, "backup", "备份提交前中断，已冻结清理，请检查空间并重试"); err != nil {
				return err
			}
		}
		return s.db.Exec("INSERT INTO audit(action,version,result) VALUES('backup',?,'failed')", id)
	})
}

// Reconcile only recorded intents. A work directory, even a sealed one, is never a commit.
func (s *Store) Reconcile(ctx context.Context) error {
	if err := s.checkPool(); err != nil {
		return err
	}
	if err := s.resumeRemovals(); err != nil {
		return err
	}
	rows, err := s.db.Query("SELECT id,job,started FROM runs WHERE state='running'")
	if err != nil {
		return err
	}
	var problems []error
	for _, r := range rows {
		id := r[0]
		if !idPattern.MatchString(id) {
			return errors.New("无效的运行标识")
		}
		dir := s.version(id)
		if _, err = os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
			if err = s.failed(id, "提交前中断", r[1]); err != nil {
				return err
			}
			continue
		} else if err != nil {
			return err
		}
		v, _, err := s.verifyTree(ctx, dir, id)
		if err != nil {
			problems = append(problems, fmt.Errorf("待核对版本 %s: %w", id, err))
			continue
		}
		if v.Job != r[1] || v.Started != r[2] {
			return errors.New("提交记录与运行不一致")
		}
		if err = s.finish(v); err != nil {
			return err
		}
	}
	return errors.Join(problems...)
}

// Scrub checks even previously suspect versions, without letting one failure hide others.
func (s *Store) Scrub(ctx context.Context) error {
	items, err := s.List("")
	if err != nil {
		return err
	}
	var problems []error
	for _, item := range items {
		if item.State != "ready" && item.State != "suspect" {
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.Progress("核对版本 " + item.ID)
		if _, _, err := s.Verify(ctx, item.ID); err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", item.ID, err))
		}
	}
	return errors.Join(problems...)
}

func (s *Store) Verify(ctx context.Context, id string) (Version, []Entry, error) {
	return s.VerifyWithProgress(ctx, id, nil)
}
func (s *Store) VerifyWithProgress(ctx context.Context, id string, report ProgressFunc) (Version, []Entry, error) {
	return s.verifyVersion(ctx, id, report, nil)
}

// A backup needs to distinguish a missing baseline pool from damaged data.
// Classify the original check without probing a flaky mount a second time.
func (s *Store) verifyVersion(ctx context.Context, id string, report ProgressFunc, poolFailure error) (Version, []Entry, error) {
	if !idPattern.MatchString(id) {
		return Version{}, nil, errors.New("无效版本 ID")
	}
	if err := s.checkPrimary(s.location(id)); err != nil {
		return Version{}, nil, errors.Join(poolFailure, err)
	}
	rows, err := s.db.Query("SELECT job,status FROM runs JOIN snapshots USING(id) WHERE id=? AND id NOT IN (SELECT id FROM removals)", id)
	if err != nil {
		return Version{}, nil, err
	}
	if len(rows) != 1 {
		return Version{}, nil, errors.New("版本不存在或未提交")
	}
	v, entries, err := s.verifyTreeProgress(ctx, s.version(id), id, report)
	if ctx.Err() != nil {
		return Version{}, nil, ctx.Err()
	}
	if poolErr := s.checkPrimary(s.location(id)); poolErr != nil {
		return Version{}, nil, errors.Join(poolFailure, poolErr)
	}
	dbErr := s.db.Transaction(func() error {
		if err == nil {
			match, e := s.matchesIndex(v)
			if e != nil {
				return e
			}
			if !match {
				err = errors.New("版本与索引不一致")
			}
		}
		status := "ready"
		if err != nil {
			status = "suspect"
		}
		if err := s.db.Exec("UPDATE snapshots SET status=? WHERE id=?", status, id); err != nil {
			return err
		}
		if err := s.db.Exec("UPDATE protection SET checked=unixepoch(),requested=0 WHERE id=?", id); err != nil {
			return err
		}
		if status == "suspect" {
			// Other versions can share the same inode. Schedule one pass when
			// damage is first detected, without repeatedly requeuing suspects.
			if rows[0][1] == "ready" {
				if err := s.db.Exec("UPDATE protection SET requested=1 WHERE id IN (SELECT id FROM runs JOIN snapshots USING(id) WHERE job=? AND status='ready')", rows[0][0]); err != nil {
					return err
				}
			}
			if err := s.db.Exec("UPDATE protection SET expires=0 WHERE id IN (SELECT id FROM runs WHERE job=?)", rows[0][0]); err != nil {
				return err
			}
		}
		return s.db.Exec("INSERT INTO audit(action,version,result) VALUES('verify',?,?)", id, status)
	})
	return v, entries, errors.Join(err, dbErr)
}

func (s *Store) Backup(ctx context.Context, job string, src Source) (v Version, err error) {
	return s.BackupWithID(ctx, job, src, newID())
}

// BackupWithID ties a durable queue entry to its publication intent and snapshot.
func (s *Store) BackupWithID(ctx context.Context, job string, src Source, id string) (v Version, err error) {
	return s.BackupPlan(ctx, job, src, id, PlanOptions{})
}

// A pending publication or removal may affect the baseline. Resolve it with
// all pools online before writing. Otherwise only the target and the latest
// baseline (verified separately) are needed by this backup.
func (s *Store) prepareBackup(ctx context.Context, primary string) error {
	if err := s.checkPrimary(primary); err != nil {
		return errors.Join(errWritePrimary, err)
	}
	rows, err := s.db.Query("SELECT 1 FROM runs WHERE state='running' UNION ALL SELECT 1 FROM removals WHERE deleted=0 LIMIT 1")
	if err != nil || len(rows) == 0 {
		return err
	}
	if err = s.Reconcile(ctx); err != nil && ctx.Err() == nil {
		return errors.Join(errReconcilePools, err)
	}
	return err
}

func (s *Store) BackupPlan(ctx context.Context, job string, src Source, id string, opts PlanOptions) (v Version, err error) {
	if !idPattern.MatchString(id) {
		return v, errors.New("无效的运行标识")
	}
	if !jobPattern.MatchString(job) {
		return v, errors.New("任务名使用 1 到 64 位字母、数字、点、短横线或下划线")
	}
	if _, err = s.signer(); err != nil {
		return v, err
	}
	defer func() {
		if err != nil && !errors.Is(err, context.Canceled) {
			err = errors.Join(err, Alarm(s.db, job, "backup", Failure(err)))
		}
	}()
	if err = s.prepareBackup(ctx, opts.Primary); err != nil {
		return v, err
	}
	if err = s.ValidatePlan(src, opts); err != nil {
		return v, err
	}
	// Worker-local allocation keeps the selected write volume out of shared readers.
	s = &Store{Config: s.Config, state: s.state, lock: s.lock, primaryLocks: s.primaryLocks, locations: s.locations, writing: opts.Primary, db: s.db, statfs: s.statfs, clientDir: s.clientDir, Progress: s.Progress}
	source, flags, err := s.source(src)
	flags = append(flags, opts.flags()...)
	if err != nil {
		return v, err
	}
	identity := source
	if src.Local == "" && src.Database == nil {
		identity = fmt.Sprintf("%s@%s:%d/%s", src.User, src.Host, src.Port, src.Identity)
	}
	if src.Export {
		identity = "export:" + identity
	}
	if src.Windows != "" {
		identity = src.windowsIdentity()
	}
	if src.VM != "" {
		identity = "vm:" + src.VM + ":" + source
	}
	v = Version{Primary: opts.Primary, Job: job, ID: id, Repo: s.Repo, Started: time.Now().UTC().Format(time.RFC3339Nano)}
	if err = s.begin(v, identity); err != nil {
		return v, err
	}
	if v.Primary != "" {
		s.locations.Store(id, v.Primary)
	}
	work := filepath.Join(s.root(v.Primary), "work", v.ID)
	committing := false
	defer func() {
		if err != nil && !committing {
			err = errors.Join(err, s.failed(v.ID, err.Error(), ""))
		}
	}()
	s.Progress("预检")
	if err = s.Capacity().Check(0, 0); err != nil {
		return v, err
	}
	rows, err := s.db.Query("SELECT runs.id FROM snapshots JOIN runs USING(id) WHERE job=? AND status='ready' ORDER BY runs.rowid DESC LIMIT 1", job)
	if err != nil {
		return v, err
	}
	var basis string
	var previous []Entry
	if len(rows) > 0 {
		poolFailure := errBaselinePrimary
		if s.location(rows[0][0]) == v.Primary {
			poolFailure = errWritePrimary
		}
		_, previous, err = s.verifyVersion(ctx, rows[0][0], nil, poolFailure)
		if err != nil {
			return v, err
		}
		if s.location(rows[0][0]) == v.Primary {
			basis = filepath.Join(s.version(rows[0][0]), "tree")
		}
	}
	if err = os.Mkdir(work, 0700); err != nil {
		return v, err
	}
	tree := filepath.Join(work, "tree")
	var smb winbatch.Manifest
	if src.SMB != "" {
		smb, err = s.pullSMB(ctx, src, job, id, tree, basis, src.mountID)
		if err != nil {
			return v, err
		}
	} else if src.Database != nil {
		if err = s.dump(ctx, *src.Database, tree, id); err != nil {
			return v, err
		}
	} else {
		if err = s.transfer(ctx, source, flags, basis, tree); err != nil {
			// A concurrent writer can exhaust the destination after estimation.
			// Preserve rsync's error and classify only a confirmed capacity block.
			if ctx.Err() == nil && CapacityError(err) == nil && errors.Is(s.Capacity().Check(0, 0), ErrCapacity) {
				err = errors.Join(ErrCapacity, err)
			}
			return v, err
		}
	}
	s.Progress("生成清单")
	if err = s.Capacity().Check(0, 0); err != nil {
		return v, err
	}
	entries, err := scan(ctx, tree, true)
	if err != nil {
		return v, err
	}
	if !src.Export && src.Database == nil && len(previous) > 0 {
		msg, block := changeWarning(previous, entries, src.VM == "")
		if msg != "" {
			if err = s.freezeBaseline(job, rows[0][0], msg); err != nil {
				return v, err
			}
			s.Progress(msg + "，已保护上次版本")
			if block && len(entries) > 0 {
				return v, fmt.Errorf("%s，暂停发布", msg)
			}
		}
	}
	if len(entries) == 0 {
		return v, errors.New("源目录为空，未发布版本")
	}
	if src.Export || src.Database != nil {
		v.Export, err = s.checkExport(tree, job, entries, time.Now())
		if err != nil {
			return v, err
		}
	} else if src.VM != "" {
		s.Progress("核对虚拟机配置、磁盘及启动文件")
		v.Export, err = s.checkVM(tree, job, src.VM, entries, time.Now())
		if err != nil {
			return v, err
		}
	} else if src.Windows != "" {
		s.Progress("校验 Windows 文件批次")
		v.Export, err = s.checkWindows(tree, job, src, entries, smb)
		if err != nil {
			return v, err
		}
	}
	v, err = s.sealContext(ctx, work, v, entries)
	if err != nil {
		return v, err
	}
	s.Progress("读回校验")
	meter := StageProgress{phase: "主池读回校验", started: time.Now()}
	report := func(p CopyProgress) {
		if line := meter.Update(p, time.Now()); line != "" {
			s.Progress(line)
		}
	}
	if _, _, err = s.verifyTreeProgress(ctx, work, v.ID, report); err != nil {
		return v, err
	}
	if err = s.checkPrimary(v.Primary); err != nil {
		return v, errors.Join(errWritePrimary, err)
	}
	if err = ctx.Err(); err != nil {
		return v, err
	}
	s.Progress("发布")
	if err = s.Capacity().Check(0, 0); err != nil {
		return v, err
	}
	if err = ctx.Err(); err != nil {
		return v, err
	}
	committing = true
	if err = renameNew(work, s.version(v.ID)); err != nil {
		return v, err
	}
	if _, err = s.record(s.version(v.ID), v.ID); err != nil {
		return v, err
	}
	return v, s.finish(v)
}
