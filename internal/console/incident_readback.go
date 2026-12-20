package console

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
)

// The per-file audit and the shared warning are committed together. Never
// copy paths, credentials or the contents of a personal report to the incident.
func (c *Console) raiseFileWarning(p archivePreview) error {
	if err := c.db.Exec("INSERT OR IGNORE INTO incidents(job,kind,opened) VALUES(?,?,unixepoch())", p.version.Job, "readback-"+p.Copy); err != nil {
		return err
	}
	return c.db.Exec(`INSERT INTO incident_events(incident,at,actor,action)
 SELECT w.incident,unixepoch(),'@system','single-read' FROM readback_warnings w WHERE w.copy=?
 AND NOT EXISTS(SELECT 1 FROM incident_events WHERE incident=w.incident AND action='single-read')`, p.Copy)
}

// Resolve the copy through both the incident kind and its job. The revision
// includes the attempt count, so an old retry cannot resubmit after a failure.
func (c *Console) incidentCopy(s session, id string) (record, error) {
	if s.Role != "admin" {
		return nil, problem("仅管理员可从告警处理副本")
	}
	rows, err := c.records("copy target origin dataTime bytes checked state phase attempts enabled closed revision busy",
		`SELECT c.id,r.target,c.origin,c.data_time,c.bytes,c.checked,c.state,c.phase,c.attempts,r.enabled,i.closed,
 (SELECT max(seq) FROM incident_events WHERE incident=i.id),
 EXISTS(SELECT 1 FROM archive_checks WHERE copy=c.id AND state IN ('queued','running','canceling'))
 OR EXISTS(SELECT 1 FROM replica_restores WHERE copy=c.id AND state IN ('queued','running'))
 OR EXISTS(SELECT 1 FROM replica_cleanup WHERE copy=c.id AND state IN ('waiting','deleting'))
 FROM incidents i JOIN copies c ON c.id=CAST(substr(i.kind,10) AS INTEGER) AND i.kind='readback-'||c.id
 JOIN replicas r ON r.id=c.replica AND r.job=i.job JOIN plans p ON p.id=r.job
 WHERE i.id=? AND (?='*' OR p.host=?)`, id, s.Scope, s.Scope)
	if err != nil || len(rows) != 1 {
		return nil, err
	}
	row := rows[0]
	if row["closed"] == "" && row["busy"] == "0" && row["enabled"] == "1" && row["checked"] != "0" && (row["state"] == "succeeded" || row["state"] == "failed") {
		raw, _ := json.Marshal([]any{id, row})
		row["token"] = fmt.Sprintf("%x", sha256.Sum256(raw))
	}
	return row, nil
}

func (c *Console) recheckIncident(s session, id, key string) error {
	if _, err := incidentNumber(id); err != nil {
		return err
	}
	row, err := c.incidentCopy(s, id)
	if err != nil {
		return err
	}
	if key == "" || row["token"] != key {
		return problem("告警或副本状态已变化，请刷新后核对")
	}
	op := "verify"
	if row["state"] == "failed" {
		op = "retry"
	}
	if err = c.copyAction(s, row["copy"], op, action{}); err != nil {
		return err
	}
	return c.db.Exec("INSERT INTO incident_events(incident,at,actor,action) VALUES(?,unixepoch(),?,'recheck')", id, s.Name)
}
