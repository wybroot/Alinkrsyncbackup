package console

import (
	"errors"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"
)

// Numeric five-field cron. Day-of-month and weekday follow traditional OR semantics.
type schedule struct {
	fields         [5][60]bool
	bothRestricted bool
	zone           *time.Location
}

var errPlan = errors.New("请检查五段数字 Cron 和 IANA 时区，星期日用 0 表示")

func parsePlan(expr, zone string) (schedule, error) {
	var p schedule
	parts := strings.Fields(expr)
	if len(parts) != 5 || len(expr) > 120 || len(zone) > 64 || zone == "" || zone == "Local" {
		return p, errPlan
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return p, errPlan
	}
	p.zone = loc
	p.bothRestricted = !strings.HasPrefix(parts[2], "*") && !strings.HasPrefix(parts[4], "*")
	for i, part := range parts {
		low, high := []int{0, 0, 1, 1, 0}[i], []int{59, 23, 31, 12, 6}[i]
		for _, item := range strings.Split(part, ",") {
			span, stride, hasStep := strings.Cut(item, "/")
			step := 1
			if hasStep {
				step, err = strconv.Atoi(stride)
				if err != nil || step < 1 || step > high+1 {
					return p, errPlan
				}
			}
			a, b := low, high
			if span != "*" {
				start, end, interval := strings.Cut(span, "-")
				a, err = strconv.Atoi(start)
				if err != nil {
					return p, errPlan
				}
				b = a
				if interval {
					b, err = strconv.Atoi(end)
				} else if hasStep {
					return p, errPlan
				}
				if err != nil || a < low || b > high || a > b {
					return p, errPlan
				}
			}
			for j := a; j <= b; j += step {
				p.fields[i][j] = true
			}
		}
	}
	return p, nil
}

// Iterate real minutes so nonexistent wall times are skipped. Reject the second
// occurrence in a fall-back interval, even when the offset change isn't an hour.
func (p *schedule) next(after time.Time) (int64, error) {
	t := after.In(p.zone).Truncate(time.Minute).Add(time.Minute)
	return p.nextBefore(t, t.AddDate(8, 0, 1))
}

// t is the first candidate minute and limit is exclusive.
func (p *schedule) nextBefore(t, limit time.Time) (int64, error) {
	f := &p.fields
	for t.Before(limit) {
		d, w := f[2][t.Day()], f[4][t.Weekday()]
		match := d && w || p.bothRestricted && (d || w)
		if !f[3][t.Month()] || !match || !f[1][t.Hour()] {
			// Don't skip over a zone transition in an offset with fractional hours.
			next := t.Add(time.Duration(60-t.Minute()) * time.Minute)
			if _, end := t.ZoneBounds(); end.After(t) && end.Before(next) {
				next = end
			}
			t = next
			continue
		}
		if f[0][t.Minute()] {
			start, _ := t.ZoneBounds()
			if !start.IsZero() {
				_, prev := start.Add(-time.Second).Zone()
				_, cur := t.Zone()
				if prev > cur && t.Sub(start) < time.Duration(prev-cur)*time.Second {
					t = t.Add(time.Minute)
					continue
				}
			}
			return t.Unix(), nil
		}
		t = t.Add(time.Minute)
	}
	return 0, errPlan
}
