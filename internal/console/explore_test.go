package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestExploreRestoreSelection(t *testing.T) {
	f := setup(t)
	owner := f.login(t, "owner", "admin", "")
	job := owner.job(t)
	work, root := t.TempDir(), t.TempDir()
	must(t, os.Chmod(work, 0700))
	d := backup.Destination{Root: root, Work: work, Allow: []string{"owner"}}
	cfg := filepath.Join(t.TempDir(), "dest.json")
	raw, _ := json.Marshal(map[string]backup.Destination{"test": d})
	must(t, os.WriteFile(cfg, raw, 0600))
	must(t, f.c.ConfigureDestinations(cfg))
	save := func(job string) string {
		owner.key = token()
		id := owner.post(t, "jobs/"+job+"/runs", "{}")
		_, err := f.c.runOne(t.Context())
		must(t, err)
		return id
	}
	write := func(name, content string) { must(t, os.WriteFile(filepath.Join(f.src, name), []byte(content), 0600)) }
	must(t, os.Mkdir(filepath.Join(f.src, "账目"), 0700))
	write("账目/合同", "A")
	write("账目/备注", "keep")
	write("old", "gone")
	write("替换", "old")
	before, err := os.Stat(filepath.Join(f.src, "账目/合同"))
	must(t, err)
	old := save(job)
	must(t, os.Remove(filepath.Join(f.src, "替换")))
	must(t, os.Mkdir(filepath.Join(f.src, "替换"), 0700))
	must(t, os.Remove(filepath.Join(f.src, "old")))
	write("账目/合同", "B")
	must(t, os.Chtimes(filepath.Join(f.src, "账目/合同"), before.ModTime(), before.ModTime()))
	write("新增", "new")
	must(t, os.Chmod(filepath.Join(f.src, "报告"), 0640))
	id := save(job)
	explore := func(query string) backup.FilePage {
		var view backup.FilePage
		payload := `{"Version":"` + id + `"` + query + `}`
		must(t, json.Unmarshal([]byte(owner.call(t, "POST", "restores/explore", payload, 200)), &view))
		return view
	}
	if got := explore(""); len(got.Items) != 4 || got.Counts != nil {
		t.Fatal(got)
	}
	if got := explore(`,"Dir":"账目"`); len(got.Items) != 2 {
		t.Fatal(got)
	}
	if got := explore(`,"Path":"合同"`); len(got.Items) != 1 || got.Items[0].Path != "账目/合同" {
		t.Fatal(got)
	}
	diff := explore(`,"Compare":"` + old + `"`)
	changes := map[string]string{}
	for _, x := range diff.Items {
		changes[x.Path] = x.Change
	}
	if changes["新增"] != "added" || changes["old"] != "deleted" || changes["账目/合同"] != "content" || changes["报告"] != "metadata" || changes["账目/备注"] != "" {
		t.Fatal(changes)
	}
	for _, kind := range []string{"added", "deleted", "type", "metadata", "content"} {
		got := explore(`,"Compare":"` + old + `","Filter":"` + kind + `"`)
		if len(got.Items) != 1 || got.Items[0].Change != kind || got.Counts[kind] != 1 || len(got.Counts) != 5 || got.Counts["content"] != 1 {
			t.Fatal(kind, got)
		}
		if kind == "metadata" && (got.Items[0].Previous == nil || got.Items[0].Attributes.Permissions != "0640") {
			t.Fatal(got)
		}
	}
	filtered := explore(`,"Compare":"` + old + `","Filter":"added","Path":"账目"`)
	if len(filtered.Items) != 0 || filtered.Counts["content"] != 1 || filtered.Counts["added"] != 0 {
		t.Fatal(filtered)
	}
	owner.call(t, "POST", "restores/explore", `{"Version":"`+id+`","Filter":"added"}`, 403)
	owner.call(t, "POST", "restores/explore", `{"Version":"`+id+`","Compare":"`+old+`","Filter":"unknown"}`, 403)
	other := owner.post(t, "jobs", `{"Host":"web","Name":"other","Zone":"UTC","Cron":"0 5 * * *"}`)
	otherID := save(other)
	owner.call(t, "POST", "restores/explore", `{"Version":"`+id+`","Compare":"`+otherID+`"}`, 403)
	f.login(t, "ops", "operator", "web").call(t, "POST", "restores/explore", `{"Version":"`+id+`"}`, 403)
	f.login(t, "restore", "restorer", "db").call(t, "POST", "restores/explore", `{"Version":"`+id+`"}`, 403)
	body := `{"Version":"` + id + `","Target":"test","Paths":`
	for _, bad := range []string{`[]`, `null`, `[""]`, `["../bad"]`, `["报告"],"Path":"新增"`} {
		owner.call(t, "POST", "restores/preview", body+bad+"}", 403)
	}
	owner.call(t, "POST", "restores/preview", body+`["新增","old"]}`, 409)
	must(t, os.WriteFile(filepath.Join(root, "新增"), []byte("existing"), 0600))
	var view struct {
		ID     string
		Report backup.DeliveryReport
	}
	request := body + `["新增","账目/合同","账目/合同"]}`
	must(t, json.Unmarshal([]byte(owner.call(t, "POST", "restores/preview", request, 200)), &view))
	if view.Report.Items != 3 || view.Report.Conflicts != 1 {
		t.Fatal(view)
	}
	owner.call(t, "POST", "restores/apply", `{"ID":"`+view.ID+`","Paths":["报告"]}`, 403)
	owner.call(t, "POST", "restores/apply", `{"ID":"`+view.ID+`"}`, 200)
	for name, want := range map[string]string{"新增": "existing", "账目/合同": "B"} {
		b, err := os.ReadFile(filepath.Join(root, name))
		must(t, err)
		if string(b) != want {
			t.Fatal(name, string(b))
		}
	}
	for _, name := range []string{"报告", "账目/备注"} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Fatal(name, err)
		}
	}
}

