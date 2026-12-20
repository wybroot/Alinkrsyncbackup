package console

import (
	"container/heap"
	"strconv"
	"time"
)

const taskCalendarLimit = 5000

type taskCalendar struct {
	At, Until          int64
	Days, Concurrency  int
	Entries, OnPublish []taskSlot
	Truncated          bool
}
type taskSlot struct {
	Job, Task, Kind, Target, Origin string
	Start, Seconds                  int64
	Samples                         int
	Maintenance                     string
	Conflict, Peer                  string
}
type taskInputs struct {
	view      taskCalendar
	plans     []record
	groups    []diagnosticGroup
	durations []record
}

// Capture inputs under the console lock. Expanding cron plans and checking
// resource contention are read-only and run after the lock is released.
func (c *Console) taskCalendarInputs(at int64, days int) (taskInputs, error) {
	in := taskInputs{view: taskCalendar{At: at, Until: at + int64(days)*86400, Days: days, Concurrency: c.settings.Values.Concurrency, Entries: []taskSlot{}, OnPublish: []taskSlot{}}}
	groups, plans, err := c.calendarInputs()
	if err != nil {
		return in, err
	}
	in.groups = groups
	inspections, err := c.records("kind name host target due days job origin", `
 SELECT 'inspect',p.name,p.host,'',k.checked+coalesce(i.days,30)*86400,coalesce(i.days,30),p.id,k.id
 FROM protection k JOIN snapshots b USING(id) JOIN runs s USING(id) JOIN plans p ON p.id=s.job
 LEFT JOIN inspection_plans i ON i.job=p.id AND i.replica=''
 WHERE k.id NOT IN (SELECT id FROM removals)
 UNION ALL SELECT 'inspect',p.name,p.host,r.target,c.checked+coalesce(i.days,30)*86400,coalesce(i.days,30),p.id,c.origin
 FROM copies c JOIN replicas r ON r.id=c.replica JOIN plans p ON p.id=r.job
 LEFT JOIN inspection_plans i ON i.job=r.job AND i.replica=r.id
 WHERE r.enabled=1 AND r.recheck=1 AND c.state='succeeded'
 ORDER BY 5,2,4,8 LIMIT 5001`)
	if err != nil {
		return in, err
	}
	in.plans = append(plans, inspections...)
	in.durations, err = c.records("job target kind seconds samples", `
 WITH history(job,target,kind,started,ended) AS (
 SELECT job,'','backup',started,ended FROM queue WHERE state='succeeded'
 UNION ALL SELECT job,'','drill',started,ended FROM drills WHERE state='succeeded'
 UNION ALL SELECT r.job,r.target,'drill',d.started,d.ended FROM replica_drills d JOIN replicas r ON r.id=d.replica WHERE d.state='succeeded'
 UNION ALL SELECT job,target,'inspect',started,ended FROM inspections WHERE state='succeeded'
 ), recent AS (
 SELECT *,row_number() OVER(PARTITION BY job,target,kind ORDER BY ended DESC,started DESC) AS n
 FROM history WHERE started>0 AND ended>=started)
 SELECT job,target,kind,cast(round(avg(max(1,ended-started))) AS INTEGER),count(*)
 FROM recent WHERE n<=10 GROUP BY job,target,kind`)
	return in, err
}

type taskCursor struct {
	slot     taskSlot
	interval int64
	cron     *schedule
	group    diagnosticGroup
	order    int
}
type taskHeap []*taskCursor

func (q taskHeap) Len() int { return len(q) }
func (q taskHeap) Less(i, j int) bool {
	if q[i].slot.Start == q[j].slot.Start {
		return q[i].order < q[j].order
	}
	return q[i].slot.Start < q[j].slot.Start
}
func (q taskHeap) Swap(i, j int) { q[i], q[j] = q[j], q[i] }
func (q *taskHeap) Push(x any)   { *q = append(*q, x.(*taskCursor)) }
func (q *taskHeap) Pop() any     { a := *q; x := a[len(a)-1]; *q = a[:len(a)-1]; return x }

