package console

import (
	"alinkbackup/internal/backup"
	"alinkbackup/internal/catalog"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"
)

type Console struct {
	previewReads    map[string]string
	checkPreviews   map[string]checkPreview
	checkCancels    map[string]context.CancelFunc
	reviewCancels   map[string]context.CancelFunc
	dirPreviews     map[string]directoryPreview
	archivePreviews map[string]archivePreview
	archiveRuns     map[string]*archiveRun
	backfills       map[string]backfillPreview
	staggers        map[string]staggerPreview
	staggerBatches  map[string]staggerBatch
	diagnostics     diagnosticState
	batches         map[string]batchPreview
	profiles        map[string]profile
	connections     map[string]connectionInput
	profilePath     string
	connecting      bool
	settings        settingsVersion
	transfers       transferGate
	nextTrim        int64
	opened          int64
	sampledAt       int64
	sampleError     bool
	channels        map[string]channel
	destinations    map[string]backup.Destination
	targets         map[string]backup.Target
	probes          map[string]backup.ProbeResult
	probeTimes      map[string]int64
	probing         map[string]bool
	primaryBusy     map[string]bool
	poolLabels      map[string]string
	control         controlSettings
	nextMaintenance time.Time
	store           *backup.Store
	db              *catalog.DB
	sources         map[string]backup.Source
	mu              sync.Mutex // Serializes control transactions, never held during rsync or HTTP writes.
	sessions        map[string]session
	attempts        map[string]attempt
	catalogPath     string
	catalogReaders  chan struct{}
	hashing         chan struct{}
	wake            chan struct{}
	cancel          context.CancelFunc
}

var key = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$")

func token() string { var b [16]byte; rand.Read(b[:]); return hex.EncodeToString(b[:]) }

