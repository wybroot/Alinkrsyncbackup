package backup

import (
	"alinkbackup/internal/catalog"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Run a real backup in a separate process so defers and SQLite shutdown
// cannot turn an abrupt interruption into a clean cancellation.
func TestBackupProcessInterruption(t *testing.T) {
	if stage := os.Getenv("ALINK_TEST_CRASH_STAGE"); stage != "" {
		state, src, id := os.Getenv("ALINK_TEST_STATE"), os.Getenv("ALINK_TEST_SOURCE"), os.Getenv("ALINK_TEST_ID")
		s, e := Open(state)
		must(t, e)
		defer s.Close()
		ctx := t.Context()
		if stage == "transfer" {
			ctx = WithBandwidth(ctx, 256)
		}
		stop := func() { _ = syscall.Kill(os.Getpid(), syscall.SIGKILL) }
		s.Progress = func(line string) {
			switch stage {
			case "transfer":
				if strings.HasPrefix(line, "传输 ") && !strings.Contains(line, "100%") {
					stop()
				}
			case "manifest":
				if line == "生成清单" {
					stop()
				}
			case "sealed":
				if line == "发布" {
					stop()
				}
			case "renamed":
				if line != "发布" {
					return
				}
				// Reserve the writer before release. Once rename succeeds, finish()
				// cannot register a snapshot until this process dies.
				lock, err := catalog.Open(filepath.Join(state, "catalog.db"), false)
				must(t, err)
				must(t, lock.Exec("BEGIN IMMEDIATE"))
				go func() {
					for {
						if _, err := os.Stat(s.version(id)); err == nil {
							stop()
							return
						}
						time.Sleep(time.Millisecond)
					}
				}()
			}
		}
		_, e = s.BackupWithID(ctx, "documents", Source{Local: src}, id)
		t.Fatalf("never reached %s: %v", stage, e)
	}
	for _, stage := range []string{"transfer", "manifest", "sealed", "renamed"} {
		t.Run(stage, func(t *testing.T) {
			s, src := setup(t)
			prior := save(t, s, src)
			must(t, s.db.Exec(`INSERT INTO replicas(id,job,target,pool,config,cron,enabled) VALUES
			('immediate','documents','first','one','','',1),
			('scheduled','documents','second','two','','0 0 * * *',1),
			('paused','documents','third','three','','',0)`))
			id := newID()
			must(t, os.WriteFile(filepath.Join(src, "keep"), []byte("new content"), 0600))
			if stage == "transfer" {
				must(t, os.WriteFile(filepath.Join(src, "large"), make([]byte, 2<<20), 0600))
			}
			s.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestBackupProcessInterruption$")
			cmd.Env = append(os.Environ(), "ALINK_TEST_CRASH_STAGE="+stage, "ALINK_TEST_STATE="+s.state, "ALINK_TEST_SOURCE="+src, "ALINK_TEST_ID="+id)
			output, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if ctx.Err() != nil || !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("%v: %s", err, output)
			}
			reopened, err := Open(s.state)
			must(t, err)
			defer reopened.Close()
			items, err := reopened.List("documents")
			must(t, err)
			if len(items) != 2 || items[0].ID != id || items[0].State != "running" {
				t.Fatal(items)
			}
			for range 2 {
				must(t, reopened.Reconcile(t.Context()))
			}
			items, err = reopened.List("documents")
			must(t, err)
			expected := "failed"
			if stage == "renamed" {
				expected = "ready"
			}
			if len(items) != 2 || items[0].State != expected || items[1].State != "ready" {
				t.Fatal(items)
			}
			rows, err := reopened.db.Query("SELECT result FROM audit WHERE action='backup' AND version=?", id)
			must(t, err)
			if len(rows) != 1 || (rows[0][0] == "succeeded") != (stage == "renamed") {
				t.Fatal(rows)
			}
			alarms, err := reopened.db.Query("SELECT message FROM alarms WHERE job='documents' AND kind='backup'")
			must(t, err)
			if (len(alarms) == 1) != (stage != "renamed") {
				t.Fatal(alarms)
			}
			copies, err := reopened.db.Query("SELECT replica,state FROM copies WHERE origin=? ORDER BY replica", id)
			must(t, err)
			if stage == "renamed" {
				if len(copies) != 2 || copies[0][0] != "immediate" || copies[0][1] != "queued" || copies[1][0] != "scheduled" || copies[1][1] != "waiting" {
					t.Fatal(copies)
				}
			} else if len(copies) != 0 {
				t.Fatal(copies)
			}
			restore := func(version, content string) {
				t.Helper()
				dest := filepath.Join(t.TempDir(), "restore")
				_, err := reopened.Restore(t.Context(), version, "", dest, false)
				must(t, err)
				got, err := os.ReadFile(filepath.Join(dest, "keep"))
				must(t, err)
				if string(got) != content {
					t.Fatalf("restored %q", got)
				}
			}
			restore(prior.ID, "keep")
			if stage == "renamed" {
				restore(id, "new content")
			} else if _, _, err = reopened.Verify(t.Context(), id); err == nil {
				t.Fatal("staging data exposed")
			}
		})
	}
}
