package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestArchiveCandidatePagination(t *testing.T) {
	f, a, job, vault := replicaSetup(t)
	c := f.c
	c.destinations = map[string]backup.Destination{"safe": {Root: t.TempDir(), Work: t.TempDir(), Isolated: true, Allow: []string{"boss"}}}
	stable := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	other := backup.Target{Driver: "local", Root: t.TempDir(), ID: "second-pool"}
	c.targets["other"] = other
	must(t, c.db.Exec("INSERT INTO replicas(id,job,target,pool,config) VALUES('second',?,'other',?,?)", job, other.ID, other.Fingerprint()))
	// Put more than a page of newer copies ahead of the two stable points.
	must(t, c.db.Exec(`WITH RECURSIVE seq(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM seq WHERE n<53)
 INSERT INTO copies(id,replica,origin,data_time,digest,bytes,state,checked)
 SELECT n,CASE WHEN n<=2 THEN ? ELSE 'second' END,printf('%032x',n),'2026-01-01T00:00:00Z',printf('%064x',n),11,'succeeded',1 FROM seq`, stable))
	check := func(url, ids string) {
		t.Helper()
		var page struct {
			Items []record
			Next  string
		}
		raw := a.call(t, "GET", url, "", 200)
		must(t, json.Unmarshal([]byte(raw), &page))
		var got []string
		for _, row := range page.Items {
			got = append(got, row["id"])
		}
		if strings.Join(got, ",") != ids || page.Next != "" {
			t.Errorf("%s got %d items, next %q, want [%s] with no next page", url, len(got), page.Next, ids)
		}
		if strings.Contains(raw, vault.Root) || strings.Contains(raw, other.Fingerprint()) {
			t.Error("target settings exposed")
		}
	}
	const bases = "archive-points/2/bases?target=safe"
	check("archive-points?before=4", "3,2,1")
	check(bases+"&before=4", "3,1")
	changed := other
	changed.Root = t.TempDir()
	c.targets["other"] = changed
	check("archive-points", "2,1")
	check(bases, "1")
	check("archive-points?q=other", "")
	a.call(t, "POST", "archive-points/3/preview", `{"Target":"safe"}`, 403)
	delete(c.targets, "other")
	check("archive-points", "2,1")
	check(bases, "1")
	c.targets["other"] = other
	must(t, c.db.Exec("UPDATE replicas SET pool='different' WHERE id='second'"))
	check("archive-points", "2,1")
	must(t, c.db.Exec("UPDATE replicas SET pool=? WHERE id='second'", other.ID))
	check("archive-points?before=4", "3,2,1")
	must(t, c.db.Exec("UPDATE copies SET data_time='invalid' WHERE id=3"))
	check("archive-points?before=4", "2,1")
	check(bases+"&before=4", "1")
	must(t, c.db.Exec("UPDATE copies SET bytes=-1 WHERE id=4"))
	check("archive-points?before=5", "2,1")
	check(bases+"&before=5", "1")
	must(t, c.db.Exec("INSERT INTO replica_cleanup(copy,ticket,state,due) VALUES(5,'test','waiting',0),(6,'test','deleting',0)"))
	must(t, c.db.Exec("UPDATE copies SET state='running' WHERE id=7"))
	check("archive-points?before=9", "8,2,1")
	check(bases+"&before=9", "8,1")
}

