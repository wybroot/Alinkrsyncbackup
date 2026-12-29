package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Client binaries are installed by the operator, never chosen in an HTTP request.
type Database struct {
	Engine, Host, Name, User, Credentials, CA string
	Port                                      int
	DDLPaused                                 bool
	ReserveMiB                                uint64
}

var (
	ErrDBConfig  = errors.New("请检查数据库来源、CA、凭据文件权限和客户端安装")
	ErrDBProbe   = errors.New("数据库预检失败，请检查证书、连接和读取权限")
	ErrDBEngine  = errors.New("MySQL 需要 InnoDB 表并确认导出期间暂停 DDL")
	ErrDBChanged = errors.New("导出期间数据库结构或依赖发生变化")
	ErrDBDump    = errors.New("数据库导出未完成")
	ErrDBArchive = errors.New("数据库归档不可读或不完整")
	ErrDBSpace   = errors.New("数据库导出空间不足")
)

func DatabaseFailure(err error) error {
	for _, e := range []error{ErrDBConfig, ErrDBProbe, ErrDBEngine, ErrDBChanged, ErrDBDump, ErrDBArchive, ErrDBSpace} {
		if errors.Is(err, e) {
			return e
		}
	}
	return nil
}

func (d Database) Validate() error {
	if d.Engine != "mysql" && d.Engine != "postgresql" || !sshName.MatchString(d.Host) || !sshName.MatchString(d.Name) || !sshName.MatchString(d.User) || d.Port < 1 || d.Port > 65535 || d.ReserveMiB > 1<<40 {
		return ErrDBConfig
	}
	for _, p := range []string{d.CA, d.Credentials} {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p {
			return ErrDBConfig
		}
	}
	if d.Engine == "mysql" && !d.DDLPaused {
		return ErrDBEngine
	}
	return nil
}

func (s *Store) client(name string) string {
	dir := s.clientDir
	if dir == "" {
		dir = "/usr/bin"
	}
	return filepath.Join(dir, name)
}
func (s *Store) validateDatabase(src Source) error {
	d := src.Database
	if src.Local != "" || src.Host != "" || src.Identity != "" || src.KnownHosts != "" || src.User != "" || src.Export || src.Port != 0 {
		return ErrDBConfig
	}
	if err := d.Validate(); err != nil {
		return err
	}
	for _, p := range []string{d.CA, d.Credentials} {
		real, err := filepath.EvalSymlinks(p)
		if err != nil || s.overlapsPrimary(real) || overlap(real, s.state) {
			return ErrDBConfig
		}
		info, err := os.Lstat(p)
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || p == d.Credentials && info.Mode().Perm()&0077 != 0 {
			return ErrDBConfig
		}
	}
	tools := []string{"psql", "pg_dump", "pg_restore"}
	if d.Engine == "mysql" {
		tools = []string{"mysql", "mysqldump"}
		// Only allow a password in the client defaults file. Options such as
		// output routing must not be inherited from arbitrary defaults.
		b, err := readRegular(d.Credentials)
		lines := strings.Split(strings.TrimSpace(string(b)), "\n")
		if err != nil || len(lines) != 2 || strings.TrimSpace(lines[0]) != "[client]" || !strings.HasPrefix(lines[1], "password=") || len(lines[1]) == 9 {
			return ErrDBConfig
		}
	}
	for _, name := range tools {
		if _, err := exec.LookPath(s.client(name)); err != nil {
			return ErrDBConfig
		}
	}
	return nil
}

func (d Database) connection() []string {
	port := strconv.Itoa(d.Port)
	if d.Engine == "mysql" {
		return []string{"--defaults-file=" + d.Credentials, "--protocol=TCP", "--ssl-mode=VERIFY_IDENTITY", "--ssl-ca=" + d.CA, "--host=" + d.Host, "--user=" + d.User, "--port=" + port}
	}
	return []string{"--no-password", "--host=" + d.Host, "--port=" + port, "--username=" + d.User, "--dbname=" + d.Name}
}

func (s *Store) dbCommand(ctx context.Context, d Database, name string, args []string, out io.Writer, failure error) error {
	cmd := exec.CommandContext(ctx, s.client(name), args...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "HOME=/nonexistent"}
	if d.Engine == "postgresql" {
		cmd.Env = append(cmd.Env, "PGSSLMODE=verify-full", "PGGSSENCMODE=disable", "PGSSLROOTCERT="+d.CA, "PGPASSFILE="+d.Credentials, "PGCONNECT_TIMEOUT=15")
	}
	cmd.Stdout = out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Run()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, ErrDBSpace) || errors.Is(err, unix.ENOSPC) {
		return ErrDBSpace
	}
	if err != nil {
		return failure
	}
	return nil
}

