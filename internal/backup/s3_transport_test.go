package backup

import (
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Exercise the actual embedded helper and SDK over loopback TLS, with no
// credentials, trust anchors or network endpoints from the host environment.
func s3Fixture(t *testing.T, h http.HandlerFunc) Target {
	t.Helper()
	if exec.Command("/usr/bin/python3", "-I", "-c", "import boto3").Run() != nil {
		t.Skip("requires /usr/bin/python3 with boto3")
	}
	s := httptest.NewTLSServer(h)
	t.Cleanup(s.Close)
	dir := t.TempDir()
	ca, creds := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "creds.json")
	must(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw}), 0600))
	must(t, os.WriteFile(creds, []byte(`{"AccessKeyId":"fixture","SecretAccessKey":"fixture-only"}`), 0600))
	return Target{Driver: "s3", Root: "archive", Bucket: "vault", Region: "us-east-1", Endpoint: s.URL, CA: ca, Credentials: creds, ID: newID()}
}

func TestS3Transport(t *testing.T) {
	var attempts atomic.Int32
	target := s3Fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
			t.Error("unsigned request")
		}
		send := func(status int, code string) {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(status)
			io.WriteString(w, "<Error><Code>"+code+"</Code><Message>private diagnostic</Message></Error>")
		}
		switch strings.TrimPrefix(r.URL.Path, "/vault/archive/") {
		case "retry":
			if attempts.Add(1) == 1 {
				send(503, "SlowDown")
				return
			}
			io.WriteString(w, "verified")
		case "limited":
			attempts.Add(1)
			send(429, "SlowDown")
		case "short":
			w.Header().Set("Content-Length", "500")
			io.WriteString(w, "incomplete")
		case "absent":
			send(404, "NoSuchKey")
		case "locked":
			if r.Method == "PUT" {
				io.Copy(io.Discard, r.Body)
				if r.Header.Get("If-None-Match") != "*" || r.Header.Get("X-Amz-Object-Lock-Mode") != "COMPLIANCE" {
					t.Error("missing lock or create-only condition")
				}
				w.Header().Set("X-Amz-Version-Id", "v1")
				return
			}
			if r.Method != "HEAD" || r.URL.Query().Get("versionId") != "v1" {
				t.Error("wrong object version")
			}
			w.Header().Set("X-Amz-Version-Id", "v1")
		default:
			send(403, "AccessDenied")
		}
	})
	must(t, target.Validate())
	r := &remoteObjects{target: target, ctx: t.Context()}
	if err := checkID(r, target.ID); !errors.Is(err, ErrS3Denied) {
		t.Fatal(err)
	}
	b, err := r.get("retry", 64)
	if err != nil || string(b) != "verified" || attempts.Load() != 2 {
		t.Fatal(string(b), err, attempts.Load())
	}
	attempts.Store(0)
	for _, tc := range []struct {
		key  string
		want error
	}{{"limited", ErrS3Throttle}, {"short", ErrS3Transport}, {"absent", os.ErrNotExist}} {
		b, err = r.get(tc.key, 1024)
		if len(b) != 0 || !errors.Is(err, tc.want) {
			t.Fatal(tc.key, len(b), err)
		}
	}
	if attempts.Load() != 4 {
		t.Fatal("retry limit", attempts.Load())
	}
	r.target.ObjectLockMode = "COMPLIANCE"
	r.until = time.Now().Add(24 * time.Hour).Unix()
	if err := r.put("locked", []byte("test")); !errors.Is(err, ErrObjectLock) {
		t.Fatal(err)
	}
}

