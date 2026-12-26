package backup

import (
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
	_, err = s.CopyPinned(ctx, target, v.ID, v.Job, v.Digest, func(p CopyProgress) {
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
	_, err = s.CopyPinned(ctx, target, v.ID, v.Job, v.Digest, nil)
	must(t, err)
	current, err := os.Stat(parts[0])
	must(t, err)
	if !os.SameFile(prev, current) {
		t.Fatal("part replaced")
	}
	must(t, os.Rename(s.Pool, s.Pool+"-offline"))
	must(t, os.Rename(src, src+"-offline"))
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
