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
}

func (m *StageProgress) Update(p CopyProgress, at time.Time) string {
	if m.phase != p.Phase || m.started.IsZero() {
		*m = StageProgress{phase: p.Phase, started: at}
	}
	complete := (p.Total > 0 || p.Count > 0) && p.Done == p.Total && p.Entries == p.Count
	if !m.last.IsZero() && at.Sub(m.last) < time.Second && (!complete || m.complete) {
		return ""
	}
	m.last, m.complete = at, complete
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
	if p.Total > p.Done {
		remaining := math.Ceil(float64(p.Total-p.Done) / rate)
		if remaining <= 365*86400 {
			line += " · 本阶段预计剩余 " + (time.Duration(remaining) * time.Second).String()
		}
	}
	return line
}
