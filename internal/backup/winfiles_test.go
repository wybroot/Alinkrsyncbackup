package backup

import (
	"alinkbackup/internal/winbatch"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWindowsOfflineRestore(t *testing.T) {
	s, src := setup(t)
	host, err := os.Hostname()
	must(t, err)
	ticket := filepath.Join(t.TempDir(), "ticket")
	must(t, os.Chmod(filepath.Dir(ticket), 0700))
	grant, err := IssueWindowsTicket(s.state, "docs", host, ticket)
	must(t, err)
	inbox := filepath.Join(t.TempDir(), "current")
	origin := Source{Local: inbox, Windows: host}
	folder := filepath.Join(src, "合同 资料")
	must(t, os.Mkdir(folder, 0700))
	must(t, os.Mkdir(filepath.Join(folder, "空目录"), 0700))
	must(t, os.WriteFile(filepath.Join(folder, "empty"), nil, 0600))
	stamp := time.Date(2020, 1, 2, 3, 4, 5, 123456700, time.UTC)
	must(t, os.Chtimes(folder, stamp, stamp))
	hash, err := winbatch.Collect(t.Context(), src, inbox, ticket)
	must(t, err)
	must(t, os.RemoveAll(src))
	must(t, os.Remove(ticket))
	reject := func(job string, want error) {
		t.Helper()
		if _, err := s.Backup(t.Context(), job, origin); !errors.Is(err, want) {
			t.Fatalf("wanted %v got %v", want, err)
		}
	}
	reject("another", ErrWinTicket)
	path := filepath.Join(inbox, "files", "keep")
	must(t, os.WriteFile(path, []byte("fake"), 0600))
	reject("docs", ErrMismatch)
	must(t, os.WriteFile(path, []byte("keep"), 0600))
	extra := filepath.Join(inbox, "files", "extra")
	must(t, os.WriteFile(extra, nil, 0600))
	reject("docs", ErrMismatch)
	must(t, os.Remove(extra))
	v, err := s.Backup(t.Context(), "docs", origin)
	must(t, err)
	if v.Export == nil || v.Export.ID != grant.ID || v.Export.Windows != host || v.Export.ManifestSHA256 != hash {
		t.Fatal(v)
	}
	reject("docs", ErrDuplicate)
	must(t, os.RemoveAll(inbox))
	target := archiveTarget(t, s)
	_, err = s.Replicate(t.Context(), target, v.ID, nil)
	must(t, err)
	trusted := filepath.Join(t.TempDir(), "trusted")
	data, err := os.ReadFile(filepath.Join(s.state, "config.json"))
	must(t, err)
	must(t, os.WriteFile(trusted, data, 0600))
	s.Close()
	must(t, os.Rename(s.Pool, s.Pool+".offline"))
	must(t, os.Rename(s.state, s.state+".offline"))
	report, err := target.ReadArchive(t.Context(), trusted, v.ID, "", false)
	must(t, err)
	archived := report.(Version)
	if archived.Export.ManifestSHA256 != hash {
		t.Fatal(archived)
	}
	restored := filepath.Join(t.TempDir(), "batch")
	_, err = target.ReadArchive(t.Context(), trusted, v.ID, restored, false)
	must(t, err)
	output := filepath.Join(t.TempDir(), "data")
	must(t, winbatch.Restore(t.Context(), restored, output, hash))
	info, err := os.Stat(filepath.Join(output, "合同 资料"))
	must(t, err)
	if !info.ModTime().Equal(stamp) {
		t.Fatal(info.ModTime())
	}
	body, err := os.ReadFile(filepath.Join(output, "keep"))
	must(t, err)
	if string(body) != "keep" {
		t.Fatal("wrong contents")
	}
}

func TestWindowsSMB(t *testing.T) {
	s, src := setup(t)
	origin := Source{Local: src, Windows: "pc", SMB: "//pc/Docs"}
	if err := s.ValidateSource(origin); !errors.Is(err, ErrSMB) {
		t.Fatal(err)
	}
	row := "42 28 0:45 / /mnt/docs ro,nosuid - cifs //pc/Docs rw"
	match := func(line string) bool { return readonlySMB(line, "/mnt/docs", origin.SMB, "42") }
	if !match(row) {
		t.Fatal("missing mount")
	}
	for _, bad := range []string{row + "\n" + row, strings.Replace(row, "ro,", "rw,", 1), strings.Replace(row, "42", "43", 1), strings.Replace(row, "Docs", "Other", 1), strings.Replace(row, "cifs", "nfs", 1)} {
		if match(bad) {
			t.Fatal(bad)
		}
	}
	tree := filepath.Join(t.TempDir(), "tree")
	m, err := s.pullSMB(t.Context(), origin, "docs", newID(), tree, "", func() (string, error) { return "42", nil })
	must(t, err)
	entries, err := scan(t.Context(), tree, true)
	must(t, err)
	b, err := s.checkWindows(tree, "docs", origin, entries, m)
	must(t, err)
	must(t, winbatch.Restore(t.Context(), tree, filepath.Join(t.TempDir(), "docs"), b.ManifestSHA256))
	ids := []string{"42", "43"}
	failed := filepath.Join(t.TempDir(), "tree")
	_, err = s.pullSMB(t.Context(), origin, "docs", newID(), failed, tree, func() (string, error) { id := ids[0]; ids = ids[1:]; return id, nil })
	if !errors.Is(err, ErrSMB) {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(failed, "ready.json")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}
