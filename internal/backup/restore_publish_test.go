package backup

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	copyEntry := func(path string, e Entry, stamp *reviewStamp) error {
		return writeFileContext(t.Context(), strings.NewReader("keep"), path, e, stamp)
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

func TestArchiveStagedContentChanged(t *testing.T) {
	s, src := setup(t)
	must(t, os.Mkdir(filepath.Join(src, "目录"), 0700))
	must(t, os.WriteFile(filepath.Join(src, "目录", "file"), []byte("good"), 0600))
	v := save(t, s, src)
	target := Target{Driver: "local", Root: t.TempDir()}
	probe, err := target.Probe(t.Context(), true, s.Pool)
	must(t, err)
	target.ID = probe.ID
	point := ReplicaPoint{Target: target, Job: v.Job, CopyPoint: v.copyPoint()}
	_, err = s.Replicate(t.Context(), target, v.ID, nil)
	must(t, err)
	must(t, os.Rename(src, src+"-offline"))

	for _, tc := range []string{"progress", "progress-extra", "content", "permissions", "missing", "extra", "nested", "replace"} {
		t.Run(tc, func(t *testing.T) {
			d := Destination{Root: t.TempDir(), Work: privateWork(t), Isolated: true}
			var stage string
			early := strings.HasPrefix(tc, "progress")
			change := func() {
				files, err := os.ReadDir(d.Work)
				must(t, err)
				if len(files) != 1 {
					t.Fatal(files)
				}
				stage = filepath.Join(d.Work, files[0].Name())
				path := filepath.Join(stage, "目录", "file")
				// Allow ctime to advance even if size and mtime are restored.
				time.Sleep(10 * time.Millisecond)
				switch tc {
				case "content", "progress":
					info, err := os.Stat(path)
					must(t, err)
					must(t, os.WriteFile(path, []byte("edit"), 0600))
					must(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
				case "permissions":
					must(t, os.Chmod(path, 0644))
				case "missing":
					must(t, os.Remove(path))
				case "extra":
					must(t, os.WriteFile(filepath.Join(stage, "extra"), []byte("extra"), 0600))
				case "replace":
					must(t, os.Remove(path))
					must(t, os.Symlink("keep", path))
				case "nested", "progress-extra":
					must(t, os.WriteFile(filepath.Join(stage, "目录", "extra"), []byte("extra"), 0600))
				}
			}
			got, err := s.RestoreReplica(t.Context(), point, d, newID(), nil, func(p CopyProgress) {
				if early && p.Entries == 2 && stage == "" {
					change()
				}
			}, func() error {
				if !early {
					change()
				}
				return nil
			})
			if stage == "" || got.State != "failed" || got.Restored != 0 || !errors.Is(err, ErrRestoreStageChanged) {
				t.Fatalf("changed staging accepted: state %q, restored %d, error %v", got.State, got.Restored, err)
			}
			items, err := os.ReadDir(d.Root)
			must(t, err)
			if len(items) != 0 {
				t.Fatal("unverified output published")
			}
			if _, err := os.Stat(stage); err != nil {
				t.Fatal("changed staging not retained", err)
			}
			retry, err := s.RestoreReplica(t.Context(), point, d, newID(), nil, nil, func() error { return nil })
			must(t, err)
			data, err := os.ReadFile(filepath.Join(retry.Destination, "目录", "file"))
			must(t, err)
			if retry.State != "succeeded" || string(data) != "good" {
				t.Fatal("retry did not recover original content")
			}
		})
	}
}

func TestRestoreStagedParentReplaced(t *testing.T) {
	for _, explicit := range []bool{true, false} {
		name := "implicit"
		if explicit {
			name = "explicit"
		}
		t.Run(name, func(t *testing.T) {
			out, work := t.TempDir(), privateWork(t)
			dirs, err := openRestoreDirs(out, work)
			must(t, err)
			defer dirs.close()
			var entries []Entry
			if explicit {
				entries = append(entries, Entry{Path: []byte("dir"), Mode: unix.S_IFDIR | 0700})
			}
			for _, path := range []string{"dir/a", "dir/b"} {
				entries = append(entries, Entry{Path: []byte(path), Mode: unix.S_IFREG | 0600, Size: 4, SHA256: digest([]byte("keep"))})
			}
			var replacement string
			moved := filepath.Join(t.TempDir(), "old")
			copyEntry := func(path string, e Entry, stamp *reviewStamp) error {
				if err := writeFileContext(t.Context(), strings.NewReader("keep"), path, e, stamp); err != nil {
					return err
				}
				if string(e.Path) == "dir/a" {
					items, err := os.ReadDir(work)
					must(t, err)
					if len(items) != 1 {
						t.Fatal(items)
					}
					replacement = filepath.Join(work, items[0].Name(), "dir")
					must(t, os.Rename(replacement, moved))
					must(t, os.Mkdir(replacement, 0700))
				}
				return nil
			}
			r, err := restoreTreeFrom(t.Context(), newID(), entries, "", filepath.Join(out, "result"), dirs, false, copyEntry, nil)
			if !errors.Is(err, ErrRestoreStageChanged) || r.State != "failed" || r.Restored != 0 {
				t.Fatalf("directory change accepted: %+v, %v", r, err)
			}
			items, err := os.ReadDir(replacement)
			must(t, err)
			if len(items) != 0 {
				t.Error("wrote into a replacement directory", items)
			}
			data, err := os.ReadFile(filepath.Join(moved, "a"))
			must(t, err)
			if string(data) != "keep" {
				t.Fatal("original file changed")
			}
		})
	}
}

func TestRestoreStagedNames(t *testing.T) {
	for _, name := range []string{".", "/file", "../file", "a/../file", "a//file", "a/"} {
		dest := filepath.Join(t.TempDir(), "result")
		e := Entry{Path: []byte(name), Mode: unix.S_IFDIR | 0700}
		r, err := restoreTree(t.Context(), newID(), []Entry{e}, "", dest, false, nil)
		if err == nil || r.State != "failed" || r.Restored != 0 {
			t.Fatalf("accepted invalid entry %q", name)
		}
	}
	// Drill selections contain only files. Preserve arbitrary Linux names.
	dest := filepath.Join(t.TempDir(), "sample")
	e := Entry{Path: []byte("a/b/\xff"), Mode: unix.S_IFREG | 0600, Size: 4, SHA256: digest([]byte("keep")), UID: uint32(os.Getuid()), GID: uint32(os.Getgid())}
	r, err := restoreTree(t.Context(), newID(), []Entry{e}, "", dest, false, func(path string, e Entry, stamp *reviewStamp) error {
		return writeFileContext(t.Context(), strings.NewReader("keep"), path, e, stamp)
	})
	must(t, err)
	data, err := os.ReadFile(filepath.Join(dest, string(e.Path)))
	must(t, err)
	if r.State != "succeeded" || r.Restored != 1 || string(data) != "keep" {
		t.Fatalf("implicit parents: %+v", r)
	}
}
