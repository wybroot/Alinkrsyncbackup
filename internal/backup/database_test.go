package backup

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// No server is involved. Simulate native client processes and exercise the
// actual staging, signing, publication and independent archive restore paths.
const fakeClient = `#!/bin/sh
set -eu
cd "$(dirname "$0")"
mode=$(cat mode)
case "$*" in *fixture-secret*) exit 11;; esac
if [ "$1" = "--version" ]; then echo 'client 1.0';exit 0;fi
case "$0" in
 */pg_restore)
 test "$mode" != corrupt
 case "$1" in --list) test "$(cat "$2")" = "PGDMPfixture";; --exit-on-error) test "$2" = "--file=/dev/null";; *) exit 2;; esac
 exit 0;;
 */pg_dump|*/psql)
 test "$PGSSLMODE" = verify-full
 test -r "$PGPASSFILE"
 test -r "$PGSSLROOTCERT";;
 *)
 case "$1" in --defaults-file=*) true;; *) exit 5;; esac
 case "$*" in *--ssl-mode=VERIFY_IDENTITY*) true;; *) exit 6;; esac;;
esac
case "$0" in
 */psql|*/mysql)
 test "$mode" != offline
 bad=0
 if [ "$mode" = changed ];then echo '{"database":"orders","server":"1","unsupported":0,"columns":"new"}';exit 0;fi
 if [ "$mode" = engine ];then bad=1;fi
 echo '{"database":"orders","server":"1","unsupported":'$bad'}';;
 *)
 if [ "$mode" = interrupt ];then echo 'partial';echo 'fixture-secret' >&2;exit 8;fi
 if [ "$mode" = drift ];then echo changed > mode; fi
 case "$0" in
 */pg_dump) printf 'PGDMPfixture';;
 *) echo '-- MySQL dump 10.13'
 echo "INSERT INTO orders VALUES (42);"
 if [ "$mode" != corrupt ];then echo '-- Dump completed on 2026-12-01';fi;;
 esac;;
esac
`

func TestOnlineExport(t *testing.T) {
	for _, engine := range []string{"mysql", "postgresql"} {
		t.Run(engine, func(t *testing.T) {
			s, _ := setup(t)
			dir := t.TempDir()
			s.clientDir = dir
			for _, tool := range []string{"mysql", "mysqldump", "psql", "pg_dump", "pg_restore"} {
				must(t, os.WriteFile(filepath.Join(dir, tool), []byte(fakeClient), 0700))
			}
			d := &Database{Engine: engine, Host: "db.example", User: "backup", Name: "orders", Port: 5432, CA: filepath.Join(dir, "ca"), Credentials: filepath.Join(dir, "credentials"), DDLPaused: true}
			must(t, os.WriteFile(d.CA, []byte("fixture"), 0600))
			must(t, os.WriteFile(d.Credentials, []byte("[client]\npassword=fixture-secret\n"), 0600))
			src := Source{Database: d}
			mode := func(m string) { must(t, os.WriteFile(filepath.Join(dir, "mode"), []byte(m), 0600)) }
			mode("ok")
			must(t, s.Probe(t.Context(), src))
			v, err := s.Backup(t.Context(), "orders", src)
			must(t, err)
			if v.Export == nil || v.Export.ID != v.ID || v.Export.Database != engine {
				t.Fatal(v)
			}
			cases := map[string]error{"offline": ErrDBProbe, "drift": ErrDBChanged, "interrupt": ErrDBDump, "corrupt": ErrDBArchive, "space": ErrDBSpace}
			if engine == "mysql" {
				cases["engine"] = ErrDBEngine
			}
			for m, want := range cases {
				mode(m)
				d.ReserveMiB = 0
				if m == "space" {
					d.ReserveMiB = 1 << 38
				}
				_, err = s.Backup(t.Context(), "orders", src)
				if !errors.Is(err, want) || strings.Contains(err.Error(), "fixture-secret") {
					t.Fatal(m, err)
				}
			}
			rows, err := s.db.Query("SELECT id FROM snapshots")
			must(t, err)
			if len(rows) != 1 || rows[0][0] != v.ID {
				t.Fatal("published invalid dump", rows)
			}
			rows, err = s.db.Query("SELECT error FROM runs WHERE state='failed'")
			must(t, err)
			if len(rows) != len(cases) {
				t.Fatal(rows)
			}
			for _, r := range rows {
				if strings.Contains(r[0], "fixture-secret") {
					t.Fatal("leaked client diagnostics")
				}
			}
			target := archiveTarget(t, s)
			_, err = s.Replicate(t.Context(), target, v.ID, nil)
			must(t, err)
			dest := filepath.Join(t.TempDir(), "restored")
			_, err = target.ReadArchive(t.Context(), filepath.Join(s.state, "config.json"), v.ID, dest, false)
			must(t, err)
			want := "database.dump"
			if engine == "mysql" {
				want = "database.sql"
			}
			for _, name := range []string{want, "database.json", "ready.json"} {
				b, err := os.ReadFile(filepath.Join(dest, name))
				must(t, err)
				if len(b) == 0 || bytes.Contains(b, []byte("fixture-secret")) {
					t.Fatal(name)
				}
			}
			must(t, os.Chmod(d.Credentials, 0644))
			if !errors.Is(s.Probe(t.Context(), src), ErrDBConfig) {
				t.Fatal("accepted shared credential file")
			}
		})
	}
}
