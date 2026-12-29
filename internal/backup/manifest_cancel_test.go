package backup

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"golang.org/x/sys/unix"
)

// Cancel only at an actual checkpoint partway through the specified file.
// This avoids racing the OS page cache or assuming a specific buffer size.
type cancelDuringHash struct {
	context.Context
	cancel context.CancelFunc
	path   string
	size   int64
}

func (c cancelDuringHash) Err() error {
	if err := c.Context.Err(); err != nil {
		return err
	}
	fds, err := os.ReadDir("/proc/self/fd")
	if err == nil {
		for _, fd := range fds {
			name, err := os.Readlink("/proc/self/fd/" + fd.Name())
			if err != nil || name != c.path {
				continue
			}
			n, err := strconv.Atoi(fd.Name())
			if err != nil {
				continue
			}
			if pos, err := unix.Seek(n, 0, io.SeekCurrent); err == nil && pos > 0 && pos < c.size {
				c.cancel()
				break
			}
		}
	}
	return c.Context.Err()
}

func TestManifestCancelBeforeCommit(t *testing.T) {
	s, _ := setup(t)
	entries := make([]Entry, 400)
	for i := range entries {
		entries[i] = Entry{Path: []byte(strconv.Itoa(i)), Mode: unix.S_IFREG | 0600, SHA256: digest(nil)}
	}
	data, err := manifest(entries)
	must(t, err)
	work := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	test := cancelDuringHash{ctx, cancel, filepath.Join(work, "manifest.jsonl"), int64(len(data))}
	if _, err := s.sealContext(test, work, Version{}, entries); !errors.Is(err, context.Canceled) {
		t.Fatalf("no cancellation during manifest write: %v", err)
	}
	if _, err := os.Stat(filepath.Join(work, "commit.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("canceled manifest has a commit")
	}
	v, err := s.sealContext(t.Context(), t.TempDir(), Version{}, entries)
	must(t, err)
	if v.Digest != digest(data) || v.Entries != len(entries) {
		t.Fatal("streamed manifest differs from canonical JSON lines")
	}
}

func TestVerifyCancelDuringHash(t *testing.T) {
	s, src := setup(t)
	for i := range 400 {
		must(t, os.WriteFile(filepath.Join(src, "file-"+strconv.Itoa(i)), nil, 0600))
	}
	must(t, os.WriteFile(filepath.Join(src, "big"), make([]byte, 1<<20), 0600))
	v := save(t, s, src)
	must(t, s.db.Exec("UPDATE protection SET checked=1,requested=1 WHERE id=?", v.ID))
	for _, path := range []string{"manifest.jsonl", "tree/big"} {
		t.Run(path, func(t *testing.T) {
			name := filepath.Join(s.version(v.ID), path)
			st, err := os.Stat(name)
			must(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			_, _, err = s.Verify(cancelDuringHash{ctx, cancel, name, st.Size()}, v.ID)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("no cancellation during hash: %v", err)
			}
			rows, err := s.db.Query("SELECT status,checked,requested FROM snapshots JOIN protection USING(id) WHERE id=?", v.ID)
			must(t, err)
			if len(rows) != 1 || rows[0][0] != "ready" || rows[0][1] != "1" || rows[0][2] != "1" {
				t.Fatal("verification state changed on cancellation", rows)
			}
		})
	}
	must(t, os.Rename(src, src+"-offline"))
	dest := filepath.Join(t.TempDir(), "out")
	_, err := s.Restore(t.Context(), v.ID, "big", dest, false)
	must(t, err)
	data, err := os.ReadFile(filepath.Join(dest, "big"))
	must(t, err)
	if digest(data) != digest(make([]byte, 1<<20)) {
		t.Fatal("recovered bytes differ after canceled verification")
	}
}
