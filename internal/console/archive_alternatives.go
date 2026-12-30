package console

import (
	"alinkbackup/internal/backup"
	"fmt"
)

type archiveAlternatives struct {
	Copy, Name, Pool, Origin, Time, Bytes string
	Destinations                          []string
	Items                                 []record
}

// The reference can be offline or undergoing a recheck. It only identifies
// a previously published version; the selected pool supplies all payloads.
func (c *Console) archiveAlternatives(s session, id string) (archiveAlternatives, error) {
	v := archiveAlternatives{Destinations: c.archiveDestinations(s)}
	if len(v.Destinations) == 0 {
		return v, problem("未授权本地隔离恢复目录")
	}
	rows, err := c.db.Query(`SELECT c.id,p.name,r.target,c.origin,c.data_time,c.bytes,r.job,c.digest,r.pool
 FROM copies c JOIN replicas r ON r.id=c.replica JOIN plans p ON p.id=r.job
 WHERE c.id=? AND c.checked>0 AND ? `+replicaScopeSQL+`
 AND c.state IN ('succeeded','failed','queued','running')
 AND NOT EXISTS(SELECT 1 FROM replica_differences d WHERE d.id=c.id)`, id, s.Scope)
	if err != nil {
		return v, err
	}
	if len(rows) != 1 || rows[0][0] != id {
		return v, problem("无法核对原副本的版本或来源授权")
	}
	ref := rows[0]
	v.Copy, v.Name, v.Pool, v.Origin, v.Time, v.Bytes = id, ref[1], ref[2], ref[3], ref[4], ref[5]
	when, err := backup.ParseTimestamp(v.Time)
	if err != nil {
		return v, problem("原副本数据时间无效，请核对复制记录")
	}
	bindings, err := targetBindings(c.targets)
	if err != nil {
		return v, err
	}
	items, err := c.records("id pool checked warningSince busy time",
		`SELECT c.id,r.target,c.checked,(SELECT opened FROM readback_warnings WHERE copy=c.id),
 EXISTS(SELECT 1 FROM replica_restores z WHERE z.copy=c.id AND z.state IN ('queued','running')),c.data_time`+archiveCandidates+`
 AND r.job=? AND c.origin=? AND c.digest=? AND c.bytes=? AND r.pool<>?
 ORDER BY c.checked DESC,c.id DESC`, s.Scope, bindings, ref[6], ref[3], ref[7], ref[5], ref[8])
	if err != nil {
		return v, err
	}
	// Each pool can record the same instant with a different UTC offset.
	// Compare full precision, as the signed replica check does.
	v.Items = items[:0]
	for _, item := range items {
		at, err := backup.ParseTimestamp(item["time"])
		if err == nil && at.Equal(when) {
			delete(item, "time")
			v.Items = append(v.Items, item)
		}
	}
	return v, nil
}

func (c *Console) validateAlternative(s session, reference string, p archivePreview) error {
	v, err := c.archiveAlternatives(s, reference)
	if err != nil {
		return err
	}
	for _, item := range v.Items {
		if item["id"] == p.Copy && item["busy"] == "0" && item["warningSince"] == "" && p.Origin == v.Origin {
			return nil
		}
	}
	return problem(fmt.Sprintf("副本 #%s 不再符合替代恢复条件，请刷新同版本副本", p.Copy))
}
