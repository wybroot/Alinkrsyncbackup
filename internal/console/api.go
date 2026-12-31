package console

import (
	"alinkbackup/internal/backup"
	"alinkbackup/internal/catalog"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

func send(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(data)
}
func fail(w http.ResponseWriter, status int, msg string) { http.Error(w, msg, status) }
func internal(w http.ResponseWriter, err error) {
	log.Print(err)
	fail(w, 500, "控制库操作失败")
}
func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	return decodeLimit(w, r, dst, 8192)
}
func decodeLimit(w http.ResponseWriter, r *http.Request, dst any, limit int64) bool {
	typ, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	dec.DisallowUnknownFields()
	if typ != "application/json" || dec.Decode(dst) != nil || dec.Decode(new(any)) != io.EOF {
		fail(w, 400, "请求格式无效")
		return false
	}
	return true
}

type action struct {
	Path, Before           string
	PreviousReview         *string
	Issues                 []int
	Limit                  int
	Base, Filter           string
	Paths                  json.RawMessage
	Recursive              bool
	Dir, Query             string
	Offset                 int
	Origins                []string
	Immediate              bool
	Selections             []scheduleRef
	DiagnosticGroup        *diagnosticGroup
	Reminders              *reminderPolicy
	Diagnostics            *diagnosticPolicy
	ReplicaLimits          *replicaLimits
	ReplicaPolicy          *replicaPolicy
	HoldDays               int
	Reason                 string
	Freshness              *freshnessPolicy
	Options                *backup.PlanOptions
	Flow                   *flowRule
	InspectionDays         *int
	Setup                  *jobSetup
	Drill                  *drillPlan
	Target, Origin, Copy   string
	Recheck                bool
	Policy                 *backup.Policy
	Token                  string
	Name, Host, Cron, Zone string
	HostGroup              string
	Enabled                bool
}
type problem string

func (p problem) Error() string { return string(p) }

