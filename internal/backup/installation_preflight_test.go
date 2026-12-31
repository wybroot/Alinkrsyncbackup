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

// Trigger on the on-disk transition rather than on a particular number
// of reads. All objects are private to this test.
type installChangeContext struct {
	context.Context
	when   func() bool
	change func()
	fired  bool
}

func (c *installChangeContext) Err() error {
	if !c.fired && c.when() {
		c.fired = true
		c.change()
	}
	return c.Context.Err()
}

func twoFileInstall(t *testing.T, isolated bool) *installation {
	t.Helper()
	p := AgentPolicy{Root: t.TempDir(), Work: privateWork(t), Replace: true}
	i := testInstallation(t, p, Delivery{ID: newID(), Policy: "replace", Operation: "apply", Isolated: isolated})
	var entries []Entry
	for _, name := range []string{"first", "last"} {
		if !isolated {
			must(t, os.WriteFile(filepath.Join(p.Root, name), []byte("old"), 0600))
		}
		entries = append(entries, Entry{Path: []byte(name), Mode: unix.S_IFREG | 0600, Size: 3, SHA256: digest([]byte("new")), UID: uint32(os.Getuid()), GID: uint32(os.Getgid())})
	}
	must(t, i.plan(t.Context(), entries))
	i.Before = i.result.Before
	return i
}

func TestInstallationRollbackMaterialChanged(t *testing.T) {
	for _, tc := range []string{"journal-missing", "journal-content", "later-slot", "after-first", "rollback"} {
		t.Run(tc, func(t *testing.T) {
			i := twoFileInstall(t, false)
			journal := filepath.Join(i.dir, "journal.json")
			first, last := filepath.Join(i.Root, "first"), filepath.Join(i.Root, "last")
			if tc == "rollback" {
				must(t, i.apply(t.Context(), strings.NewReader("newnew")))
				i.Operation = "rollback"
				i.result = &DeliveryReport{}
			}
			ctx := &installChangeContext{Context: t.Context(), when: func() bool {
				if tc == "after-first" {
					b, _ := os.ReadFile(first)
					return string(b) == "new"
				}
				_, err := os.Stat(journal)
				return err == nil
			}, change: func() {
				switch tc {
				case "journal-content":
					raw, err := os.ReadFile(journal)
					must(t, err)
					must(t, os.WriteFile(journal, []byte(strings.Repeat(" ", len(raw))), 0600))
				case "later-slot":
					must(t, os.WriteFile(filepath.Join(i.dir, "1"), []byte("bad"), 0600))
				default:
					must(t, os.Rename(journal, journal+".saved"))
				}
			}}
			want, a, b := 0, "old", "old"
			var err error
			if tc == "rollback" {
				a, b = "new", "new"
				err = i.rollback(ctx)
			} else {
				if tc == "after-first" {
					want, a = 1, "new"
				}
				err = i.apply(ctx, strings.NewReader("newnew"))
			}
			wantErr := journalChanged
			if tc == "later-slot" {
				wantErr = changed
			}
			if !ctx.fired || !errors.Is(err, wantErr) || i.result.Written != want || i.result.State == "succeeded" {
				t.Errorf("changed rollback material: triggered=%v written=%d want=%d err=%v", ctx.fired, i.result.Written, want, err)
			}
			for path, expected := range map[string]string{first: a, last: b} {
				data, err := os.ReadFile(path)
				must(t, err)
				if string(data) != expected {
					t.Errorf("%s: got %q want %q", filepath.Base(path), data, expected)
				}
			}
			if tc == "after-first" || tc == "rollback" {
				must(t, os.Rename(journal+".saved", journal))
				i.Operation = "rollback"
				i.result = &DeliveryReport{}
				must(t, i.rollback(t.Context()))
				undo := 2
				if tc == "after-first" {
					undo = 1
				}
				if i.result.Written != undo || i.result.Unchanged != 2-undo {
					t.Fatalf("retry counts: %+v", i.result)
				}
				for _, path := range []string{first, last} {
					data, err := os.ReadFile(path)
					must(t, err)
					if string(data) != "old" {
						t.Fatal("retry did not restore original")
					}
				}
			}
		})
	}
}
