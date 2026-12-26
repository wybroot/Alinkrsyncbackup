// Package catalog implements the single-writer M1 catalog on Linux.
package catalog

/*
#cgo linux LDFLAGS: -l:libsqlite3.so.0
#include <stdlib.h>
// Only the stable SQLite C ABI is needed. No loadable extensions or callbacks.
typedef struct sqlite3 sqlite3;
typedef struct sqlite3_stmt sqlite3_stmt;
extern int sqlite3_open_v2(const char*,sqlite3**,int,const char*);
extern int sqlite3_close(sqlite3*);
extern void sqlite3_interrupt(sqlite3*);
extern const char *sqlite3_errmsg(sqlite3*);
extern int sqlite3_prepare_v2(sqlite3*,const char*,int,sqlite3_stmt**,const char**);
extern int sqlite3_bind_text(sqlite3_stmt*,int,const char*,int,void(*)(void*));
extern int sqlite3_bind_parameter_count(sqlite3_stmt*);
extern int sqlite3_step(sqlite3_stmt*);
extern int sqlite3_column_count(sqlite3_stmt*);
extern const unsigned char *sqlite3_column_text(sqlite3_stmt*,int);
extern int sqlite3_finalize(sqlite3_stmt*);
typedef struct sqlite3_backup sqlite3_backup;
extern sqlite3_backup *sqlite3_backup_init(sqlite3*,const char*,sqlite3*,const char*);
extern int sqlite3_backup_step(sqlite3_backup*,int);
extern int sqlite3_backup_finish(sqlite3_backup*);
static int snapshot(sqlite3 *dst, sqlite3 *src) {
    sqlite3_backup *b=sqlite3_backup_init(dst,"main",src,"main");
    if (!b) return 1;
    int result=sqlite3_backup_step(b,-1);
    int finish=sqlite3_backup_finish(b);
    return result==101 ? finish : result;
}
static int bind_string(sqlite3_stmt *stmt, int n, char *value) {
    return sqlite3_bind_text(stmt,n,value,-1,(void(*)(void*))-1);
}
*/
import "C"
import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unsafe"
)

type DB struct{ handle *C.sqlite3 }

func Open(path string, create bool) (*DB, error) {
	name := C.CString(path)
	defer C.free(unsafe.Pointer(name))
	var db DB
	flags := 2 | 0x01000000 // READWRITE | NOFOLLOW
	if create {
		flags |= 4
	}
	if C.sqlite3_open_v2(name, &db.handle, C.int(flags), nil) != 0 {
		err := db.err()
		db.Close()
		return nil, err
	}
	if err := db.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	if err := db.Exec(`CREATE TABLE IF NOT EXISTS version_guards(id TEXT PRIMARY KEY REFERENCES protection(id) ON DELETE CASCADE,
 until_at INTEGER NOT NULL DEFAULT 0,warning TEXT NOT NULL DEFAULT '',revision TEXT NOT NULL)`); err != nil {
		db.Close()
		return nil, err
	}
	if err := db.Exec("CREATE TABLE IF NOT EXISTS primary_locations(id TEXT PRIMARY KEY REFERENCES runs(id),name TEXT NOT NULL,pool TEXT NOT NULL)"); err != nil {
		db.Close()
		return nil, err
	}
	return &db, nil
}

