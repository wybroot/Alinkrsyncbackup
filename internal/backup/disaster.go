package backup

import (
	"alinkbackup/internal/catalog"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

type controlCopy struct {
	Config  Config
	Catalog []byte
	Sources []byte
}

const format = "alink-control-v1\n"

func controlCipher(path string) (cipher.AEAD, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() != 32 {
		return nil, errors.New("请使用独立的 32 字节密钥文件，权限 0600")
	}
	key, err := readRegular(path)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// SaveControl includes the public verification key, never the signing seed.
func (s *Store) SaveControl(dest, keyPath, sources string) error {
	_, err := s.PublishControl(dest, keyPath, sources)
	return err
}

// PublishControl returns the SHA-256 of the exact ciphertext read back before publication.
func (s *Store) PublishControl(dest, keyPath, sources string) (string, error) {
	if err := s.checkPool(); err != nil {
		return "", err
	}
	if !filepath.IsAbs(dest) || filepath.Clean(dest) != dest {
		return "", errors.New("控制备份需要规范的绝对路径")
	}
	dir, err := canonical(filepath.Dir(dest))
	if err != nil {
		return "", err
	}
	if dir != filepath.Dir(dest) || overlap(dest, s.state) || s.overlapsPrimary(dest) {
		return "", errors.New("请选择独立于控制目录和池的备份位置")
	}
	aead, err := controlCipher(keyPath)
	if err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(s.state, ".control-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	dbFile := filepath.Join(tmp, "catalog.db")
	if err = s.db.Snapshot(dbFile); err != nil {
		return "", err
	}
	data, err := readRegular(dbFile)
	if err != nil {
		return "", err
	}
	copy := controlCopy{Config: s.Config, Catalog: data}
	if sources != "" {
		copy.Sources, err = readRegular(sources)
		if err != nil {
			return "", err
		}
		var src map[string]Source
		if json.Unmarshal(copy.Sources, &src) != nil || len(src) == 0 {
			return "", errors.New("无效来源配置")
		}
	}
	raw, err := json.Marshal(copy)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	rand.Read(nonce)
	encrypted := aead.Seal(append([]byte(format), nonce...), nonce, raw, []byte(format))
	temp := filepath.Join(dir, ".pending-"+newID())
	defer os.Remove(temp)
	if err = writeNew(temp, encrypted); err != nil {
		return "", err
	}
	if err = verifyControlBytes(temp, encrypted); err != nil {
		return "", err
	}
	if err = renameNew(temp, dest); err != nil {
		return "", err
	}
	return digest(encrypted), s.db.Exec("INSERT INTO audit(action,version,result) VALUES('save-control',?,'succeeded')", s.Repo)
}

func verifyControlBytes(path string, expected []byte) error {
	f, err := openRegular(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() != int64(len(expected)) {
		return errors.New("控制备份读回长度不符")
	}
	buf := make([]byte, 64*1024)
	for len(expected) > 0 {
		n := min(len(buf), len(expected))
		if _, err := io.ReadFull(f, buf[:n]); err != nil {
			return err
		}
		if !bytes.Equal(buf[:n], expected[:n]) {
			return errors.New("控制备份读回内容不符")
		}
		expected = expected[n:]
	}
	return nil
}

// VerifyControl authenticates an existing checkpoint and checks repository
// identity. It does not install the checkpoint or access primary data.
func (s *Store) VerifyControl(path, key, expected string) error {
	if key == "" {
		return errors.New("控制备份需要独立密钥")
	}
	data, err := readRegular(path)
	if err != nil {
		return err
	}
	if expected != "" && digest(data) != expected {
		return errors.New("与控制备份发布摘要不符")
	}
	saved, err := decodeControl(data, key)
	if err != nil {
		return err
	}
	if saved.Config.Repo != s.Repo || !bytes.Equal(saved.Config.Public, s.Public) {
		return errors.New("控制备份所属仓库不符")
	}
	return nil
}

func readCopy(file, keyPath string) (controlCopy, error) {
	data, err := readRegular(file)
	if err != nil {
		return controlCopy{}, err
	}
	return decodeControl(data, keyPath)
}

func decodeControl(data []byte, keyPath string) (controlCopy, error) {
	var c controlCopy
	if keyPath == "" {
		// Explicitly trusted offline config, supplied separately from the pool.
		err := json.Unmarshal(data, &c.Config)
		return c, err
	}
	aead, err := controlCipher(keyPath)
	if err != nil {
		return c, err
	}
	offset := len(format) + aead.NonceSize()
	if len(data) < offset || string(data[:len(format)]) != format {
		return c, errors.New("控制备份格式无效")
	}
	raw, err := aead.Open(nil, data[len(format):offset], data[offset:], []byte(format))
	if err != nil {
		return c, errors.New("控制备份解密或认证失败")
	}
	if err = json.Unmarshal(raw, &c); err != nil || len(c.Catalog) == 0 {
		return c, errors.New("控制备份内容不完整")
	}
	return c, nil
}

type RecoveryImpact struct {
	DrillSchedules, DrillRuns, Inspections                     int
	BackupSchedules, BackupRuns                                int
	ReplicaSchedules, ReplicaRuns, ReplicaCleanups             int
	ArchiveChecks, ReplicaRestores, RestoreReviews, Deliveries int
	Notices, ConnectionSchedules, Accounts, AdditionalGrants   int
}

type RecoveryIssue struct {
	ID, Primary, Reason string
}

type RecoveryPool struct {
	Verified, Added, Excluded, Quarantined int
}

func recoveryPoolName(name string) string {
	if name == "" {
		return "default"
	}
	return name
}

type Recovery struct {
	Pools                     map[string]*RecoveryPool
	Issues                    []RecoveryIssue `json:",omitempty"`
	Impact                    RecoveryImpact
	Verified, Added, Excluded int
	Quarantined               []string
	Repo, State               string
	SigningKeyMatched         bool
}

// Recover publishes a new private control directory only after re-reading the
// repository. No write to the repository, no inherited scheduling or cleanup.
func Recover(ctx context.Context, dest, pool, file, keyPath string) (Recovery, error) {
	return RecoverNode(ctx, dest, pool, file, keyPath, "", false)
}

// RecoverNode validates in a private sibling directory. Preview never installs
// a signing key, and only the final no-replace rename publishes a usable node.
func RecoverNode(ctx context.Context, dest, pool, file, keyPath, signingPath string, preview bool) (Recovery, error) {
	return RecoverWithPrimaries(ctx, dest, pool, file, keyPath, signingPath, preview, nil)
}

// RecoverWithPrimaries remaps directories, never the trusted pool IDs.
func RecoverWithPrimaries(ctx context.Context, dest, pool, file, keyPath, signingPath string, preview bool, roots map[string]string) (Recovery, error) {
	var report Recovery
	copy, err := readCopy(file, keyPath)
	if err != nil {
		return report, err
	}
	report.Repo = copy.Config.Repo
	var seed []byte
	if signingPath != "" {
		st, e := os.Lstat(signingPath)
		if e != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() != ed25519.SeedSize {
			return report, errors.New("请提供独立保管的 32 字节私有签名密钥文件")
		}
		seed, e = readRegular(signingPath)
		if e != nil || len(seed) != ed25519.SeedSize || !ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey).Equal(ed25519.PublicKey(copy.Config.Public)) {
			return report, errors.New("签名密钥与可信仓库不匹配")
		}
		report.SigningKeyMatched = true
	}
	if pool != "" {
		copy.Config.Pool, err = canonical(pool)
		if err != nil {
			return report, err
		}
	}
	for name, root := range roots {
		primary, ok := copy.Config.Primaries[name]
		if !ok || name == "" || name == "default" {
			return report, errors.New("恢复映射包含未登记主池")
		}
		if !filepath.IsAbs(root) || filepath.Clean(root) != root {
			return report, errors.New("恢复映射需要规范绝对路径")
		}
		primary.Root = root
		copy.Config.Primaries[name] = primary
	}
	dest, err = canonical(dest)
	if err != nil {
		return report, err
	}
	if copy.Config.overlapsPrimary(dest) {
		return report, errors.New("控制目录不可与池重叠")
	}
	if _, err = os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		return report, errors.New("请使用新的控制目录")
	}
	tmp, err := os.MkdirTemp(filepath.Dir(dest), ".recover-")
	if err != nil {
		return report, err
	}
	defer os.RemoveAll(tmp)
	config, err := json.Marshal(copy.Config)
	if err != nil {
		return report, err
	}
	if err = writeNew(filepath.Join(tmp, "config.json"), config); err != nil {
		return report, err
	}
	if len(copy.Sources) > 0 {
		if err = writeNew(filepath.Join(tmp, "sources.json"), copy.Sources); err != nil {
			return report, err
		}
	}
	path := filepath.Join(tmp, "catalog.db")
	if len(copy.Catalog) != 0 {
		if err = writeNew(path, copy.Catalog); err != nil {
			return report, err
		}
	} else {
		db, err := catalog.Open(path, true)
		if err != nil {
			return report, err
		}
		db.Close()
	}
	if err = os.Chmod(path, 0600); err != nil {
		return report, err
	}
	s, err := Open(tmp)
	if err != nil {
		return report, err
	}
	defer s.Close()
	if err = s.db.Check(); err != nil {
		return report, err
	}
	if err = s.rebuild(ctx, &report); err != nil {
		return report, err
	}
	if err = s.db.Check(); err != nil {
		return report, err
	}
	if err = s.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		return report, err
	}
	if err = s.checkPool(); err != nil {
		return report, err
	}
	if err = ctx.Err(); err != nil {
		return report, err
	}
	if preview {
		report.State = "checked"
		return report, nil
	}
	if len(seed) > 0 {
		if err = writeNew(filepath.Join(tmp, "signing.key"), seed); err != nil {
			return report, err
		}
	}
	if err = syncDir(tmp); err != nil {
		return report, err
	}
	// Close SQLite before moving its containing directory.
	s.db.Close()
	if err = renameNew(tmp, dest); err != nil {
		return report, err
	}
	report.State = "recovered"
	return report, nil
}

const pendingRecoveryCopies = "state IN ('waiting','queued','running')"

// A recovered control backup may predate a cancellation on the old node.
// Invalidate outstanding work before the new console can start workers.
// Older control backups may not contain some of these tables.
func (s *Store) interruptRecoveredWork(impact *RecoveryImpact) error {
	rows, err := s.db.Query("SELECT name FROM sqlite_master WHERE type='table'")
	if err != nil {
		return err
	}
	tables := map[string]bool{}
	for _, row := range rows {
		tables[row[0]] = true
	}
	// Count the original checkpoint before triggers or state changes can
	// alter it. Both -check and installation use this same transaction.
	for _, item := range []struct {
		table, condition string
		count            *int
	}{
		{"drill_plans", "days>0", &impact.DrillSchedules},
		{"replica_drill_plans", "days>0", &impact.DrillSchedules},
		{"drills", "state IN ('queued','running')", &impact.DrillRuns},
		{"replica_drills", "state IN ('queued','running')", &impact.DrillRuns},
		{"inspections", "state IN ('queued','running','canceling')", &impact.Inspections},
		{"plans", "due>0", &impact.BackupSchedules},
		{"queue", "state IN ('queued','running','canceling')", &impact.BackupRuns},
		{"replicas", "enabled=1", &impact.ReplicaSchedules},
		{"copies", pendingRecoveryCopies, &impact.ReplicaRuns},
		{"replica_cleanup", "state IN ('waiting','deleting')", &impact.ReplicaCleanups},
		{"archive_checks", "state IN ('queued','running','canceling')", &impact.ArchiveChecks},
		{"replica_restores", "state IN ('queued','running','canceling')", &impact.ReplicaRestores},
		{"restore_reviews", "state IN ('queued','running','canceling')", &impact.RestoreReviews},
		{"deliveries", "state IN ('previewing','preview','running','downloading','reverting')", &impact.Deliveries},
		{"outbox", "state IN ('queued','sending','failed','paused')", &impact.Notices},
		{"diagnostic_policy", "json_extract(body,'$.ConnectionMinutes')>0", &impact.ConnectionSchedules},
		{"diagnostic_groups", "minutes>0", &impact.ConnectionSchedules},
		{"accounts", "role!='disabled'", &impact.Accounts},
		{"account_grants", "1=1", &impact.AdditionalGrants},
	} {
		if !tables[item.table] {
			continue
		}
		counts, e := s.db.Query("SELECT count(*) FROM " + item.table + " WHERE " + item.condition)
		if e != nil {
			return e
		}
		n, e := strconv.Atoi(counts[0][0])
		if e != nil {
			return e
		}
		*item.count += n
	}
	// Review details are written in batches. Only a finished review has a
	// complete index. Older control backups may predate the index table.
	if tables["restore_reviews"] && tables["restore_review_issues"] {
		if err := s.db.Exec(`DELETE FROM restore_review_issues WHERE review IN
 (SELECT id FROM restore_reviews WHERE state IN ('queued','running','canceling'))`); err != nil {
			return err
		}
	}
	for _, table := range []string{"archive_checks", "replica_restores", "restore_reviews", "inspections"} {
		if tables[table] {
			if err := s.db.Exec("UPDATE " + table + " SET state='interrupted',ended=unixepoch(),phase='控制库重建，请核对原执行结果' WHERE state IN ('queued','running','canceling')"); err != nil {
				return err
			}
		}
	}
	for _, item := range []struct{ table, sql string }{
		{"account_grants", `DELETE FROM account_grants`},
		{"diagnostic_policy", `UPDATE diagnostic_policy SET due=0,revision=lower(hex(randomblob(16))),body=json_set(body,'$.ConnectionMinutes',0)`},
		{"diagnostic_groups", `UPDATE diagnostic_groups SET minutes=0,due=0,revision=lower(hex(randomblob(16))) WHERE minutes>0`},
		{"deliveries", `UPDATE deliveries SET state='interrupted',phase='控制库重建，请核对恢复目标' WHERE state IN ('previewing','preview','running','downloading','reverting')`},
		{"copy_attempts", `UPDATE copy_attempts SET state='interrupted',result='控制库重建，原执行结果未知' WHERE state='running'`},
		{"notice_attempts", `UPDATE notice_attempts SET state='interrupted',detail='控制库重建，渠道接收结果未知' WHERE state='sending'`},
	} {
		if tables[item.table] {
			if err := s.db.Exec(item.sql); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) rebuild(ctx context.Context, report *Recovery) error {
	var entries []os.DirEntry
	found := map[string]bool{}
	gone := map[string]bool{}
	report.Pools = make(map[string]*RecoveryPool)
	for _, name := range append([]string{""}, s.PrimaryNames()...) {
		report.Pools[recoveryPoolName(name)] = &RecoveryPool{}
		root := s.root(name)
		list, err := os.ReadDir(filepath.Join(root, "snapshots"))
		if err != nil {
			return err
		}
		for _, entry := range list {
			id := entry.Name()
			if found[id] {
				return errors.New("多个主池包含同一版本，拒绝重建")
			}
			found[id] = true
			if old, ok := s.locations.Load(id); ok && old != name {
				return errors.New("版本主池与控制库不一致")
			}
			s.locations.Store(id, name)
			entries = append(entries, entry)
		}
		markers := filepath.Join(root, "tombstones")
		if err = checkDir(markers); err == nil {
			list, err = os.ReadDir(markers)
			if err != nil {
				return err
			}
			for _, marker := range list {
				id := marker.Name()
				if strings.HasPrefix(id, ".pending-") {
					continue
				}
				if old, ok := s.locations.Load(id); ok && old != name {
					return errors.New("删除记录与版本主池不一致")
				}
				s.locations.Store(id, name)
				valid, e := s.removed(id)
				if e != nil || !valid {
					return errors.New("存在不可验证的删除记录")
				}
				gone[id] = true
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	deleted, err := s.db.Query("SELECT id FROM removals WHERE deleted>0")
	if err != nil {
		return err
	}
	for _, row := range deleted {
		gone[row[0]] = true
	}
	known, err := s.db.Query("SELECT s.id,s.status,r.job FROM snapshots s JOIN runs r ON r.id=s.id")
	if err != nil {
		return err
	}
	existing := map[string]bool{}
	removedSuspects := map[string]bool{}
	for _, row := range known {
		existing[row[0]] = true
		if gone[row[0]] && row[1] == "suspect" {
			removedSuspects[row[2]] = true
		}
	}
	report.Excluded = len(gone)
	for id := range gone {
		report.Pools[recoveryPoolName(s.location(id))].Excluded++
	}
	reasons := map[string]string{}
	var versions []Version
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		id := entry.Name()
		if gone[id] {
			continue
		}
		if !idPattern.MatchString(id) || !entry.IsDir() {
			reasons[id] = "invalid-entry"
			continue
		}
		v, _, err := s.verifyTree(ctx, s.version(id), id)
		if err != nil {
			reasons[id] = "verification-failed"
			continue
		}
		versions = append(versions, v)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	sort.Slice(versions, func(i, j int) bool { return versions[i].Started < versions[j].Started })
	return s.db.Transaction(func() error {
		if err := s.interruptRecoveredWork(&report.Impact); err != nil {
			return err
		}
		outbox, err := s.db.Query("SELECT 1 FROM sqlite_master WHERE type='table' AND name='notice_routes'")
		if err != nil {
			return err
		}
		if len(outbox) > 0 {
			if err = s.db.Exec("DELETE FROM notice_routes"); err != nil {
				return err
			}
			if err = s.db.Exec("UPDATE outbox SET state='retired',detail='控制库重建' WHERE state IN ('queued','sending','failed','paused')"); err != nil {
				return err
			}
		}
		for _, q := range []string{
			"UPDATE replicas SET enabled=0",
			"UPDATE copies SET state='failed',phase='控制库重建，请核对目标' WHERE " + pendingRecoveryCopies,
			"DELETE FROM removals", "DELETE FROM retention", "DELETE FROM alarms",
			"UPDATE runs SET state='failed',error='控制库重建' WHERE state='running'",
			"UPDATE protection SET expires=0,locked=1,requested=0",
		} {
			if err := s.db.Exec(q); err != nil {
				return err
			}
		}
		// A recovered checkpoint can predate a cancellation or a successful
		// removal. Never carry deletion authority to a replacement node.
		cleanup, e := s.db.Query("SELECT 1 FROM sqlite_master WHERE type='table' AND name='replica_cleanup'")
		if e != nil {
			return e
		}
		if len(cleanup) > 0 {
			if e = s.db.Exec("UPDATE replica_cleanup SET state='blocked',detail='控制库重建，已停止旧清理申请，请重新核对' WHERE state IN ('waiting','deleting')"); e != nil {
				return e
			}
			if e = s.db.Exec("UPDATE copies SET state='failed',phase='控制库重建，清理结果待核对' WHERE state='retiring'"); e != nil {
				return e
			}
		}
		tables, err := s.db.Query("SELECT name FROM sqlite_master WHERE type='table' AND name='plans'")
		if err != nil {
			return err
		}
		if len(tables) > 0 {
			drillTables, e := s.db.Query("SELECT 1 FROM sqlite_master WHERE type='table' AND name='drill_plans'")
			if e != nil {
				return e
			}
			if len(drillTables) > 0 {
				if e = s.db.Exec("UPDATE drill_plans SET days=0,due=0"); e != nil {
					return e
				}
				if e = s.db.Exec("UPDATE drills SET state='interrupted',ended=unixepoch(),phase='控制库重建' WHERE state IN ('running','queued')"); e != nil {
					return e
				}
			}
			replicaPlans, e := s.db.Query("SELECT 1 FROM sqlite_master WHERE type='table' AND name='replica_drill_plans'")
			if e != nil {
				return e
			}
			if len(replicaPlans) > 0 {
				if e = s.db.Exec("UPDATE replica_drill_plans SET days=0,due=0"); e != nil {
					return e
				}
				if e = s.db.Exec("UPDATE replica_drills SET state='interrupted',ended=unixepoch(),phase='控制库重建' WHERE state IN ('running','queued')"); e != nil {
					return e
				}
			}
			for _, q := range []string{
				"UPDATE plans SET due=0",
				"UPDATE queue SET state='canceled',ended=unixepoch(),phase='控制库重建' WHERE state IN ('running','queued','canceling')",
				"UPDATE accounts SET role='disabled',scope='',salt='',hash='',revision=lower(hex(randomblob(16)))",
			} {
				if err := s.db.Exec(q); err != nil {
					return err
				}
			}
		}
		for id := range gone {
			delete(existing, id)
			if err := s.db.Exec("DELETE FROM snapshots WHERE id=?", id); err != nil {
				return err
			}
			if err := s.db.Exec("INSERT INTO removals VALUES(?,unixepoch())", id); err != nil {
				return err
			}
		}
		var recovered []string
		for _, v := range versions {
			if err := ctx.Err(); err != nil {
				return err
			}
			if existing[v.ID] {
				status, err := s.indexStatus(s.db, v)
				if err != nil {
					return err
				}
				if status == "" {
					return fmt.Errorf("控制库与签名冲突 %s", v.ID)
				}
				if status != "ready" {
					recovered = append(recovered, v.ID)
				}
				delete(existing, v.ID)
			} else {
				if err := s.db.Exec("INSERT OR IGNORE INTO jobs VALUES(?,'recovered:unknown')", v.Job); err != nil {
					return err
				}
				if err := s.db.Exec("INSERT INTO runs(id,job,started,state) VALUES(?,?,?,'succeeded') ON CONFLICT(id) DO UPDATE SET job=excluded.job,started=excluded.started,state='succeeded',error=''", v.ID, v.Job, v.Started); err != nil {
					return err
				}
				if err := s.register(v); err != nil {
					return err
				}
				if v.Primary != "" {
					if err := s.db.Exec("INSERT OR IGNORE INTO primary_locations VALUES(?,?,?)", v.ID, v.Primary, s.Primaries[v.Primary].ID); err != nil {
						return err
					}
				}
				report.Added++
				report.Pools[recoveryPoolName(s.location(v.ID))].Added++
			}
			if err := s.db.Exec("UPDATE protection SET checked=unixepoch(),locked=1 WHERE id=?", v.ID); err != nil {
				return err
			}
			report.Verified++
			report.Pools[recoveryPoolName(s.location(v.ID))].Verified++
		}
		// Status changes trigger job-wide integrity incidents. Quarantine only
		// unmatched snapshots, before clearing any prior suspect status.
		for id := range existing {
			if err := s.db.Exec("UPDATE snapshots SET status='suspect' WHERE id=?", id); err != nil {
				return err
			}
			if reasons[id] == "" {
				reasons[id] = "missing"
			}
		}
		for _, id := range recovered {
			if err := s.db.Exec("UPDATE snapshots SET status='ready' WHERE id=?", id); err != nil {
				return err
			}
		}
		if err := s.resolveRemovedIncidents(removedSuspects); err != nil {
			return err
		}
		for id := range reasons {
			report.Quarantined = append(report.Quarantined, id)
		}
		sort.Strings(report.Quarantined)
		for _, id := range report.Quarantined {
			primary := recoveryPoolName(s.location(id))
			report.Pools[primary].Quarantined++
			report.Issues = append(report.Issues, RecoveryIssue{ID: id, Primary: primary, Reason: reasons[id]})
		}
		return s.db.Exec("INSERT INTO audit(action,version,result) VALUES('rebuild',?,'verified')", s.Repo)
	})
}

// Removing a tombstoned snapshot does not fire the suspect-to-ready trigger.
// Clear the old alert only after verifying the remaining snapshots of its job.
func (s *Store) resolveRemovedIncidents(jobs map[string]bool) error {
	if len(jobs) == 0 {
		return nil
	}
	tables, err := s.db.Query("SELECT 1 FROM sqlite_master WHERE type='table' AND name='incidents'")
	if err != nil || len(tables) == 0 {
		return err
	}
	for job := range jobs {
		if err := s.db.Exec(`UPDATE incidents SET closed=unixepoch()
 WHERE job=? AND kind='integrity' AND closed IS NULL
 AND EXISTS(SELECT 1 FROM snapshots s JOIN runs r USING(id) WHERE r.job=incidents.job AND s.status='ready')
 AND NOT EXISTS(SELECT 1 FROM snapshots s JOIN runs r USING(id) WHERE r.job=incidents.job AND s.status='suspect')`, job); err != nil {
			return err
		}
	}
	return nil
}
