package backup

import (
	"fmt"
	"math"
	"time"
)

// StageProgress belongs to a single transfer. Rates count logical bytes,
// including parts reused from a previous attempt.
type StageProgress struct {
	phase         string
	started, last time.Time
	complete      bool
	lastDone      int64
	estimateStart time.Time
	estimateBase  int64
}

func (m *StageProgress) Update(p CopyProgress, at time.Time) string {
	if m.phase != p.Phase || m.started.IsZero() {
		*m = StageProgress{phase: p.Phase, started: at}
	}
	complete := (p.Total > 0 || p.Count > 0) && p.Done == p.Total && p.Entries == p.Count
	if !m.last.IsZero() && at.Sub(m.last) < time.Second && (!complete || m.complete) {
		return ""
	}
	advanced := p.Done > m.lastDone
	if p.Done < m.lastDone {
		m.estimateStart, m.estimateBase = at, p.Done
	}
	m.last, m.complete, m.lastDone = at, complete, p.Done
	line := p.Phase
	if p.Total > 0 && p.Done <= p.Total {
		percent := min(99, int(100*float64(p.Done)/float64(p.Total)))
		if complete {
			percent = 100
		}
		line += fmt.Sprintf(" %d%% · %d/%d B", percent, p.Done, p.Total)
	} else if p.Done > 0 {
		line += fmt.Sprintf(" · 已处理 %d B", p.Done)
	}
	if p.Count > 0 {
		line += fmt.Sprintf(" · %d/%d 项", p.Entries, p.Count)
	}
	elapsed := at.Sub(m.started)
	if elapsed < time.Second || p.Done <= 0 {
		return line
	}
	rate := float64(p.Done) / elapsed.Seconds()
	switch {
	case rate >= 1<<20:
		line += fmt.Sprintf(" · %.1f MiB/s", rate/(1<<20))
	case rate >= 1024:
		line += fmt.Sprintf(" · %.1f KiB/s", rate/1024)
	case rate >= 1:
		line += fmt.Sprintf(" · %.0f B/s", rate)
	default:
		return line
	}
	if p.Total > p.Done && advanced {
		// A tiny first file may be reported only after a slow startup.
		// Keep the displayed average over the whole phase, but measure the
		// forecast from that first sample when it is below one percent.
		if m.estimateStart.IsZero() {
			m.estimateStart, m.estimateBase = m.started, 0
			if float64(p.Done) < float64(p.Total)/100 {
				m.estimateStart, m.estimateBase = at, p.Done
				return line
			}
		}
		// Require a full rsync block or one percent of a smaller job.
		bytes := p.Done - m.estimateBase
		duration := at.Sub(m.estimateStart)
		if duration < time.Second || (bytes < 32<<10 && float64(bytes) < float64(p.Total)/100) {
			return line
		}
		remaining := math.Ceil(float64(p.Total-p.Done) * duration.Seconds() / float64(bytes))
		if remaining <= 365*86400 {
			line += " · 本阶段预计剩余 " + (time.Duration(remaining) * time.Second).String()
		}
	}
	return line
}
