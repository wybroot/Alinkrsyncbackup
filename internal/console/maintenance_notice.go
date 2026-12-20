package console

// Maintenance notices are informational and never open incidents. Store
// the window identity alongside the durable outbox to survive restarts.
func (c *Console) retireMaintenance(at int64) error {
	return c.db.Exec(`UPDATE outbox SET state='retired',detail='维护已开始或计划已变更'
 WHERE event='maintenance' AND state IN ('queued','failed') AND NOT EXISTS(
 SELECT 1 FROM maintenance_notices n JOIN diagnostic_groups g ON g.id=n.group_id
 WHERE n.id=outbox.id AND n.revision=g.revision AND n.starts>?)`, stamp(at))
}

// Called by the scheduler inside its transaction. A changed group retires
// pending work, but delivery already completed for the same start is kept.
func (c *Console) scheduleMaintenanceNotices(at int64) error {
	if err := c.retireMaintenance(at); err != nil {
		return err
	}
	groups, err := c.diagnosticGroups()
	if err != nil {
		return err
	}
	for _, g := range groups {
		lead := int64(g.Window.LeadMinutes) * 60
		if lead <= 0 {
			continue
		}
		g.occurrences(at, at+lead+1, func(start, end int64) {
			if start <= at || err != nil {
				return
			}
			var routes [][]string
			routes, err = c.db.Query(`SELECT r.id,r.fingerprint FROM notice_routes r
 WHERE NOT EXISTS(SELECT 1 FROM maintenance_notices n JOIN outbox o ON o.id=n.id
 WHERE n.group_id=? AND n.starts=? AND o.route=r.id AND o.fingerprint=r.fingerprint AND o.state!='retired')`, g.ID, stamp(start))
			if err != nil {
				return
			}
			for _, r := range routes {
				id := token()
				err = c.db.Exec("INSERT INTO outbox(id,route,fingerprint,event,created) VALUES(?,?,?,'maintenance',?)", id, r[0], r[1], stamp(at))
				if err != nil {
					return
				}
				err = c.db.Exec("INSERT INTO maintenance_notices(id,group_id,revision,starts,ends) VALUES(?,?,?,?,?)", id, g.ID, g.Token, stamp(start), stamp(end))
				if err != nil {
					return
				}
			}
		})
		if err != nil {
			return err
		}
	}
	return nil
}