const mysqlInspect = `SELECT JSON_OBJECT('server',VERSION(),'database',DATABASE(),
 'unsupported',(SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE() AND table_type='BASE TABLE' AND COALESCE(engine,'')<>'InnoDB'),
 'charset',@@character_set_database,'collation',@@collation_database,'gtid',@@GLOBAL.gtid_mode,
 'objects',(SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE()),
 'columns',(SELECT COALESCE(BIT_XOR(CRC32(CONCAT_WS('|',TABLE_NAME,COLUMN_NAME,ORDINAL_POSITION,COLUMN_TYPE,IS_NULLABLE,COLUMN_DEFAULT))),0) FROM information_schema.columns WHERE table_schema=DATABASE()),
 'definers',(SELECT JSON_ARRAYAGG(owner) FROM (
 SELECT DEFINER owner FROM information_schema.views WHERE TABLE_SCHEMA=DATABASE()
 UNION SELECT DEFINER FROM information_schema.routines WHERE ROUTINE_SCHEMA=DATABASE()
 UNION SELECT DEFINER FROM information_schema.triggers WHERE TRIGGER_SCHEMA=DATABASE()
 UNION SELECT DEFINER FROM information_schema.events WHERE EVENT_SCHEMA=DATABASE()) AS owners))`

const pgInspect = `SELECT json_build_object('server',current_setting('server_version'),'database',current_database(),
 'encoding',current_setting('server_encoding'),
 'extensions',(SELECT json_agg(extname||':'||extversion ORDER BY extname) FROM pg_extension),
 'owners',(SELECT json_agg(DISTINCT pg_get_userbyid(relowner) ORDER BY pg_get_userbyid(relowner)) FROM pg_class),
 'tablespaces',(SELECT json_agg(spcname ORDER BY spcname) FROM pg_tablespace),
 'columns',(SELECT md5(string_agg(concat_ws('|',table_schema,table_name,column_name,ordinal_position,data_type,is_nullable),',' ORDER BY table_schema,table_name,ordinal_position)) FROM information_schema.columns WHERE table_schema NOT IN ('pg_catalog','information_schema')))`

type dbInspection struct {
	Tool    string
	Catalog json.RawMessage
}

func (s *Store) inspectDB(ctx context.Context, d Database) (dbInspection, error) {
	var result dbInspection
	args := d.connection()
	query, dump := "psql", "pg_dump"
	if d.Engine == "mysql" {
		query, dump = "mysql", "mysqldump"
		args = append(args, "--batch", "--raw", "--skip-column-names", "--connect-timeout=15", "--database="+d.Name, "--execute="+mysqlInspect)
	} else {
		args = append(args, "-X", "-qAt", "-v", "ON_ERROR_STOP=1", "-c", pgInspect)
	}
	var ver, meta agentResponse
	if err := s.dbCommand(ctx, d, dump, []string{"--version"}, &ver, ErrDBConfig); err != nil {
		return result, err
	}
	result.Tool = strings.TrimSpace(string(ver.Bytes()))
	if result.Tool == "" || len(result.Tool) > 512 || strings.Contains(strings.ToLower(result.Tool), "mariadb") {
		return result, ErrDBConfig
	}
	if err := s.dbCommand(ctx, d, query, args, &meta, ErrDBProbe); err != nil {
		return result, err
	}
	var fields struct {
		Server, Database string
		Unsupported      *int
	}
	if json.Unmarshal(meta.Bytes(), &fields) != nil || fields.Server == "" || fields.Database != d.Name {
		return result, ErrDBProbe
	}
	if d.Engine == "mysql" && (fields.Unsupported == nil || *fields.Unsupported != 0 || strings.Contains(strings.ToLower(fields.Server), "mariadb")) {
		return result, ErrDBEngine
	}
	result.Catalog = bytes.TrimSpace(meta.Bytes())
	return result, nil
}

// Keep free space for the catalog and unrelated jobs even on long exports.
type dumpWriter struct {
	writeErr error
	file     *os.File
	reserve  uint64
	budget   uint64
}

func (w *dumpWriter) Write(p []byte) (n int, err error) {
	// A writer failure can also terminate the client with a broken pipe.
	// Keep the storage error even if cmd.Run returns the exit status.
	defer func() {
		if err != nil {
			w.writeErr = err
		}
	}()
	if w.budget < uint64(len(p)) {
		var st unix.Statfs_t
		if unix.Fstatfs(int(w.file.Fd()), &st) != nil {
			return 0, ErrDBSpace
		}
		total, free, ok := volumeBytes(st)
		if !ok {
			return 0, ErrDBSpace
		}
		reserve := max(w.reserve, total/20+1)
		if free < reserve || free-reserve < uint64(len(p)) {
			return 0, ErrDBSpace
		}
		w.budget = min(8<<20, free-reserve)
	}
	w.budget -= uint64(len(p))
	return w.file.Write(p)
}

