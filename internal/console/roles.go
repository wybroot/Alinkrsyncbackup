package console

import (
	"sort"
	"strings"
)

type roleGrant struct{ Role, Scope string }

// Keep each role's source scope independent. An authenticated session has
// exactly one active grant, even for an account with multiple roles.
func (c *Console) validateGrant(g roleGrant) error {
	switch g.Role {
	case "admin", "auditor":
		if g.Scope != "*" {
			return problem("管理员和审计员须使用全部来源")
		}
	case "operator", "restorer":
		if r, ok := resourceScope(g.Scope); ok && g.Role == "restorer" {
			return validateRestoreScope(c.db, c.store.Config, r)
		}
		if g.Scope != "*" {
			src, ok := c.sources[g.Scope]
			if !ok {
				return problem("请选择已登记的来源")
			}
			rows, err := c.db.Query("SELECT 1 FROM hosts WHERE id=? AND fingerprint=?", g.Scope, fingerprint(src))
			if err != nil {
				return err
			}
			if len(rows) != 1 {
				return problem("来源未登记或配置已变更")
			}
		}
	default:
		return problem("角色无效")
	}
	return nil
}

func (c *Console) validateGrants(in accountInput) (string, error) {
	grants := append([]roleGrant{{in.Role, in.Scope}}, in.Additional...)
	if len(grants) > 4 {
		return "", problem("角色数超出范围")
	}
	var extra []string
	seen := map[string]bool{}
	for i, g := range grants {
		if seen[g.Role] {
			return "", problem("每个角色只能设置一次")
		}
		seen[g.Role] = true
		if err := c.validateGrant(g); err != nil {
			return "", err
		}
		if i > 0 {
			extra = append(extra, g.Role+":"+g.Scope)
		}
	}
	sort.Strings(extra)
	return strings.Join(extra, ","), nil
}

// Revision tokens in queued work bind the active role at submission time.
// Existing single-role rows contain only the account revision.
func (s session) workRevision() string {
	if s.secondary {
		return s.revision + ":" + s.Role
	}
	return s.revision
}

func (c *Console) workSession(name, binding string) (session, error) {
	rev, role, tagged := strings.Cut(binding, ":")
	secondary := tagged && !strings.HasPrefix(role, ":")
	role = strings.TrimPrefix(role, ":")
	if rev == "" || tagged && role == "" {
		return session{}, errArchiveChanged
	}
	rows, err := c.accountGrant(name, rev, role)
	if err != nil {
		return session{}, err
	}
	if len(rows) != 1 || secondary != (rows[0][2] == "1") {
		return session{}, errArchiveChanged
	}
	return session{Name: name, Role: rows[0][0], Scope: rows[0][1], revision: rev, secondary: secondary}, nil
}

func (c *Console) accountGrant(name, revision, role string) ([][]string, error) {
	return c.db.Query(`SELECT role,scope,0 FROM accounts WHERE name=? AND revision=? AND role!='disabled' AND (?='' OR role=?)
 UNION ALL SELECT g.role,g.scope,1 FROM account_grants g JOIN accounts a ON a.name=g.name
 WHERE a.name=? AND a.revision=? AND a.role!='disabled' AND g.role=?`, name, revision, role, role, name, revision, role)
}
