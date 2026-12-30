package backup

import (
	"alinkbackup/internal/catalog"
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"
)

type Policy struct {
	Recent, Days, Weeks, Months, Years int
	Zone                               string
	Enabled                            bool
}
type Decision struct {
	ID, Time, Reason string
	Bytes, Expires   int64
	Candidate        bool
}
type Preview struct {
	Policy       Policy
	Versions     []Decision
	LogicalBytes int64
	Token        string
}

var ErrPolicy = errors.New("保留规则无效或预览已变化，请重新预览")

func Current(db *catalog.DB, job, zone string) (Policy, error) {
	p := Policy{Recent: 7, Weeks: 4, Months: 12, Years: 3, Zone: zone}
	rows, err := db.Query("SELECT policy FROM retention WHERE job=?", job)
	if err == nil && len(rows) > 0 {
		err = json.Unmarshal([]byte(rows[0][0]), &p)
	}
	return p, err
}

func Alarm(db *catalog.DB, job, kind, message string) error {
	if message == "" {
		return db.Exec("DELETE FROM alarms WHERE job=? AND kind=?", job, kind)
	}
	if err := db.Exec("INSERT INTO alarms VALUES(?,?,?,unixepoch()) ON CONFLICT(job,kind) DO UPDATE SET message=excluded.message,at=excluded.at WHERE message!=excluded.message", job, kind, message); err != nil {
		return err
	}
	return db.Exec("UPDATE protection SET expires=0 WHERE id IN (SELECT id FROM runs WHERE job=?)", job)
}

func Failure(err error) string {
	if e := PrimaryFailure(err); e != nil {
		return e.Error()
	}
	if e := CapacityError(err); e != nil {
		return e.Error()
	}
	if e := DatabaseFailure(err); e != nil {
		return e.Error()
	}
	for _, e := range []error{ErrVM, ErrIncomplete, ErrExpired, ErrMismatch, ErrDuplicate, ErrSMB, ErrWinTicket, ErrWinManifest, ErrWinChanged, ErrWinUnsafe} {
		if errors.Is(err, e) {
			return e.Error()
		}
	}
	if strings.Contains(err.Error(), "暂停发布") {
		return "条目缺失超过 30%，已冻结清理"
	}
	if strings.Contains(err.Error(), "源目录为空") {
		return "源目录为空，已冻结清理"
	}
	return "备份失败，已冻结清理"
}

type point struct {
	Decision
	at                                             time.Time
	locked, drill, suspect, requested, invalidTime bool
	invalidGuard                                   bool
}

func matchesDataTime(at time.Time, indexed string) bool {
	t, err := time.Parse(time.RFC3339Nano, indexed)
	return err == nil && t.Equal(at)
}

func (p Policy) Validate() (*time.Location, error) {
	for _, n := range []int{p.Recent, p.Days, p.Weeks, p.Months, p.Years} {
		if n < 0 || n > 9999 {
			return nil, ErrPolicy
		}
	}
	loc, err := time.LoadLocation(p.Zone)
	if err != nil || p.Zone == "" || p.Zone == "Local" {
		return nil, ErrPolicy
	}
	return loc, nil
}

// ValidProtectionSQL checks the protection row (alias k) of a live snapshot.
// An explicit unlock clears the minimum hold and requires any warning to
// have been reviewed. Readback alone cannot detect lost lock bits.
const ValidProtectionSQL = `(k.id IS NOT NULL AND k.locked IN (0,1) AND k.drill IN (0,1) AND k.requested IN (0,1)
 AND (k.locked=1 OR NOT EXISTS(SELECT 1 FROM version_guards g WHERE g.id=k.id AND (g.until_at<>0 OR g.warning<>''))))`

