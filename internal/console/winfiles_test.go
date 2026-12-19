package console

import (
	"alinkbackup/internal/backup"
	"alinkbackup/internal/winbatch"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowsWeb(t *testing.T) {
	f := setup(t)
	host, err := os.Hostname()
	must(t, err)
	dir := t.TempDir()
	must(t, os.Chmod(dir, 0700))
	inbox := filepath.Join(dir, "inbox")
	must(t, os.Mkdir(inbox, 0700))
	f.c.sources["web"] = backup.Source{Windows: host, Local: inbox}
	admin := f.login(t, "admin", "admin", "")
	job := admin.job(t)
	ticket := filepath.Join(dir, "ticket")
	_, err = backup.IssueWindowsTicket(f.state, job, host, ticket)
	must(t, err)
	must(t, os.Remove(inbox))
	_, err = winbatch.Collect(t.Context(), f.src, inbox, ticket)
	must(t, err)
	id := admin.post(t, "jobs/"+job+"/runs", "{}")
	_, err = f.c.runOne(t.Context())
	must(t, err)
	v, _, err := f.c.store.Verify(t.Context(), id)
	must(t, err)
	dashboard := admin.call(t, "GET", "dashboard", "", 200)
	if !strings.Contains(dashboard, "Windows · 静态文件批次") || !strings.Contains(dashboard, v.Export.ID) || strings.Contains(dashboard, ticket) {
		t.Fatal(dashboard)
	}
}
