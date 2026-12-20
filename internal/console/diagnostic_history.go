package console

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
)

var errDiagnosticID = errors.New("巡检记录编号无效")

// The notification payload includes the kind. Keep endpoint names, IDs
// and connection details out of the global delivery channels.
func diagnosticKind(group, subject string) string {
	if group == "system" {
		return "diagnostic-system-" + subject
	}
	return fmt.Sprintf("diagnostic-%s-%.16x", group, sha256.Sum256([]byte(subject)))
}

// Persist the whole sweep and its incident/outbox transitions in one commit.
// Missing readings and inconclusive checks never resolve an existing incident.
func (c *Console) saveDiagnostics(p diagnosticProgress, checks []record) error {
	return c.db.Transaction(func() error {
		plan, err := c.diagnosticPlan()
		if err != nil {
			return err
		}
		policy := plan.Policy
		if err := c.db.Exec("INSERT INTO diagnostic_runs(mode,actor,started,ended) VALUES(?,?,?,?)", p.Mode, p.Actor, stamp(p.Started), stamp(p.Ended)); err != nil {
			return err
		}
		ids, err := c.db.Query("SELECT last_insert_rowid()")
		if err != nil {
			return err
		}
		id := ids[0][0]
		for _, r := range checks {
			group, subject := r["group"], r["subject"]
			if subject == "" {
				subject = r["name"]
			}
			err = c.db.Exec(`INSERT INTO diagnostic_results(run,category,subject,name,state,checked,message,advice,previous)
        VALUES(?,?,?,?,?,?,?,?,(SELECT state FROM diagnostic_results WHERE category=? AND subject=? ORDER BY run DESC LIMIT 1))`,
				id, group, subject, r["name"], r["state"], r["checked"], r["message"], r["advice"], group, subject)
			if err != nil {
				return err
			}
			if group != "capacity" {
				if err := c.diagnosticAlarm(diagnosticKind(group, subject), r, policy.Failures); err != nil {
					return err
				}
			}
		}
		if p.Mode == "auto-connections" {
			if err := c.db.Exec("UPDATE diagnostic_policy SET due=? WHERE id=1", stamp(p.Ended+int64(policy.ConnectionMinutes)*60)); err != nil {
				return err
			}
		}
		if policy.KeepDays > 0 {
			// Bound each batch and cascade only to diagnostic_results.
			return c.db.Exec(`DELETE FROM diagnostic_runs WHERE id IN
                (SELECT id FROM diagnostic_runs WHERE ended<? ORDER BY ended,id LIMIT 100)`, stamp(p.Ended-int64(policy.KeepDays)*86400))
		}
		return nil
	})
}

func diagnosticID(id string) error {
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || n <= 0 || stamp(n) != id {
		return errDiagnosticID
	}
	return nil
}

func (c *Console) diagnosticHistory(v *diagnosticReport, before string) error {
	where := ""
	var args []string
	if before != "" {
		if err := diagnosticID(before); err != nil {
			return err
		}
		where = "WHERE id<?"
		args = append(args, before)
	}
	// Bound the runs before aggregating. Refreshing the dashboard must not
	// scan the full history once an hour of data becomes several years.
	rows, err := c.records("id mode actor started ended total failed changed recovered", `
 SELECT r.id,r.mode,r.actor,r.started,r.ended,count(*),sum(d.state='failed'),
 sum(d.previous IS NOT NULL AND d.state<>d.previous),
 sum(d.previous IS 'failed' AND d.state='ok')
 FROM (SELECT * FROM diagnostic_runs `+where+` ORDER BY id DESC LIMIT 11) r
 JOIN diagnostic_results d ON d.run=r.id GROUP BY r.id ORDER BY r.id DESC`, args...)
	if err != nil {
		return err
	}
	if len(rows) > 10 {
		v.Next = rows[9]["id"]
		rows = rows[:10]
	}
	v.History = rows
	return nil
}

func (c *Console) diagnosticDetail(s session, id string) ([]record, error) {
	if s.Role != "admin" {
		return nil, problem("仅管理员可查看巡检历史")
	}
	if err := diagnosticID(id); err != nil {
		return nil, err
	}
	rows, err := c.records("group name state checked message advice previous", `
 SELECT category,name,state,checked,message,advice,previous FROM diagnostic_results WHERE run=?
 ORDER BY (state='failed') DESC,(previous IS NOT NULL AND state<>previous) DESC,category,name`, id)
	if err == nil && len(rows) == 0 {
		return nil, problem("巡检记录不存在")
	}
	return rows, err
}