func Plan(db *catalog.DB, job string, p Policy, now time.Time) (Preview, error) {
	result := Preview{Policy: p, Versions: []Decision{}}
	loc, err := p.Validate()
	if err != nil {
		return result, err
	}
	rows, err := db.Query(`SELECT id,data_time,bytes,coalesce(expires,0),locked,drill,status,requested,
 EXISTS(SELECT 1 FROM copies c WHERE c.origin=runs.id AND c.state NOT IN ('succeeded','abandoned','expired')), EXISTS(SELECT 1 FROM deliveries d WHERE d.origin=runs.id AND d.state IN ('running','previewing','downloading')),
 EXISTS(SELECT 1 FROM deliveries d WHERE d.origin=runs.id AND d.state='preview'
 AND CAST(json_extract(d.request,'$.Expires') AS INTEGER)>CAST(? AS INTEGER)),
 coalesce((SELECT exported FROM batches WHERE version=runs.id),runs.started),
 `+ValidProtectionSQL+`
 FROM snapshots JOIN runs USING(id) LEFT JOIN protection k USING(id) WHERE job=?`, strconv.FormatInt(now.Unix(), 10), job)
	if err != nil {
		return result, err
	}
	frozen, err := db.Query("SELECT 1 FROM alarms WHERE job=? UNION ALL SELECT 1 FROM runs WHERE state='running' UNION ALL SELECT 1 FROM removals WHERE deleted=0", job)
	if err != nil {
		return result, err
	}
	freeze := len(frozen) > 0
	var points []point
	for _, r := range rows {
		t, parseErr := time.Parse(time.RFC3339Nano, r[1])
		size, err := strconv.ParseInt(r[2], 10, 64)
		if err != nil {
			return result, err
		}
		expires, err := strconv.ParseInt(r[3], 10, 64)
		if err != nil {
			return result, err
		}
		point := point{
			Decision: Decision{ID: r[0], Time: r[1], Bytes: size, Expires: expires},
			at:       t.In(loc), locked: r[4] == "1", drill: r[5] == "1", suspect: r[6] != "ready", requested: r[7] == "1",
			invalidTime:  parseErr != nil || t.After(now) || !matchesDataTime(t, r[11]),
			invalidGuard: r[12] != "1",
		}
		var references []string
		for i, label := range []string{"待复制保护", "恢复读取保护", "恢复预览有效期内"} {
			if r[8+i] == "1" {
				references = append(references, label)
			}
		}
		point.Reason = strings.Join(references, " · ")
		if point.suspect || point.invalidTime || point.invalidGuard {
			freeze = true
		}
		points = append(points, point)
	}
	sort.Slice(points, func(i, j int) bool {
		if points[i].at.Equal(points[j].at) {
			return points[i].ID > points[j].ID
		}
		return points[i].at.After(points[j].at)
	})
	seen := map[[2]int]time.Time{}
	buckets := func(t time.Time) [4]int {
		y, m, d := t.Date()
		day := int(time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Unix() / 86400)
		return [4]int{day, day - (int(t.Weekday())+6)%7, y*12 + int(m), y}
	}
	current := buckets(now.In(loc))
	healthy, rank := 0, 0
	var previous time.Time
	for _, x := range points {
		reasons := []string{}
		if x.Reason != "" {
			reasons = append(reasons, x.Reason)
		}
		if freeze {
			reasons = append(reasons, "清理冻结")
		}
		if x.locked {
			reasons = append(reasons, "手动保护")
		}
		if x.drill {
			reasons = append(reasons, "最近完整恢复")
		}
		if x.requested {
			reasons = append(reasons, "待校验")
		}
		if x.suspect {
			reasons = append(reasons, "疑似损坏")
		}
		if x.invalidTime {
			reasons = append(reasons, "数据时间异常")
		}
		if x.invalidGuard {
			reasons = append(reasons, "保护记录异常")
		}
		if !x.suspect && !x.invalidTime && !x.invalidGuard {
			// IDs only stabilize the preview. Keep every tie at a cutoff.
			if healthy == 0 || !x.at.Equal(previous) {
				rank, previous = healthy, x.at
			}
			if rank == 0 {
				reasons = append(reasons, "最新健康版本")
			}
			if rank < p.Recent {
				reasons = append(reasons, "最近份数")
			}
			healthy++
			for i, n := range buckets(x.at) {
				key := [2]int{i, n}
				if _, ok := seen[key]; !ok {
					seen[key] = x.at
				}
				if seen[key].Equal(x.at) && n <= current[i] && current[i]-n < [4]int{p.Days, p.Weeks * 7, p.Months, p.Years}[i] {
					reasons = append(reasons, [4]string{"每日", "每周", "每月", "每年"}[i])
				}
			}
		}
		x.Reason = strings.Join(reasons, " · ")
		if len(reasons) == 0 {
			x.Candidate = true
			x.Reason = "超过保留期"
			result.LogicalBytes += x.Bytes
		}
		result.Versions = append(result.Versions, x.Decision)
	}
	currentPolicy, err := Current(db, job, p.Zone)
	if err != nil {
		return result, err
	}
	data, _ := json.Marshal([]any{job, currentPolicy, result})
	result.Token = digest(data)
	return result, nil
}

// Apply is called inside the authorization and audit transaction.
func Apply(db *catalog.DB, job string, p Policy, token string, now time.Time) error {
	preview, err := Plan(db, job, p, now)
	if err != nil {
		return err
	}
	if preview.Token != token {
		return ErrPolicy
	}
	data, _ := json.Marshal(p)
	if err = db.Exec("INSERT OR REPLACE INTO retention VALUES(?,?)", job, string(data)); err != nil {
		return err
	}
	if err = db.Exec("UPDATE protection SET expires=0 WHERE id IN (SELECT id FROM runs WHERE job=?)", job); err != nil {
		return err
	}
	return stage(db, preview, now)
}

