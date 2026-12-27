package winbatch

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWindowsValidation(t *testing.T) {
	for _, s := range []string{"..", "/root", "a/../b", "a\\b", "nul.txt", "COM¹.log", "con .pdf", "C:", "a:ads", "a ", "a.", "\x01", strings.Repeat("a", 256)} {
		if validPath(s) {
			t.Fatal(s)
		}
	}
	ts := time.Now().UTC()
	m := Manifest{Format: Format, Job: "job", Host: "pc", ID: strings.Repeat("0", 32), Started: ts, Modified: ts, Items: []Item{{Path: "Doc", Directory: true, Modified: ts}, {Path: "doc", Directory: true, Modified: ts}}}
	if m.validate() == nil {
		t.Fatal("case collision")
	}
	m.Items[1].Path = "doc/合同"
	if m.validate() == nil {
		t.Fatal("missing parent")
	}
	m.Items[1].Path = "Doc/合同"
	if err := m.validate(); err != nil {
		t.Fatal(err)
	}
}

func TestWindowsIntegrity(t *testing.T) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	host, err := os.Hostname()
	must(err)
	ticket, err := Issue("docs", host, time.Now())
	must(err)
	raw, err := json.Marshal(ticket)
	must(err)
	dir := t.TempDir()
	key := filepath.Join(dir, "ticket")
	must(os.WriteFile(key, raw, 0600))
	src := filepath.Join(dir, "source")
	must(os.Mkdir(src, 0700))
	batch := filepath.Join(dir, "batch")
	out := filepath.Join(dir, "out")
	file := filepath.Join(src, "合同.txt")
	must(os.WriteFile(file, []byte("good"), 0600))
	stamp := time.Unix(1700000000, 123456700)
	must(os.Chtimes(file, stamp, stamp))
	must(os.Mkdir(filepath.Join(src, "空目录"), 0700))
	must(os.WriteFile(filepath.Join(src, "零字节"), nil, 0600))
	_, err = Collect(t.Context(), src, filepath.Join(src, "bad"), key)
	if err == nil {
		t.Fatal("recursive")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = Collect(ctx, src, batch, key); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	must(os.Link(key, filepath.Join(src, "key")))
	if _, err = Collect(t.Context(), src, batch, key); !errors.Is(err, ErrUnsafe) {
		t.Fatal(err)
	}
	must(os.Remove(filepath.Join(src, "key")))
	hash, err := Collect(t.Context(), src, batch, key)
	must(err)
	path := filepath.Join(batch, "ready.json")
	raw, err = os.ReadFile(path)
	must(err)
	auth := func(data []byte, at time.Time) error {
		_, e := Authenticate(data, ticket.Grant, "docs", host, at)
		return e
	}
	must(auth(raw, time.Now()))
	if !errors.Is(auth(raw, ticket.Expires), ErrTicket) {
		t.Fatal("expiry")
	}
	tampered := strings.Replace(string(raw), "合同", "篡改", 1)
	if !errors.Is(auth([]byte(tampered), time.Now()), ErrManifest) {
		t.Fatal("tampered signature")
	}
	if err = Restore(t.Context(), batch, out, Hash(nil)); err == nil {
		t.Fatal("wrong digest")
	}
	must(Restore(t.Context(), batch, out, hash))
	restored := filepath.Join(out, "合同.txt")
	got, err := os.ReadFile(restored)
	must(err)
	info, err := os.Stat(restored)
	must(err)
	dirInfo, err := os.Stat(filepath.Join(out, "空目录"))
	must(err)
	empty, err := os.Stat(filepath.Join(out, "零字节"))
	must(err)
	if string(got) != "good" || !info.ModTime().Equal(stamp) || !dirInfo.IsDir() || !empty.Mode().IsRegular() || empty.Size() != 0 {
		t.Fatal("restored batch mismatch", info, dirInfo, empty)
	}
	if err = Restore(t.Context(), batch, out, hash); err == nil {
		t.Fatal("overwrite")
	}
	must(os.WriteFile(filepath.Join(batch, "files", "合同.txt"), []byte("evil"), 0600))
	bad := filepath.Join(dir, "bad")
	if err = Restore(t.Context(), batch, bad, hash); !errors.Is(err, ErrChanged) {
		t.Fatal(err)
	}
	if _, err = os.Lstat(bad); !os.IsNotExist(err) {
		t.Fatal("published damaged data")
	}
	m, err := Inspect(t.Context(), src, "docs", host, ticket.ID)
	must(err)
	must(os.WriteFile(file, []byte("evil"), 0600))
	must(os.Chtimes(file, m.Items[0].Modified, m.Items[0].Modified))
	if !errors.Is(m.Check(t.Context(), src), ErrChanged) {
		t.Fatal("source change undetected")
	}
}
