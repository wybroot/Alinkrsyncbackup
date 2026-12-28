package backup

import (
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/pkg/sftp"
)

var ErrSFTPSync = errors.New("SFTP 未确认文件或目录已同步到磁盘，请检查连接、存储状态和 fsync 扩展支持")

func (p *ProbeResult) sftpCapacity(v *sftp.StatVFS) {
	// statvfs counts fragments, and Bfree includes blocks reserved for root.
	if v.Frsize == 0 || v.Blocks == 0 || v.Bavail > v.Blocks || v.Blocks > math.MaxUint64/v.Frsize {
		return
	}
	total, free := v.Blocks*v.Frsize, v.Bavail*v.Frsize
	p.Total, p.Free = &total, &free
}

func syncRemotePath(c *sftp.Client, path string) error {
	// OPEN with read access gives OpenSSH a file descriptor suitable for
	// fsync even on a directory. OPENDIR returns a listing handle instead.
	f, err := c.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// sftpBarrier confirms data before the directory entries naming it. A successful
// readback may still come from the server's page cache. In particular put -f
// runs before the hard link publishes a key and cannot protect that link.
func (t Target) sftpBarrier(ctx context.Context, report *ProbeResult, r receipt, idx *archiveIndex) error {
	if t.Driver != "sftp" {
		return nil
	}
	if err := t.validateRemote(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	return t.withSFTP(ctx, ErrSFTPSync, func(c *sftp.Client) error {
		return t.syncSFTP(c, report, r, idx)
	})
}

// A failed upload may never have created its temporary name. Verify absence
// with protocol statuses, without relying on remote diagnostic strings or a
// directory listing (which can omit hidden files).
func (t Target) pendingAbsent(ctx context.Context, pending string) bool {
	return t.withSFTP(ctx, ErrSFTPPending, func(c *sftp.Client) error {
		_, err := c.Lstat(t.Root + "/" + pending)
		if !errors.Is(err, os.ErrNotExist) {
			return ErrSFTPPending
		}
		dir, err := c.Lstat(t.Root)
		if err != nil || !dir.IsDir() {
			return ErrSFTPPending
		}
		return nil
	}) == nil
}

func (t Target) withSFTP(ctx context.Context, failure error, run func(*sftp.Client) error) error {
	args := sshCommand(t.User, t.Port, t.Identity, t.KnownHosts)
	cmd := exec.CommandContext(ctx, "/usr/bin/ssh", append(args, "-T", "-s", t.Host, "sftp")...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	var stderr limitedError
	cmd.Stderr = &stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return failure
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return failure
	}
	defer out.Close()
	if err := cmd.Start(); err != nil {
		return failure
	}
	client, err := sftp.NewClientPipe(out, in)
	if err == nil {
		err = run(client)
		err = errors.Join(err, client.Close())
	} else {
		in.Close()
		out.Close()
	}
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return errors.Join(failure, ctx.Err())
	}
	if err != nil || waitErr != nil {
		if strings.Contains(stderr.String(), "Host key verification failed") {
			return ErrSFTPHostKey
		}
		return failure
	}
	return nil
}

func (t Target) syncSFTP(c *sftp.Client, report *ProbeResult, r receipt, idx *archiveIndex) error {
	syncKey := func(key string) error { return syncRemotePath(c, t.Root+"/"+key) }
	if idx != nil {
		for i, part := range idx.Parts {
			if err := syncKey(r.part(i, part.Tag)); err != nil {
				return err
			}
		}
		if err := syncKey(r.index()); err != nil {
			return err
		}
		if err := syncKey(r.key()); err != nil {
			return err
		}
	}
	if report != nil && report.ID != "" {
		if err := syncKey(marker); err != nil {
			return err
		}
	}
	if err := syncRemotePath(c, t.Root); err != nil {
		return err
	}
	if report != nil {
		if _, ok := c.HasExtension("statvfs@openssh.com"); ok {
			if v, err := c.StatVFS(t.Root); err == nil {
				report.sftpCapacity(v)
			}
		}
	}
	return nil
}
