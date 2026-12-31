package console

import (
	"alinkbackup/internal/backup"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"testing"
	"time"
)

func TestBackupReport(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	rid := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	run := a.post(t, "jobs/"+job+"/runs", "{}")
	_, err := f.c.runOne(t.Context())
	must(t, err)
	_, err = f.c.copyOne(t.Context())
	must(t, err)
	a.post(t, "hosts", `{"Host":"db","Name":"另一来源"}`)
	other := a.post(t, "jobs", `{"Name":"其他","Host":"db","Cron":"0 1 * * *","Zone":"UTC"}`)
	db := f.c.db
	at := time.Date(2026, 3, 2, 12, 0, 0, 0, reportZone)
	start := time.Date(2026, 3, 1, 0, 0, 0, 0, reportZone).Unix()
	must(t, db.Exec("UPDATE queue SET ended=? WHERE id=?", stamp(start), run))
	add := func(job, state string, ended int64) {
		must(t, db.Exec("INSERT INTO queue(id,job,actor,created,ended,state) VALUES(?,?,'test',?,?,?)", token(), job, stamp(ended), stamp(ended), state))
	}
	add(job, "failed", start-1)
	add(job, "failed", start+86399)
	add(job, "canceled", start+86400)
	add(job, "succeeded", start+86401)
	add(other, "failed", start)
	add(job, "failed", at.Unix()+1)
	must(t, db.Exec("INSERT INTO drills(id,job,actor,created,ended,samples,mib,state,phase) VALUES('d',?,'a',?,?,2,1,'partial','')", job, stamp(start), stamp(start)))
	must(t, db.Exec("INSERT INTO replica_drills(id,replica,actor,created,ended,samples,mib,state,phase) VALUES('r',?,'a',?,?,2,1,'succeeded','')", rid, stamp(start), stamp(start)))
	q := url.Values{"reportStart": {"2026-03-01"}, "reportEnd": {"2026-03-02"}}
	report, err := f.c.reportSource().build(f.c.db, session{Role: "operator", Scope: "web"}, q, at)
	must(t, err)
	x := report.Total
	if len(report.Daily) != 2 || len(report.Jobs) != 1 || x.Success != 2 || x.Failed != 1 || x.Canceled != 1 || x.Bytes != 11 || x.UnknownSize != 1 || x.Covered != 1 || x.Primary.Partial != 1 || x.Replica.Success != 1 || report.Forecast != nil {
		t.Fatal(report)
	}
	if report.Daily[0].Failed != 1 || report.Daily[0].Success != 1 || report.Daily[1].Canceled != 1 {
		t.Fatal(report.Daily)
	}
	must(t, db.Exec("UPDATE copies SET state='failed' WHERE origin=?", run))
	q.Set("reportJob", job)
	report, err = f.c.reportSource().build(f.c.db, session{Role: "admin", Scope: "*"}, q, at)
	must(t, err)
	if report.Total.Covered != 0 || report.Forecast != nil {
		t.Fatal(report)
	}
	const path = "dashboard?reports=1"
	var got struct {
		Report backupReport `json:"report"`
	}
	must(t, json.Unmarshal([]byte(a.call(t, "GET", path, "", 200)), &got))
	if len(got.Report.Daily) != 7 || len(got.Report.Jobs) != 2 || got.Report.Forecast == nil {
		t.Fatal(got)
	}
	a.call(t, "GET", path+"&reportStart=2022-01-01&reportEnd=2023-02-01", "", 400)
	a.call(t, "GET", path+"&reportStart=bad", "", 400)
	f.login(t, "ops", "operator", "web").call(t, "GET", path+"&reportJob="+other, "", 400)
	f.login(t, "restore", "restorer", "web").call(t, "GET", path, "", 403)
}

