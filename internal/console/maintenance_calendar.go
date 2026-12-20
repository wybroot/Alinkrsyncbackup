package console

import (
	"sort"
	"strconv"
	"time"
)

type calendarEntry struct {
	Group, Name string
	Start, End  int64
	Window      maintenanceWindow
	Overlaps    int
	Impacts     []calendarImpact
}
type calendarImpact struct {
	Task, Type, Target string
	First              int64
}
type maintenanceCalendar struct {
	At, Until int64
	Days      int
	Entries   []calendarEntry
}

// Gather a consistent snapshot under c.mu. The potentially longer cron
// projection then runs outside the lock without touching the catalog.
func (c *Console) calendarInputs() ([]diagnosticGroup, []record, error) {
	groups, err := c.diagnosticGroups()
	if err != nil {
		return nil, nil, err
	}
	plans, err := c.records("kind name host target cron zone due days job", `
 SELECT 'backup',name,host,'',cron,zone,due,0,id FROM plans WHERE due>0
 UNION ALL SELECT 'copy',p.name,p.host,r.target,r.cron,r.zone,r.due,0,p.id
 FROM replicas r JOIN plans p ON p.id=r.job WHERE r.enabled=1
 UNION ALL SELECT 'drill',p.name,p.host,'','','',d.due,d.days,p.id
 FROM drill_plans d JOIN plans p ON p.id=d.job WHERE d.days>0 AND d.due>0
 UNION ALL SELECT 'drill',p.name,p.host,r.target,'','',d.due,d.days,p.id
 FROM replica_drill_plans d JOIN replicas r ON r.id=d.replica JOIN plans p ON p.id=r.job WHERE d.days>0 AND d.due>0
 ORDER BY 2,1,4`)
	return groups, plans, err
}

// Include a running window and each later start before the horizon.
func (g diagnosticGroup) occurrences(at, until int64, visit func(int64, int64)) {
	for at < until {
		start, end := g.occurrence(at)
		if end <= at || start >= until {
			return
		}
		visit(start, end)
		if g.Window.Repeat == "" {
			return
		}
		at = end
	}
}

func calendarTrigger(p record, from, to int64) (int64, bool) {
	due, _ := strconv.ParseInt(p["due"], 10, 64)
	if p["kind"] == "copy" && p["cron"] == "" {
		return 0, true
	}
	if due <= 0 || due >= to {
		return 0, false
	}
	if due >= from {
		return due, true
	}
	if p["kind"] == "drill" {
		days, _ := strconv.ParseInt(p["days"], 10, 64)
		step := days * 86400
		if step <= 0 {
			return 0, false
		}
		first := due + ((from-due+step-1)/step)*step
		return first, first < to
	}
	plan, err := parsePlan(p["cron"], p["zone"])
	if err != nil {
		return 0, false
	}
	first := time.Unix(from-1, 0).In(plan.zone).Truncate(time.Minute).Add(time.Minute)
	t, err := plan.nextBefore(first, time.Unix(to, 0))
	return t, err == nil
}

func buildCalendar(groups []diagnosticGroup, plans []record, at int64, days int) maintenanceCalendar {
	v := maintenanceCalendar{At: at, Days: days, Until: at + int64(days)*86400, Entries: []calendarEntry{}}
	byMember := map[string][]record{}
	for _, p := range plans {
		kind := diagnosticKind("source", p["host"])
		if p["target"] != "" {
			kind = diagnosticKind("target", p["target"])
		}
		byMember[kind] = append(byMember[kind], p)
	}
	for _, g := range groups {
		w := g.Window
		g.occurrences(at, v.Until, func(start, end int64) {
			entry := calendarEntry{Group: g.ID, Name: g.Name, Start: start, End: end, Window: w, Impacts: []calendarImpact{}}
			for _, m := range g.Members {
				for _, p := range byMember[m] {
					k := p["kind"]
					if !(k == "backup" && w.Backups || k == "copy" && w.Copies || k == "drill" && w.Drills) {
						continue
					}
					if first, ok := calendarTrigger(p, max(at, start), min(v.Until, end)); ok {
						entry.Impacts = append(entry.Impacts, calendarImpact{Task: p["name"], Type: k, Target: p["target"], First: first})
					}
				}
			}
			v.Entries = append(v.Entries, entry)
		})
	}
	entries := v.Entries
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Start < entries[j].Start })
	// Overlaps = all starts before this end minus windows already ended and self.
	ends := make([]int64, len(entries))
	for i := range entries {
		ends[i] = entries[i].End
	}
	sort.Slice(ends, func(i, j int) bool { return ends[i] < ends[j] })
	for i, e := range entries {
		entries[i].Overlaps = sort.Search(len(entries), func(j int) bool { return entries[j].Start >= e.End }) -
			sort.Search(len(ends), func(j int) bool { return ends[j] > e.Start }) - 1
	}
	return v
}
