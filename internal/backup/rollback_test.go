package backup

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Stop the receiver at its next cancellation checkpoint after a real
// exchange. No sleeps, polling races or fault switches in production code.
type killAfterExchange struct {
	context.Context
	path, want string
}

func (c killAfterExchange) Err() error {
	if b, err := os.ReadFile(c.path); err == nil && string(b) == c.want {
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
	}
	return c.Context.Err()
}

func TestDeliveryAgentInterruption(t *testing.T) {
	if policy := os.Getenv("ALINK_TEST_RECEIVER"); policy != "" {
		ctx := context.Background()
		if b, err := os.ReadFile(policy + ".kill"); err == nil {
			var trigger [2]string
			must(t, json.Unmarshal(b, &trigger))
			ctx = killAfterExchange{ctx, trigger[0], trigger[1]}
		}
		if RunAgent(ctx, policy, os.Stdin, os.Stdout) != nil {
			os.Exit(2)
		}
		os.Exit(0)
	}
	s, src := setup(t)
	for _, name := range []string{"a", "new", "z"} {
		must(t, os.WriteFile(filepath.Join(src, name), []byte("backup-"+name), 0600))
	}
	v := save(t, s, src)
	for _, stop := range []string{"apply", "rollback"} {
		t.Run(stop, func(t *testing.T) {
			p := AgentPolicy{Name: "remote", Root: t.TempDir(), Work: privateWork(t), Trust: filepath.Join(s.state, "config.json"), Replace: true}
			policy := filepath.Join(t.TempDir(), "policy.json")
			b, err := json.Marshal(p)
			must(t, err)
			must(t, os.WriteFile(policy, b, 0600))
			for _, name := range []string{"a", "keep", "z"} {
				must(t, os.WriteFile(filepath.Join(p.Root, name), []byte("old-"+name), 0600))
			}
			ctx, host, _, _, _ := sshFixture(t, func(ctx context.Context, kind, value string) *exec.Cmd {
				if kind != "exec" || value != "alink-restore-v1" {
					return nil
				}
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestDeliveryAgentInterruption$")
				cmd.Env = append(os.Environ(), "ALINK_TEST_RECEIVER="+policy)
				return cmd
			})
			d := Destination{Host: host.Host, Port: host.Port, User: host.User, Identity: host.Identity, KnownHosts: host.KnownHosts, Replace: []string{"boss"}}
			q := Delivery{ID: newID(), Target: p.Name, Version: v.ID, Job: v.Job, Digest: v.Digest, Policy: "replace", Actor: "boss", Expires: time.Now().Unix() + 600, Operation: "preview"}
			r, err := s.Deliver(ctx, d, q, nil)
			must(t, err)
			q.Before = r.Before
			q.Operation = "apply"
			name, want := "a", "backup-a"
			if stop == "rollback" {
				_, err = s.Deliver(ctx, d, q, nil)
				must(t, err)
				q.Operation = "rollback"
				name, want = "z", "old-z"
			}
			b, err = json.Marshal([2]string{filepath.Join(p.Root, name), want})
			must(t, err)
			must(t, os.WriteFile(policy+".kill", b, 0600))
			if r, err = s.Deliver(ctx, d, q, nil); err == nil || r.State != "" {
				t.Fatalf("expected dropped receiver, got %+v %v", r, err)
			}
			must(t, os.Remove(policy+".kill"))
			check := func(name, want string) {
				t.Helper()
				got, e := os.ReadFile(filepath.Join(p.Root, name))
				must(t, e)
				if string(got) != want {
					t.Fatalf("%s = %q, want %q", name, got, want)
				}
			}
			check("a", "backup-a")
			check("z", "old-z")
			writes := 1
			if stop == "rollback" {
				check("keep", "keep")
				check("new", "backup-new")
				writes = 2
			} else {
				check("keep", "old-keep")
				if _, err := os.Stat(filepath.Join(p.Root, "new")); !os.IsNotExist(err) {
					t.Fatal("unexpected create", err)
				}
			}
			must(t, os.WriteFile(filepath.Join(p.Root, "extra"), []byte("live"), 0600))
			q.Operation = "rollback"
			for _, written := range []int{writes, 0} {
				r, err = s.Deliver(ctx, d, q, nil)
				must(t, err)
				if r.State != "succeeded" || r.Items != 3 || r.Written != written || r.Unchanged != 3-written {
					t.Fatal(r)
				}
				for _, name := range []string{"a", "keep", "z"} {
					check(name, "old-"+name)
				}
				check("extra", "live")
				if stop == "rollback" {
					check("new", "backup-new")
				}
			}
		})
	}
}

func TestRollbackPreflight(t *testing.T) {
	s, src := setup(t)
	must(t, os.WriteFile(filepath.Join(src, "z"), []byte("backup"), 0600))
	v := save(t, s, src)
	d := Destination{Root: t.TempDir(), Work: privateWork(t), Replace: []string{"boss"}}
	first, last := filepath.Join(d.Root, "keep"), filepath.Join(d.Root, "z")
	for _, path := range []string{first, last} {
		must(t, os.WriteFile(path, []byte("old"), 0600))
	}
	q := Delivery{ID: newID(), Target: "docs", Version: v.ID, Job: v.Job, Digest: v.Digest, Policy: "replace", Actor: "boss", Expires: time.Now().Unix() + 600, Operation: "preview"}
	r, err := s.Deliver(t.Context(), d, q, nil)
	must(t, err)
	q.Before, q.Operation = r.Before, "apply"
	_, err = s.Deliver(t.Context(), d, q, nil)
	must(t, err)
	q.Operation = "rollback"
	reject := func() {
		t.Helper()
		r, err := s.Deliver(t.Context(), d, q, nil)
		if err == nil || r.Written != 0 {
			t.Fatal("expected refusal before writing", r, err)
		}
		b, err := os.ReadFile(last)
		must(t, err)
		if string(b) != "backup" {
			t.Fatal("partial rollback")
		}
	}
	stage := filepath.Join(d.Work, q.ID)
	path := filepath.Join(stage, "journal.json")
	raw, err := os.ReadFile(path)
	must(t, err)
	var j journal
	must(t, json.Unmarshal(raw, &j))
	write := func(j journal) {
		b, err := json.Marshal(j)
		must(t, err)
		must(t, os.WriteFile(path, b, 0600))
	}
	short := j
	short.Moves = j.Moves[:1]
	write(short)
	reject()
	write(j)
	must(t, os.Rename(stage, stage+".saved"))
	must(t, os.Symlink(stage+".saved", stage))
	reject()
	must(t, os.Remove(stage))
	must(t, os.Rename(stage+".saved", stage))
	must(t, os.Rename(first, first+".saved"))
	must(t, os.WriteFile(first, []byte("live"), 0600))
	reject()
	b, err := os.ReadFile(first)
	must(t, err)
	if string(b) != "live" {
		t.Fatal("lost business change")
	}
	must(t, os.Rename(first+".saved", first))
	j.Root = nil
	write(j)
	reject()
	// Original RC1 journal layout with its unprefixed preview digest.
	q.Before = strings.TrimPrefix(q.Before, rollbackPrefix)
	j.Request.Before = q.Before
	write(j)
	r, err = s.Deliver(t.Context(), d, q, nil)
	must(t, err)
	if r.Written != 2 || r.Unchanged != 0 {
		t.Fatal(r)
	}
}
