// Package winbatch defines the portable, content-only Windows batch format.
package winbatch

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const Format = "alink-windows-static-v1"
const MaxManifest = 64 << 20

var ErrTicket = errors.New("Windows 作业凭证无效、已过期或与来源不匹配")
var ErrManifest = errors.New("Windows 批次清单、签名或文件路径无效")
var name = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)
var id = regexp.MustCompile(`^[0-9a-f]{32}$`)
var reserved = regexp.MustCompile(`^(CON|PRN|AUX|NUL|CONIN\$|CONOUT\$|(COM|LPT)[1-9¹²³])$`)

type Grant struct {
	Job, Host, ID   string
	Issued, Expires time.Time
	Public          ed25519.PublicKey
}

type Ticket struct {
	Grant
	Seed []byte
}

func ValidName(s string) bool { return name.MatchString(s) }

func Issue(job, host string, now time.Time) (Ticket, error) {
	if !ValidName(job) || !ValidName(host) {
		return Ticket{}, ErrTicket
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return Ticket{}, err
	}
	return Ticket{Grant{job, host, fmt.Sprintf("%x", pub[:16]), now.UTC(), now.UTC().Add(6 * time.Hour), pub}, priv.Seed()}, nil
}

func (g Grant) valid(at time.Time) bool {
	return ValidName(g.Job) && ValidName(g.Host) && id.MatchString(g.ID) && len(g.Public) == ed25519.PublicKeySize &&
		!at.Before(g.Issued) && at.Before(g.Expires) && g.Expires.Equal(g.Issued.Add(6*time.Hour))
}

type Item struct {
	Path      string
	Directory bool
	Modified  time.Time
	Bytes     int64
	SHA256    string
}
type Manifest struct {
	Format, Job, Host, ID string
	Started, Modified     time.Time
	Items                 []Item
	Signature             []byte `json:",omitempty"`
}

func Hash(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func validPath(p string) bool {
	if p == "." || !fs.ValidPath(p) || len(p) > 3500 || strings.ContainsAny(p, `\<>:"|?*`) {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		base, _, _ := strings.Cut(part, ".")
		if len(part) > 255 || strings.TrimRight(part, ". ") != part || reserved.MatchString(strings.ToUpper(strings.TrimRight(base, " "))) {
			return false
		}
		for _, c := range part {
			if c < 32 || c == utf8.RuneError {
				return false
			}
		}
	}
	return true
}

func (m Manifest) validate() error {
	if m.Format != Format || !ValidName(m.Job) || !ValidName(m.Host) || !id.MatchString(m.ID) || m.Started.IsZero() || m.Modified.IsZero() || len(m.Items) == 0 {
		return ErrManifest
	}
	seen := map[string]bool{}
	dirs := map[string]bool{".": true}
	for _, e := range m.Items {
		k := strings.ToUpper(e.Path)
		if !validPath(e.Path) || seen[k] || !dirs[path.Dir(e.Path)] || e.Modified.IsZero() || e.Bytes < 0 {
			return ErrManifest
		}
		seen[k] = true
		if e.Directory {
			if e.Bytes != 0 || e.SHA256 != "" {
				return ErrManifest
			}
			dirs[e.Path] = true
		} else if b, err := hex.DecodeString(e.SHA256); err != nil || len(b) != sha256.Size {
			return ErrManifest
		}
	}
	return nil
}

func parse(raw []byte) (Manifest, error) {
	var m Manifest
	if len(raw) > MaxManifest || json.Unmarshal(raw, &m) != nil {
		return m, ErrManifest
	}
	canonical, err := json.Marshal(m)
	if err != nil || !bytes.Equal(canonical, raw) {
		return m, ErrManifest
	}
	return m, m.validate()
}

// Authenticate uses the controller's public grant, never a key from the inbox.
func Authenticate(raw []byte, g Grant, job, host string, now time.Time) (Manifest, error) {
	if !g.valid(now) || g.Job != job || g.Host != host {
		return Manifest{}, ErrTicket
	}
	m, err := parse(raw)
	if err != nil {
		return m, err
	}
	if m.ID != g.ID || m.Host != host || m.Job != job || !g.valid(m.Started) || m.Started.After(now) {
		return m, ErrTicket
	}
	sig := m.Signature
	m.Signature = nil
	body, err := json.Marshal(m)
	if err != nil || !ed25519.Verify(g.Public, body, sig) {
		return m, ErrManifest
	}
	m.Signature = sig
	return m, nil
}
