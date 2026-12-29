package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// Model another writer replacing a directory between creation and the final
// metadata pass. Trigger on visible state, independent of the number of checks.
type directoryChangeContext struct {
	context.Context
	path    string
	swapped bool
}

func (c *directoryChangeContext) Err() error {
	if !c.swapped {
		if _, err := os.Stat(c.path); err == nil {
			if err = os.Rename(c.path, c.path+".created"); err != nil {
				return err
			}
			if err = os.Rename(c.path+".other", c.path); err != nil {
				return err
			}
			c.swapped = true
		}
	}
	return c.Context.Err()
}

func TestInstallationDirectoryReplaced(t *testing.T) {
	p := AgentPolicy{Root: t.TempDir(), Work: privateWork(t)}
	q := Delivery{ID: newID(), Policy: "skip", Operation: "apply"}
	i := &installation{AgentPolicy: p, Delivery: q, root: syncTestDir(t, p.Root, unix.O_RDONLY), dir: filepath.Join(p.Work, q.ID), result: &DeliveryReport{}}
	dir := filepath.Join(i.Root, "docs")
	must(t, os.Mkdir(dir+".other", 0750))
	must(t, os.WriteFile(filepath.Join(dir+".other", "keep"), []byte("existing"), 0600))
	before, err := stateAt(t.Context(), i.root, "docs.other")
	must(t, err)
	entries := []Entry{
		{Path: []byte("docs"), Mode: unix.S_IFDIR | 0500, UID: before.UID, GID: before.GID, MtimeNS: 1700000000123456789},
		{Path: []byte("next"), Mode: unix.S_IFDIR | 0700, UID: before.UID, GID: before.GID, MtimeNS: 1700000000123456789},
	}
	must(t, i.plan(t.Context(), entries))
	i.Before = i.result.Before
	ctx := &directoryChangeContext{Context: t.Context(), path: dir}
	err = i.apply(ctx, strings.NewReader(""))
	if !ctx.swapped {
		t.Fatalf("test did not replace directory: %v", err)
	}
	if !errors.Is(err, changed) {
		t.Errorf("expected directory change error, state=%s err=%v", i.result.State, err)
	}
	after, err := stateAt(t.Context(), i.root, "docs")
	must(t, err)
	if before != after {
		t.Errorf("changed existing directory: before=%+v after=%+v", before, after)
	}
	keep, err := os.ReadFile(filepath.Join(dir, "keep"))
	must(t, err)
	if string(keep) != "existing" {
		t.Error("existing file changed")
	}
}

func TestInstallationMergeReadOnlyRollback(t *testing.T) {
	p := AgentPolicy{Root: t.TempDir(), Work: privateWork(t), Replace: true}
	q := Delivery{ID: newID(), Policy: "replace", Operation: "apply"}
	i := &installation{AgentPolicy: p, Delivery: q, root: syncTestDir(t, p.Root, unix.O_RDONLY), dir: filepath.Join(p.Work, q.ID), result: &DeliveryReport{}}
	dir := filepath.Join(i.Root, "docs")
	must(t, os.Mkdir(dir, 0700))
	must(t, os.WriteFile(filepath.Join(dir, "keep"), []byte("other"), 0400))
	must(t, os.WriteFile(filepath.Join(dir, "doc"), []byte("old"), 0400))
	state := func(name string) fileState {
		t.Helper()
		s, err := stateAt(t.Context(), i.root, name)
		must(t, err)
		return s
	}
	parent, other, old := state("docs"), state("docs/keep"), state("docs/doc")
	wanted := Entry{Path: []byte("docs/doc"), Mode: unix.S_IFREG | 0440, UID: old.UID, GID: old.GID, Size: 3, SHA256: digest([]byte("new")), MtimeNS: 1700000000123456789}
	must(t, i.plan(t.Context(), []Entry{
		{Path: []byte("docs"), Mode: unix.S_IFDIR | 0500, UID: parent.UID, GID: parent.GID, MtimeNS: wanted.MtimeNS},
		wanted,
	}))
	i.Before = i.result.Before
	must(t, i.apply(t.Context(), strings.NewReader("new")))
	if i.result.State != "partial" || i.result.Written != 1 || i.result.Skipped != 1 || !strings.Contains(strings.Join(i.result.Details, " "), "合并已有目录") {
		t.Fatal(i.result)
	}
	current := state("docs/doc")
	if current.Hash != wanted.SHA256 || current.Mode != wanted.Mode || current.Time != wanted.MtimeNS {
		t.Fatalf("restored file attributes: %+v", current)
	}
	check := func() {
		t.Helper()
		now := state("docs")
		// Installing a child can change directory mtime.
		if now.Inode != parent.Inode || now.Mode != parent.Mode || now.UID != parent.UID || now.GID != parent.GID || state("docs/keep") != other {
			t.Fatal("changed existing directory permissions or unrelated file")
		}
	}
	check()
	i.Operation = "rollback"
	work := syncTestDir(t, i.Work, unix.O_RDONLY)
	// The file still matches the journal even when another directory
	// has taken the place of its parent. Do not exchange it there.
	must(t, os.Rename(dir, dir+".original"))
	must(t, os.Mkdir(dir, 0700))
	must(t, os.Rename(filepath.Join(dir+".original", "doc"), filepath.Join(dir, "doc")))
	i.result = &DeliveryReport{}
	if err := i.rollback(t.Context(), work); !errors.Is(err, changed) || i.result.Written != 0 || state("docs/doc") != current {
		t.Fatalf("rollback into a different parent: %v, %v", i.result, err)
	}
	must(t, os.Rename(filepath.Join(dir, "doc"), filepath.Join(dir+".original", "doc")))
	must(t, os.Remove(dir))
	must(t, os.Rename(dir+".original", dir))
	i.result = &DeliveryReport{}
	must(t, i.rollback(t.Context(), work))
	if i.result.Written != 1 || i.result.State != "succeeded" || state("docs/doc") != old {
		t.Fatal("read-only original not restored", i.result)
	}
	check()
}

func TestInstallationChildParentReplaced(t *testing.T) {
	for _, kind := range []string{"file", "directory"} {
		t.Run(kind, func(t *testing.T) {
			p := AgentPolicy{Root: t.TempDir(), Work: privateWork(t)}
			q := Delivery{ID: newID(), Policy: "skip", Operation: "apply"}
			i := &installation{AgentPolicy: p, Delivery: q, root: syncTestDir(t, p.Root, unix.O_RDONLY), dir: filepath.Join(p.Work, q.ID), result: &DeliveryReport{}}
			dir := filepath.Join(p.Root, "docs")
			must(t, os.Mkdir(dir+".other", 0700))
			child := Entry{Path: []byte("docs/new"), Mode: unix.S_IFDIR | 0700}
			if kind == "file" {
				child.Mode = unix.S_IFREG | 0600
				child.Size = 3
				child.SHA256 = digest([]byte("new"))
			}
			must(t, i.plan(t.Context(), []Entry{{Path: []byte("docs"), Mode: unix.S_IFDIR | 0700}, child}))
			i.Before = i.result.Before
			ctx := &directoryChangeContext{Context: t.Context(), path: dir}
			err := i.apply(ctx, strings.NewReader("new"))
			if !ctx.swapped || !errors.Is(err, changed) || i.result.Written != 1 {
				t.Errorf("expected only original directory created, got %d, %v", i.result.Written, err)
			}
			files, err := os.ReadDir(dir)
			must(t, err)
			if len(files) != 0 {
				t.Errorf("unexpected child in replacement parent: %v", files)
			}
		})
	}
}