func (s *Store) checkDump(ctx context.Context, d Database, path string) error {
	if d.Engine == "postgresql" {
		if err := s.dbCommand(ctx, d, "pg_restore", []string{"--list", path}, io.Discard, ErrDBArchive); err != nil {
			return err
		}
		return s.dbCommand(ctx, d, "pg_restore", []string{"--exit-on-error", "--file=/dev/null", path}, io.Discard, ErrDBArchive)
	}
	f, err := os.Open(path)
	if err != nil {
		return ErrDBArchive
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() == 0 {
		return ErrDBArchive
	}
	var head [64]byte
	n, _ := f.Read(head[:])
	if !bytes.HasPrefix(head[:n], []byte("-- MySQL dump")) {
		return ErrDBArchive
	}
	tail := make([]byte, min(st.Size(), 512))
	if _, err = f.ReadAt(tail, st.Size()-int64(len(tail))); err != nil {
		return ErrDBArchive
	}
	lines := strings.Split(strings.TrimSpace(string(tail)), "\n")
	if !strings.HasPrefix(lines[len(lines)-1], "-- Dump completed on ") {
		return ErrDBArchive
	}
	return nil
}

func (s *Store) dump(ctx context.Context, d Database, tree, id string) error {
	s.Progress("数据库预检")
	first, err := s.inspectDB(ctx, d)
	if err != nil {
		return err
	}
	if err = os.Mkdir(tree, 0700); err != nil {
		return err
	}
	ready := false
	defer func() {
		if !ready {
			os.RemoveAll(tree)
		}
	}()
	name, tool, format := "database.dump", "pg_dump", "PostgreSQL custom"
	args := d.connection()
	if d.Engine == "mysql" {
		name, tool, format = "database.sql", "mysqldump", "MySQL SQL, InnoDB single transaction, GTID_PURGED=OFF"
		args = append(args, "--single-transaction", "--quick", "--skip-lock-tables", "--no-tablespaces", "--set-gtid-purged=OFF", "--routines", "--events", "--triggers", "--hex-blob", "--comments", "--dump-date", d.Name)
	} else {
		args = append(args, "--format=custom")
	}
	path := filepath.Join(tree, name)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	w := &dumpWriter{file: f, reserve: max(d.ReserveMiB, 64) << 20}
	started := time.Now().UTC()
	s.Progress("逻辑导出 · " + d.Engine)
	err = s.dbCommand(ctx, d, tool, args, w, ErrDBDump)
	if ctx.Err() == nil {
		switch {
		case errors.Is(w.writeErr, unix.EDQUOT):
			err = ErrQuota
		case errors.Is(w.writeErr, ErrDBSpace), errors.Is(w.writeErr, unix.ENOSPC):
			err = ErrDBSpace
		}
	}
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	ended := time.Now().UTC()
	s.Progress("检查数据库导出文件")
	if err = s.checkDump(ctx, d, path); err != nil {
		return err
	}
	last, err := s.inspectDB(ctx, d)
	if err != nil {
		return err
	}
	if !bytes.Equal(first.Catalog, last.Catalog) || first.Tool != last.Tool {
		return ErrDBChanged
	}
	metadata, err := json.Marshal(struct {
		Format         string
		Started, Ended time.Time
		Inspection     dbInspection
	}{format, started, ended, first})
	if err != nil {
		return err
	}
	if err = writeNew(filepath.Join(tree, "database.json"), metadata); err != nil {
		return err
	}
	m := exportManifest{Batch: Batch{ID: id, Database: d.Engine, Exported: started.Format(time.RFC3339Nano), Tool: first.Tool}}
	for _, key := range []string{name, "database.json"} {
		input, err := os.Open(filepath.Join(tree, key))
		if err != nil {
			return err
		}
		h := sha256.New()
		size, err := io.Copy(h, input)
		input.Close()
		if err != nil || size <= 0 {
			return ErrDBArchive
		}
		m.Files = append(m.Files, exportFile{key, size, hex.EncodeToString(h.Sum(nil))})
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err = writeNew(filepath.Join(tree, "ready.json"), raw); err != nil {
		return fmt.Errorf("写入批次清单: %w", err)
	}
	ready = true
	return nil
}