func openDB(state string) (*catalog.DB, error) {
	db, err := catalog.Open(filepath.Join(state, "catalog.db"), false)
	if err != nil {
		return nil, err
	}
	err = db.Transaction(func() error {
		for _, q := range []string{
			"CREATE TABLE IF NOT EXISTS accounts(name TEXT PRIMARY KEY,role TEXT,scope TEXT,salt TEXT,hash TEXT,revision TEXT)",
			"CREATE TABLE IF NOT EXISTS account_grants(name TEXT NOT NULL REFERENCES accounts(name) ON DELETE CASCADE,role TEXT NOT NULL,scope TEXT NOT NULL,PRIMARY KEY(name,role))",
			`CREATE TABLE IF NOT EXISTS archive_checks(id TEXT PRIMARY KEY,copy INTEGER NOT NULL REFERENCES copies(id),actor TEXT NOT NULL,revision TEXT NOT NULL,destination TEXT NOT NULL,binding TEXT NOT NULL,created INTEGER NOT NULL,state TEXT NOT NULL,phase TEXT NOT NULL,ended INTEGER,items TEXT NOT NULL,total INTEGER NOT NULL,passed INTEGER DEFAULT 0,failed INTEGER DEFAULT 0,receipt TEXT NOT NULL DEFAULT '')`,
			"CREATE UNIQUE INDEX IF NOT EXISTS archive_check_active ON archive_checks(copy) WHERE state IN ('queued','running','canceling')",
			"CREATE INDEX IF NOT EXISTS archive_check_actor ON archive_checks(actor,created)",
			`CREATE TABLE IF NOT EXISTS archive_check_retries(run TEXT PRIMARY KEY REFERENCES archive_checks(id) ON DELETE CASCADE,parent TEXT NOT NULL REFERENCES archive_checks(id))`,
			`CREATE TABLE IF NOT EXISTS archive_check_stats(run TEXT PRIMARY KEY REFERENCES archive_checks(id) ON DELETE CASCADE,logical INTEGER NOT NULL,parts INTEGER NOT NULL,planned INTEGER NOT NULL,dirs INTEGER NOT NULL,links INTEGER NOT NULL,read_parts INTEGER NOT NULL DEFAULT 0,read_bytes INTEGER NOT NULL DEFAULT 0)`,
			`CREATE TABLE IF NOT EXISTS replica_restores(id TEXT PRIMARY KEY,copy INTEGER NOT NULL REFERENCES copies(id),actor TEXT NOT NULL,revision TEXT NOT NULL,destination TEXT NOT NULL,binding TEXT NOT NULL,created INTEGER NOT NULL,state TEXT NOT NULL,phase TEXT NOT NULL,ended INTEGER,restored INTEGER DEFAULT 0,warnings INTEGER DEFAULT 0)`,
			`CREATE TABLE IF NOT EXISTS restore_locations(run TEXT PRIMARY KEY REFERENCES replica_restores(id) ON DELETE CASCADE,binding TEXT NOT NULL,selection TEXT NOT NULL DEFAULT '')`,
			`CREATE TABLE IF NOT EXISTS restore_reviews(id TEXT PRIMARY KEY,run TEXT NOT NULL REFERENCES replica_restores(id) ON DELETE CASCADE,revision TEXT NOT NULL,state TEXT NOT NULL,created INTEGER NOT NULL,ended INTEGER,phase TEXT NOT NULL,body TEXT NOT NULL DEFAULT '')`,
			`CREATE TABLE IF NOT EXISTS restore_review_issues(review TEXT NOT NULL REFERENCES restore_reviews(id) ON DELETE CASCADE,seq INTEGER NOT NULL,path TEXT NOT NULL,kinds TEXT NOT NULL,recoverable INTEGER NOT NULL,PRIMARY KEY(review,seq)) WITHOUT ROWID`,
			`CREATE TABLE IF NOT EXISTS restore_repairs(run TEXT PRIMARY KEY REFERENCES replica_restores(id) ON DELETE CASCADE,review TEXT NOT NULL REFERENCES restore_reviews(id))`,
			"CREATE INDEX IF NOT EXISTS restore_repairs_review ON restore_repairs(review)",
			"CREATE UNIQUE INDEX IF NOT EXISTS restore_review_active ON restore_reviews(run) WHERE state IN ('queued','running','canceling')",
			"CREATE INDEX IF NOT EXISTS restore_issue_path ON restore_review_issues(review,path)",
			"CREATE INDEX IF NOT EXISTS restore_review_history ON restore_reviews(run,created)",
			`CREATE TABLE IF NOT EXISTS replica_restore_progress(run TEXT PRIMARY KEY REFERENCES replica_restores(id) ON DELETE CASCADE,body TEXT NOT NULL)`,
			`CREATE TABLE IF NOT EXISTS replica_restore_retries(run TEXT PRIMARY KEY REFERENCES replica_restores(id) ON DELETE CASCADE,parent TEXT NOT NULL REFERENCES replica_restores(id), CHECK(run<>parent))`,
			"CREATE INDEX IF NOT EXISTS restore_retry_parent ON replica_restore_retries(parent)",
			`CREATE TABLE IF NOT EXISTS replica_restore_sources(run TEXT PRIMARY KEY REFERENCES replica_restores(id) ON DELETE CASCADE,reference INTEGER NOT NULL REFERENCES copies(id))`,
			`CREATE TABLE IF NOT EXISTS replica_restore_details(run TEXT PRIMARY KEY REFERENCES replica_restores(id) ON DELETE CASCADE,scope TEXT NOT NULL,report TEXT NOT NULL DEFAULT '')`,
			"CREATE INDEX IF NOT EXISTS replica_restore_copy_run ON replica_restores(copy,id)",
			"CREATE UNIQUE INDEX IF NOT EXISTS replica_restore_active ON replica_restores(copy) WHERE state IN ('queued','running')",
			"CREATE INDEX IF NOT EXISTS replica_restore_history ON replica_restores(actor,created)",
			`CREATE TABLE IF NOT EXISTS backfills(id INTEGER PRIMARY KEY,replica TEXT NOT NULL REFERENCES replicas(id),actor TEXT NOT NULL,created INTEGER NOT NULL,mode TEXT NOT NULL)`,
			"CREATE INDEX IF NOT EXISTS backfill_replica ON backfills(replica,id)",
			"CREATE TABLE IF NOT EXISTS backfill_items(batch INTEGER NOT NULL REFERENCES backfills(id),copy INTEGER PRIMARY KEY REFERENCES copies(id))",
			"CREATE INDEX IF NOT EXISTS backfill_batch ON backfill_items(batch)",
			"CREATE TABLE IF NOT EXISTS replica_cleanup(copy INTEGER PRIMARY KEY REFERENCES copies(id),ticket TEXT NOT NULL,state TEXT NOT NULL,due INTEGER NOT NULL,manifest TEXT NOT NULL DEFAULT '',detail TEXT NOT NULL DEFAULT '')",
			"CREATE INDEX IF NOT EXISTS cleanup_due ON replica_cleanup(state,due)",
			"CREATE TABLE IF NOT EXISTS replica_freshness(replica TEXT PRIMARY KEY REFERENCES replicas(id) ON DELETE CASCADE,lag_hours INTEGER NOT NULL,max_hours INTEGER NOT NULL,revision TEXT NOT NULL)",
			replicaDifferences,
			// A short inspection can acquire and release its reference between
			// maintenance ticks. Revoke the old deadline in the same write.
			`CREATE TRIGGER IF NOT EXISTS copy_pin_insert AFTER INSERT ON copies
 WHEN NEW.state NOT IN ('succeeded','abandoned','expired')
 BEGIN UPDATE protection SET expires=0 WHERE id=NEW.origin AND expires<>0; END`,
			`CREATE TRIGGER IF NOT EXISTS copy_pin_update AFTER UPDATE OF state ON copies
 WHEN NEW.state NOT IN ('succeeded','abandoned','expired')
 BEGIN UPDATE protection SET expires=0 WHERE id=NEW.origin AND expires<>0; END`,
			"CREATE TABLE IF NOT EXISTS replica_retention(replica TEXT PRIMARY KEY REFERENCES replicas(id),enabled INTEGER NOT NULL,recent INTEGER NOT NULL,days INTEGER NOT NULL,warn_mib INTEGER NOT NULL,revision TEXT NOT NULL)",
			`CREATE TABLE IF NOT EXISTS copy_attempts(
 copy INTEGER NOT NULL REFERENCES copies(id) ON DELETE CASCADE,
 attempt INTEGER NOT NULL,kind TEXT NOT NULL,started INTEGER NOT NULL,ended INTEGER,
 rate INTEGER NOT NULL,hours INTEGER NOT NULL,state TEXT NOT NULL,phase TEXT NOT NULL,result TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(copy,attempt))`,
			"CREATE TABLE IF NOT EXISTS replica_copy_facts(copy INTEGER PRIMARY KEY REFERENCES copies(id) ON DELETE CASCADE,published INTEGER NOT NULL,locked_through INTEGER NOT NULL)",
			"INSERT OR IGNORE INTO replica_copy_facts SELECT id,checked,0 FROM copies WHERE checked>0",
			"CREATE TABLE IF NOT EXISTS replica_lock_checks(copy INTEGER PRIMARY KEY REFERENCES replica_copy_facts(copy) ON DELETE CASCADE,checked INTEGER NOT NULL,protected_until INTEGER NOT NULL CHECK(protected_until>0))",
			"CREATE TABLE IF NOT EXISTS policy_templates(id TEXT PRIMARY KEY,name TEXT UNIQUE NOT NULL,revision TEXT NOT NULL,body TEXT NOT NULL,actor TEXT NOT NULL,updated INTEGER NOT NULL)",
			"CREATE TABLE IF NOT EXISTS web_connections(id TEXT PRIMARY KEY,body TEXT NOT NULL,fingerprint TEXT NOT NULL)",
			"CREATE TABLE IF NOT EXISTS web_pools(name TEXT PRIMARY KEY, pool TEXT UNIQUE NOT NULL, fingerprint TEXT NOT NULL, label TEXT NOT NULL, ready INTEGER DEFAULT 0)",
			"CREATE TABLE IF NOT EXISTS pending_pool_locks(pool TEXT PRIMARY KEY REFERENCES web_pools(pool) ON DELETE CASCADE,deadline INTEGER NOT NULL CHECK(deadline>0))",
			"CREATE TABLE IF NOT EXISTS hosts(id TEXT PRIMARY KEY,name TEXT UNIQUE,fingerprint TEXT,probe TEXT DEFAULT '',checked INTEGER DEFAULT 0)",
			"CREATE TABLE IF NOT EXISTS primary_checks(name TEXT PRIMARY KEY,checked INTEGER,message TEXT,identity_ok INTEGER,written INTEGER,readback INTEGER,hardlink INTEGER,cleaned INTEGER)",
			"CREATE TABLE IF NOT EXISTS host_groups(host TEXT PRIMARY KEY REFERENCES hosts(id) ON DELETE CASCADE,label TEXT NOT NULL,revision TEXT NOT NULL)",
			"CREATE TABLE IF NOT EXISTS plans(id TEXT PRIMARY KEY,name TEXT UNIQUE,host TEXT REFERENCES hosts(id),cron TEXT,zone TEXT,due INTEGER)",
			"CREATE TABLE IF NOT EXISTS plan_options(job TEXT PRIMARY KEY REFERENCES plans(id) ON DELETE CASCADE,body TEXT NOT NULL)",
			"CREATE TABLE IF NOT EXISTS inspection_plans(job TEXT NOT NULL REFERENCES plans(id) ON DELETE CASCADE,replica TEXT NOT NULL,days INTEGER NOT NULL,PRIMARY KEY(job,replica))",
			"CREATE TABLE IF NOT EXISTS inspections(id TEXT PRIMARY KEY,job TEXT NOT NULL,origin TEXT NOT NULL,replica TEXT NOT NULL,target TEXT NOT NULL,digest TEXT NOT NULL,bytes INTEGER NOT NULL,reason TEXT NOT NULL,started INTEGER NOT NULL,ended INTEGER,state TEXT NOT NULL DEFAULT 'running',phase TEXT NOT NULL DEFAULT '核对版本身份',done INTEGER NOT NULL DEFAULT 0)",
			"CREATE INDEX IF NOT EXISTS inspection_blocked ON inspections(origin,ended) WHERE replica='' AND state='blocked'",
			"CREATE INDEX IF NOT EXISTS inspection_history ON inspections(job,started)",
			"CREATE TABLE IF NOT EXISTS plan_archives(job TEXT PRIMARY KEY REFERENCES plans(id),at INTEGER NOT NULL)",
			"CREATE TABLE IF NOT EXISTS plan_changes(seq INTEGER PRIMARY KEY,job TEXT NOT NULL,actor TEXT NOT NULL,at INTEGER NOT NULL,action TEXT NOT NULL,body TEXT NOT NULL)",
			"CREATE INDEX IF NOT EXISTS changes_by_job ON plan_changes(job,seq)",
			"CREATE TRIGGER IF NOT EXISTS archived_run BEFORE INSERT ON runs WHEN NEW.state='running' AND EXISTS(SELECT 1 FROM plan_archives WHERE job=NEW.job) BEGIN SELECT RAISE(ABORT,'任务已归档'); END",
			"CREATE TABLE IF NOT EXISTS drill_plans(job TEXT PRIMARY KEY REFERENCES plans(id),days INTEGER NOT NULL,samples INTEGER NOT NULL,mib INTEGER NOT NULL,due INTEGER NOT NULL)",
			"CREATE TABLE IF NOT EXISTS drills(id TEXT PRIMARY KEY,job TEXT NOT NULL REFERENCES plans(id),actor TEXT NOT NULL,created INTEGER NOT NULL,samples INTEGER NOT NULL,mib INTEGER NOT NULL,state TEXT NOT NULL,phase TEXT NOT NULL,version TEXT,started INTEGER,ended INTEGER,elapsed INTEGER,report TEXT)",
			"CREATE UNIQUE INDEX IF NOT EXISTS drill_active ON drills(job) WHERE state IN ('queued','running')",
			"CREATE INDEX IF NOT EXISTS drill_history ON drills(job,state,ended)",
			"CREATE TABLE IF NOT EXISTS replica_drill_plans(replica TEXT PRIMARY KEY REFERENCES replicas(id),days INTEGER NOT NULL,samples INTEGER NOT NULL,mib INTEGER NOT NULL,due INTEGER NOT NULL)",
			"CREATE TABLE IF NOT EXISTS replica_drills(id TEXT PRIMARY KEY,replica TEXT NOT NULL REFERENCES replicas(id),actor TEXT NOT NULL,created INTEGER NOT NULL,samples INTEGER NOT NULL,mib INTEGER NOT NULL,state TEXT NOT NULL,phase TEXT NOT NULL,version TEXT,started INTEGER,ended INTEGER,elapsed INTEGER,report TEXT)",
			"CREATE UNIQUE INDEX IF NOT EXISTS replica_drill_active ON replica_drills(replica) WHERE state IN ('queued','running')",
			"CREATE INDEX IF NOT EXISTS replica_drill_history ON replica_drills(replica,state,ended)",
			`CREATE TABLE IF NOT EXISTS stagger_history(id INTEGER PRIMARY KEY,actor TEXT NOT NULL,applied INTEGER NOT NULL,changed INTEGER NOT NULL,body TEXT NOT NULL,guards TEXT NOT NULL,restored INTEGER NOT NULL DEFAULT 0,restorer TEXT NOT NULL DEFAULT '')`,
			"CREATE TABLE IF NOT EXISTS run_options(run TEXT PRIMARY KEY REFERENCES queue(id) ON DELETE CASCADE,body TEXT NOT NULL)",
			"CREATE TABLE IF NOT EXISTS queue(id TEXT PRIMARY KEY,job TEXT REFERENCES plans(id),actor TEXT,created INTEGER,started INTEGER,ended INTEGER,state TEXT,phase TEXT)",
			`CREATE TABLE IF NOT EXISTS run_stages(
 run TEXT NOT NULL REFERENCES queue(id) ON DELETE CASCADE,
 stage TEXT NOT NULL, started INTEGER NOT NULL DEFAULT (unixepoch()), detail TEXT NOT NULL,
 PRIMARY KEY(run,stage))`,
			"CREATE TABLE IF NOT EXISTS run_metrics(run TEXT PRIMARY KEY REFERENCES queue(id) ON DELETE CASCADE,estimate_exit INTEGER,transfer_exit INTEGER,entries INTEGER,bytes INTEGER,rate INTEGER,hours INTEGER)",
			"CREATE TABLE IF NOT EXISTS plan_flows(job TEXT PRIMARY KEY REFERENCES plans(id) ON DELETE CASCADE,predecessor TEXT REFERENCES plans(id),opens TEXT NOT NULL,closes TEXT NOT NULL,retries INTEGER NOT NULL)",
			"CREATE TABLE IF NOT EXISTS run_flows(run TEXT PRIMARY KEY REFERENCES queue(id),previous TEXT REFERENCES queue(id),opens TEXT NOT NULL,closes TEXT NOT NULL,zone TEXT NOT NULL,retries INTEGER NOT NULL)",
			"CREATE INDEX IF NOT EXISTS flow_followers ON run_flows(previous)",
			"CREATE TABLE IF NOT EXISTS report_sizes(id TEXT PRIMARY KEY,bytes INTEGER NOT NULL)",
			"CREATE TRIGGER IF NOT EXISTS capture_report_size AFTER INSERT ON snapshots BEGIN INSERT OR IGNORE INTO report_sizes(id,bytes) VALUES(NEW.id,NEW.bytes); END",
			"INSERT OR IGNORE INTO report_sizes(id,bytes) SELECT id,bytes FROM snapshots",
			"CREATE INDEX IF NOT EXISTS report_copies ON copies(origin,state,checked)",
			"CREATE TABLE IF NOT EXISTS backup_retries(run TEXT PRIMARY KEY REFERENCES queue(id),origin TEXT NOT NULL,attempt INTEGER NOT NULL,due INTEGER NOT NULL)",
			"CREATE UNIQUE INDEX IF NOT EXISTS one_active ON queue(job) WHERE state IN ('queued','running','canceling')",
			"CREATE TABLE IF NOT EXISTS requests(actor TEXT,job TEXT,key TEXT,run TEXT REFERENCES queue(id),PRIMARY KEY(actor,job,key))",
			"CREATE TABLE IF NOT EXISTS events(seq INTEGER PRIMARY KEY,run TEXT REFERENCES queue(id),at INTEGER,message TEXT)",
			"CREATE INDEX IF NOT EXISTS event_run ON events(run,seq)",
			"CREATE INDEX IF NOT EXISTS queue_ended ON queue(ended)",
			"CREATE INDEX IF NOT EXISTS queue_job ON queue(job)",
			`CREATE TABLE IF NOT EXISTS diagnostic_runs(id INTEGER PRIMARY KEY,mode TEXT NOT NULL,actor TEXT NOT NULL,started INTEGER NOT NULL,ended INTEGER NOT NULL)`,
			`CREATE TABLE IF NOT EXISTS diagnostic_results(run INTEGER REFERENCES diagnostic_runs(id) ON DELETE CASCADE,category TEXT NOT NULL,subject TEXT NOT NULL,
             name TEXT NOT NULL,state TEXT NOT NULL,checked INTEGER NOT NULL,message TEXT NOT NULL,advice TEXT NOT NULL,previous TEXT,PRIMARY KEY(run,category,subject))`,
			"CREATE INDEX IF NOT EXISTS diagnostic_expiry ON diagnostic_runs(ended)",
			`CREATE TABLE IF NOT EXISTS diagnostic_groups(id TEXT PRIMARY KEY,revision TEXT NOT NULL,name TEXT NOT NULL UNIQUE,minutes INTEGER NOT NULL,due INTEGER NOT NULL,starts INTEGER NOT NULL,ends INTEGER NOT NULL)`,
			`CREATE TABLE IF NOT EXISTS maintenance_windows(group_id TEXT PRIMARY KEY REFERENCES diagnostic_groups(id) ON DELETE CASCADE,body TEXT NOT NULL)`,
			`CREATE TABLE IF NOT EXISTS diagnostic_members(kind TEXT PRIMARY KEY,group_id TEXT NOT NULL REFERENCES diagnostic_groups(id) ON DELETE CASCADE)`,
			"CREATE INDEX IF NOT EXISTS diagnostic_members_group ON diagnostic_members(group_id)",
			"CREATE TABLE IF NOT EXISTS diagnostic_policy(id INTEGER PRIMARY KEY,revision TEXT NOT NULL,body TEXT NOT NULL,due INTEGER NOT NULL)",
			"CREATE TABLE IF NOT EXISTS diagnostic_failures(kind TEXT PRIMARY KEY,name TEXT NOT NULL,failures INTEGER NOT NULL)",
			"CREATE INDEX IF NOT EXISTS diagnostic_subject ON diagnostic_results(category,subject,run)",
			"CREATE TABLE IF NOT EXISTS primary_volume_history(name TEXT NOT NULL,pool TEXT NOT NULL,hour INTEGER NOT NULL,at INTEGER NOT NULL,total TEXT,free TEXT,filesystem TEXT NOT NULL,PRIMARY KEY(name,pool,hour)) WITHOUT ROWID",
			"CREATE TABLE IF NOT EXISTS volume_history(hour INTEGER PRIMARY KEY,at INTEGER NOT NULL,pool_total TEXT,pool_free TEXT,control_total TEXT,control_free TEXT)",
			"CREATE TABLE IF NOT EXISTS control_publications(name TEXT PRIMARY KEY,digest TEXT NOT NULL CHECK(length(digest)=64)) WITHOUT ROWID",
			"CREATE TABLE IF NOT EXISTS activity(seq INTEGER PRIMARY KEY,at INTEGER,actor TEXT,action TEXT,target TEXT)",
			stopCleanupOnLock,
			"CREATE INDEX IF NOT EXISTS control_activity ON activity(action,seq DESC,target) WHERE actor='@worker'",
			"CREATE TABLE IF NOT EXISTS runtime_settings(id INTEGER PRIMARY KEY,at INTEGER NOT NULL,actor TEXT NOT NULL,body TEXT NOT NULL,origin INTEGER NOT NULL)",
		} {
			if err := db.Exec(q); err != nil {
				return err
			}
		}
		// Old rows retain their original location binding. Never generate a
		// new approval digest from historical selection data during upgrade.
		cols, err := db.Query("SELECT 1 FROM pragma_table_info('restore_locations') WHERE name='selection'")
		if err != nil {
			return err
		}
		if len(cols) == 0 {
			if err := db.Exec("ALTER TABLE restore_locations ADD COLUMN selection TEXT NOT NULL DEFAULT ''"); err != nil {
				return err
			}
		}
		cols, err = db.Query("SELECT 1 FROM pragma_table_info('archive_checks') WHERE name='receipt'")
		if err != nil {
			return err
		}
		if len(cols) == 0 {
			if err := db.Exec("ALTER TABLE archive_checks ADD COLUMN receipt TEXT NOT NULL DEFAULT ''"); err != nil {
				return err
			}
		}
		if err := auditSchema(db); err != nil {
			return err
		}
		if err := freshnessSchema(db); err != nil {
			return err
		}
		if err := noticeSchema(db); err != nil {
			return err
		}
		if err := incidentSchema(db); err != nil {
			return err
		}
		return reminderSchema(db)
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func audit(db *catalog.DB, actor, action, target string) error {
	return db.Exec("INSERT INTO activity(at,actor,action,target) VALUES(unixepoch(),?,?,?)", actor, action, target)
}

func loadSources(path string) (map[string]backup.Source, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var sources map[string]backup.Source
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if dec.Decode(&sources) != nil || dec.Decode(new(any)) != io.EOF || len(sources) == 0 {
		return nil, errors.New("来源配置应为非空 JSON 对象")
	}
	for id, s := range sources {
		if err := s.ValidateVM(); err != nil {
			return nil, err
		}
		if err := s.ValidateWindows(); err != nil {
			return nil, err
		}
		if !key.MatchString(id) {
			return nil, errors.New("来源标识无效")
		}
		if s.Database != nil {
			if err := s.Database.Validate(); err != nil {
				return nil, err
			}
			if s.Local != "" || s.Host != "" || s.User != "" || s.KnownHosts != "" || s.Identity != "" || s.Port != 0 || s.Export {
				return nil, backup.ErrDBConfig
			}
		} else if s.Local != "" {
			if !filepath.IsAbs(s.Local) || s.Host != "" || s.User != "" || s.Identity != "" || s.KnownHosts != "" {
				return nil, fmt.Errorf("本地来源 %s 配置无效", id)
			}
		} else if s.Host == "" || s.User == "" || s.Identity == "" || s.KnownHosts == "" || s.Port < 1 || s.Port > 65535 {
			return nil, fmt.Errorf("SSH 来源 %s 配置不完整", id)
		}
	}
	return sources, nil
}

func DatabaseSource(path, id string) (backup.Source, error) {
	sources, err := loadSources(path)
	if err != nil {
		return backup.Source{}, err
	}
	src := sources[id]
	if src.Database == nil {
		return backup.Source{}, errors.New("请指定已配置的在线数据库来源")
	}
	return src, nil
}

func fingerprint(src backup.Source) string {
	data, _ := json.Marshal(src)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func (c *Console) source(id, fprint string) (backup.Source, error) {
	c.mu.Lock()
	src, ok := c.sources[id]
	c.mu.Unlock()
	if !ok || fingerprint(src) != fprint {
		return src, errors.New("来源已移除或变更，请登记新来源")
	}
	if src.Local != "" {
		real, err := filepath.EvalSymlinks(src.Local)
		if err != nil || real != filepath.Clean(src.Local) {
			return src, errors.New("本地源目录不可用或含符号链接")
		}
	}
	return src, nil
}

// CheckConfig does not reconcile the queue, create accounts or start a listener.
func CheckConfig(store *backup.Store, path, targets, destinations, dir, key string) error {
	return CheckServeConfig(store, "", path, targets, destinations, dir, key, "")
}
func CheckServeConfig(store *backup.Store, state, path, targets, destinations, dir, key, profiles string) error {
	sources, err := loadSources(path)
	if err != nil {
		return err
	}
	c := &Console{store: store, sources: sources}
	if state != "" {
		c.db, err = catalog.Open(filepath.Join(state, "catalog.db"), false)
		if err != nil {
			return err
		}
		defer c.db.Close()
	}
	if err = c.ConfigureControl(dir, key, path); err != nil {
		return err
	}
	if err = c.ConfigureStorage(targets, profiles); err != nil {
		return err
	}
	for id, src := range sources {
		if _, err = c.source(id, fingerprint(src)); err != nil {
			return err
		}
		if err = store.ValidateSource(src); err != nil {
			return err
		}
	}
	return c.ConfigureDestinations(destinations)
}

func Open(ctx context.Context, state, path string, store *backup.Store) (*Console, error) {
	sources, err := loadSources(path)
	if err != nil {
		return nil, err
	}
	if err = store.Reconcile(ctx); err != nil {
		return nil, err
	}
	db, err := openDB(state)
	if err != nil {
		return nil, err
	}
	c := &Console{db: db, store: store, sources: sources, sessions: map[string]session{}, attempts: map[string]attempt{}, catalogPath: filepath.Join(state, "catalog.db"), catalogReaders: make(chan struct{}, 2), hashing: make(chan struct{}, 2), wake: make(chan struct{}, 1)}
	// Recover after an interrupted worker, including a crash between publication and UI update.
	err = db.Transaction(func() error {
		var e error
		if c.settings, e = c.loadSettings(); e != nil {
			return e
		}
		if e = c.db.Exec("UPDATE inspections SET state='interrupted',phase='服务中断，未确认结果',ended=unixepoch() WHERE state='running'"); e != nil {
			return e
		}
		if e = db.Exec("UPDATE archive_checks SET state='interrupted',phase='服务中断，保留已完成明细',ended=unixepoch() WHERE state IN ('running','canceling')"); e != nil {
			return e
		}
		if e = db.Exec("DELETE FROM restore_review_issues WHERE review IN (SELECT id FROM restore_reviews WHERE state IN ('running','canceling'))"); e != nil {
			return e
		}
		if e = db.Exec("UPDATE restore_reviews SET state='interrupted',phase='服务中断，请重新复查',ended=unixepoch() WHERE state IN ('running','canceling')"); e != nil {
			return e
		}
		if e = db.Exec("UPDATE replica_restores SET state='interrupted',phase='服务中断，请核对隔离目录',ended=unixepoch() WHERE state='running'"); e != nil {
			return e
		}
		if e = c.recoverDrills(); e != nil {
			return e
		}
		if err := c.recoverDeliveries(); err != nil {
			return err
		}
		// Close orphan attempts before requeueing. A restored control
		// database may already have marked the copy itself failed.
		if err := db.Exec(`UPDATE copy_attempts SET state='interrupted',result='服务中断，未确认结果',
 phase=coalesce((SELECT phase FROM copies WHERE id=copy_attempts.copy AND state='running'), phase)
 WHERE state='running'`); err != nil {
			return err
		}
		// Outstanding references may predate installation of the triggers.
		// Reapply existing locks only when there is still work to stop.
		if err := db.Exec(`UPDATE protection SET locked=1,expires=0 WHERE locked=1 AND id IN (
 SELECT c.origin FROM replica_cleanup x JOIN copies c ON c.id=x.copy WHERE x.state='waiting')`); err != nil {
			return err
		}
		if err := db.Exec(`UPDATE protection SET expires=0 WHERE expires<>0 AND EXISTS (
 SELECT 1 FROM copies c WHERE c.origin=protection.id AND c.state NOT IN ('succeeded','abandoned','expired'))`); err != nil {
			return err
		}
		if err := db.Exec("UPDATE copies SET state='queued',phase='重启后重新核对' WHERE state='running'"); err != nil {
			return err
		}
		rows, err := db.Query(`SELECT q.id,q.state,coalesce(r.state,''),q.job,
 EXISTS(SELECT 1 FROM alarms WHERE job=q.job AND kind='backup'),
 EXISTS(SELECT 1 FROM runs newer WHERE newer.job=q.job AND newer.state='succeeded'
   AND CASE WHEN r.id IS NULL THEN unixepoch(newer.started)>q.started ELSE newer.rowid>r.rowid END)
 FROM queue q LEFT JOIN runs r USING(id) WHERE q.state IN ('running','canceling')`)
		if err != nil {
			return err
		}
		for _, r := range rows {
			state, msg := "failed", "服务中断，未发布版本"
			if r[2] == "succeeded" {
				state, msg = "succeeded", "重启核对完成，版本已发布"
			} else if r[1] == "canceling" {
				state, msg = "canceled", "已取消"
			} else if r[4] == "0" && r[5] == "0" {
				// The worker can die before recording its intent or between
				// recording failure and raising the storage alarm.
				if err := backup.Alarm(db, r[3], "backup", "备份服务中断，未发布版本，已冻结清理，请检查后重试"); err != nil {
					return err
				}
			}
			if err := c.finish(r[0], state, msg); err != nil {
				return err
			}
			if err := c.monitorFreshness(now(), r[3]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	c.diagnostics = diagnosticState{catalog: c.catalogPath, requests: make(chan string, 1), targets: map[string]targetReading{}}
	c.opened = now()
	return c, nil
}

func (c *Console) Close() { c.db.Close() }
func (c *Console) notify() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}
func stamp(n int64) string { return fmt.Sprint(n) }
func now() int64           { return time.Now().Unix() }
