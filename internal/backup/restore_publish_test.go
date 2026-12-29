package backup

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestPrimaryRestoreParentReplaced(t *testing.T) {
	s, src := setup(t)
	v := save(t, s, src)
	must(t, os.Rename(src, src+"-offline"))
	parent := filepath.Join(t.TempDir(), "out")
	must(t, os.Mkdir(parent, 0700))
	dest := filepath.Join(parent, "result")
	s.Progress = func(phase string) {
		if phase == "复制并读回恢复文件" {
			must(t, os.Rename(parent, parent+"-old"))
			must(t, os.Mkdir(parent, 0700))
		}
	}
	r, err := s.Restore(t.Context(), v.ID, "", dest, false)
	if !errors.Is(err, ErrArchiveDestination) || r.State != "failed" || r.Restored != 0 {
		t.Errorf("replacement accepted: state %s, count %d, error %v", r.State, r.Restored, err)
	}
	for _, dir := range []string{parent, parent + "-old"} {
		entries, e := os.ReadDir(dir)
		must(t, e)
		if len(entries) != 0 {
			t.Error("unexpected publication or staging residue", entries)
		}
	}
	rows, err := s.db.Query("SELECT drill FROM protection WHERE id=?", v.ID)
	must(t, err)
	if len(rows) != 1 || rows[0][0] != "0" {
		t.Error("incorrect full restore protection", rows)
	}
}

func TestArchiveStagingReplaced(t *testing.T) {
	s, src := setup(t)
	v := save(t, s, src)
	target := Target{Driver: "local", Root: t.TempDir()}
	probe, err := target.Probe(t.Context(), true, s.Pool)
	must(t, err)
	target.ID = probe.ID
	point := ReplicaPoint{Target: target, Job: v.Job, CopyPoint: v.copyPoint()}
	_, err = s.Replicate(t.Context(), target, v.ID, nil)
	must(t, err)
	must(t, os.Rename(src, src+"-offline"))
	for _, tc := range []string{"work", "stage", "denied"} {
		t.Run(tc, func(t *testing.T) {
			d := Destination{Root: t.TempDir(), Work: privateWork(t), Isolated: true}
			moved := filepath.Join(t.TempDir(), "original")
			var marker string
			denied := errors.New("grant withdrawn")
			got, err := s.RestoreReplica(t.Context(), point, d, newID(), nil, nil, func() error {
				files, e := os.ReadDir(d.Work)
				must(t, e)
				if len(files) != 1 {
					t.Fatal(files)
				}
				stage := filepath.Join(d.Work, files[0].Name())
				if tc == "work" {
					must(t, os.Rename(d.Work, moved))
					must(t, os.Mkdir(d.Work, 0700))
				} else {
					must(t, os.Rename(stage, moved))
				}
				must(t, os.Mkdir(stage, 0700))
				marker = filepath.Join(stage, "other")
				must(t, os.WriteFile(marker, []byte("unrelated"), 0600))
				if tc == "denied" {
					return denied
				}
				return nil
			})
			want := ErrArchiveDestination
			if tc == "denied" {
				want = denied
			}
			if !errors.Is(err, want) || got.Restored != 0 || got.State != "failed" {
				t.Errorf("unexpected publication: %s, %d, %v", got.State, got.Restored, err)
			}
			b, e := os.ReadFile(marker)
			if e != nil || string(b) != "unrelated" {
				t.Error("substituted directory changed or removed")
			}
			files, e := os.ReadDir(d.Root)
			must(t, e)
			if len(files) != 0 {
				t.Error("unverified directory published")
			}
			if tc == "work" {
				files, e = os.ReadDir(moved)
				must(t, e)
				if len(files) != 0 {
					t.Error("original work directory not cleaned")
				}
			}
			retry, err := s.RestoreReplica(t.Context(), point, d, newID(), nil, nil, func() error { return nil })
			must(t, err)
			b, e = os.ReadFile(filepath.Join(retry.Destination, "keep"))
			must(t, e)
			if retry.State != "succeeded" || string(b) != "keep" {
				t.Fatal("retry did not restore the backup")
			}
		})
	}
}

func TestRestorePublishedSyncFailure(t *testing.T) {
	parent, work := t.TempDir(), privateWork(t)
	// Rename succeeds through O_PATH but the subsequent parent fsync fails.
	dirs := restoreDirs{root: syncTestDir(t, parent, unix.O_PATH), work: syncTestDir(t, work, unix.O_RDONLY), parent: parent, scratch: work}
	dest := filepath.Join(parent, "out")
	entry := Entry{Path: []byte("keep"), Mode: unix.S_IFREG | 0640, Size: 4, SHA256: digest([]byte("keep"))}
	copyEntry := func(path string, e Entry) error {
		return writeFileContext(t.Context(), strings.NewReader("keep"), path, e)
	}
	result, err := restoreTreeFrom(t.Context(), newID(), []Entry{entry}, "", dest, dirs, false, copyEntry, nil)
	if !errors.Is(err, ErrRestoreSync) || !errors.Is(err, unix.EBADF) || result.State != "failed" || result.Restored != 1 {
		t.Fatalf("expected visible entry with sync error, got %+v %v", result, err)
	}
	b, err := os.ReadFile(filepath.Join(dest, "keep"))
	must(t, err)
	if digest(b) != entry.SHA256 {
		t.Fatal("published file differs")
	}
	if result, err = restoreTreeFrom(t.Context(), newID(), []Entry{entry}, "", dest, dirs, false, copyEntry, nil); !errors.Is(err, unix.EEXIST) || result.Restored != 0 {
		t.Fatalf("destination collision: %+v %v", result, err)
	}
	items, err := os.ReadDir(work)
	must(t, err)
	if len(items) != 0 {
		t.Fatal("work not empty after collision")
	}
}
