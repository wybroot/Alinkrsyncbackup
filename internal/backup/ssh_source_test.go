package backup

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// Only run explicitly permitted test helpers. No shell, forwarding, or
// system SSH configuration is needed for this loopback test.
func serveSSHFixture(conn net.Conn, cfg *ssh.ServerConfig, command func(string, string) *exec.Cmd, cutAfter int64) {
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(30 * time.Second))
	server, chans, requests, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		return
	}
	defer server.Close()
	go ssh.DiscardRequests(requests)
	for ch := range chans {
		if ch.ChannelType() != "session" {
			ch.Reject(ssh.UnknownChannelType, "session only")
			continue
		}
		stream, reqs, e := ch.Accept()
		if e != nil {
			return
		}
		defer stream.Close()
		for req := range reqs {
			var payload struct{ Command string }
			if ssh.Unmarshal(req.Payload, &payload) != nil {
				req.Reply(false, nil)
				continue
			}
			cmd := command(req.Type, payload.Command)
			if cmd == nil {
				req.Reply(false, nil)
				continue
			}
			req.Reply(true, nil)
			cmd.Stdout, cmd.Stderr = stream, stream.Stderr()
			stdin, e := cmd.StdinPipe()
			if e != nil {
				return
			}
			go func() {
				defer stdin.Close()
				if cutAfter > 0 {
					if _, e := io.CopyN(stdin, stream, cutAfter); e == nil {
						conn.Close()
					}
					return
				}
				io.Copy(stdin, stream)
			}()
			status := uint32(0)
			if cmd.Run() != nil {
				status = 1
			}
			stream.CloseWrite()
			stream.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
			// Let OpenSSH receive the command result before the TCP connection closes.
			stream.Close()
			server.Wait()
			return
		}
	}
}

func TestSSHReadOnlySource(t *testing.T) {
	for _, tool := range []string{"/usr/bin/ssh", "/usr/bin/rrsync"} {
		if _, err := os.Stat(tool); os.IsNotExist(err) {
			t.Skip(tool + " unavailable")
		}
	}
	root := t.TempDir()
	path := func(name string) string { return filepath.Join(root, name) }
	must(t, os.Mkdir(path("source"), 0700))
	must(t, os.WriteFile(path("source/report"), []byte("sample"), 0600))
	must(t, os.WriteFile(path("source/skip.tmp"), []byte("omit"), 0600))
	ctx, src, trust, host, client := sshFixture(t, func(ctx context.Context, kind, value string) *exec.Cmd {
		if kind != "exec" || !strings.HasPrefix(value, "rsync --server ") {
			return nil
		}
		dir := path("source")
		cmd := exec.CommandContext(ctx, "/usr/bin/rrsync", "-ro", dir)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "SSH_ORIGINAL_COMMAND=" + value}
		cmd.Dir = dir
		return cmd
	})
	var err error
	must(t, Init(path("state"), path("pool")))
	must(t, AddPrimary(path("state"), "cold", path("cold")))
	s, err := Open(path("state"))
	must(t, err)
	defer s.Close()
	trust(client)
	if err = s.Probe(ctx, src); err == nil || !strings.Contains(err.Error(), "Host key verification failed") {
		t.Fatalf("wrong host key: %v", err)
	}
	trust(host)
	must(t, s.Probe(ctx, src))
	v, err := s.BackupOptions(ctx, "remote", src, PlanOptions{Primary: "cold", Exclude: []string{"*.tmp"}})
	must(t, err)
	_, err = s.Restore(ctx, v.ID, "", path("out"), false)
	must(t, err)
	raw, err := os.ReadFile(path("out/report"))
	must(t, err)
	if string(raw) != "sample" || v.Primary != "cold" {
		t.Fatal("SSH content or pool mismatch")
	}
	if _, err = os.Stat(path("out/skip.tmp")); !os.IsNotExist(err) {
		t.Fatal("excluded file restored")
	}
	_, flags, err := s.source(src)
	must(t, err)
	err = runRsync(ctx, append(flags, "--", path("out/report"), src.Host+":./forbidden"), nil)
	if err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("write restriction: %v", err)
	}
	if _, err = os.Stat(path("source/forbidden")); !os.IsNotExist(err) {
		t.Fatal("unexpected write")
	}
}