// The first readback is deliberately truncated. A retry must reuse the
// intact part and publish only after a complete, independent readback.
func TestS3ArchiveRecovery(t *testing.T) {
	s, src := setup(t)
	v := save(t, s, src)
	var mu sync.Mutex
	id := newID()
	data := map[string][]byte{marker: []byte(id)}
	var interrupted atomic.Bool
	var writes, commits atomic.Int32
	target := s3Fixture(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		key := strings.TrimPrefix(r.URL.Path, "/vault/archive/")
		content, exists := data[key]
		switch r.Method {
		case "GET", "HEAD":
			if !exists {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(404)
				io.WriteString(w, "<Error><Code>NoSuchKey</Code></Error>")
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(content)))
			if r.Method == "HEAD" {
				return
			}
			if strings.HasSuffix(key, ".bin") && interrupted.CompareAndSwap(false, true) {
				w.Write(content[:len(content)/2])
				return
			}
			w.Write(content)
		case "PUT":
			var body io.Reader = r.Body
			if strings.Contains(r.Header.Get("Content-Encoding"), "aws-chunked") {
				body = httputil.NewChunkedReader(body)
			}
			b, e := io.ReadAll(body)
			if e != nil || r.Header.Get("If-None-Match") != "*" {
				t.Error("invalid upload", key, e)
				w.WriteHeader(400)
				return
			}
			if exists {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(412)
				io.WriteString(w, "<Error><Code>PreconditionFailed</Code></Error>")
				return
			}
			data[key] = b
			if strings.HasSuffix(key, ".bin") {
				writes.Add(1)
			}
			if strings.HasSuffix(key, ".commit") {
				commits.Add(1)
			}
		case "DELETE":
			if !strings.HasPrefix(key, "probe-") {
				t.Error("unexpected delete", key)
				w.WriteHeader(403)
				return
			}
			delete(data, key)
			w.WriteHeader(204)
		default:
			t.Error("unexpected method", r.Method)
			w.WriteHeader(400)
		}
	})
	target.ID = id
	replicate := func() error {
		_, err := s.CopyPinned(t.Context(), target, v.Job, v.copyPoint(), nil)
		return err
	}
	err := replicate()
	if !errors.Is(err, ErrS3Transport) || !interrupted.Load() || commits.Load() != 0 || writes.Load() != 1 {
		t.Fatal("incomplete copy", err, commits.Load(), writes.Load())
	}
	if ok, err := target.ReconcileCopy(t.Context(), s.Config, v.Job, v.copyPoint(), nil); err != nil || ok {
		t.Fatal("incomplete upload accepted", ok, err)
	}
	must(t, replicate())
	if commits.Load() != 1 || writes.Load() != 1 {
		t.Fatal("duplicate upload", commits.Load(), writes.Load())
	}
	must(t, os.Rename(s.Pool, s.Pool+"-offline"))
	must(t, os.Rename(src, src+"-offline"))
	wrong := v.copyPoint()
	wrong.DataTime = "2000-01-01T00:00:00Z"
	if ok, err := target.ReconcileCopy(t.Context(), s.Config, v.Job, wrong, nil); ok || !errors.Is(err, ErrCopyTime) {
		t.Fatal("offline receipt accepted with the wrong time", ok, err)
	}
	ok, err := target.ReconcileCopy(t.Context(), s.Config, v.Job, v.copyPoint(), nil)
	if err != nil || !ok {
		t.Fatal("offline receipt reconciliation", ok, err)
	}
	if commits.Load() != 1 || writes.Load() != 1 {
		t.Fatal("reconciliation rewrote archive")
	}
	dest := filepath.Join(t.TempDir(), "restore")
	_, err = target.ReadArchive(t.Context(), filepath.Join(s.state, "config.json"), v.ID, dest, false)
	must(t, err)
	b, err := os.ReadFile(filepath.Join(dest, "keep"))
	must(t, err)
	if string(b) != "keep" {
		t.Fatal("restored content mismatch")
	}
}

func TestS3ProbeDeleteDenied(t *testing.T) {
	var refused atomic.Value
	var created atomic.Bool
	target := s3Fixture(t, func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/vault/archive/")
		if key == marker && r.Method == "GET" {
			w.WriteHeader(404)
			io.WriteString(w, "<Error><Code>NoSuchKey</Code></Error>")
			return
		}
		if !strings.HasPrefix(key, "probe-") || !idPattern.MatchString(strings.TrimPrefix(key, "probe-")) {
			t.Errorf("unexpected key %q", key)
			w.WriteHeader(400)
			return
		}
		switch r.Method {
		case "PUT":
			io.Copy(io.Discard, r.Body)
			if created.Swap(true) {
				w.WriteHeader(412)
				io.WriteString(w, "<Error><Code>PreconditionFailed</Code></Error>")
			}
		case "GET", "HEAD":
			w.Header().Set("Content-Length", strconv.Itoa(len(key)))
			if r.Method == "GET" {
				io.WriteString(w, key)
			}
		case "DELETE":
			refused.Store(key)
			w.WriteHeader(403)
			io.WriteString(w, "<Error><Code>AccessDenied</Code><Message>private detail</Message></Error>")
		default:
			t.Error(r.Method)
			w.WriteHeader(400)
		}
	})
	target.ID = ""
	_, err := target.Preview(t.Context(), t.TempDir())
	key, _ := refused.Load().(string)
	if key == "" || !errors.Is(err, ErrS3Denied) || RemoteFailure(err) == nil {
		t.Fatal(err, key)
	}
	msg := RemoteFailure(err).Error()
	if !strings.Contains(msg, key) || !strings.Contains(msg, ErrS3Denied.Error()) || strings.Contains(msg, "private") || strings.Contains(msg, target.Endpoint) {
		t.Fatal(msg)
	}
}

