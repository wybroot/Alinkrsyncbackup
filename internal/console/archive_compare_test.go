package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestArchiveCompareRecovery(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	c := f.c
	other := f.login(t, "wrong", "restorer", "db")
	root, work := t.TempDir(), t.TempDir()
	must(t, os.Chmod(work, 0700))
	c.destinations = map[string]backup.Destination{"safe": {Root: root, Work: work, Isolated: true, Allow: []string{"boss", "wrong"}}}
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	save := func() string {
		a.key = token()
		id := a.post(t, "jobs/"+job+"/runs", "{}")
		_, e := c.runOne(t.Context())
		must(t, e)
		ok, e := c.copyOne(t.Context())
		if !ok {
			t.Fatal("missing replica for " + id)
		}
		must(t, e)
		return id
	}
	file := func(n string) string { return filepath.Join(f.src, n) }
	for i := 0; i < 102; i++ {
		must(t, os.WriteFile(file(fmt.Sprintf("old-%03d", i)), []byte("recover"), 0600))
	}
	must(t, os.WriteFile(file("mode"), []byte("m"), 0600))
	must(t, os.WriteFile(file("type"), []byte("t"), 0600))
	// Exercise pagination without crossing the mass deletion guard.
	for i := 0; i < 250; i++ {
		must(t, os.WriteFile(file(fmt.Sprintf("keep-%03d", i)), nil, 0600))
	}
	must(t, os.WriteFile(file("before"), []byte("moved"), 0600))
	old := save()
	must(t, os.Rename(file("before"), file("after")))
	for i := 0; i < 102; i++ {
		must(t, os.Remove(file(fmt.Sprintf("old-%03d", i))))
	}
	must(t, os.WriteFile(file("new"), []byte("n"), 0600))
	must(t, os.Chmod(file("mode"), 0640))
	must(t, os.Remove(file("type")))
	must(t, os.Mkdir(file("type"), 0700))
	must(t, os.WriteFile(file("报告"), []byte("new content"), 0600))
	current := save()
	must(t, os.Rename(c.store.Pool, c.store.Pool+"-offline"))
	must(t, os.Rename(f.src, f.src+"-offline"))
	base := "archive-points/2/"
	other.call(t, "GET", base+"bases?target=safe", "", 403)
	bases := a.call(t, "GET", base+"bases?target=safe", "", 200)
	if !strings.Contains(bases, old) || !strings.Contains(bases, current) || strings.Contains(bases, target.Root) {
		t.Fatal(bases)
	}
	body := `{"Base":"1","Target":"safe"}`
	other.call(t, "POST", base+"compare", body, 403)
	a.call(t, "POST", base+"compare", `{"Base":"2","Target":"safe"}`, 403)
	var diff backup.ReplicaChanges
	must(t, json.Unmarshal([]byte(a.call(t, "POST", base+"compare", body, 200)), &diff))
	if diff.Next != 100 || len(diff.Items) != 100 || diff.Counts["deleted"] != 103 || diff.Counts["added"] != 2 || diff.Counts["type"] != 1 || diff.Counts["metadata"] != 1 || diff.Counts["content"] != 1 {
		t.Fatal(diff.Counts)
	}
	if diff.Items[0].Path != "after" || diff.Items[0].MatchedPath != "before" || diff.Items[1].MatchedPath != "after" {
		t.Fatal(diff.Items[:2])
	}
	page := a.call(t, "POST", base+"compare", `{"Base":"1","Target":"safe","Query":"old-","Filter":"deleted","Offset":100}`, 200)
	if !strings.Contains(page, "old-101") || strings.Contains(page, "old-099") {
		t.Fatal(page)
	}
	for _, p := range []string{"报告", "new", "type", "nosuch"} {
		a.call(t, "POST", base+"deleted", `{"Base":"1","Target":"safe","Paths":["`+p+`"]}`, 403)
	}
	preview := func() string {
		var p archivePreview
		text := a.call(t, "POST", base+"deleted", `{"Base":"1","Target":"safe","Paths":["old-101"]}`, 200)
		must(t, json.Unmarshal([]byte(text), &p))
		if p.Copy != "1" || p.Origin != old || p.Scope.MissingFrom != current || p.Budget.Files != 1 || p.Budget.Estimate != 8199 {
			t.Fatal(text)
		}
		return `{"Token":"` + p.Token + `"}`
	}
	k := preview()
	a.call(t, "POST", base+"apply", k, 403)
	must(t, c.db.Exec("UPDATE copies SET checked=checked-1 WHERE id=2"))
	a.call(t, "POST", "archive-points/1/apply", k, 403)
	id := a.post(t, "archive-points/1/apply", preview())
	ok, err := c.restoreArchiveOne(t.Context())
	must(t, err)
	if !ok {
		t.Fatal("not dispatched")
	}
	dest := filepath.Join(root, "archive-"+id)
	b, err := os.ReadFile(filepath.Join(dest, "old-101"))
	must(t, err)
	if string(b) != "recover" {
		t.Fatal(string(b))
	}
	list, err := os.ReadDir(dest)
	must(t, err)
	if len(list) != 1 {
		t.Fatal(list)
	}
	report := a.call(t, "GET", "archive-restores/"+id, "", 200)
	if !strings.Contains(report, old) || !strings.Contains(report, current) {
		t.Fatal(report)
	}
	must(t, os.Chmod(work, 0755))
	a.call(t, "POST", base+"preview", `{"Target":"safe"}`, 403)
}
