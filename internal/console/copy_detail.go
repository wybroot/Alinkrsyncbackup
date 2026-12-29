package console

// The caller holds Console.mu. Read the current phase from copies so that
// progress callbacks don't need to write a second row on every update.
func (c *Console) copyDetail(s session, id string) (any, error) {
	if !s.canRun() && s.Role != "auditor" {
		return nil, problem("无复制详情权限")
	}
	bindings, err := targetBindings(c.targets)
	if err != nil {
		return nil, err
	}
	rows, err := c.records("id job name origin target dataTime bytes created attempts state phase checked warningSince enabled unavailable",
		`SELECT c.id,r.job,p.name,c.origin,r.target,c.data_time,c.bytes,c.created,c.attempts,c.state,c.phase,c.checked,w.opened,r.enabled,`+copyUnavailable+`
 FROM copies c JOIN replicas r ON r.id=c.replica JOIN plans p ON p.id=r.job
 LEFT JOIN readback_warnings w ON w.copy=c.id WHERE c.id=? AND `+jobScopeSQL, bindings, id, s.Scope)
	if err != nil {
		return nil, err
	}
	if len(rows) != 1 {
		return nil, problem("复制记录不存在或无权查看")
	}
	item := rows[0]
	attempts, err := c.records("attempt kind started ended rate hours state phase result",
		`SELECT a.attempt,a.kind,a.started,a.ended,a.rate,a.hours,a.state,
 CASE WHEN a.state='running' THEN c.phase ELSE a.phase END,a.result
 FROM copy_attempts a JOIN copies c ON c.id=a.copy WHERE a.copy=? ORDER BY a.attempt DESC LIMIT 50`, item["id"])
	if err != nil {
		return nil, err
	}
	return map[string]any{"copy": item, "attempts": attempts}, nil
}