func sshFixture(t *testing.T, command func(context.Context, string, string) *exec.Cmd, cutAfter ...int64) (context.Context, Source, func(ssh.Signer), ssh.Signer, ssh.Signer) {
	root := t.TempDir()
	path := func(name string) string { return filepath.Join(root, name) }
	var limit int64
	if len(cutAfter) > 0 {
		limit = cutAfter[0]
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	key := func() (ssh.Signer, []byte) {
		_, k, err := ed25519.GenerateKey(rand.Reader)
		must(t, err)
		signer, err := ssh.NewSignerFromKey(k)
		must(t, err)
		block, err := ssh.MarshalPrivateKey(k, "loopback")
		must(t, err)
		return signer, pem.EncodeToMemory(block)
	}
	host, _ := key()
	client, priv := key()
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(m ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if m.User() == "reader" && bytes.Equal(k.Marshal(), client.PublicKey().Marshal()) {
			return nil, nil
		}
		return nil, errors.New("unexpected identity")
	}}
	cfg.AddHostKey(host)
	must(t, os.WriteFile(path("client"), priv, 0600))
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	must(t, err)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, e := l.Accept()
			if e != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				serveSSHFixture(conn, cfg, func(kind, value string) *exec.Cmd { return command(ctx, kind, value) }, limit)
			}()
		}
	}()
	t.Cleanup(func() { cancel(); l.Close(); wg.Wait() })
	src := Source{Host: "127.0.0.1", Port: l.Addr().(*net.TCPAddr).Port, User: "reader", Identity: path("client"), KnownHosts: path("known")}
	trust := func(k ssh.Signer) {
		line := fmt.Sprintf("[127.0.0.1]:%d %s", src.Port, ssh.MarshalAuthorizedKey(k.PublicKey()))
		must(t, os.WriteFile(src.KnownHosts, []byte(line), 0600))
	}
	trust(host)
	return ctx, src, trust, host, client
}

func TestSSHTransportPolicy(t *testing.T) {
	s, _ := setup(t)
	src := Source{Host: "127.0.0.1", Port: 2255, User: "reader", Identity: filepath.Join(t.TempDir(), "client"), KnownHosts: filepath.Join(t.TempDir(), "known")}
	for _, path := range []string{src.Identity, src.KnownHosts} {
		must(t, os.WriteFile(path, []byte("fixture"), 0600))
	}
	_, flags, err := s.source(src)
	must(t, err)
	target := Target{Driver: "sftp", Root: "/archive", Host: src.Host, Port: src.Port, User: src.User, Identity: src.Identity, KnownHosts: src.KnownHosts}
	remote, err := target.remote(t.Context())
	must(t, err)
	defer remote.close()
	for name, args := range map[string][]string{
		"rsync":   strings.Fields(flags[len(flags)-1]),
		"restore": sshCommand(src.User, src.Port, src.Identity, src.KnownHosts),
		"sftp":    remote.(*remoteObjects).args,
	} {
		for _, want := range []string{
			"-oConnectTimeout=10", "-oServerAliveInterval=15", "-oServerAliveCountMax=3",
			"-oStrictHostKeyChecking=yes", "-oUserKnownHostsFile=" + src.KnownHosts, "-oGlobalKnownHostsFile=/dev/null",
			"-oIdentitiesOnly=yes", "-oIdentityAgent=none", "-oBatchMode=yes", "-oClearAllForwardings=yes",
			"-oUpdateHostKeys=no", "-i", src.Identity, "-F", "/dev/null",
		} {
			if !slices.Contains(args, want) {
				t.Errorf("%s missing %s", name, want)
			}
		}
	}
}