func TestReportUnknownSizes(t *testing.T) {
	f := setup(t)
	job := f.login(t, "boss", "admin", "").job(t)
	at := time.Date(2026, 3, 1, 12, 0, 0, 0, reportZone)
	db := f.c.db
	for _, size := range []string{"11", "0", "", "-4", "unknown", "1.5"} {
		id := token()
		must(t, db.Exec("INSERT INTO queue(id,job,actor,created,ended,state) VALUES(?,?,'test',?,?,'succeeded')", id, job, stamp(at.Unix()), stamp(at.Unix())))
		if size != "" {
			must(t, db.Exec("INSERT INTO report_sizes(id,bytes) VALUES(?,?)", id, size))
		}
	}
	report, err := f.c.reportSource().build(db, session{Role: "operator", Scope: "web"}, nil, at)
	must(t, err)
	for _, stats := range []reportStats{report.Total, report.Jobs[0].reportStats, report.Daily[6].reportStats} {
		if stats.Success != 6 || stats.UnknownSize != 4 || stats.Bytes != 11 {
			t.Errorf("invalid size changed reported usage: %+v", stats)
		}
	}
}

func TestForecastSampleQuality(t *testing.T) {
	const end = 100 * 86400
	var rows [][]string
	for i := int64(0); i <= 24; i++ {
		rows = append(rows, []string{stamp(end - 86400 + i*3600), "10000", stamp(3140 - i*10)})
	}
	got := poolForecast(rows, end)
	if got.Days == nil || *got.Days != 10 || got.DailyGrowth != 240 {
		t.Fatal(got)
	}
	if poolForecast(rows[2:], end).Days != nil || poolForecast(rows, end+86400).Days != nil {
		t.Fatal("forecast using short or stale trend")
	}
	rows[10][1] = "20000"
	if poolForecast(rows, end).Days != nil {
		t.Fatal("did not reset at resize")
	}
	rows[10][1] = "10000"
	for _, r := range rows {
		r[2] = "1500"
	}
	if poolForecast(rows, end).Days != nil {
		t.Fatal("flat trend")
	}
	rows[24][2] = "500"
	if v := poolForecast(rows, end); v.Days == nil || *v.Days != 0 {
		t.Fatal(v)
	}
}

func TestForecastResetExplanation(t *testing.T) {
	const end = 100 * 86400
	for _, tc := range []struct {
		previous []string
		reason   string
	}{
		{[]string{stamp(end - 3*3600), "1000", "900", "disk"}, ""},
		{[]string{stamp(end - 3*3600 - 1), "1000", "900", "disk"}, "采样中断超过 3 小时"},
		{[]string{stamp(end - 3600), "1000", "900", "other"}, "文件系统已变更"},
		{[]string{stamp(end - 3600), "2000", "900", "disk"}, "磁盘容量已变化"},
		{[]string{stamp(end - 3600), "1000", "1001", "disk"}, "采样不可用"},
		{[]string{stamp(end), "1000", "900", "disk"}, "采样时间异常"},
	} {
		rows := [][]string{tc.previous, {stamp(end), "1000", "800", "disk"}, {stamp(end + 3600), "1000", "700", "disk"}}
		got := poolForecast(rows, end+3600)
		want := 2
		if tc.reason == "" {
			want = 3
		}
		if got.Samples != want || got.ResetReason != tc.reason || got.Days != nil || got.Last != end+3600 || want == 2 && got.First != end {
			t.Fatal(tc, got)
		}
	}
}