func TestComparisonBasePagination(t *testing.T) {
	f := setup(t)
	a := f.login(t, "writer", "restorer", "web")
	admin := f.login(t, "boss", "admin", "")
	job := admin.job(t)
	db := f.c.db
	id := func(i int) string { return fmt.Sprintf("%032x", i) }
	insert := func(n int, at string) error {
		if err := db.Exec("INSERT INTO runs(id,job,started,state) VALUES(?,?,?,'succeeded')", id(n), job, at); err != nil {
			return err
		}
		if err := db.Exec("INSERT INTO snapshots VALUES(?,'test',1,2,'ready')", id(n)); err != nil {
			return err
		}
		return db.Exec("INSERT INTO protection(id,data_time) VALUES(?,?)", id(n), at)
	}
	must(t, db.Transaction(func() error {
		if err := db.Exec("INSERT INTO jobs VALUES(?,?)", job, f.src); err != nil {
			return err
		}
		for i := 1; i <= 205; i++ {
			if err := insert(i, "2026-01-01T00:00:00Z"); err != nil {
				return err
			}
		}
		return insert(0, "2026-01-01T00:00:00.1Z")
	}))
	must(t, db.Exec("UPDATE snapshots SET status='suspect' WHERE id=?", id(1)))
	must(t, db.Exec("INSERT INTO removals(id) VALUES(?)", id(2)))
	body := func(cursor string) string { return `{"Version":"` + id(205) + `","BeforeVersion":"` + cursor + `"}` }
	page := func(cursor string) comparisonBases {
		var result comparisonBases
		must(t, json.Unmarshal([]byte(a.call(t, "POST", "restores/bases", body(cursor), 200)), &result))
		return result
	}
	first := page("")
	if len(first.Versions) != 100 || first.Versions[0]["id"] != id(0) || first.NextBase != id(106) {
		t.Fatal(first.NextBase)
	}
	must(t, insert(206, "2026-01-02T00:00:00Z"))
	second := page(first.NextBase)
	if len(second.Versions) != 100 || second.NextBase != id(6) {
		t.Fatal(second.NextBase)
	}
	last := page(second.NextBase)
	if len(last.Versions) != 3 || last.NextBase != "" || last.Versions[2]["id"] != id(3) {
		t.Fatal(last)
	}
	if len(page(id(1)).Versions) > 0 {
		t.Fatal("unavailable cursor accepted")
	}
	f.login(t, "outsider", "restorer", "db").call(t, "POST", "restores/bases", body(first.NextBase), 403)
	a.call(t, "POST", "restores/bases", body("../"), 403)
}
