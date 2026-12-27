package backup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestSFTPArchiveRecovery(t *testing.T) {
	const server = "/usr/lib/openssh/sftp-server"
	for _, path := range []string{server, "/usr/bin/sftp"} {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			t.Skip(path + " unavailable")
		}
	}
	s, src := setup(t)
	v := save(t, s, src)
	root := t.TempDir()
	var interrupt atomic.Bool
	ctx, ssh, trust, host, client := sshFixture(t, func(ctx context.Context, kind, value string) *exec.Cmd {
		if kind != "subsystem" || value != "sftp" || interrupt.Swap(false) {
			return nil
		}
		cmd := exec.CommandContext(ctx, server, "-d", root)
		cmd.Dir = root
		cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C"}
		return cmd
	})
	target := Target{Driver: "sftp", Root: root, Host: ssh.Host, Port: ssh.Port, User: ssh.User, Identity: ssh.Identity, KnownHosts: ssh.KnownHosts}
	trust(client)
	if _, err := target.Probe(ctx, true, s.Pool); !errors.Is(err, ErrSFTPHostKey) || err.Error() != ErrSFTPHostKey.Error() {
		t.Fatal(err)
	}
	trust(host)
	p, err := target.Probe(ctx, true, s.Pool)
	must(t, err)
	target.ID = p.ID
	_, err = s.CopyPinned(ctx, target, v.Job, v.copyPoint(), func(p CopyProgress) {
		if p.Phase == "目标读回校验" {
			interrupt.Store(true)
		}
	})
	if err == nil || interrupt.Load() {
		t.Fatal("missing interruption")
	}
	if _, err = os.Stat(filepath.Join(root, v.ID+".commit")); !os.IsNotExist(err) {
		t.Fatal("published before readback")
	}
	parts, err := filepath.Glob(filepath.Join(root, "*.bin"))
	must(t, err)
	if len(parts) != 1 {
		t.Fatal(parts)
	}
	prev, err := os.Stat(parts[0])
	must(t, err)
	_, err = s.CopyPinned(ctx, target, v.Job, v.copyPoint(), nil)
	must(t, err)
	current, err := os.Stat(parts[0])
	must(t, err)
	if !os.SameFile(prev, current) {
		t.Fatal("part replaced")
	}
	must(t, os.Rename(s.Pool, s.Pool+"-offline"))
	must(t, os.Rename(src, src+"-offline"))
	wrong := v.copyPoint()
	wrong.DataTime = "2000-01-01T00:00:00Z"
	if ok, err := target.ReconcileCopy(ctx, s.Config, v.Job, wrong, nil); ok || !errors.Is(err, ErrCopyTime) {
		t.Fatal("offline receipt accepted with the wrong time", ok, err)
	}
	ok, err := target.ReconcileCopy(ctx, s.Config, v.Job, v.copyPoint(), nil)
	if err != nil || !ok {
		t.Fatal("offline receipt reconciliation", ok, err)
	}
	inventory, err := target.Inventory(ctx, s.Config, true)
	must(t, err)
	if len(inventory.Versions) != 1 || inventory.Versions[0].ID != v.ID || len(inventory.Quarantined) != 0 {
		t.Fatal(inventory)
	}
	dest := filepath.Join(t.TempDir(), "restore")
	_, err = target.ReadArchive(ctx, filepath.Join(s.state, "config.json"), v.ID, dest, false)
	must(t, err)
	b, err := os.ReadFile(filepath.Join(dest, "keep"))
	must(t, err)
	if string(b) != "keep" {
		t.Fatal("restored content mismatch")
	}
}

func TestSFTPInterruptedUpload(t *testing.T) {
	const server = "/usr/lib/openssh/sftp-server"
	for _, path := range []string{server, "/usr/bin/sftp"} {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			t.Skip(path + " unavailable")
		}
	}
	root := t.TempDir()
	// Close the connection after a partial upload. The next session is
	// allowed to clean up only the temporary key of this attempt.
	var offline atomic.Bool
	var uploads atomic.Int32
	ctx, ssh, _, _, _ := sshFixture(t, func(ctx context.Context, kind, value string) *exec.Cmd {
		if kind != "subsystem" || value != "sftp" || offline.Load() && uploads.Add(1) > 1 {
			return nil
		}
		cmd := exec.CommandContext(ctx, server, "-d", root)
		cmd.Dir = root
		return cmd
	}, 640<<10)
	target := Target{Driver: "sftp", Root: root, Host: ssh.Host, Port: ssh.Port, User: ssh.User, Identity: ssh.Identity, KnownHosts: ssh.KnownHosts}
	o, err := target.open(ctx)
	must(t, err)
	defer o.close()
	key := newID() + ".bin"
	foreign := filepath.Join(root, ".pending-"+newID())
	must(t, os.WriteFile(foreign, []byte("other"), 0600))
	if err = o.put(key, bytes.Repeat([]byte("a"), 1<<20)); err == nil {
		t.Fatal("interrupted write reported success")
	}
	if _, err = os.Stat(filepath.Join(root, key)); !os.IsNotExist(err) {
		t.Fatal("partial object published")
	}
	pending, err := filepath.Glob(filepath.Join(root, ".pending-*"))
	must(t, err)
	if len(pending) != 1 || pending[0] != foreign {
		t.Fatal("pending count after disconnect", len(pending))
	}
	payload := []byte("retry")
	must(t, o.put(key, payload))
	if err = o.put(key, []byte("overwrite")); err == nil {
		t.Fatal("overwrote immutable object")
	}
	b, err := o.get(key, 1024)
	must(t, err)
	if !bytes.Equal(b, payload) {
		t.Fatal("bad retry")
	}
	pending, err = filepath.Glob(filepath.Join(root, ".pending-*"))
	must(t, err)
	if len(pending) != 1 || pending[0] != foreign {
		t.Fatal("pending count after conflict", len(pending))
	}
	offline.Store(true)
	if err = o.put(newID()+".bin", bytes.Repeat([]byte("b"), 1<<20)); !errors.Is(err, ErrSFTPPending) {
		t.Fatal("missing cleanup warning", err)
	}
	if uploads.Load() != 2 {
		t.Fatal("unexpected attempts", uploads.Load())
	}
	pending, err = filepath.Glob(filepath.Join(root, ".pending-*"))
	must(t, err)
	if len(pending) != 2 {
		t.Fatal("missing interrupted file")
	}
	for _, path := range pending {
		if path != foreign {
			stat, e := os.Stat(path)
			must(t, e)
			if stat.Size() == 0 || stat.Size() >= 1<<20 {
				t.Fatal("expected partial file", stat.Size())
			}
		}
	}
}
