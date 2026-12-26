package console

import (
	"alinkbackup/internal/backup"
	"alinkbackup/internal/catalog"
	"context"
	"path/filepath"
	"sort"
	"strings"
)

// Resource scopes use a separator forbidden in source IDs. An older server
// that only understands source scopes therefore cannot broaden a grant.
type restoreScope struct{ kind, job, pool string }

func (r restoreScope) supports(role string) bool {
	return role == "restorer" || (role == "operator" && r.kind == "job")
}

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

func validateResourceScope(db *catalog.DB, cfg backup.Config, scope restoreScope) error {
	rows, err := db.Query("SELECT host FROM plans WHERE id=?", scope.job)
	if err != nil {
		return err
	}
	if len(rows) != 1 {
		return problem("授权任务不存在")
	}
	switch scope.kind {
	case "primary":
		if _, ok := cfg.Primaries[scope.pool]; !ok && scope.pool != "default" {
			return problem("主池未登记")
		}
	case "replica":
		rows, err = db.Query("SELECT 1 FROM replicas WHERE id=? AND job=?", scope.pool, scope.job)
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

func (c *Console) scopeHost(s session) (string, error) {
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

type RestoreScopeOption struct{ Job, Host, Name, Scope, Target string }

// RestoreScopes lists stable CLI grant values without locking a storage pool
// or migrating the live control database.
func RestoreScopes(ctx context.Context, state string) ([]RestoreScopeOption, error) {
	cfg, err := backup.RecoveryConfig(filepath.Join(state, "config.json"), "")
	if err != nil {
		return nil, err
	}
	var names []string
	for name := range cfg.Primaries {
		names = append(names, name)
	}
	sort.Strings(names)
	names = append([]string{"default"}, names...)
	out := []RestoreScopeOption{}
	err = catalog.ReadOnly(ctx, filepath.Join(state, "catalog.db"), func(db *catalog.DB) error {
		tables, e := db.Query("SELECT 1 FROM sqlite_master WHERE type='table' AND name='plans'")
		if e != nil || len(tables) == 0 {
			return e
		}
		rows, e := db.Query(`SELECT p.id,p.host,p.name,r.id,r.target FROM plans p LEFT JOIN replicas r ON r.job=p.id ORDER BY p.id,r.target,r.id`)
		if e != nil {
			return e
		}
		prev := ""
		for _, row := range rows {
			if err := ctx.Err(); err != nil {
				return err
			}
			job := row[0]
			option := RestoreScopeOption{Job: job, Host: row[1], Name: row[2]}
			if job != prev {
				option.Scope = "job:" + job
				out = append(out, option)
				for _, name := range names {
					option.Scope = "primary:" + job + ":" + name
					option.Target = name
					out = append(out, option)
				}
				prev = job
			}
			if row[3] != "" {
				option.Scope = "replica:" + job + ":" + row[3]
				option.Target = row[4]
				out = append(out, option)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
