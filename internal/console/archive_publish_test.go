package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
)

func TestArchivePublicationFailureReport(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	c := f.c
	root, work := t.TempDir(), t.TempDir()
	must(t, os.Chmod(work, 0700))
	c.destinations = map[string]backup.Destination{"safe": {Root: root, Work: work, Isolated: true, Allow: []string{"boss"}}}
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	origin := a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := c.runOne(t.Context())
	must(t, err)
	_, err = c.copyOne(t.Context())
	must(t, err)
	const point = "archive-points/1/"
	for _, failure := range []error{backup.ErrRestoreStageChanged, backup.ErrRestoreSync, backup.ErrRestorePublishedChanged} {
		var p archivePreview
		must(t, json.Unmarshal([]byte(a.call(t, "POST", point+"preview", `{"Target":"safe"}`, 200)), &p))
		id := a.post(t, point+"apply", `{"Token":"`+p.Token+`"}`)
		row := []string{id, "1", "boss", "", "safe", "", origin}
		res := backup.ArchiveResult{RestoreResult: backup.RestoreResult{State: "failed"}}
		if failure == backup.ErrRestoreSync {
			res.Restored = 1
		}
		must(t, c.finishArchive(row, res, errors.Join(failure, errors.New("private details"))))
		var report archiveReportData
		raw := a.call(t, "GET", "archive-restores/"+id, "", 200)
		must(t, json.Unmarshal([]byte(raw), &report))
		if report.Run["state"] != "failed" || report.Run["phase"] != failure.Error() || !report.RetryAvailable || report.Result != nil || strings.Contains(raw, "private details") {
			t.Errorf("missing failure report, state %q, phase %q", report.Run["state"], report.Run["phase"])
		}
		if failure == backup.ErrRestoreSync && report.Run["restored"] != "1" {
			t.Error("lost publication count")
		}
		rows, err := c.db.Query("SELECT action,outcome FROM activity WHERE action LIKE ?", "副本隔离恢复 "+id+"%")
		must(t, err)
		if len(rows) != 1 || !strings.Contains(rows[0][0], failure.Error()) || rows[0][1] != "failed" {
			t.Error("missing audit notice", rows)
		}
	}
}
