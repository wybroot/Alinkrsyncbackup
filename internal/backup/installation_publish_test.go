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

// Exchange only after the restored file is in the unpublished payload. Both
// directory trees remain available for inspection regardless of the outcome.
type publishChangeContext struct {
	context.Context
	doc, target, other string
	swapped            bool
}

func (c *publishChangeContext) Err() error {
	if !c.swapped {
		if _, err := os.Stat(c.doc); err == nil {
			if err := unix.Renameat2(unix.AT_FDCWD, c.target, unix.AT_FDCWD, c.other, unix.RENAME_EXCHANGE); err != nil {
				return err
			}
			c.swapped = true
		}
	}
	return c.Context.Err()
}

func TestInstallationPublishDirectoryChange(t *testing.T) {
	for _, which := range []string{"root", "stage", "payload"} {
		t.Run(which, func(t *testing.T) {
			i := syncTestPlan(t, true)
			payload := filepath.Join(i.dir, "payload")
			other := t.TempDir()
			must(t, os.WriteFile(filepath.Join(other, "doc"), []byte("other"), 0600))
			target := i.Root
			original := filepath.Join(payload, "doc")
			switch which {
			case "stage":
				target = i.dir
				original = filepath.Join(other, "payload", "doc")
			case "payload":
				target = payload
				original = filepath.Join(other, "doc")
			}
			ctx := &publishChangeContext{Context: t.Context(), doc: filepath.Join(payload, "doc"), target: target, other: other}
			err := i.apply(ctx, strings.NewReader("new"))
			if !ctx.swapped {
				t.Fatalf("directory exchange not triggered: %v", err)
			}
			if !errors.Is(err, changed) || i.result.Written != 0 || i.result.State == "succeeded" {
				t.Errorf("unexpected publication result: state=%q written=%d err=%v", i.result.State, i.result.Written, err)
			}
			unpublished := func(root string) {
				t.Helper()
				if _, err := os.Lstat(filepath.Join(root, i.ID)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("unexpected publication in %s: %v", root, err)
				}
			}
			unpublished(i.Root)
			if which == "root" {
				unpublished(other)
			}
			check := func(path, want string) {
				t.Helper()
				got, err := os.ReadFile(path)
				if err != nil || string(got) != want {
					t.Errorf("expected %q at %s, got %q err=%v", want, path, got, err)
				}
			}
			check(filepath.Join(target, "doc"), "other")
			check(original, "new")
		})
	}
}

func TestInstallationRenameTakenDuringTransfer(t *testing.T) {
	p := AgentPolicy{Root: t.TempDir(), Work: privateWork(t)}
	i := testInstallation(t, p, Delivery{ID: newID(), Policy: "rename", Operation: "apply"})
	must(t, os.WriteFile(filepath.Join(p.Root, "report"), []byte("live"), 0600))
	entry := func(name string) Entry {
		return Entry{Path: []byte(name), Mode: unix.S_IFREG | 0600, Size: 3, SHA256: digest([]byte("new"))}
	}
	must(t, i.plan(t.Context(), []Entry{entry("first"), entry("report")}))
	i.Before = i.result.Before
	// Another writer takes the proposed name after the receiver has
	// accepted the plan. The original report itself is unchanged.
	alternate := "report.restored-" + i.ID
	must(t, os.WriteFile(filepath.Join(p.Root, alternate), []byte("other"), 0600))
	err := i.apply(t.Context(), strings.NewReader("newnew"))
	if !errors.Is(err, changed) || i.result.Written != 0 {
		t.Errorf("wanted refusal before first write, got written=%d err=%v", i.result.Written, err)
	}
	if _, err = os.Stat(filepath.Join(p.Root, "first")); !os.IsNotExist(err) {
		t.Error("an earlier file was published despite a known collision")
	}
	for name, want := range map[string]string{"report": "live", alternate: "other"} {
		got, err := os.ReadFile(filepath.Join(p.Root, name))
		must(t, err)
		if string(got) != want {
			t.Errorf("unexpected contents of %s", name)
		}
	}
}

func TestInstallationStagingMovedDuringTransfer(t *testing.T) {
	i := syncTestPlan(t, false)
	other := t.TempDir()
	ctx := &publishChangeContext{Context: t.Context(), doc: filepath.Join(i.dir, "0"), target: i.dir, other: other}
	err := i.apply(ctx, strings.NewReader("new"))
	if !ctx.swapped || !errors.Is(err, changed) || i.result.Written != 0 {
		t.Fatalf("staging changed: swapped=%v written=%d err=%v", ctx.swapped, i.result.Written, err)
	}
	if files, err := os.ReadDir(i.dir); err != nil || len(files) != 0 {
		t.Fatalf("wrote into replacement: %v %v", files, err)
	}
	if data, err := os.ReadFile(filepath.Join(i.Root, "doc")); err != nil || string(data) != "old" {
		t.Fatalf("original changed: %q %v", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(other, "0")); err != nil || string(data) != "new" {
		t.Fatalf("missing staged bytes: %q %v", data, err)
	}
}

func TestInstallationRollbackWorkReplaced(t *testing.T) {
	i := syncTestPlan(t, false)
	must(t, i.apply(t.Context(), strings.NewReader("new")))
	i.Operation = "rollback"
	i.result = &DeliveryReport{}
	other := t.TempDir()
	must(t, unix.Renameat2(unix.AT_FDCWD, i.Work, unix.AT_FDCWD, other, unix.RENAME_EXCHANGE))
	// The journal is still accessible under the original name, but its
	// parent no longer matches the locked work directory.
	must(t, os.Rename(filepath.Join(other, i.ID), i.dir))
	if err := i.rollback(t.Context()); !errors.Is(err, changed) || i.result.Written != 0 {
		t.Fatalf("rollback with a different work directory: written=%d err=%v", i.result.Written, err)
	}
	if data, err := os.ReadFile(filepath.Join(i.Root, "doc")); err != nil || string(data) != "new" {
		t.Fatalf("live file changed: %q %v", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(i.dir, "0")); err != nil || string(data) != "old" {
		t.Fatalf("rollback copy changed: %q %v", data, err)
	}
}
