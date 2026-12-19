package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBandwidth(t *testing.T) {
	s, dir := setup(t)
	must(t, os.WriteFile(filepath.Join(dir, "sample"), make([]byte, 256*1024), 0600))
	start := time.Now()
	v, err := s.Backup(WithBandwidth(t.Context(), 256), "test", Source{Local: dir})
	must(t, err)
	if time.Since(start) < 600*time.Millisecond {
		t.Fatal("rsync rate not applied")
	}
	target := Target{Driver: "local", Root: t.TempDir()}
	p, err := target.Probe(t.Context(), true, s.Pool)
	must(t, err)
	target.ID = p.ID
	start = time.Now()
	_, err = s.Replicate(WithBandwidth(t.Context(), 512), target, v.ID, nil)
	must(t, err)
	if time.Since(start) < 950*time.Millisecond {
		t.Fatal("missing upload or readback delay")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := (pacedStore{ctx: ctx, rate: 1024}).pace(time.Now(), 1<<20); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
