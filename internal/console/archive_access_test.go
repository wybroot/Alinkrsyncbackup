package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestArchiveRoleVisibility(t *testing.T) {
	f, boss, job, _ := replicaSetup(t)
	c := f.c
	boss.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	boss.post(t, "jobs/"+job+"/runs", "{}")
	_, err := c.runOne(t.Context())
	must(t, err)
	_, err = c.copyOne(t.Context())
	must(t, err)
	d := backup.Destination{Root: t.TempDir(), Work: t.TempDir(), Isolated: true, Allow: []string{"team"}}
	must(t, os.Chmod(d.Work, 0700))
	c.destinations = map[string]backup.Destination{"safe": d}
	boss.call(t, "POST", "accounts/create", `{"Name":"team","Current":"test-password","Password":"team-password","Role":"admin","Scope":"*","Additional":[{"Role":"restorer","Scope":"web"}]}`, 200)
	login := func(role string) *client {
		a := &client{f: f, key: token()}
		a.call(t, "POST", "sessions", `{"Name":"team","Password":"team-password","Role":"`+role+`"}`, 200)
		return a
	}
	admin, restorer := login("admin"), login("restorer")
	const path = "archive-points/1/"
	const body = `{"Target":"safe","Paths":["报告"]}`
	submit := func(a *client) string {
		var p archivePreview
		must(t, json.Unmarshal([]byte(a.call(t, "POST", path+"selection", body, 200)), &p))
		return a.post(t, path+"apply", `{"Token":"`+p.Token+`"}`)
	}
	first := submit(admin)
	restorer.call(t, "POST", "archive-restores/"+first+"/cancel", "{}", 403)
	_, err = c.restoreArchiveOne(t.Context())
	must(t, err)
	review := admin.post(t, "archive-restores/"+first+"/reviews", "{}")
	restorer.call(t, "GET", "restore-reviews/"+review, "", 403)
	restorer.call(t, "POST", "restore-reviews/"+review+"/cancel", "{}", 403)
	restorer.call(t, "POST", "archive-restores/"+first+"/reviews", "{}", 403)
	_, err = c.reviewOne(t.Context())
	must(t, err)
	admin.call(t, "GET", "restore-reviews/"+review, "", 200)
	second := submit(restorer)
	admin.call(t, "GET", "archive-restores/"+second, "", 403)
	admin.call(t, "POST", "archive-restores/"+second+"/cancel", "{}", 403)
	restorer.call(t, "POST", "archive-restores/"+second+"/cancel", "{}", 200)
	var p checkPreview
	must(t, json.Unmarshal([]byte(restorer.call(t, "POST", path+"check-preview", body, 200)), &p))
	id := restorer.post(t, path+"check-apply", `{"Token":"`+p.Token+`"}`)
	admin.call(t, "GET", "archive-checks/"+id, "", 403)
	admin.call(t, "POST", "archive-checks/"+id+"/cancel", "{}", 403)
	if strings.Contains(admin.call(t, "GET", "archive-checks", "", 200), id) {
		t.Fatal("other role check")
	}
	restorer.call(t, "POST", "archive-checks/"+id+"/cancel", "{}", 200)
	// More than one page of hidden records must not displace a visible run.
	must(t, c.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<60)
 INSERT INTO replica_restores(id,copy,actor,revision,destination,binding,created,state,phase)
 SELECT 'hidden'||i,copy,actor,revision,destination,binding,created,state,phase FROM replica_restores,n WHERE id=?`, second))
	var page struct {
		Items []record
		Next  string
	}
	must(t, json.Unmarshal([]byte(admin.call(t, "GET", "archive-restores", "", 200)), &page))
	if len(page.Items) != 1 || page.Items[0]["id"] != first || page.Next != "" {
		t.Fatal(page)
	}
	d.Allow = []string{"team:restorer"}
	c.destinations["safe"] = d
	admin.call(t, "GET", "archive-restores/"+first, "", 403)
	admin.call(t, "GET", "restore-reviews/"+review, "", 403)
	restorer.call(t, "GET", "archive-restores/"+second, "", 200)
	delete(c.destinations, "safe")
	admin.call(t, "GET", "archive-restores/"+first, "", 200)
	restorer.call(t, "GET", "archive-restores/"+first, "", 403)
	// Untagged rows from earlier releases belong to the unchanged primary grant.
	must(t, c.db.Exec("UPDATE replica_restores SET revision=(SELECT revision FROM accounts WHERE name=actor) WHERE id=?", first))
	admin.call(t, "GET", "archive-restores/"+first, "", 200)
	restorer.call(t, "GET", "archive-restores/"+first, "", 403)
	must(t, c.db.Exec("UPDATE replica_restores SET revision='stale' WHERE id=?", first))
	admin.call(t, "GET", "archive-restores/"+first, "", 403)
}
