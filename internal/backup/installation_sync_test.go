package backup

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// An O_PATH directory supports descriptor-relative rename but rejects fsync.
// This fails the real sync after a successful write without affecting the disk.
func syncTestDir(t *testing.T, path string, flags int) int {
	t.Helper()
	fd, err := unix.Open(path, flags|unix.O_CLOEXEC|unix.O_DIRECTORY, 0)
	must(t, err)
	t.Cleanup(func() { unix.Close(fd) })
	return fd
}

func testInstallation(t *testing.T, p AgentPolicy, q Delivery) *installation {
	t.Helper()
	return &installation{
		AgentPolicy: p, Delivery: q, result: &DeliveryReport{},
		root: syncTestDir(t, p.Root, unix.O_RDONLY),
		work: syncTestDir(t, p.Work, unix.O_RDONLY),
		dir:  filepath.Join(p.Work, q.ID),
	}
}

func syncTestPlan(t *testing.T, isolated bool) *installation {
	t.Helper()
	p := AgentPolicy{Root: t.TempDir(), Work: privateWork(t), Replace: true}
	q := Delivery{ID: newID(), Policy: "replace", Isolated: isolated, Operation: "apply"}
	if !isolated {
		must(t, os.WriteFile(filepath.Join(p.Root, "doc"), []byte("old"), 0640))
	}
	i := testInstallation(t, p, q)
	entry := Entry{Path: []byte("doc"), Mode: unix.S_IFREG | 0600, Size: 3, SHA256: digest([]byte("new"))}
	must(t, i.plan(t.Context(), []Entry{entry}))
	i.Before = i.result.Before
	return i
}

func TestInstallationIsolatedCounts(t *testing.T) {
	for _, published := range []bool{false, true} {
		i := syncTestPlan(t, true)
		dir := filepath.Join(i.Root, i.ID)
		if published {
			i.root = syncTestDir(t, i.Root, unix.O_PATH)
		} else {
			// Another directory appeared after preview and must remain untouched.
			must(t, os.Mkdir(dir, 0700))
		}
		err := i.apply(t.Context(), strings.NewReader("new"))
		if published {
			if !errors.Is(err, unix.EBADF) || i.result.Written != 1 || !strings.Contains(err.Error(), "已发布") {
				t.Errorf("post-publication sync failure: written=%d, err=%v", i.result.Written, err)
			}
			data, err := os.ReadFile(filepath.Join(dir, "doc"))
			must(t, err)
			if string(data) != "new" {
				t.Fatal("published bytes differ")
			}
		} else {
			if !errors.Is(err, unix.EEXIST) || i.result.Written != 0 {
				t.Errorf("unpublished staging: written=%d, err=%v", i.result.Written, err)
			}
			if _, err := os.Stat(filepath.Join(dir, "doc")); !os.IsNotExist(err) {
				t.Fatal("overwrote destination")
			}
		}
	}
}

func TestInstallationRollbackResync(t *testing.T) {
	i := syncTestPlan(t, false)
	must(t, i.apply(t.Context(), strings.NewReader("new")))
	stage := syncTestDir(t, i.dir, unix.O_PATH)
	check := func(live, saved fileState) {
		t.Helper()
		current, err := stateAt(t.Context(), i.root, "doc")
		must(t, err)
		other, err := stateAt(t.Context(), stage, "0")
		must(t, err)
		if current != live || other != saved {
			t.Fatal("exchange altered or lost file state")
		}
	}
	m := i.moves[0]
	check(m.New, m.Old)
	if written, err := i.installOne(t.Context(), i.root, stage, 0, &m, checkRollback); err != nil || written {
		t.Fatalf("preflight should only verify the exchange: written=%v, err=%v", written, err)
	}
	for _, want := range []bool{true, false} {
		written, err := i.installOne(t.Context(), i.root, stage, 0, &m, undoInstall)
		if written != want || !errors.Is(err, unix.EBADF) {
			t.Errorf("rollback sync: written=%v want=%v err=%v", written, want, err)
		} else if !written && !strings.Contains(err.Error(), "已是原状") {
			t.Errorf("unexpected retry failure: %v", err)
		}
		check(m.Old, m.New)
	}
	i.Operation = "rollback"
	i.result = &DeliveryReport{}
	must(t, i.rollback(t.Context()))
	if i.result.Written != 0 || i.result.Unchanged != 1 || i.result.State != "succeeded" {
		t.Fatal(i.result)
	}
	check(m.Old, m.New)
	i.Operation = "apply"
	i.result = &DeliveryReport{}
	err := i.applyMove(t.Context(), i.root, stage, 0)
	if !errors.Is(err, unix.EBADF) || i.result.Written != 1 || !strings.Contains(err.Error(), "同步失败") {
		t.Fatalf("live exchange not counted: written=%d, err=%v", i.result.Written, err)
	}
	check(m.New, m.Old)
	i.Operation = "rollback"
	i.result = &DeliveryReport{}
	must(t, i.rollback(t.Context()))
	if i.result.Written != 1 || i.result.Unchanged != 0 {
		t.Fatal(i.result)
	}
	check(m.Old, m.New)
}
