package console

import "encoding/json"

// New primary grants carry an explicit role. Older jobs used the account
// revision alone for the primary grant and revision:role for extra grants.
func (s session) archiveRevision() string {
	if s.secondary {
		return s.workRevision()
	}
	return s.revision + "::" + s.Role
}

// Keep reports readable while a destination is unavailable. An explicit
// change to its grant takes effect on the next request.
func (c *Console) archiveAccess(s session) string {
	a := struct {
		Role, Legacy string
		Denied       []string
	}{Role: s.Role}
	if !s.secondary {
		a.Legacy = s.revision
	}
	for id, d := range c.destinations {
		if !d.Isolated || d.Host != "" || d.Original != "" || !s.destinationGrant(d.Allow) {
			a.Denied = append(a.Denied, id)
		}
	}
	raw, _ := json.Marshal(a)
	return string(raw)
}

// ?1 is the requested key or page cursor. Apply visibility before grouping,
// counting and pagination, including retry chains that change destination.
const archiveOwner = ` z.actor=?2 AND (
 (instr(z.revision,':')=0 AND z.revision<>'' AND z.revision=json_extract(?4,'$.Legacy'))
 OR (instr(z.revision,':')>0 AND ltrim(substr(z.revision,instr(z.revision,':')),':')=json_extract(?4,'$.Role'))
) AND z.destination NOT IN (SELECT value FROM json_each(?4,'$.Denied') WHERE value IS NOT NULL) `

const archiveVisible = archiveOwner + ` AND (?3='*' OR p.host=?3) `

// A retry can use a different destination. Only link to a parent whose
// report is still visible, even when the current attempt is accessible.
const archiveParent = `(SELECT z.id FROM replica_restores z JOIN copies c ON c.id=z.copy
 JOIN replicas r ON r.id=c.replica JOIN plans p ON p.id=r.job
 WHERE z.id=t.parent AND ` + archiveVisible + `)`