func TestArchiveRestoreIndependent(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	c := f.c
	replicaID := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	origin := a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := c.runOne(t.Context())
	must(t, err)
	_, err = c.copyOne(t.Context())
	must(t, err)
	rest := f.login(t, "writer", "restorer", "web")
	other := f.login(t, "other", "restorer", "db")
	op := f.login(t, "ops", "operator", "web")
	op.call(t, "GET", "archive-restores", "", 403)
	a.call(t, "GET", "archive-points", "", 403)
	root, work := t.TempDir(), t.TempDir()
	must(t, os.Chmod(work, 0700))
	dest := backup.Destination{Root: root, Work: work, Isolated: true, Allow: []string{"boss", "writer", "other", "ops"}}
	path := filepath.Join(t.TempDir(), "destinations.json")
	raw, _ := json.Marshal(map[string]backup.Destination{"safe": dest})
	must(t, os.WriteFile(path, raw, 0600))
	must(t, c.ConfigureDestinations(path))
	// Keep the service online but make both primary data and source unavailable.
	must(t, c.db.Exec("INSERT INTO removals(id,deleted) VALUES(?,1)", origin))
	must(t, os.Rename(c.store.Pool, c.store.Pool+"-offline"))
	must(t, os.Rename(f.src, f.src+"-offline"))
	op.call(t, "GET", "archive-points", "", 403)
	if strings.Contains(other.call(t, "GET", "archive-points", "", 200), origin) {
		t.Fatal("scope leak")
	}
	list := rest.call(t, "GET", "archive-points?q=vault", "", 200)
	var points struct{ Items []record }
	must(t, json.Unmarshal([]byte(list), &points))
	if len(points.Items) != 1 || points.Items[0]["origin"] != origin || strings.Contains(list, root) || strings.Contains(list, target.Root) {
		t.Fatal(list)
	}
	copyID := points.Items[0]["id"]
	if strings.Contains(rest.call(t, "GET", "archive-points?before="+copyID, "", 200), origin) {
		t.Fatal("pagination")
	}
	base := "archive-points/" + copyID + "/"
	input := `{"Target":"safe"}`
	other.call(t, "POST", base+"preview", input, 403)
	rest.call(t, "POST", base+"preview", `{"Target":"invalid"}`, 403)
	preview := func() string {
		var p archivePreview
		text := rest.call(t, "POST", base+"preview", input, 200)
		must(t, json.Unmarshal([]byte(text), &p))
		if p.Origin != origin || p.ID == "" || p.Token == "" || strings.Contains(text, root) || strings.Contains(text, "Digest") {
			t.Fatal(text)
		}
		return `{"Token":"` + p.Token + `"}`
	}
	key := preview()
	a.call(t, "POST", base+"apply", key, 403)
	must(t, c.db.Exec("UPDATE copies SET checked=checked-1"))
	rest.call(t, "POST", base+"apply", key, 403)
	// Undo the stale-preview fixture before checking the verified list.
	// Subtracting one second can place a fast copy's check before its data.
	must(t, c.db.Exec("UPDATE copies SET checked=checked+1"))
	key = preview()
	canceled := rest.post(t, base+"apply", key)
	rest.call(t, "POST", base+"apply", key, 403)
	rest.call(t, "POST", base+"preview", input, 403)
	a.call(t, "POST", "copies/"+copyID+"/verify", "{}", 403)
	checkBusyReplica(t, a, replicaID)
	cancel := "archive-restores/" + canceled + "/cancel"
	a.call(t, "POST", cancel, "{}", 403)
	rest.call(t, "POST", cancel, "{}", 200)
	rest.call(t, "POST", cancel, "{}", 403)
	checkAuditCount(t, c, "writer", canceled, origin, "canceled", 1)
	run := func(want string) string {
		t.Helper()
		id := rest.post(t, base+"apply", preview())
		ok, e := c.restoreArchiveOne(t.Context())
		must(t, e)
		if !ok {
			t.Fatal("missing restore")
		}
		history := rest.call(t, "GET", "archive-restores", "", 200)
		var h struct{ Items []record }
		must(t, json.Unmarshal([]byte(history), &h))
		if len(h.Items) == 0 || h.Items[0]["state"] != want || h.Items[0]["id"] != id || strings.Contains(history, root) {
			t.Fatal(history)
		}
		if strings.Contains(a.call(t, "GET", "archive-restores", "", 200), id) {
			t.Fatal("history scope leak")
		}
		return filepath.Join(root, "archive-"+id)
	}
	restored := run("succeeded")
	data, err := os.ReadFile(filepath.Join(restored, "报告"))
	must(t, err)
	if string(data) != "secret file" {
		t.Fatal("content mismatch")
	}
	parts, err := filepath.Glob(filepath.Join(target.Root, "*.bin"))
	must(t, err)
	if len(parts) != 1 {
		t.Fatal(parts)
	}
	must(t, os.WriteFile(parts[0], []byte("bad"), 0600))
	failed := run("failed")
	if _, err = os.Stat(failed); !os.IsNotExist(err) {
		t.Fatal("published bad copy")
	}
	files, err := os.ReadDir(work)
	must(t, err)
	if len(files) != 0 {
		t.Fatal(files)
	}
}

func TestArchiveRestoreRevocation(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	c := f.c
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := c.runOne(t.Context())
	must(t, err)
	_, err = c.copyOne(t.Context())
	must(t, err)
	c.destinations = map[string]backup.Destination{"safe": {Isolated: true, Root: t.TempDir(), Work: t.TempDir(), Allow: []string{"boss"}}}
	must(t, os.Chmod(c.destinations["safe"].Work, 0700))
	must(t, c.db.Exec("INSERT INTO replica_cleanup(copy,ticket,state,due) VALUES(1,'ticket','waiting',1)"))
	input := `{"Target":"safe"}`
	a.call(t, "POST", "archive-points/1/preview", input, 403)
	must(t, c.db.Exec("DELETE FROM replica_cleanup"))
	var p archivePreview
	must(t, json.Unmarshal([]byte(a.call(t, "POST", "archive-points/1/preview", input, 200)), &p))
	id := a.post(t, "archive-points/1/apply", `{"Token":"`+p.Token+`"}`)
	must(t, c.db.Exec("UPDATE accounts SET role='disabled',revision='revoked' WHERE name='boss'"))
	ok, err := c.restoreArchiveOne(t.Context())
	must(t, err)
	rows, err := c.db.Query("SELECT state,phase FROM replica_restores WHERE id=?", id)
	must(t, err)
	if !ok || rows[0][0] != "failed" || !strings.Contains(rows[0][1], "授权") {
		t.Fatal(rows)
	}
}
