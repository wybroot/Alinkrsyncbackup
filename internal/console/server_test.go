package console

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// A real HTTP/TLS server and client without requiring a loopback port.
type pipeListener struct {
	incoming chan net.Conn
	closed   chan struct{}
	once     sync.Once
}

func (p *pipeListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }
func (p *pipeListener) Close() error   { p.once.Do(func() { close(p.closed) }); return nil }
func (p *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-p.incoming:
		return c, nil
	case <-p.closed:
		return nil, net.ErrClosed
	}
}
func (p *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case p.incoming <- server:
		return client, nil
	case <-ctx.Done():
	case <-p.closed:
	}
	client.Close()
	server.Close()
	return nil, net.ErrClosed
}

func TestHTTPSAndScheduler(t *testing.T) {
	f := setup(t)
	a := f.login(t, "boss", "admin", "")
	job := a.job(t)
	must(t, f.c.db.Exec("UPDATE plans SET due=unixepoch()-600 WHERE id=?", job))
	// Both plans are overdue on startup. The primary worker must publish
	// the backup before the drill chooses its version.
	a.post(t, "jobs/"+job+"/drills/plan", `{"Drill":{"Days":1,"Samples":2,"MiB":1}}`)
	must(t, f.c.db.Exec("UPDATE drill_plans SET due=unixepoch()-600 WHERE job=?", job))
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	must(t, err)
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"localhost"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, priv)
	must(t, err)
	pk, err := x509.MarshalPKCS8PrivateKey(priv)
	must(t, err)
	root, err := x509.ParseCertificate(der)
	must(t, err)
	pool := x509.NewCertPool()
	pool.AddCert(root)
	dir := t.TempDir()
	crt, key := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	must(t, os.WriteFile(crt, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600))
	must(t, os.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk}), 0600))
	ln := &pipeListener{incoming: make(chan net.Conn), closed: make(chan struct{})}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- f.c.serve(ctx, ln, crt, key) }()
	defer func() { cancel(); must(t, <-done) }()
	jar, err := cookiejar.New(nil)
	must(t, err)
	cli := http.Client{Jar: jar, Timeout: 15 * time.Second, Transport: &http.Transport{DialContext: ln.dial, TLSClientConfig: &tls.Config{RootCAs: pool}}}
	defer cli.CloseIdleConnections()
	res, err := cli.Post("https://localhost/api/v1/sessions", "application/json", strings.NewReader(`{"Name":"boss","Password":"test-password"}`))
	must(t, err)
	_, err = io.Copy(io.Discard, res.Body)
	must(t, err)
	res.Body.Close()
	if res.StatusCode != 200 || res.TLS == nil {
		t.Fatal(res.Status)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		res, err = cli.Get("https://localhost/api/v1/dashboard?drills=1")
		must(t, err)
		data, err := io.ReadAll(res.Body)
		must(t, err)
		res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatal(res.Status)
		}
		var dashboard struct{ Runs, Versions, Drills []record }
		must(t, json.Unmarshal(data, &dashboard))
		if len(dashboard.Drills) > 0 && dashboard.Drills[0]["ended"] != "" {
			if len(dashboard.Drills) != 1 || len(dashboard.Runs) != 1 || len(dashboard.Versions) != 1 {
				t.Fatalf("unexpected scheduled work: %+v", dashboard)
			}
			run, version, drill := dashboard.Runs[0], dashboard.Versions[0], dashboard.Drills[0]
			if run["actor"] != "@timer" || run["state"] != "succeeded" || version["status"] != "ready" ||
				drill["actor"] != "@timer" || drill["version"] != version["id"] || drill["state"] != "succeeded" {
				t.Fatalf("scheduled backup and drill mismatch: %+v", dashboard)
			}
			var report struct{ Restored int }
			must(t, json.Unmarshal([]byte(drill["report"]), &report))
			if report.Restored != 1 {
				t.Fatalf("unexpected drill result: %+v", report)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("scheduled backup or drill still pending: %+v", dashboard)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