func (p *taskCursor) advance(until int64) bool {
	if p.cron != nil {
		t := time.Unix(p.slot.Start, 0).In(p.cron.zone).Truncate(time.Minute).Add(time.Minute)
		next, err := p.cron.nextBefore(t, time.Unix(until, 0))
		if err != nil {
			return false
		}
		p.slot.Start = next
	} else if p.interval > 0 {
		p.slot.Start += p.interval * 86400
	} else {
		return false
	}
	return p.slot.Start < until
}

func (in taskInputs) project() taskCalendar {
	v := in.view
	groups := map[string]diagnosticGroup{}
	for _, g := range in.groups {
		for _, m := range g.Members {
			groups[m] = g
		}
	}
	type key struct{ job, target, kind string }
	durations := map[key]record{}
	for _, r := range in.durations {
		durations[key{r["job"], r["target"], r["kind"]}] = r
	}
	var q taskHeap
	for i, r := range in.plans {
		slot := taskSlot{Job: r["job"], Origin: r["origin"], Task: r["name"], Kind: r["kind"], Target: r["target"]}
		if slot.Kind == "copy" && r["cron"] == "" {
			v.OnPublish = append(v.OnPublish, slot)
			continue
		}
		due, err := strconv.ParseInt(r["due"], 10, 64)
		if err != nil || due >= v.Until {
			continue
		}
		slot.Start = max(due, v.At)
		hist := durations[key{r["job"], slot.Target, slot.Kind}]
		slot.Samples, _ = strconv.Atoi(hist["samples"])
		slot.Seconds, _ = strconv.ParseInt(hist["seconds"], 10, 64)
		if slot.Seconds <= 0 {
			slot.Seconds = 60
		}
		member := diagnosticKind("source", r["host"])
		if slot.Target != "" {
			member = diagnosticKind("target", slot.Target)
		}
		p := &taskCursor{slot: slot, order: i, group: groups[member]}
		if r["cron"] != "" {
			plan, e := parsePlan(r["cron"], r["zone"])
			if e == nil {
				p.cron = &plan
			}
		} else {
			p.interval, _ = strconv.ParseInt(r["days"], 10, 64)
		}
		q = append(q, p)
	}
	heap.Init(&q)
	for len(q) > 0 && len(v.Entries) < taskCalendarLimit {
		p := heap.Pop(&q).(*taskCursor)
		s := p.slot
		w := p.group.Window
		if (s.Kind == "backup" && w.Backups || s.Kind == "drill" && w.Drills || s.Target != "" && s.Kind != "drill" && w.Copies) && p.group.paused(s.Start) {
			s.Maintenance = p.group.Name
		}
		v.Entries = append(v.Entries, s)
		if p.advance(v.Until) {
			heap.Push(&q, p)
		}
	}
	v.Truncated = len(q) > 0
	v.markConflicts()
	return v
}

// Each worker runs one operation at a time. Primary inspection occupies
// the primary worker but does not acquire the cross-lane transfer gate.
func (v *taskCalendar) markConflicts() {
	const primaryInspect = 2
	var last [3]*taskSlot
	for i := range v.Entries {
		s := &v.Entries[i]
		if s.Maintenance != "" {
			continue
		}
		lane := primaryLane
		if s.Target != "" {
			lane = copyLane
		} else if s.Kind == "inspect" {
			lane = primaryInspect
		}
		for other, prev := range last {
			if prev == nil || prev.Start+prev.Seconds <= s.Start {
				continue
			}
			reason := "主队列重叠"
			if lane == copyLane && other == copyLane {
				reason = "副本队列重叠"
			} else if lane == copyLane || other == copyLane {
				if v.Concurrency != 1 || lane == primaryInspect || other == primaryInspect {
					continue
				}
				reason = "全局串行限制"
			}
			if prev.Conflict == "" {
				prev.Conflict, prev.Peer = reason, s.Task
			}
			if s.Conflict == "" {
				s.Conflict, s.Peer = reason, prev.Task
			}
		}
		if prev := last[lane]; prev == nil || prev.Start+prev.Seconds < s.Start+s.Seconds {
			last[lane] = s
		}
	}
}
