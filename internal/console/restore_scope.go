package console

import "strings"

// Resource scopes use a separator forbidden in source IDs. An older server
// that only understands source scopes therefore cannot broaden a grant.
type restoreScope struct{ kind, job, pool string }

func resourceScope(value string) (restoreScope, bool) {
	fields := strings.Split(value, ":")
	if len(fields) < 2 || !key.MatchString(fields[1]) {
		return restoreScope{}, false
	}
	r := restoreScope{kind: fields[0], job: fields[1]}
	switch {
	case r.kind == "job" && len(fields) == 2:
	case (r.kind == "primary" || r.kind == "replica") && len(fields) == 3 && key.MatchString(fields[2]):
		r.pool = fields[2]
	default:
		return restoreScope{}, false
	}
	return r, true
}

func (c *Console) validateRestoreScope(scope restoreScope) error {
	rows, err := c.db.Query("SELECT host FROM plans WHERE id=?", scope.job)
	if err != nil {
		return err
	}
	if len(rows) != 1 {
		return problem("恢复任务不存在")
	}
	switch scope.kind {
	case "primary":
		if _, ok := c.store.Primaries[scope.pool]; !ok && scope.pool != "default" {
			return problem("主池未登记")
		}
	case "replica":
		rows, err = c.db.Query("SELECT 1 FROM replicas WHERE id=? AND job=?", scope.pool, scope.job)
		if err != nil {
			return err
		}
		if len(rows) != 1 {
			return problem("复制任务与授权任务不匹配")
		}
	}
	return nil
}

// Check the actual version location, not the current plan's default pool.
// No location row means the built-in primary pool.
const primaryScopeSQL = ` (? IN ('*',p.host,'job:'||r.job,
 'primary:'||r.job||':'||coalesce((SELECT name FROM primary_locations WHERE id=r.id),'default'))) `

const deliveryScopeSQL = `(?='*' OR host=? OR EXISTS(
 SELECT 1 FROM runs r JOIN plans p ON p.id=r.job WHERE r.id=deliveries.origin AND ` + primaryScopeSQL + `))`

// Pin the replica task ID, which also fixes the pool identity. A replacement
// replica with the same target label requires a fresh grant.
const replicaScopeSQL = ` IN ('*',p.host,'job:'||r.job,'replica:'||r.job||':'||r.id) `

func (c *Console) restoreHost(s session) (string, error) {
	if r, ok := resourceScope(s.Scope); ok {
		if r.kind == "replica" {
			return "", nil
		}
		rows, e := c.db.Query("SELECT host FROM plans WHERE id=?", r.job)
		if e != nil || len(rows) == 0 {
			return "", e
		}
		return rows[0][0], nil
	}
	return s.Scope, nil
}