// A conditional PUT can be retried by the SDK after the server stored the
// marker but the response was lost. The retry then sees a 412. Only the
// original marker with its requested retention may resolve that conflict.
func TestS3LockedMarkerLostResponse(t *testing.T) {
	var stored atomic.Value
	var writes atomic.Int32
	var fault atomic.Value
	fault.Store("")
	target := s3Fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/vault" || r.URL.Path == "/vault/" {
			w.Header().Set("Content-Type", "application/xml")
			switch {
			case r.URL.Query().Has("versioning"):
				io.WriteString(w, "<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>")
			case r.URL.Query().Has("object-lock"):
				io.WriteString(w, "<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>")
			default:
				t.Error("unexpected bucket request", r.URL)
				w.WriteHeader(400)
			}
			return
		}
		if r.URL.Path != "/vault/archive/"+marker {
			t.Error("unexpected object request", r.URL)
			w.WriteHeader(400)
			return
		}
		if r.Method == "PUT" {
			var body io.Reader = r.Body
			if strings.Contains(r.Header.Get("Content-Encoding"), "aws-chunked") {
				body = httputil.NewChunkedReader(body)
			}
			b, err := io.ReadAll(body)
			if err != nil || !idPattern.Match(b) || r.Header.Get("If-None-Match") != "*" || r.Header.Get("X-Amz-Object-Lock-Mode") != "COMPLIANCE" {
				t.Error("invalid marker write", err)
				w.WriteHeader(400)
				return
			}
			writes.Add(1)
			stored.Store(string(b))
			w.WriteHeader(412)
			io.WriteString(w, "<Error><Code>PreconditionFailed</Code></Error>")
			return
		}
		id, _ := stored.Load().(string)
		if id == "" {
			w.WriteHeader(404)
			io.WriteString(w, "<Error><Code>NoSuchKey</Code></Error>")
			return
		}
		w.Header().Set("X-Amz-Version-Id", "retained")
		w.Header().Set("X-Amz-Object-Lock-Mode", "COMPLIANCE")
		w.Header().Set("X-Amz-Object-Lock-Retain-Until-Date", time.Now().UTC().Add(48*time.Hour).Format(time.RFC3339))
		switch fault.Load() {
		case "foreign":
			id = newID()
		case "short":
			w.Header().Set("X-Amz-Object-Lock-Retain-Until-Date", time.Now().UTC().Add(time.Hour).Format(time.RFC3339))
		case "unversioned":
			w.Header().Del("X-Amz-Version-Id")
		case "mode":
			w.Header().Set("X-Amz-Object-Lock-Mode", "GOVERNANCE")
		}
		io.WriteString(w, id)
	})
	target.ID = ""
	target.ObjectLockDays, target.ObjectLockMode = 1, "COMPLIANCE"
	for _, change := range []string{"", "foreign", "short", "unversioned", "mode"} {
		fault.Store(change)
		stored.Store("")
		report, err := target.Probe(t.Context(), true, t.TempDir())
		if change == "" {
			if err != nil || report.ID != stored.Load() {
				t.Fatal("lost response was not reconciled", err)
			}
			if _, err := target.Probe(t.Context(), true, t.TempDir()); err == nil || writes.Load() != 1 {
				t.Fatal("adopted or replaced an existing marker", err)
			}
		} else if err == nil || change != "foreign" && !errors.Is(err, ErrObjectLock) {
			t.Fatal(change, err)
		}
	}
	if writes.Load() != 5 {
		t.Fatal("unexpected marker writes", writes.Load())
	}
	// A failed deadline write must not leave a remote marker. On retry,
	// verify the deadline from the original reservation, never a new one.
	stored.Store("")
	var persisted int64
	saveErr := errors.New("deadline not saved")
	res := PoolReservation{ID: newID(), SaveDeadline: func(int64) error { return saveErr }}
	if _, err := target.Register(t.Context(), t.TempDir(), res); !errors.Is(err, saveErr) || writes.Load() != 5 {
		t.Fatal("marker written before reservation", err)
	}
	res.SaveDeadline = func(deadline int64) error { persisted = deadline; return nil }
	fault.Store("short")
	if _, err := target.Register(t.Context(), t.TempDir(), res); !errors.Is(err, ErrObjectLock) || persisted <= time.Now().Unix() {
		t.Fatal("short initial retention", err)
	}
	res.SaveDeadline = func(int64) error { return saveErr }
	if _, err := target.Register(t.Context(), t.TempDir(), res); !errors.Is(err, ErrMarkerDeadline) {
		t.Fatal("missing deadline accepted", err)
	}
	res.LockUntil = persisted
	if _, err := target.Register(t.Context(), t.TempDir(), res); !errors.Is(err, ErrObjectLock) {
		t.Fatal("short retention accepted on retry", err)
	}
	fault.Store("")
	report, err := target.Register(t.Context(), t.TempDir(), res)
	if err != nil || report.ID != res.ID || writes.Load() != 6 {
		t.Fatal("registration failed or rewrote marker", err, writes.Load())
	}
}