// ReadOnly gives fn an independent connection without migrations. A canceled
// request interrupts only this reader. Do not retain db after fn returns.
func ReadOnly(ctx context.Context, path string, fn func(db *DB) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	name := C.CString(path)
	defer C.free(unsafe.Pointer(name))
	var db DB
	if C.sqlite3_open_v2(name, &db.handle, 1|0x01000000, nil) != 0 { // READONLY | NOFOLLOW
		err := db.err()
		db.Close()
		return err
	}
	defer db.Close()
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { C.sqlite3_interrupt(db.handle); close(done) })
	defer func() {
		if !stop() {
			<-done
		}
	}()
	for _, q := range []string{"PRAGMA trusted_schema=OFF", "PRAGMA busy_timeout=2000"} {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := db.Exec(q); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	err := fn(&db)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func Diagnose(ctx context.Context, path string) error {
	return ReadOnly(ctx, path, func(db *DB) error {
		for _, q := range []string{"BEGIN", "SELECT id FROM plans LIMIT 1"} {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := db.Exec(q); err != nil {
				return err
			}
		}
		rows, err := db.Query("PRAGMA quick_check(1)")
		if err != nil {
			return err
		}
		if len(rows) != 1 || rows[0][0] != "ok" {
			return errors.New("控制库快速检查未通过")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rows, err = db.Query("SELECT 1 FROM pragma_foreign_key_check LIMIT 1")
		if err != nil {
			return err
		}
		if len(rows) > 0 {
			return errors.New("控制库外键检查未通过")
		}
		return ctx.Err()
	})
}

func (db *DB) Close() {
	if db.handle != nil {
		C.sqlite3_close(db.handle)
		db.handle = nil
	}
}

// Snapshot copies a consistent database, including committed WAL pages.
// The caller owns the new, private destination.
func (db *DB) Snapshot(path string) error {
	dst, err := Open(path, true)
	if err != nil {
		return err
	}
	defer dst.Close()
	if code := C.snapshot(dst.handle, db.handle); code != 0 {
		return fmt.Errorf("SQLite 备份失败 (%d): %w", code, dst.err())
	}
	return dst.Check()
}

func (db *DB) Check() error {
	rows, err := db.Query("PRAGMA integrity_check")
	if err != nil {
		return err
	}
	if len(rows) != 1 || rows[0][0] != "ok" {
		return errors.New("控制库完整性校验失败")
	}
	rows, err = db.Query("PRAGMA foreign_key_check")
	if err != nil {
		return err
	}
	if len(rows) != 0 {
		return errors.New("控制库引用错误")
	}
	return nil
}
func (db *DB) err() error { return fmt.Errorf("SQLite: %s", C.GoString(C.sqlite3_errmsg(db.handle))) }

func (db *DB) Query(sql string, args ...string) ([][]string, error) {
	query := C.CString(sql)
	defer C.free(unsafe.Pointer(query))
	var stmt *C.sqlite3_stmt
	if C.sqlite3_prepare_v2(db.handle, query, -1, &stmt, nil) != 0 {
		return nil, db.err()
	}
	defer C.sqlite3_finalize(stmt)
	if int(C.sqlite3_bind_parameter_count(stmt)) != len(args) {
		return nil, errors.New("SQL parameter count mismatch")
	}
	for i, arg := range args {
		if strings.IndexByte(arg, 0) >= 0 {
			return nil, errors.New("invalid NUL in SQL value")
		}
		value := C.CString(arg)
		rc := C.bind_string(stmt, C.int(i+1), value)
		C.free(unsafe.Pointer(value))
		if rc != 0 {
			return nil, db.err()
		}
	}
	var rows [][]string
	for {
		switch C.sqlite3_step(stmt) {
		case 101:
			return rows, nil // SQLITE_DONE
		case 100: // SQLITE_ROW
			row := make([]string, int(C.sqlite3_column_count(stmt)))
			for i := range row {
				row[i] = C.GoString((*C.char)(unsafe.Pointer(C.sqlite3_column_text(stmt, C.int(i)))))
			}
			rows = append(rows, row)
		default:
			return nil, db.err()
		}
	}
}

func (db *DB) Exec(sql string, args ...string) error { _, err := db.Query(sql, args...); return err }
func (db *DB) Transaction(fn func() error) error {
	if err := db.Exec("BEGIN IMMEDIATE"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = db.Exec("ROLLBACK")
		}
	}()
	if err := fn(); err != nil {
		return err
	}
	err := db.Exec("COMMIT")
	committed = err == nil
	return err
}

func (db *DB) migrate() error {
	for _, q := range []string{"PRAGMA busy_timeout=5000", "PRAGMA journal_mode=WAL", "PRAGMA synchronous=FULL", "PRAGMA foreign_keys=ON", "PRAGMA trusted_schema=OFF"} {
		if err := db.Exec(q); err != nil {
			return err
		}
	}
	version, err := db.Query("PRAGMA user_version")
	if err != nil {
		return err
	}
	switch version[0][0] {
	case "4":
		return nil
	case "3":
		return db.deliveries()
	case "2":
		return db.replicas()
	case "1":
		return db.upgrade()
	case "0":
	default:
		return errors.New("unsupported catalog version")
	}
	err = db.Transaction(func() error {
		for _, q := range []string{
			"CREATE TABLE jobs (id TEXT PRIMARY KEY, source TEXT NOT NULL)",
			"CREATE TABLE runs (id TEXT PRIMARY KEY, job TEXT NOT NULL REFERENCES jobs(id), started TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN ('running','failed','succeeded')), error TEXT NOT NULL DEFAULT '')",
			"CREATE UNIQUE INDEX active_run ON runs(job) WHERE state='running'",
			"CREATE TABLE snapshots (id TEXT PRIMARY KEY REFERENCES runs(id), digest TEXT NOT NULL, entries INTEGER NOT NULL, bytes INTEGER NOT NULL, status TEXT NOT NULL CHECK(status IN ('ready','suspect')))",
			"CREATE TABLE audit (seq INTEGER PRIMARY KEY, at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP, action TEXT NOT NULL, version TEXT NOT NULL, result TEXT NOT NULL)",
			"PRAGMA user_version=1",
		} {
			if err := db.Exec(q); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return db.upgrade()
}

func (db *DB) upgrade() error {
	err := db.Transaction(func() error {
		for _, q := range []string{
			"CREATE TABLE protection(id TEXT PRIMARY KEY REFERENCES snapshots(id) ON DELETE CASCADE,checked INTEGER DEFAULT 0,locked INTEGER DEFAULT 0,drill INTEGER DEFAULT 0,expires INTEGER DEFAULT 0,requested INTEGER DEFAULT 0,data_time TEXT NOT NULL)",
			"INSERT INTO protection(id,data_time) SELECT id,started FROM runs JOIN snapshots USING(id)",
			"CREATE TABLE retention(job TEXT PRIMARY KEY,policy TEXT NOT NULL)",
			"CREATE TABLE batches(job TEXT,batch TEXT,exported TEXT,version TEXT UNIQUE,PRIMARY KEY(job,batch))",
			"CREATE TABLE alarms(job TEXT,kind TEXT,message TEXT,at INTEGER,PRIMARY KEY(job,kind))",
			"CREATE TABLE removals(id TEXT PRIMARY KEY,deleted INTEGER NOT NULL DEFAULT 0)",
			"CREATE INDEX run_history ON runs(job,started)",
			"PRAGMA user_version=2",
		} {
			if err := db.Exec(q); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return db.replicas()
}

func (db *DB) replicas() error {
	err := db.Transaction(func() error {
		for _, q := range []string{
			"CREATE TABLE replicas(id TEXT PRIMARY KEY,job TEXT NOT NULL,target TEXT NOT NULL,pool TEXT NOT NULL,config TEXT NOT NULL,enabled INTEGER NOT NULL DEFAULT 1,cron TEXT DEFAULT '',zone TEXT DEFAULT 'Asia/Shanghai',due INTEGER DEFAULT 0,recheck INTEGER NOT NULL DEFAULT 0,UNIQUE(job,pool))",
			"CREATE TABLE copies(id INTEGER PRIMARY KEY,replica TEXT REFERENCES replicas(id),origin TEXT NOT NULL,data_time TEXT NOT NULL,digest TEXT NOT NULL,bytes INTEGER NOT NULL,created INTEGER NOT NULL DEFAULT (unixepoch()),state TEXT NOT NULL DEFAULT 'queued',phase TEXT NOT NULL DEFAULT '等待复制',attempts INTEGER DEFAULT 0,checked INTEGER DEFAULT 0,UNIQUE(replica,origin))",
			"CREATE INDEX copy_protection ON copies(origin,state)",
			"CREATE TABLE copy_history(seq INTEGER PRIMARY KEY,copy INTEGER REFERENCES copies(id),at INTEGER DEFAULT (unixepoch()),result TEXT NOT NULL)",
			"PRAGMA user_version=3",
		} {
			if err := db.Exec(q); err != nil {
				return err
			}
		}
		return nil
	})

	if err != nil {
		return err
	}
	return db.deliveries()
}
func (db *DB) deliveries() error {
	return db.Transaction(func() error {
		if err := db.Exec(`CREATE TABLE deliveries(id TEXT PRIMARY KEY,origin TEXT NOT NULL,actor TEXT NOT NULL,host TEXT NOT NULL,target TEXT NOT NULL,config TEXT NOT NULL,request TEXT NOT NULL,state TEXT NOT NULL,phase TEXT NOT NULL DEFAULT '',result TEXT NOT NULL DEFAULT '',created INTEGER DEFAULT (unixepoch()))`); err != nil {
			return err
		}
		if err := db.Exec("CREATE INDEX delivery_protection ON deliveries(origin,state)"); err != nil {
			return err
		}
		return db.Exec("PRAGMA user_version=4")
	})
}
