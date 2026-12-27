package console

import (
	"encoding/json"
	"net/url"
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
	// Two verified targets still represent one covered source version.
	must(t, db.Exec("INSERT INTO replicas(id,job,target,pool,config) VALUES('extra',?,'another','second','config')", job))
	must(t, db.Exec("INSERT INTO copies(replica,origin,data_time,digest,bytes,state,checked) SELECT 'extra',origin,data_time,digest,bytes,state,checked FROM copies WHERE origin=?", run))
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
	report, err := f.c.report(session{Role: "operator", Scope: "web"}, q, at)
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
	report, err = f.c.report(session{Role: "admin", Scope: "*"}, q, at)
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