func TestReportDrillCoverage(t *testing.T) {
	f, a, job, vault := replicaSetup(t)
	c := f.c
	second := backup.Target{Driver: "local", Root: t.TempDir()}
	probe, err := second.Probe(t.Context(), true, c.store.Pool)
	must(t, err)
	second.ID = probe.ID
	c.targets["mirror"] = second
	a.post(t, "targets/mirror/probe", "{}")
	rid := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	mirror := a.post(t, "jobs/"+job+"/replicas", `{"Target":"mirror"}`)
	origin := a.post(t, "jobs/"+job+"/runs", "{}")
	_, err = c.runOne(t.Context())
	must(t, err)
	for range 2 {
		ok, err := c.copyOne(t.Context())
		must(t, err)
		if !ok {
			t.Fatal("expected a copy on each target")
		}
	}
	t.Logf("job=%s version=%s replicas=%s,%s", job, origin, rid, mirror)
	check := func(step string, want int64) {
		t.Helper()
		var body struct{ Report backupReport }
		must(t, json.Unmarshal([]byte(a.call(t, "GET", "dashboard?reports=1&reportJob="+job, "", 200)), &body))
		r := body.Report
		var daily int64
		for _, day := range r.Daily {
			daily += day.Covered
		}
		if r.Total.Success != 1 || len(r.Jobs) != 1 || r.Total.Covered != want || r.Jobs[0].Covered != want || daily != want {
			t.Errorf("%s: want %d covered, got total=%d daily=%d", step, want, r.Total.Covered, daily)
		}
	}
	drill := func(want string) {
		t.Helper()
		id := a.post(t, "replicas/"+rid+"/drills/run", "{}")
		ran, err := c.runDrillLane(t.Context(), copyLane)
		must(t, err)
		rows, err := c.db.Query("SELECT state FROM replica_drills WHERE id=?", id)
		must(t, err)
		if !ran || len(rows) != 1 || rows[0][0] != want {
			t.Fatal("drill disagrees", rows)
		}
	}
	check("two eligible copies", 1)
	must(t, c.db.Exec("INSERT INTO incidents(job,kind,opened) SELECT ?,'readback-'||id,unixepoch() FROM copies WHERE replica=?", job, mirror))
	check("one remaining copy", 1)
	must(t, c.db.Exec("INSERT INTO replica_cleanup(copy,ticket,state,due) SELECT id,'test','waiting',unixepoch()+86400 FROM copies WHERE replica=?", rid))
	check("waiting for cleanup", 0)
	drill("failed")
	must(t, c.db.Exec("UPDATE replica_cleanup SET state='deleting'"))
	check("deleting", 0)
	must(t, c.db.Exec("DELETE FROM replica_cleanup"))
	must(t, c.db.Exec("UPDATE copies SET bytes=bytes+1 WHERE replica=?", rid))
	check("index mismatch", 0)
	must(t, c.db.Exec("UPDATE copies SET bytes=bytes-1 WHERE replica=?", rid))
	delete(c.targets, "vault")
	check("missing target", 0)
	changed := vault
	changed.Root = t.TempDir()
	c.targets["vault"] = changed
	check("changed target", 0)
	drill("failed")
	c.targets["vault"] = vault
	must(t, c.db.Exec("INSERT INTO removals VALUES(?,1)", origin))
	check("primary expired", 1)
	drill("succeeded")
	must(t, c.db.Exec("UPDATE copies SET data_time='invalid' WHERE replica=?", rid))
	check("invalid time after primary expiry", 0)
	must(t, c.db.Exec("UPDATE incidents SET closed=unixepoch() WHERE job=? AND kind LIKE 'readback-%'", job))
	check("mirror recovered", 1)
}

