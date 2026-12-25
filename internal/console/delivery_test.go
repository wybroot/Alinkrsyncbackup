package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWebRestoreAuthorizationAndRollback(t *testing.T) {
	f := setup(t)
	owner := f.login(t, "boss", "admin", "")
	job := owner.job(t)
	version := owner.post(t, "jobs/"+job+"/runs", "{}")
	_, err := f.c.runOne(t.Context())
	must(t, err)
	ops := f.login(t, "writer", "restorer", "web")
	work := t.TempDir()
	must(t, os.Chmod(work, 0700))
	d := backup.Destination{Root: f.src, Original: "web", Work: work, Allow: []string{"boss", "writer"}, Replace: []string{"writer"}}
	raw, _ := json.Marshal(map[string]backup.Destination{"original": d})
	path := filepath.Join(t.TempDir(), "destinations.json")
	must(t, os.WriteFile(path, raw, 0600))
	must(t, f.c.ConfigureDestinations(path))
	input := `{"Version":"` + version + `","Path":"报告"}`
	if !strings.Contains(ops.call(t, "POST", "restores/browse", input, 200), "报告") {
		t.Fatal("missing entry")
	}
	checkGrace := func(want string) {
		t.Helper()
		rows, err := f.c.db.Query("SELECT expires FROM protection WHERE id=?", version)
		must(t, err)
		if len(rows) != 1 || rows[0][0] != want {
			t.Fatal(rows)
		}
	}
	must(t, f.c.db.Exec("UPDATE protection SET expires=1 WHERE id=?", version))
	if got := ops.call(t, "POST", "restores/download", input, 200); got != "secret file" {
		t.Fatal(got)
	}
	checkGrace("0")
	must(t, f.c.db.Exec("UPDATE protection SET expires=1 WHERE id=?", version))
	file := filepath.Join(f.src, "报告")
	must(t, os.WriteFile(file, []byte("live"), 0600))
	body := `{"Version":"` + version + `","Target":"original","Policy":"replace"}`
	owner.call(t, "POST", "restores/preview", body, 403)
	checkGrace("1")
	id := func() string {
		var view struct {
			ID     string
			Report backup.DeliveryReport
		}
		must(t, json.Unmarshal([]byte(ops.call(t, "POST", "restores/preview", body, 200)), &view))
		if view.Report.Conflicts != 1 || view.Report.State != "preview" {
			t.Fatal(view)
		}
		return view.ID
	}()
	checkGrace("0")
	view, err := backup.Plan(f.c.db, job, backup.Policy{Zone: "UTC"}, time.Now())
	must(t, err)
	if len(view.Versions) != 1 || !strings.Contains(view.Versions[0].Reason, "恢复预览有效期内") {
		t.Fatal(view)
	}
	confirm := `{"ID":"` + id + `","Confirm":"original"}`
	owner.call(t, "POST", "restores/apply", confirm, 403)
	ops.call(t, "POST", "restores/apply", `{"ID":"`+id+`"}`, 403)
	ops.call(t, "POST", "restores/apply", confirm, 200)
	ops.call(t, "POST", "restores/apply", confirm, 403)
	check := func(want string) {
		data, err := os.ReadFile(file)
		must(t, err)
		if string(data) != want {
			t.Fatal(string(data))
		}
	}
	check("secret file")
	ops.call(t, "POST", "restores/rollback", confirm, 200)
	check("live")
	got := ops.call(t, "GET", "dashboard", "", 200)
	if !strings.Contains(got, "reverted") || !strings.Contains(got, "rollback reverted") {
		t.Fatal(got)
	}
	other := f.login(t, "viewer", "restorer", "db")
	other.call(t, "POST", "restores/download", input, 403)
	other.call(t, "POST", "restores/browse", input, 403)
}
