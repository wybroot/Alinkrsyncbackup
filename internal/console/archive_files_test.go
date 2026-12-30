package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestArchiveFilesSelectionAndReport(t *testing.T) {
	f, a, job, target := replicaSetup(t)
	c := f.c
	wrong := f.login(t, "wrong", "restorer", "db")
	root, work := t.TempDir(), t.TempDir()
	must(t, os.Chmod(work, 0700))
	c.destinations = map[string]backup.Destination{"safe": {Isolated: true, Root: root, Work: work, Allow: []string{"boss", "wrong"}}}
	a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	dir := filepath.Join(f.src, "合同")
	must(t, os.Mkdir(dir, 0750))
	must(t, os.WriteFile(filepath.Join(dir, "甲"), []byte("alpha"), 0640))
	must(t, os.WriteFile(filepath.Join(dir, "乙"), []byte("beta"), 0640))
	must(t, os.Symlink("../outside", filepath.Join(dir, "外链")))
	attrs := filepath.Join(f.src, "属性")
	must(t, os.Mkdir(attrs, 0750))
	must(t, os.WriteFile(filepath.Join(attrs, "样本"), []byte("sample"), 0600))
	// Link warnings are discovered first. They must not crowd the only
	// attribute difference out of the 100 displayed notes.
	for i := range 101 {
		must(t, os.Symlink("../outside", filepath.Join(attrs, fmt.Sprintf("链接-%03d", i))))
	}
	must(t, os.Chmod(attrs, 0750|os.ModeSticky))
	stamp := time.Unix(1701234567, 123456777)
	must(t, os.Chtimes(attrs, stamp, stamp))
	a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := c.runOne(t.Context())
	must(t, err)
	_, err = c.copyOne(t.Context())
	must(t, err)
	must(t, os.Rename(c.store.Pool, c.store.Pool+"-offline"))
	must(t, os.Rename(f.src, f.src+"-offline"))
	base := "archive-points/1/"
	input := `{"Target":"safe","Dir":"合同"}`
	wrong.call(t, "POST", base+"explore", input, 403)
	page := a.call(t, "POST", base+"explore", input, 200)
	if !strings.Contains(page, "合同/甲") || strings.Contains(page, "报告") || strings.Contains(page, target.Root) {
		t.Fatal(page)
	}
	search := a.call(t, "POST", base+"explore", `{"Target":"safe","Query":"乙"}`, 200)
	if !strings.Contains(search, "合同/乙") || strings.Contains(search, "合同/甲") {
		t.Fatal(search)
	}
	a.call(t, "POST", base+"explore", `{"Target":"safe","Dir":".."}`, 403)
	for _, paths := range []string{`null`, `[]`, `["/tmp"]`, `["a/../b"]`, `["合同/甲","无此文件"]`} {
		a.call(t, "POST", base+"selection", `{"Target":"safe","Paths":`+paths+`}`, 403)
	}
	a.call(t, "POST", base+"preview", `{"Target":"safe","Paths":[]}`, 403)
	queue := func(paths string, n int64) string {
		t.Helper()
		var p archivePreview
		raw := a.call(t, "POST", base+"selection", `{"Target":"safe","Paths":`+paths+`}`, 200)
		must(t, json.Unmarshal([]byte(raw), &p))
		if p.Scope == nil || p.Scope.Bytes != n || p.Token == "" {
			t.Fatal(raw)
		}
		return a.post(t, base+"apply", `{"Token":"`+p.Token+`"}`)
	}
	run := func(id string) string {
		t.Helper()
		ok, err := c.restoreArchiveOne(t.Context())
		must(t, err)
		if !ok {
			t.Fatal("not dispatched")
		}
		wrong.call(t, "GET", "archive-restores/"+id, "", 403)
		return a.call(t, "GET", "archive-restores/"+id, "", 200)
	}
	checkRange := func(id string) {
		t.Helper()
		path := "archive-restores/" + id
		saved, e := c.db.Query("SELECT scope FROM replica_restore_details WHERE run=?", id)
		must(t, e)
		check := func(confirmed bool) {
			t.Helper()
			var r archiveReportData
			must(t, json.Unmarshal([]byte(a.call(t, "GET", path, "", 200)), &r))
			if r.ScopeUnconfirmed == confirmed || (r.Scope != nil) != confirmed || r.Result == nil || r.CanReview != confirmed {
				t.Errorf("scope confirmed=%v, selection present=%v, can review=%v, want %v", !r.ScopeUnconfirmed, r.Scope != nil, r.CanReview, confirmed)
			}
		}
		check(true)
		must(t, c.db.Exec("UPDATE replica_restore_details SET scope='null' WHERE run=?", id))
		check(false)
		a.call(t, "POST", path+"/reviews", "{}", 403)
		must(t, c.db.Exec("UPDATE replica_restore_details SET scope=? WHERE run=?", saved[0][0], id))
		check(true)
		must(t, c.db.Exec("UPDATE restore_locations SET selection='changed' WHERE run=?", id))
		check(false)
		a.call(t, "POST", path+"/reviews", "{}", 403)
		// Legacy records with an intact location binding still work.
		must(t, c.db.Exec("UPDATE restore_locations SET selection='' WHERE run=?", id))
		check(true)
	}
	id := queue(`["合同/甲"]`, 5)
	report := run(id)
	if !strings.Contains(report, `"VerifiedBytes":5`) || !strings.Contains(report, `"VerifiedFiles":1`) || !strings.Contains(report, `"state":"succeeded"`) {
		t.Fatal(report)
	}
	checkRange(id)
	file := filepath.Join(root, "archive-"+id, "合同", "甲")
	b, err := os.ReadFile(file)
	must(t, err)
	if string(b) != "alpha" {
		t.Fatal(string(b))
	}
	if _, err = os.Stat(filepath.Join(filepath.Dir(file), "乙")); !os.IsNotExist(err) {
		t.Fatal("sibling restored")
	}
	id = queue(`["合同","合同/甲"]`, 9)
	report = run(id)
	if !strings.Contains(report, `"VerifiedFiles":2`) || !strings.Contains(report, `"state":"partial"`) || !strings.Contains(report, "不安全链接") || strings.Contains(report, work) {
		t.Fatal(report)
	}
	checkRange(id)
	if _, err = os.Stat(filepath.Join(root, "archive-"+id, "报告")); !os.IsNotExist(err) {
		t.Fatal("unexpected file")
	}
	id = queue(`["合同/甲"]`, 5)
	must(t, c.db.Exec("DELETE FROM replica_restore_details WHERE run=?", id))
	if report = run(id); !strings.Contains(report, `"state":"failed"`) {
		t.Fatal(report)
	}
	if _, err = os.Stat(filepath.Join(root, "archive-"+id)); !os.IsNotExist(err) {
		t.Fatal("unexpected whole restore")
	}
	id = queue(`["属性"]`, 6)
	report = run(id)
	var details archiveReportData
	must(t, json.Unmarshal([]byte(report), &details))
	if details.Run["state"] != "partial" || details.Run["warnings"] != "102" ||
		details.Result == nil || len(details.Result.Notes) != 100 {
		t.Fatal("missing directory attribute warning", details.Run["state"])
	}
	if !strings.Contains(details.Result.Notes[1], "链接-000") || !strings.Contains(details.Result.Notes[99], "链接-098") {
		t.Error("unexpected order of skipped links")
	}
	info, err := os.Stat(filepath.Join(root, "archive-"+id, "属性"))
	must(t, err)
	if info.Mode() != os.ModeDir|0750 || !info.ModTime().Equal(stamp) {
		t.Fatal(info)
	}
	st := info.Sys().(*syscall.Stat_t)
	want := fmt.Sprintf("仅设置普通权限位，预期 1750 %d:%d mtime=%d，实际 0750 %d:%d mtime=%d",
		st.Uid, st.Gid, stamp.UnixNano(), st.Uid, st.Gid, stamp.UnixNano())
	note := details.Result.Notes[0]
	if !strings.Contains(note, `"属性"`) || !strings.Contains(note, want) {
		t.Errorf("missing expected and actual directory attributes in %q", note)
	}
	for _, private := range []string{root, work, target.Root, "/proc/self/fd/"} {
		if strings.Contains(report, private) {
			t.Error("private restore path in report")
		}
	}
}