func TestReportWaitingReader(t *testing.T) {
	f := setup(t)
	c := f.c
	a := f.login(t, "reader", "auditor", "*")
	for i := 0; i < cap(c.catalogReaders); i++ {
		c.catalogReaders <- struct{}{}
	}
	for _, step := range []string{"cancel", "config", "revoke"} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		r := httptest.NewRequest("GET", "/api/v1/dashboard?reports=1", nil).WithContext(ctx)
		r.AddCookie(a.cookie)
		done := make(chan error, 1)
		started := make(chan struct{})
		go func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			close(started)
			out, err := c.dashboard(r, c.sessions[a.cookie.Value], r.URL.Query())
			if out != nil {
				err = errors.New("stale report returned")
			}
			done <- err
		}()
		<-started
		c.mu.Lock()
		// A queued report must leave the writer available.
		err := c.db.Exec("INSERT INTO activity(at,actor,action,target) VALUES(unixepoch(),'reader','test',?)", step)
		var want error
		switch step {
		case "cancel":
			want = context.Canceled
			cancel()
		case "config":
			c.targets = map[string]backup.Target{"other": {Driver: "local", Root: t.TempDir()}}
			want = problem("存储池配置已更新，请重新生成报表")
			<-c.catalogReaders
		case "revoke":
			delete(c.sessions, a.cookie.Value)
			want = errReadRevoked
			<-c.catalogReaders
		}
		c.mu.Unlock()
		must(t, err)
		got := <-done
		cancel()
		if !errors.Is(got, want) {
			t.Fatalf("%s: %v", step, got)
		}
		if step == "config" {
			c.catalogReaders <- struct{}{}
		}
	}
}

func TestReportYear(t *testing.T) {
	f, a, job, _ := replicaSetup(t)
	rep := a.post(t, "jobs/"+job+"/replicas", `{"Target":"vault"}`)
	n := 1000
	if os.Getenv("ALINK_MEASURE_REPORT") == "1" {
		n = 100000
	}
	// Freeze the fixture at a single instant so a midnight rollover cannot
	// change which day contains the first or last successful publication.
	today := time.Now().In(reportZone)
	const numbers = "WITH RECURSIVE num(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM num WHERE i<CAST(? AS INTEGER)) "
	must(t, f.c.db.Exec(numbers+`INSERT INTO queue(id,job,actor,created,ended,state)
 SELECT printf('%032x',i),?,'test',?3-86400*(i%365),?3-86400*(i%365),'succeeded' FROM num`, strconv.Itoa(n), job, stamp(today.Unix())))
	must(t, f.c.db.Exec(`INSERT INTO copies(replica,origin,data_time,digest,bytes,state,checked)
 SELECT ?,id,'2026-01-01T12:00:00Z',printf('%064x',rowid),4,'succeeded',unixepoch() FROM queue WHERE job=?`, rep, job))
	must(t, f.c.db.Exec("INSERT INTO replica_cleanup(copy,ticket,state,due) SELECT id,'test','waiting',unixepoch()+86400 FROM copies WHERE id%4=0"))
	from := today.AddDate(0, 0, -365).Format(time.DateOnly)
	start := time.Now()
	raw := a.call(t, "GET", "dashboard?reports=1&reportStart="+from+"&reportEnd="+today.Format(time.DateOnly), "", 200)
	elapsed := time.Since(start)
	var out struct{ Report backupReport }
	must(t, json.Unmarshal([]byte(raw), &out))
	if len(out.Report.Daily) != 366 || out.Report.Total.Success != int64(n) || out.Report.Total.Covered != int64(n*3/4) {
		t.Fatal(out.Report.Total)
	}
	t.Logf("versions=%d covered=%d dashboard=%s", n, out.Report.Total.Covered, elapsed)

	// The narrow date range should see exactly the same last seven daily
	// buckets, including the boundary day and the current partial day.
	start = time.Now()
	raw = a.call(t, "GET", "dashboard?reports=1&reportJob="+job+"&reportStart="+today.AddDate(0, 0, -6).Format(time.DateOnly)+"&reportEnd="+today.Format(time.DateOnly), "", 200)
	var week struct{ Report backupReport }
	must(t, json.Unmarshal([]byte(raw), &week))
	if len(week.Report.Daily) != 7 {
		t.Fatal("unexpected number of daily rows", len(week.Report.Daily))
	}
	for i, day := range week.Report.Daily {
		if day != out.Report.Daily[len(out.Report.Daily)-7+i] {
			t.Fatalf("weekly and yearly reports differ on %s", day.Label)
		}
	}
	t.Logf("weekly versions=%d covered=%d dashboard=%s", week.Report.Total.Success, week.Report.Total.Covered, time.Since(start))
}
