package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestArchiveCheckWarningLifecycle(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	c := f.c
	other := f.login(t, "other", "restorer", "web")
	root, work := t.TempDir(), t.TempDir()
	must(t, os.Chmod(work, 0700))
	c.destinations = map[string]backup.Destination{"safe": {Root: root, Work: work, Isolated: true, Allow: []string{"boss", "other"}}}
	replica := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	copyOne := func() {
		ok, e := c.copyOne(t.Context())
		must(t, e)
		if !ok {
			t.Fatal("no copy")
		}
	}
	origin := a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := c.runOne(t.Context())
	must(t, err)
	copyOne()
	must(t, c.db.Exec("INSERT INTO notice_routes(id,fingerprint) VALUES('offline','test')"))
	base := "archive-points/1/"
	restore := func() archivePreview {
		var p archivePreview
		must(t, json.Unmarshal([]byte(a.call(t, "POST", base+"preview", `{"Target":"safe"}`, 200)), &p))
		return p
	}
	old := restore()
	if old.WarningSince != "" {
		t.Fatal(old)
	}
	check := func() record {
		var p checkPreview
		must(t, json.Unmarshal([]byte(other.call(t, "POST", base+"check-preview", `{"Target":"safe","Paths":["报告"]}`, 200)), &p))
		id := other.post(t, base+"check-apply", `{"Token":"`+p.Token+`"}`)
		ok, e := c.checkArchiveOne(t.Context())
		must(t, e)
		if !ok {
			t.Fatal("no check")
		}
		var r archiveCheckReport
		must(t, json.Unmarshal([]byte(other.call(t, "GET", "archive-checks/"+id, "", 200)), &r))
		return r.Run
	}
	parts, e := filepath.Glob(filepath.Join(target.Root, origin+"-*.bin"))
	must(t, e)
	if len(parts) != 1 {
		t.Fatal(parts)
	}
	part := parts[0]
	must(t, os.Rename(part, part+".away"))
	for range 2 {
		r := check()
		if r["state"] != "failed" || r["warningSince"] == "" {
			t.Fatal(r)
		}
	}
	status := func(warn bool) {
		rows, e := c.replicaOverview("*", replica, now())
		must(t, e)
		if len(rows) != 1 || (rows[0]["readback"] != "") != warn || (rows[0]["latestOrigin"] == "") != warn {
			t.Fatal(rows)
		}
		out := map[string]any{}
		admin := session{Name: "boss", Role: "admin", Scope: "*"}
		must(t, c.copyView(admin, out, url.Values{"copyJob": {job}}))
		if (out["copies"].([]record)[0]["warningSince"] != "") != warn {
			t.Fatal(out)
		}
		for _, state := range []string{"verified", "warning"} {
			page := map[string]any{}
			must(t, c.copyView(admin, page, url.Values{"copyJob": {job}, "copyState": {state}}))
			if (len(page["copies"].([]record)) == 1) != (warn == (state == "warning")) {
				t.Fatal(state, warn, page["copies"])
			}
		}
		raw, e := c.replicaRetention(admin, replica, action{})
		must(t, e)
		v := raw.(replicaPreview)
		if v.Versions[0].ReadbackWarning != warn {
			t.Fatal(v)
		}
		v.Versions = append(v.Versions, replicaPoint{Origin: "old", Candidate: true})
		if _, ok := cleanupCandidate(v, "old"); ok == warn {
			t.Fatal(v)
		}
		cov, e := c.replicaCoverage(admin, replica, "", "")
		must(t, e)
		if (cov.Counts["unverified"] == 1) != warn {
			t.Fatal(cov)
		}
	}
	status(true)
	points := a.call(t, "GET", "archive-points", "", 200)
	if !strings.Contains(points, `"warningSince":"`) || strings.Contains(points, "报告") {
		t.Fatal(points)
	}
	a.call(t, "POST", base+"apply", `{"Token":"`+old.Token+`"}`, 403)
	if restore().WarningSince == "" {
		t.Fatal("no warning in preview")
	}
	other.call(t, "POST", "copies/1/verify", "{}", 403)
	a.call(t, "POST", "copies/1/verify", "{}", 200)
	copyOne()
	incidents := func(resolved bool) {
		rows, e := c.db.Query(`SELECT i.closed,count(o.id) FROM incidents i LEFT JOIN outbox o ON o.incident=i.id WHERE i.kind='readback-1' GROUP BY i.id`)
		must(t, e)
		n := "1"
		if resolved {
			n = "2"
		}
		if len(rows) != 1 || (rows[0][0] != "") != resolved || rows[0][1] != n {
			t.Fatal(rows)
		}
	}
	incidents(false)
	must(t, os.Rename(part+".away", part))
	a.call(t, "POST", "copies/1/retry", "{}", 200)
	copyOne()
	incidents(true)
	status(false)
	if restore().WarningSince != "" {
		t.Fatal("stale warning")
	}
	must(t, os.Rename(part, part+".away"))
	check()
	must(t, os.Rename(part+".away", part))
	if r := check(); r["state"] != "succeeded" || r["warningSince"] == "" {
		t.Fatal(r)
	}
	status(true)
}
