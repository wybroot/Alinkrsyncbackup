package backup

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestObjectLockConfig(t *testing.T) {
	base := Target{Driver: "s3", Endpoint: "https://storage.example", Bucket: "vault", Root: "archive", Region: "us-east-1", Credentials: "/private/creds"}
	must(t, base.Validate())
	b, _ := json.Marshal(base)
	if strings.Contains(string(b), "ObjectLock") {
		t.Fatal("changed legacy fingerprint")
	}
	for _, mode := range []string{"GOVERNANCE", "COMPLIANCE"} {
		v := base
		v.ObjectLockMode = mode
		if v.Validate() == nil {
			t.Fatal("missing duration")
		}
		v.ObjectLockDays = 30
		must(t, v.Validate())
		if v.Fingerprint() == base.Fingerprint() {
			t.Fatal("missing lock binding")
		}
		v.ObjectLockDays = 3651
		if v.Validate() == nil {
			t.Fatal("long duration")
		}
	}
	for _, v := range []Target{{Driver: "local", Root: "/tmp/dir", ObjectLockDays: 1, ObjectLockMode: "COMPLIANCE"}, {Driver: "s3", ObjectLockMode: "other", ObjectLockDays: 1}, {Driver: "s3", ObjectLockDays: 1}} {
		if v.validateLock() == nil {
			t.Fatal(v)
		}
	}
}

type retainedFixture struct {
	objects
	proof    *lockProof
	deadline int64
	short    string
}

func (f *retainedFixture) startProof() *lockProof {
	f.proof = &lockProof{deadline: f.deadline}
	return f.proof
}
func (f *retainedFixture) get(key string, max int64) ([]byte, error) {
	b, e := f.objects.get(key, max)
	if e == nil && key != marker {
		until := f.deadline
		if f.short != "" && strings.HasSuffix(key, f.short) {
			until--
		}
		f.proof.observe(until)
	}
	return b, e
}

func TestObjectLockArchive(t *testing.T) {
	s, src := setup(t)
	v := save(t, s, src)
	_, files, e := s.Verify(t.Context(), v.ID)
	must(t, e)
	for _, short := range []string{".bin", ".index", ".commit", ""} {
		local := archiveTarget(t, s)
		remote := Target{ID: local.ID, Driver: "s3", ObjectLockMode: "GOVERNANCE", ObjectLockDays: 7}
		o, e := local.open(t.Context())
		must(t, e)
		f := &retainedFixture{objects: o, short: short, deadline: time.Now().Unix() + 7*86400}
		publish := func() error {
			_, e := s.publishArchive(t.Context(), remote, f, ProbeResult{}, v, files, nil)
			return e
		}
		err := publish()
		if short != "" {
			if !errors.Is(err, ErrObjectLock) {
				t.Fatal(short, err)
			}
			if short != ".commit" {
				if _, e := os.Stat(filepath.Join(local.Root, v.ID+".commit")); !os.IsNotExist(e) {
					t.Fatal("published unprotected data")
				}
			}
			o.close()
			continue
		}
		must(t, err)
		must(t, publish())
		f.short = ".bin"
		if !errors.Is(publish(), ErrObjectLock) {
			t.Fatal("unprotected retry")
		}
		o.close()
		dest := filepath.Join(t.TempDir(), "restore")
		_, e = local.ReadArchive(t.Context(), filepath.Join(s.state, "config.json"), v.ID, dest, false)
		must(t, e)
		data, e := os.ReadFile(filepath.Join(dest, "keep"))
		must(t, e)
		if string(data) != "keep" {
			t.Fatal("restore mismatch")
		}
	}
}

func TestObjectLockObservedRange(t *testing.T) {
	target := Target{ObjectLockMode: "COMPLIANCE", ObjectLockDays: 1}
	required := time.Now().Unix() + 86400
	idx := &archiveIndex{
		Parts: []archivePart{{}, {}},
		Lock:  &objectRetention{Mode: target.ObjectLockMode, Days: target.ObjectLockDays, Until: required},
	}
	var p lockProof
	var updates []CopyProgress
	progress := func(update CopyProgress) { updates = append(updates, update) }
	for _, end := range []int64{required + 3600, required + 7200, required + 86400} {
		p.observe(end)
	}
	must(t, p.verify(target, idx, false, progress))
	if len(updates) != 0 {
		t.Fatal("reported protection before reading the receipt")
	}
	p.observe(required + 1800)
	must(t, p.verify(target, idx, true, progress))
	if len(updates) != 1 || updates[0].ProtectedUntil != required+1800 || updates[0].LockedThrough != required+86400 ||
		!strings.Contains(updates[0].Phase, time.Unix(required+1800, 0).UTC().Format(time.RFC3339)) {
		t.Fatal(updates)
	}
}

func TestObjectLockExtendedAfterOriginalDeadline(t *testing.T) {
	target := Target{ObjectLockMode: "COMPLIANCE", ObjectLockDays: 1}
	now := time.Now().Unix()
	idx := &archiveIndex{Lock: &objectRetention{Mode: target.ObjectLockMode, Days: 1, Until: now - 3600}}
	for _, tc := range []struct {
		name     string
		earliest int64
		ok       bool
	}{
		{"all extended", now + 3600, true},
		{"one expired", now - 30, false},
		{"missing lock proof", 0, false},
		{"shorter than signed", now - 7200, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var p lockProof
			p.observe(now + 86400)
			p.observe(tc.earliest)
			var got CopyProgress
			err := p.verify(target, idx, true, func(report CopyProgress) { got = report })
			if !tc.ok {
				if err == nil || got != (CopyProgress{}) {
					t.Fatal(err, got)
				}
				return
			}
			must(t, err)
			if got.ProtectedUntil != tc.earliest || got.LockedThrough != now+86400 {
				t.Fatal(got)
			}
		})
	}
}