// ProtectionDeadline rounds up to whole catalog seconds. Each protection
// day lasts a full 24 hours, even across daylight saving transitions.
func ProtectionDeadline(now time.Time, days int) int64 {
	return now.Add(time.Duration(days)*24*time.Hour + time.Second - time.Nanosecond).Unix()
}

func CleanupDeadline(now time.Time) int64 {
	return ProtectionDeadline(now, 1)
}

func stage(db *catalog.DB, preview Preview, now time.Time) error {
	// Earlier jobs can take hours to verify. A reference may have been
	// released since the pass began, so start new grace periods here.
	deadline := strconv.FormatInt(max(CleanupDeadline(now), CleanupDeadline(time.Now())), 10)
	for _, d := range preview.Versions {
		if d.Candidate && preview.Policy.Enabled {
			if err := db.Exec("UPDATE protection SET expires=? WHERE id=? AND expires=0", deadline, d.ID); err != nil {
				return err
			}
		} else if d.Expires != 0 {
			if err := db.Exec("UPDATE protection SET expires=0 WHERE id=?", d.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// A pool outage can hide the newest healthy version of a job. Clear the
// deadlines for all of that job's candidates, including those on other pools.
// Already committed tombstones still follow the normal recovery protocol.
func (s *Store) checkRetentionPools() error {
	if _, ok := s.Primaries[""]; ok {
		return errors.New("无效主池名称")
	}
	if _, ok := s.Primaries["default"]; ok {
		return errors.New("无效主池名称")
	}
	var failures []error
	var offline []string
	for _, name := range append([]string{""}, s.PrimaryNames()...) {
		if err := s.checkPrimary(name); err != nil {
			failures = append(failures, err)
			offline = append(offline, name)
		}
	}
	if len(offline) == 0 {
		return nil
	}
	resetErr := s.db.Transaction(func() error {
		for _, name := range offline {
			if err := s.db.Exec(`UPDATE protection SET expires=0 WHERE expires>0 AND id IN (
 SELECT id FROM runs WHERE job IN (
  SELECT r.job FROM runs r JOIN snapshots b ON b.id=r.id
  LEFT JOIN primary_locations l ON l.id=r.id WHERE coalesce(l.name,'')=?))`, name); err != nil {
				return err
			}
		}
		return nil
	})
	return errors.Join(append(failures, resetErr)...)
}

// Maintain runs only on the serial pool worker. Verify a whole job before
// expiring anything; namespace mutations and references use the same writer.
func (s *Store) Maintain(ctx context.Context, now time.Time) error {
	if err := s.checkRetentionPools(); err != nil {
		return err
	}
	if err := s.resumeRemovals(); err != nil {
		return err
	}
	jobs, err := s.db.Query("SELECT job FROM retention")
	if err != nil {
		return err
	}
	for _, r := range jobs {
		job := r[0]
		expired := false
		err = s.db.Transaction(func() error {
			p, err := Current(s.db, job, "UTC")
			if err != nil || !p.Enabled {
				return err
			}
			plan, err := Plan(s.db, job, p, now)
			if err != nil {
				return err
			}
			for _, d := range plan.Versions {
				if d.Candidate && d.Expires > 0 && d.Expires <= now.Unix() {
					expired = true
				}
			}
			return stage(s.db, plan, now)
		})
		if err != nil {
			return err
		}
		if !expired {
			continue
		}
		rows, err := s.db.Query("SELECT id FROM runs JOIN snapshots USING(id) WHERE job=?", job)
		if err != nil {
			return err
		}
		clean := true
		for _, row := range rows {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if _, _, err := s.Verify(ctx, row[0]); err != nil {
				clean = false
			}
		}
		if !clean {
			if err := s.checkRetentionPools(); err != nil {
				return err
			}
			continue
		}
		for {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err := s.checkRetentionPools(); err != nil {
				return err
			}
			var id string
			err = s.db.Transaction(func() error {
				p, err := Current(s.db, job, "UTC")
				if err != nil || !p.Enabled {
					return err
				}
				preview, err := Plan(s.db, job, p, now)
				if err != nil {
					return err
				}
				for _, d := range preview.Versions {
					if d.Candidate && d.Expires > 0 && d.Expires <= now.Unix() {
						id = d.ID
						return s.db.Exec("INSERT INTO removals(id) VALUES(?)", id)
					}
				}
				return nil
			})
			if err != nil {
				return err
			}
			if id == "" {
				break
			}
			if err := s.remove(id); err != nil {
				return err
			}
		}
	}
	return nil
}
