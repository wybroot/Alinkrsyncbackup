package backup

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestReplicaDrillCrossPart(t *testing.T) {
	s, src := setup(t)
	for _, name := range []string{"aa", "ab", "ac"} {
		b := make([]byte, partSize/2+13)
		copy(b, name)
		must(t, os.WriteFile(filepath.Join(src, name), b, 0600))
	}
	v := save(t, s, src)
	target := Target{Driver: "local", Root: t.TempDir()}
	p, err := target.Probe(t.Context(), true, s.Pool)
	must(t, err)
	target.ID = p.ID
	point := ReplicaPoint{Target: target, Job: v.Job, CopyPoint: v.copyPoint()}
	_, err = s.Replicate(t.Context(), target, v.ID, nil)
	must(t, err)
	must(t, os.Rename(s.Pool, s.Pool+"-offline"))
	wrong := point
	wrong.Digest = "wrong"
	_, err = s.DrillReplica(t.Context(), wrong, newID(), 5, 40<<20, nil)
	if !errors.Is(err, ErrReplicaVerify) {
		t.Fatal(err)
	}
	report, err := s.DrillReplica(t.Context(), point, newID(), 5, 40<<20, nil)
	must(t, err)
	if report.Restored != 4 || report.Bytes != v.Bytes {
		t.Fatal(report)
	}
	report, err = s.DrillReplica(t.Context(), point, newID(), 1, 4, nil)
	must(t, err)
	if report.Restored != 1 || report.Bytes != 4 {
		t.Fatal(report)
	}
}