func (c *Console) Handler() http.Handler {
	mux := http.NewServeMux()
	registerWeb(mux)
	mux.HandleFunc("POST /api/v1/sessions", c.login)
	mux.HandleFunc("POST /api/v1/accounts/{op}", c.accountAction)
	mux.HandleFunc("POST /api/v1/connections/{op}", c.connectionAction)
	mux.HandleFunc("POST /api/v1/templates/{op}", c.templateAction)
	mux.HandleFunc("POST /api/v1/settings/{op}", c.settingsAction)
	mux.HandleFunc("POST /api/v1/restores/{op}", c.delivery)
	mux.HandleFunc("POST /api/v1/audit/archive", c.archiveAudit)
	for _, pattern := range []string{
		"GET /api/v1/jobs/{id}/lifecycle", "POST /api/v1/jobs/{id}/lifecycle/{op}",
		"POST /api/v1/jobs/{id}/inspections/{op}", "POST /api/v1/replicas/{id}/inspections/{op}",
		"POST /api/v1/jobs/{id}/drills/{op}",
		"POST /api/v1/replicas/{id}/drills/{op}",
		"GET /api/v1/incidents/{id}", "GET /api/v1/incidents/{id}/notices", "POST /api/v1/incidents/{id}/notes", "POST /api/v1/incidents/{id}/recheck",
		"POST /api/v1/archive-points/{id}/previous", "POST /api/v1/archive-points/{id}/timeline", "POST /api/v1/archive-points/{id}/verify-file",
		"GET /api/v1/archive-points/{id}/alternatives", "POST /api/v1/archive-points/{id}/alternative-preview", "POST /api/v1/archive-points/{id}/alternative-check",
		"GET /api/v1/archive-points/{id}/bases", "POST /api/v1/archive-points/{id}/compare", "POST /api/v1/archive-points/{id}/deleted",
		"POST /api/v1/archive-points/{id}/explore", "POST /api/v1/archive-points/{id}/selection", "GET /api/v1/archive-restores/{id}",
		"GET /api/v1/archive-points", "POST /api/v1/archive-points/{id}/preview", "POST /api/v1/archive-points/{id}/apply",
		"POST /api/v1/archive-points/{id}/check-preview", "POST /api/v1/archive-points/{id}/check-apply",
		"POST /api/v1/archive-checks/{id}/retry-preview", "GET /api/v1/archive-checks", "GET /api/v1/archive-checks/{id}", "POST /api/v1/archive-checks/{id}/cancel",
		"POST /api/v1/archive-restores/{id}/retry-preview", "POST /api/v1/archive-restores/{id}/reviews", "POST /api/v1/restore-reviews/{id}/next-preview", "POST /api/v1/restore-reviews/{id}/repair-preview", "GET /api/v1/restore-reviews/{id}", "GET /api/v1/restore-reviews/{id}/export", "GET /api/v1/restore-reviews/{id}/selection", "GET /api/v1/restore-reviews/{id}/files/{index}",
		"GET /api/v1/restore-reviews/{id}/directories", "POST /api/v1/restore-reviews/{id}/directories/preview", "POST /api/v1/restore-reviews/{id}/directories/apply", "POST /api/v1/restore-reviews/{id}/cancel",
		"GET /api/v1/archive-restores", "POST /api/v1/archive-restores/{id}/cancel", "POST /api/v1/archive-restores/{id}/stop",
		"GET /api/v1/replicas/{id}/coverage", "POST /api/v1/replicas/{id}/backfills/preview", "POST /api/v1/replicas/{id}/backfills/apply",
		"GET /api/v1/replicas/{id}/backfills", "GET /api/v1/backfills/{id}", "POST /api/v1/backfills/{id}/retry",
		"POST /api/v1/stagger-batches/preview", "POST /api/v1/stagger-batches/apply", "POST /api/v1/stagger-batches/{id}/restore", "GET /api/v1/stagger-batches", "GET /api/v1/stagger-batches/{id}",
		"POST /api/v1/jobs/{id}/stagger/preview", "POST /api/v1/jobs/{id}/stagger/apply", "GET /api/v1/task-calendar", "GET /api/v1/maintenance-calendar", "GET /api/v1/diagnostics/{id}", "POST /api/v1/diagnostics/{op}", "PUT /api/v1/diagnostics/policy", "POST /api/v1/diagnostic-groups/{op}", "PUT /api/v1/reminders", "GET /api/v1/notices/{id}", "POST /api/v1/notices/{id}/{op}",
		"POST /api/v1/targets/{id}/register",
		"PUT /api/v1/jobs/{id}/freshness", "PUT /api/v1/jobs/{id}/flow", "PUT /api/v1/jobs/{id}/options", "POST /api/v1/jobs/preview", "POST /api/v1/jobs/sample", "PUT /api/v1/jobs/{id}/notifications",
		"POST /api/v1/targets/{id}/probe", "POST /api/v1/jobs/{id}/replicas", "POST /api/v1/copies/{id}/{op}", "POST /api/v1/replicas/{id}/{op}",
		"POST /api/v1/jobs/{id}/retention", "POST /api/v1/versions/{id}/{op}",
		"POST /api/v1/audit/export", "GET /api/v1/me", "GET /api/v1/dashboard", "GET /api/v1/runs/{id}/events", "GET /api/v1/runs/{id}", "GET /api/v1/copies/{id}",
		"DELETE /api/v1/sessions/current", "POST /api/v1/hosts", "PUT /api/v1/hosts/{id}/group", "POST /api/v1/hosts/{id}/probe", "POST /api/v1/primaries/{id}/probe",
		"POST /api/v1/jobs", "PUT /api/v1/jobs/{id}", "POST /api/v1/jobs/{id}/runs", "POST /api/v1/runs/{id}/cancel",
	} {
		mux.HandleFunc(pattern, c.api)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'; object-src 'none'")
		if site := r.Header.Get("Sec-Fetch-Site"); site == "cross-site" && strings.HasPrefix(r.URL.Path, "/api/") {
			fail(w, 403, "拒绝跨站请求")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

const archiveReadTimeout = 5 * time.Minute

func (c *Console) api(w http.ResponseWriter, r *http.Request) {
	var in action
	if r.Method == "POST" || r.Method == "PUT" {
		limit := int64(8192)
		if r.Pattern == "POST /api/v1/restore-reviews/{id}/repair-preview" {
			limit = 32 << 10
		}
		if r.Pattern == "POST /api/v1/archive-points/{id}/alternative-preview" || r.Pattern == "POST /api/v1/archive-points/{id}/check-preview" || r.Pattern == "POST /api/v1/diagnostic-groups/{op}" || r.Pattern == "POST /api/v1/archive-points/{id}/selection" || r.Pattern == "POST /api/v1/archive-points/{id}/deleted" || r.Pattern == "POST /api/v1/archive-points/{id}/previous" {
			limit = 256 << 10
		}
		if !decodeLimit(w, r, &in, limit) {
			return
		}
	}
	c.mu.Lock()
	s, ok := c.current(r)
	if !ok {
		c.mu.Unlock()
		fail(w, 401, "请登录")
		return
	}
	if r.Method != "GET" && r.Method != "HEAD" && r.Header.Get("X-CSRF-Token") != s.CSRF {
		c.mu.Unlock()
		fail(w, 403, "请求校验失败")
		return
	}
	// A throttled replica read can outlast the server's normal write deadline.
	// Leave time to send the result even when the read itself times out.
	switch r.Pattern {
	case "POST /api/v1/archive-points/{id}/timeline", "POST /api/v1/archive-points/{id}/verify-file",
		"POST /api/v1/archive-points/{id}/check-preview", "POST /api/v1/archive-checks/{id}/retry-preview":
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(archiveReadTimeout + 5*time.Second))
	}
	id := r.PathValue("id")
	var out any = map[string]bool{"ok": true}
	var err error
	switch r.Pattern {
	case "POST /api/v1/targets/{id}/probe", "POST /api/v1/targets/{id}/register":
		c.mu.Unlock()
		c.probeTarget(w, r, s, id, in)
		return
	case "GET /api/v1/jobs/{id}/lifecycle":
		out, err = c.lifecycleView(s, id)
	case "POST /api/v1/archive-points/{id}/check-preview":
		out, err = c.previewCheck(r, s, id, in)
	case "POST /api/v1/archive-checks/{id}/retry-preview":
		out, err = c.retryCheckPreview(r, s, id, in)
	case "GET /api/v1/archive-checks":
		out, err = c.checkHistory(s, r.URL.Query().Get("before"))
	case "GET /api/v1/archive-checks/{id}":
		out, err = c.checkReport(s, id)
	case "GET /api/v1/archive-points":
		out, err = c.archivePoints(s, r.URL.Query().Get("before"), r.URL.Query().Get("q"))
	case "GET /api/v1/archive-points/{id}/alternatives":
		out, err = c.archiveAlternatives(s, id)
	case "POST /api/v1/restore-reviews/{id}/next-preview", "POST /api/v1/restore-reviews/{id}/repair-preview", "POST /api/v1/archive-restores/{id}/retry-preview", "POST /api/v1/archive-points/{id}/alternative-preview", "POST /api/v1/archive-points/{id}/alternative-check":
		out, err = c.archiveFiles(r, s, id, in)
	case "GET /api/v1/archive-points/{id}/bases":
		out, err = c.archiveBases(s, id, r.URL.Query().Get("target"), r.URL.Query().Get("before"))
	case "POST /api/v1/archive-points/{id}/timeline", "POST /api/v1/archive-points/{id}/verify-file":
		out, err = c.archivePathRequest(r, s, id, in)
	case "POST /api/v1/archive-points/{id}/previous", "POST /api/v1/archive-points/{id}/compare", "POST /api/v1/archive-points/{id}/deleted", "POST /api/v1/archive-points/{id}/preview", "POST /api/v1/archive-points/{id}/explore", "POST /api/v1/archive-points/{id}/selection":
		out, err = c.archiveFiles(r, s, id, in)
	case "GET /api/v1/restore-reviews/{id}":
		out, err = c.reviewPage(s, id, r.URL.Query())
	case "GET /api/v1/restore-reviews/{id}/directories":
		out, err = c.repairDirectories(s, id, r.URL.Query())
	case "POST /api/v1/restore-reviews/{id}/directories/preview":
		out, err = c.previewDirectoryReviews(s, id, in.Origins)
	case "GET /api/v1/restore-reviews/{id}/files/{index}":
		out, err = c.repairFileHistory(s, id, r.PathValue("index"), r.URL.Query())
	case "GET /api/v1/restore-reviews/{id}/selection":
		out, err = c.selectReviewFiles(s, id, r.URL.Query())
	case "GET /api/v1/restore-reviews/{id}/export":
		c.mu.Unlock()
		c.exportReview(w, r, s, id)
		return
	case "GET /api/v1/archive-restores/{id}":
		out, err = c.archiveReport(s, id)
	case "GET /api/v1/archive-restores":
		out, err = c.archiveHistory(s, r.URL.Query().Get("before"), r.URL.Query().Get("filter"))
	case "GET /api/v1/replicas/{id}/coverage":
		out, err = c.replicaCoverage(s, id, r.URL.Query().Get("before"), r.URL.Query().Get("filter"))
	case "GET /api/v1/replicas/{id}/backfills":
		out, err = c.backfillHistory(s, id, r.URL.Query().Get("before"))
	case "GET /api/v1/backfills/{id}":
		out, err = c.backfillDetail(s, id)
	case "POST /api/v1/replicas/{id}/backfills/preview":
		out, err = c.previewBackfill(s, id, in)
	case "GET /api/v1/stagger-batches":
		out, err = c.batchHistory(s, r.URL.Query().Get("before"))
	case "GET /api/v1/stagger-batches/{id}":
		out, err = c.batchReport(s, id, now())
	case "POST /api/v1/stagger-batches/preview":
		var inputs []staggerInput
		inputs, err = c.batchInputs(s, in.Selections, now())
		if err == nil {
			c.mu.Unlock()
			batch := recommendBatch(inputs)
			c.mu.Lock()
			c.rememberBatch(s, batch)
			out = batch
		}
	case "POST /api/v1/jobs/{id}/stagger/preview":
		var input staggerInput
		input, err = c.staggerInputs(s, id, in.Target, now())
		if err == nil {
			c.mu.Unlock()
			preview := input.recommend()
			c.mu.Lock()
			if preview.Token != "" {
				c.rememberStagger(s, preview)
			}
			out = preview
		}
	case "GET /api/v1/task-calendar":
		if s.Role != "admin" {
			err = problem("仅管理员可查看全局任务日历")
			break
		}
		days := r.URL.Query().Get("days")
		if days == "" {
			days = "7"
		}
		if days != "1" && days != "7" && days != "30" {
			c.mu.Unlock()
			fail(w, 400, "请选择 1、7 或 30 天")
			return
		}
		n, _ := strconv.Atoi(days)
		input, e := c.taskCalendarInputs(now(), n)
		c.mu.Unlock()
		if e != nil {
			internal(w, e)
			return
		}
		send(w, input.project())
		return
	case "GET /api/v1/maintenance-calendar":
		if s.Role != "admin" {
			err = problem("仅管理员可查看维护日历")
			break
		}
		days := r.URL.Query().Get("days")
		if days == "" {
			days = "30"
		}
		if days != "7" && days != "30" && days != "90" {
			c.mu.Unlock()
			fail(w, 400, "请选择 7、30 或 90 天")
			return
		}
		groups, plans, e := c.calendarInputs()
		c.mu.Unlock()
		if e != nil {
			internal(w, e)
			return
		}
		n, _ := strconv.Atoi(days)
		send(w, buildCalendar(groups, plans, now(), n))
		return
	case "GET /api/v1/diagnostics/{id}":
		out, err = c.diagnosticDetail(s, id)
	case "GET /api/v1/notices/{id}":
		out, err = c.noticeDetail(s, id)
	case "GET /api/v1/incidents/{id}/notices":
		out, err = c.incidentNotices(s, id, r.URL.Query().Get("before"))
	case "GET /api/v1/incidents/{id}":
		out, err = c.incidentDetail(s, id, r.URL.Query().Get("before"))
	case "GET /api/v1/me":
		out = s
	case "DELETE /api/v1/sessions/current":
		ck, _ := r.Cookie(cookieName)
		delete(c.sessions, ck.Value)
		http.SetCookie(w, cookie(r, "", -1))
		err = audit(c.db, s.Name, "退出", "")
	case "POST /api/v1/audit/export":
		out, err = c.exportAudit(r, s, r.URL.Query())
	case "GET /api/v1/dashboard":
		out, err = c.dashboard(r, s, r.URL.Query())
	case "POST /api/v1/jobs/sample":
		out, err = c.samplePlan(r, s, in)
	case "POST /api/v1/jobs/preview":
		out, err = c.previewPlanForJob(s, in, r.URL.Query().Get("job"), time.Now())
	case "GET /api/v1/copies/{id}":
		out, err = c.copyDetail(s, id)
	case "GET /api/v1/runs/{id}":
		out, err = c.runDetail(s, id)
	case "GET /api/v1/runs/{id}/events":
		if !s.canRun() {
			err = problem("无日志权限")
			break
		}
		out, err = c.records("at message", "SELECT e.at,"+s.runText("e.message")+" FROM events e JOIN queue q ON q.id=e.run JOIN plans p ON p.id=q.job WHERE e.run=? AND "+jobScopeSQL+" ORDER BY seq DESC LIMIT 300", id, s.Scope)
	case "POST /api/v1/primaries/{id}/probe":
		out, err = c.probePrimary(r, s, id)
	case "POST /api/v1/hosts/{id}/probe":
		if s.Role != "admin" {
			err = problem("仅管理员可检查来源")
			break
		}
		c.mu.Unlock()
		c.probe(w, r, s, id)
		return
	default:
		var after func()
		err = c.db.Transaction(func() error {
			var e error
			switch r.Pattern {
			case "POST /api/v1/jobs/{id}/inspections/{op}", "POST /api/v1/replicas/{id}/inspections/{op}":
				out, e = c.inspectionAction(s, id, r.PathValue("op"), in.InspectionDays, strings.HasPrefix(r.Pattern, "POST /api/v1/replicas/"))
				after = c.notify
			case "POST /api/v1/jobs/{id}/drills/{op}", "POST /api/v1/replicas/{id}/drills/{op}":
				out, e = c.drillAction(s, id, r.PathValue("op"), in.Drill, strings.HasPrefix(r.Pattern, "POST /api/v1/replicas/"))
				after = c.notify
			case "POST /api/v1/incidents/{id}/recheck":
				e = c.recheckIncident(s, id, in.Token)
			case "POST /api/v1/incidents/{id}/notes":
				e = c.incidentNote(s, id, in)
			case "POST /api/v1/diagnostics/{op}":
				after, e = c.requestDiagnostics(s, r.PathValue("op"))
			case "POST /api/v1/diagnostic-groups/{op}":
				e = c.editDiagnosticGroup(s, r.PathValue("op"), in)
			case "PUT /api/v1/diagnostics/policy":
				e = c.setDiagnosticPolicy(s, in)
			case "PUT /api/v1/reminders":
				e = c.setReminders(s, in)
			case "POST /api/v1/notices/{id}/{op}":
				e = c.noticeAction(s, id, r.PathValue("op"))
			case "POST /api/v1/jobs/{id}/replicas":
				out, e = c.newReplica(s, id, in)
			case "POST /api/v1/copies/{id}/{op}":
				e = c.copyAction(s, id, r.PathValue("op"), in)
			case "POST /api/v1/replicas/{id}/{op}":
				if op := r.PathValue("op"); op == "freshness" || op == "catch-up" {
					e = c.updateReplicaHealth(s, id, op, in)
				} else if op == "cleanup" || op == "cancel-cleanup" {
					e = c.cleanupAction(s, id, op, in)
				} else if op == "retention" {
					out, e = c.replicaRetention(s, id, in)
				} else {
					e = c.replicaAction(s, id, r.PathValue("op"))
				}
			case "POST /api/v1/archive-points/{id}/check-apply":
				out, e = c.enqueueCheck(s, id, in.Token)
				after = func() { delete(c.checkPreviews, s.CSRF) }
			case "POST /api/v1/archive-checks/{id}/cancel":
				e = c.cancelCheck(s, id)
				after = func() {
					if cancel := c.checkCancels[id]; cancel != nil {
						cancel()
					}
				}
			case "POST /api/v1/archive-points/{id}/apply":
				out, e = c.enqueueArchive(s, id, in.Token)
				after = func() { delete(c.archivePreviews, s.CSRF) }
			case "POST /api/v1/archive-restores/{id}/reviews":
				out, e = c.startReview(s, id, in.PreviousReview)
			case "POST /api/v1/restore-reviews/{id}/directories/apply":
				out, e = c.applyDirectoryReviews(s, id, in.Token)
				after = func() { delete(c.dirPreviews, s.CSRF); c.notify() }
			case "POST /api/v1/restore-reviews/{id}/cancel":
				after, e = c.cancelReview(s, id)
			case "POST /api/v1/archive-restores/{id}/stop":
				after, e = c.stopArchive(s, id)
			case "POST /api/v1/archive-restores/{id}/cancel":
				e = c.cancelArchive(s, id)
			case "POST /api/v1/replicas/{id}/backfills/apply":
				out, e = c.applyBackfill(s, id, in.Token)
				after = func() { delete(c.backfills, s.CSRF); c.notify() }
			case "POST /api/v1/backfills/{id}/retry":
				e = c.retryBackfill(s, id, in.Token)
				after = c.notify
			case "POST /api/v1/stagger-batches/apply":
				out, e = c.applyStaggerBatch(s, in.Token)
				after = func() { delete(c.staggerBatches, s.CSRF); c.notify() }
			case "POST /api/v1/stagger-batches/{id}/restore":
				e = c.restoreBatch(s, id)
				after = c.notify
			case "POST /api/v1/jobs/{id}/stagger/apply":
				e = c.applyStagger(s, id, in)
				after = func() { delete(c.staggers, s.CSRF); c.notify() }
			case "POST /api/v1/jobs/{id}/lifecycle/{op}":
				out, e = c.lifecycleAction(s, id, r.PathValue("op"), in)
				after = c.notify
			case "PUT /api/v1/jobs/{id}/freshness":
				e = c.setFreshness(s, id, in)
			case "PUT /api/v1/jobs/{id}/options":
				e = c.setPlanOptions(s, id, in)
			case "PUT /api/v1/jobs/{id}/flow":
				e = c.setFlow(s, id, in)
			case "PUT /api/v1/jobs/{id}/notifications":
				e = c.updateJobRoutes(s, id, in.Setup)
				if e == nil {
					e = c.recordPlan(s.Name, id, "更新任务通知")
				}
			case "POST /api/v1/jobs/{id}/retention":
				out, after, e = c.retention(s, id, in)
				if e == nil && in.Token != "" {
					e = c.recordPlan(s.Name, id, "更新保留策略")
				}
			case "POST /api/v1/versions/{id}/{op}":
				out, after, e = c.protect(s, id, r.PathValue("op"), in)
			default:
				out, after, e = c.change(s, r.Pattern, id, r.Header.Get("Idempotency-Key"), in)
			}
			return e
		})
		if err == nil && after != nil {
			after()
		}
	}
	c.mu.Unlock()
	var bad problem
	switch {
	case err == nil:
		send(w, out)
	case errors.Is(err, errReadRevoked):
		fail(w, 403, err.Error())
	case errors.As(err, &bad):
		fail(w, 403, bad.Error())
	case errors.Is(err, errCopyFilter), errors.Is(err, errAuditFilter), errors.Is(err, errDiagnosticID), errors.Is(err, errDeliveryCursor), errors.Is(err, errIncidentFilter), errors.Is(err, errReportFilter), errors.Is(err, errPlan), errors.Is(err, errFilter), errors.Is(err, errLogFilter), errors.Is(err, errDrillPlan):
		fail(w, 400, err.Error())
	case errors.Is(err, backup.ErrPolicy), errors.Is(err, errTriggerBlocked):
		fail(w, 409, err.Error())
	case strings.Contains(err.Error(), "UNIQUE constraint"):
		fail(w, 409, "名称或来源已登记")
	default:
		internal(w, err)
	}
}

func (c *Console) probe(w http.ResponseWriter, r *http.Request, s session, id string) {
	c.mu.Lock()
	rows, err := c.db.Query("SELECT fingerprint FROM hosts WHERE id=?", id)
	c.mu.Unlock()
	if err != nil {
		internal(w, err)
		return
	}
	if len(rows) == 0 {
		fail(w, 404, "未登记来源")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	src, err := c.source(id, rows[0][0])
	if err == nil {
		err = c.store.Probe(ctx, src)
	}
	msg, state := "连接正常", "succeeded"
	if err != nil {
		msg, state = probeReason(src, err), "failed"
	}
	c.mu.Lock()
	current, ok := c.current(r)
	if !ok || current.CSRF != s.CSRF || current.Role != "admin" {
		c.mu.Unlock()
		fail(w, 403, "请重新登录后再检查")
		return
	}
	err = c.db.Transaction(func() error {
		if err := c.db.Exec("UPDATE hosts SET probe=?,checked=unixepoch() WHERE id=?", msg, id); err != nil {
			return err
		}
		return auditResult(c.db, s.Name, "检查来源 "+msg, id, state)
	})
	c.mu.Unlock()
	if err != nil {
		internal(w, err)
		return
	}
	send(w, map[string]string{"message": msg})
}

func (c *Console) change(s session, pattern, id, req string, in action) (any, func(), error) {
	deny := func(msg string) (any, func(), error) { return nil, nil, problem(msg) }
	if !s.canRun() {
		return deny("无操作权限")
	}
	if pattern == "PUT /api/v1/jobs/{id}" || pattern == "POST /api/v1/jobs/{id}/runs" {
		if err := c.checkFlowScope(s, id); err != nil {
			return nil, nil, err
		}
		if err := c.requireActive(id); err != nil {
			return nil, nil, err
		}
	}
	in.Name = strings.TrimSpace(in.Name)
	valid := in.Name != "" && len(in.Name) <= 128 && !strings.ContainsAny(in.Name, "\r\n\x00")
	var after func()
	var actionName string
	var err error
	switch pattern {
	case "PUT /api/v1/hosts/{id}/group":
		return map[string]string{"id": id}, nil, c.setHostGroup(s, id, in.HostGroup, in.Token)
	case "POST /api/v1/hosts":
		src, ok := c.sources[in.Host]
		if s.Role != "admin" || !ok || !valid {
			return deny("需要管理员权限、有效名称和已配置来源")
		}
		id = in.Host
		err = c.db.Exec("INSERT INTO hosts(id,name,fingerprint) VALUES(?,?,?)", id, in.Name, fingerprint(src))
		if err == nil && in.HostGroup != "" {
			err = c.setHostGroup(s, id, in.HostGroup, "")
		}
		actionName = "登记主机"
	case "POST /api/v1/jobs", "PUT /api/v1/jobs/{id}":
		if !valid {
			return deny("请填写有效任务名")
		}
		p, e := parsePlan(in.Cron, in.Zone)
		if e != nil {
			return nil, nil, e
		}
		next, e := p.next(time.Now())
		if e != nil {
			return nil, nil, e
		}
		if in.Setup != nil {
			if id != "" {
				return deny("请单独修改保留策略、副本和通知")
			}
			if _, e = c.previewPlan(s, in, time.Now()); e != nil {
				return nil, nil, e
			}
		} else if in.Policy != nil {
			return deny("请通过任务向导或保留策略页面设置保留规则")
		}
		if id == "" {
			rows, e := c.db.Query("SELECT 1 FROM hosts WHERE id=?", in.Host)
			if e != nil {
				return nil, nil, e
			}
			if !s.allowed(in.Host) || len(rows) == 0 {
				return deny("无权使用该来源")
			}
			id = token()
			// Earlier clients can send Enabled=true even when creating a disabled plan.
			if in.Setup == nil || !in.Enabled {
				next = 0
			}
			err = c.db.Exec("INSERT INTO plans VALUES(?,?,?,?,?,?)", id, in.Name, in.Host, in.Cron, in.Zone, stamp(next))
			replica := action{Target: in.Target, Token: in.Token, Recheck: in.Recheck}
			if err == nil && in.Setup != nil {
				replica.Cron = in.Setup.CopyCron
				err = c.saveJobOptions(s, id, in)
			}
			if err == nil && in.Target != "" {
				_, err = c.newReplica(s, id, replica)
			}
			actionName = "新建任务"
			if next != 0 {
				actionName = "新建并启用计划 " + in.Cron + " " + in.Zone
				after = c.notify
			}
		} else {
			if in.Target != "" {
				return deny("请通过副本管理修改复制计划")
			}
			rows, e := c.db.Query("SELECT host,cron,zone,due FROM plans WHERE id=?", id)
			if e != nil {
				return nil, nil, e
			}
			if len(rows) == 0 || !s.allowsJob(rows[0][0], id) || in.Host != rows[0][0] {
				return deny("无权操作或任务来源已变化")
			}
			// Saving a name between a due time and the next scheduler tick
			// must not consume the slot or reset the missed-start deadline.
			old := rows[0]
			if in.Enabled == (old[3] != "0") && in.Zone == old[2] &&
				slices.Equal(strings.Fields(in.Cron), strings.Fields(old[1])) {
				err = c.db.Exec("UPDATE plans SET name=? WHERE id=?", in.Name, id)
				actionName = "保存任务名称"
			} else {
				actionName = "修改计划 " + in.Cron + " " + in.Zone
				if !in.Enabled {
					next = 0
					actionName = "停用计划"
				}
				err = c.db.Exec("UPDATE plans SET name=?,cron=?,zone=?,due=? WHERE id=?", in.Name, in.Cron, in.Zone, stamp(next), id)
			}
		}
	case "POST /api/v1/jobs/{id}/runs":
		rows, e := c.db.Query("SELECT host FROM plans WHERE id=?", id)
		if e != nil {
			return nil, nil, e
		}
		if len(rows) == 0 || !s.allowsJob(rows[0][0], id) {
			return deny("无权操作该任务")
		}
		if !key.MatchString(req) {
			return deny("需要有效的 Idempotency-Key")
		}
		run, e := c.enqueue(id, s.Name, req)
		return map[string]string{"id": run}, c.notify, e
	case "POST /api/v1/runs/{id}/cancel":
		rows, e := c.db.Query("SELECT q.state,q.phase,p.host,q.job FROM queue q JOIN plans p ON p.id=q.job WHERE q.id=?", id)
		if e != nil {
			return nil, nil, e
		}
		if len(rows) == 0 || !s.allowsJob(rows[0][2], rows[0][3]) {
			return deny("无权操作该运行")
		}
		switch rows[0][0] {
		case "queued":
			err = c.finish(id, "canceled", "排队时取消")
			after = c.notify
		case "running":
			if rows[0][1] == "发布" || c.cancel == nil {
				return deny("已进入发布，无法取消")
			}
			err = c.db.Exec("UPDATE queue SET state='canceling',phase='正在取消' WHERE id=?", id)
			after = c.cancel
		default:
			return deny("当前状态无法取消")
		}
		actionName = "请求取消"
	default:
		return deny("操作不支持")
	}
	if err != nil {
		return nil, nil, err
	}
	if pattern == "POST /api/v1/jobs" || pattern == "PUT /api/v1/jobs/{id}" {
		if err = c.recordPlan(s.Name, id, actionName); err != nil {
			return nil, nil, err
		}
	}
	return map[string]string{"id": id}, after, audit(c.db, s.Name, actionName, id)
}

type record map[string]string

func (c *Console) records(columns, query string, args ...string) ([]record, error) {
	return recordsFrom(c.db, columns, query, args...)
}
func recordsFrom(db *catalog.DB, columns, query string, args ...string) ([]record, error) {
	names := strings.Fields(columns)
	rows, err := db.Query(query, args...)
	records := make([]record, 0, len(rows))
	for _, row := range rows {
		m := record{}
		for i, name := range names {
			m[name] = row[i]
		}
		records = append(records, m)
	}
	return records, err
}

// Call with c.mu held. Bound long scans across audit and reporting, and
// release the control lock while waiting and reading. Recheck access before
// using the result, with the lock held again.
func (c *Console) authorizedRead(r *http.Request, s session, read func(*catalog.DB) error) (err error) {
	path := c.catalogPath
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if active, ok := c.current(r); !ok || active != s {
			err = errReadRevoked
		}
	}()
	select {
	case c.catalogReaders <- struct{}{}:
		defer func() { <-c.catalogReaders }()
	case <-r.Context().Done():
		return r.Context().Err()
	}
	if !c.stillAuthorized(r, s) {
		return errReadRevoked
	}
	return catalog.ReadOnly(r.Context(), path, read)
}

func (c *Console) dashboard(r *http.Request, s session, q url.Values) (map[string]any, error) {
	if (q.Get("operations") == "1" || q.Get("events") == "1") && !s.canRun() {
		return nil, problem("无运维监控或日志权限")
	}
	result := map[string]any{"me": s, "repo": c.store.Repo}
	// Complete the unlocked scan before collecting shared dashboard state.
	if q.Get("audit") == "1" {
		var e error
		result["audit"], result["nextAudit"], e = c.authorizedAudit(r, s, q, 25, nil)
		if e != nil {
			return nil, e
		}
	}
	if q.Get("reports") == "1" {
		report, err := c.authorizedReport(r, s, q)
		if err != nil {
			return nil, err
		}
		result["report"] = report
	}
	if q.Get("connections") == "1" {
		if s.Role != "admin" {
			return nil, problem("需要管理员权限")
		}
		kinds := map[string]string{}
		for name, p := range c.profiles {
			kinds[name] = p.Kind
		}
		result["profiles"] = kinds
		result["connections"] = maps.Clone(c.connections)
	}
	resource, limited := resourceScope(s.Scope)
	poolOnly := limited && resource.kind != "job"
	if !poolOnly {
		capacity := c.store.Capacity()
		result["capacity"] = capacity
		if capacity.Pool.Status != "unknown" {
			result["free"] = capacity.Pool.Free
		}
	} else {
		result["poolOnly"] = true
	}
	var err error
	get := func(field, names, sql string, args ...string) {
		if err == nil {
			result[field], err = c.records(names, sql, args...)
		}
	}
	filter := " WHERE " + jobScopeSQL
	if s.canRun() {
		get("flows", "job before start end retries", `SELECT f.job,CASE WHEN ?='*' OR prev.host=? THEN f.predecessor WHEN f.predecessor IS NOT NULL THEN 'restricted' END,f.opens,f.closes,f.retries
 FROM plan_flows f JOIN plans p ON p.id=f.job LEFT JOIN plans prev ON prev.id=f.predecessor`+filter, s.Scope, s.Scope, s.Scope)
		get("hosts", "id name probe checked fingerprint group groupToken", "SELECT h.id,h.name,h.probe,h.checked,h.fingerprint,g.label,g.revision FROM hosts h LEFT JOIN host_groups g ON h.id=g.host WHERE (?1 IN ('*',h.id) OR EXISTS(SELECT 1 FROM plans p WHERE p.host=h.id AND ?1='job:'||p.id)) ORDER BY h.name", s.Scope)
		if err != nil {
			return nil, err
		}
		registered := map[string]bool{}
		for _, h := range result["hosts"].([]record) {
			src, ok := c.sources[h["id"]]
			registered[h["id"]] = true
			h["type"] = "本机目录"
			if src.Host != "" {
				h["type"] = "SSH"
			}
			if src.Export {
				h["type"] += " · 导出批次"
			}
			if src.Database != nil {
				h["type"] = src.Database.Engine + " · 在线逻辑导出"
			}
			if src.VM != "" {
				h["type"] = "KVM · 关机导出包"
			}
			if src.Windows != "" {
				h["type"] = "Windows · 静态文件批次"
				if src.SMB != "" {
					h["type"] = "Windows · 只读 SMB"
				}
			}
			if !ok || fingerprint(src) != h["fingerprint"] {
				h["probe"] = "来源配置变更"
				h["configChanged"] = "1"
			}
			delete(h, "fingerprint")
		}
		available := []string{}
		if s.Role == "admin" {
			for id := range c.sources {
				if !registered[id] {
					available = append(available, id)
				}
			}
		}
		sort.Strings(available)
		result["available"] = available
		if s.Role == "admin" {
			result["primaries"] = c.store.PrimaryNames()
			result["primaryCapacity"] = c.store.AdditionalCapacity()
			get("primaryChecks", "name checked message identity written readback hardlink cleaned", "SELECT name,checked,message,identity_ok,written,readback,hardlink,cleaned FROM primary_checks ORDER BY name")
		}
	}

	if poolOnly {
		// Hide aggregate freshness, last run and alerts from other pools.
		get("jobs", "id name host archived", `SELECT p.id,p.name,p.host,EXISTS(SELECT 1 FROM plan_archives WHERE job=p.id) FROM plans p WHERE p.id=?`, resource.job)
		if resource.kind == "replica" {
			get("scopeReplica", "target", "SELECT target FROM replicas WHERE id=? AND job=?", resource.pool, resource.job)
		}
		result["alarms"] = []record{}
	} else if err == nil {
		jobs, e := c.records(freshnessNames+" name host lastState lastDrill archived primary",
			`SELECT `+freshnessFields+`,p.name,p.host,
  (SELECT state FROM queue WHERE job=p.id ORDER BY rowid DESC LIMIT 1),
  (SELECT max(ended) FROM drills WHERE job=p.id AND state='succeeded'),EXISTS(SELECT 1 FROM plan_archives WHERE job=p.id),
 (SELECT json_extract(body,'$.Primary') FROM plan_options WHERE job=p.id)
  FROM plans p JOIN plan_freshness f ON f.job=p.id`+filter+" ORDER BY p.rowid DESC", s.Scope)
		if e != nil {
			return nil, e
		}
		at := now()
		for _, j := range jobs {
			j["stale"], j["missed"], e = freshnessStatus(j, at)
			if e != nil {
				return nil, e
			}
		}
		result["jobs"] = jobs
	}
	if err == nil && s.Role != "restorer" {
		err = c.runHistory(s, result, q)
	}
	if err == nil {
		result["versions"], result["nextVersion"], err = c.versions(s, q)
	}
	if !poolOnly {
		get("alarms", "job name kind message at", `SELECT a.job,coalesce(p.name,a.job),a.kind,a.message,a.at FROM (
	 SELECT * FROM alarms UNION ALL
	 SELECT job,'integrity',count(*)||' 个版本疑似损坏，已冻结清理',max(checked)
	 FROM snapshots JOIN protection USING(id) JOIN runs USING(id) WHERE status='suspect' GROUP BY job
	 ) a LEFT JOIN plans p ON p.id=a.job`+filter+" AND (?='admin' OR a.kind NOT LIKE 'diagnostic-%') ORDER BY a.at DESC", s.Scope, s.Role)
	}
	if s.Role == "admin" {
		types := map[string]string{}
		for id, r := range c.channels {
			types[id] = r.Type
		}
		result["channels"] = types
		if err == nil {
			result["reminders"], err = c.reminders(now())
		}
		get("jobRoutes", "job route", "SELECT job,route FROM job_routes ORDER BY job,route")
		get("incidents", "id job kind opened ack", "SELECT i.id,coalesce(p.name,i.job),i.kind,i.opened,i.ack FROM incidents i LEFT JOIN plans p ON p.id=i.job WHERE i.closed IS NULL ORDER BY i.ack='' DESC,i.id DESC LIMIT 200")
		if mode := q.Get("noticeState"); mode != "" && err == nil {
			filter := ""
			switch mode {
			case "failed":
				filter = failedNoticeSQL
			case "pending":
				filter = "o.state IN ('sending','queued')"
			case "all":
				filter = "1=1"
			default:
				return nil, errIncidentFilter
			}
			var page map[string]any
			page, err = c.noticePage(filter, q.Get("noticeBefore"))
			if err == nil {
				result["outbox"], result["nextNotice"] = page["notices"], page["next"]
			}
		} else {
			get("outbox", noticeColumns, noticeSelect+" ORDER BY o.state='failed' DESC,o.rowid DESC LIMIT 200")
		}
	} else if q.Get("noticeState") != "" {
		return nil, problem("仅管理员可查看通知投递记录")
	}
	if err == nil && q.Get("audit") != "1" {
		result["audit"], _, err = c.auditPage(s, nil, 100)
	}
	if err == nil && s.Role != "restorer" {
		err = c.copyView(s, result, q)
	}
	if err == nil {
		err = c.deliveryView(s, result, q.Get("deliveryBefore"))
	}
	if err == nil && q.Get("incidents") == "1" {
		err = c.incidentHistory(s, q, result)
	}
	if err == nil && q.Get("health") == "1" && s.Role != "restorer" {
		result["health"], err = c.health(s, result, now())
	}
	if err == nil && q.Get("templates") == "1" {
		if s.Role != "admin" {
			return nil, problem("仅管理员可查看策略模板")
		}
		result["templates"], err = c.records("id name revision body actor updated", "SELECT id,name,revision,body,actor,updated FROM policy_templates ORDER BY name")
	}
	if err == nil && q.Get("diagnostics") == "1" {
		if !s.canRun() {
			return nil, problem("无系统诊断权限")
		}
		var v diagnosticReport
		v, err = c.diagnosticView(s, result, now())
		if err == nil && s.Role == "admin" {
			err = c.diagnosticHistory(&v, q.Get("before"))
			if err == nil {
				v.Schedule, err = c.diagnosticScheduleView()
			}
		}
		result["diagnostics"] = v
	}
	if err == nil && q.Get("operations") == "1" {
		err = c.operations(s, result, now())
	}
	if err == nil && q.Get("events") == "1" {
		err = c.searchEvents(s, result, q)
	}
	if err == nil && q.Get("accounts") == "1" {
		err = c.accountView(s, result)
	}
	if err == nil && q.Get("inspections") == "1" {
		err = c.inspectionView(s, result, q.Get("job"))
	}
	if err == nil && q.Get("drills") == "1" {
		err = c.drillView(s, result)
	}
	if err == nil && q.Get("settings") == "1" {
		if s.Role != "admin" {
			return nil, problem("仅管理员可读取系统配置")
		}
		result["settings"], err = c.settingsHistory()
	}
	if err == nil {
		err = c.showMaintenance(result, now())
	}
	return result, err
}
