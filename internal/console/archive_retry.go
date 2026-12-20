package console

import "encoding/json"

// Include the latest canceled attempt so a preview cannot be replayed after
// another session has submitted and then canceled its own retry.
func (c *Console) retrySource(s session, id string) (*archiveReportData, string, error) {
	parent, err := c.archiveReport(s, id)
	if err != nil {
		return nil, "", err
	}
	if !parent.RetryAvailable {
		return nil, "", problem("原记录不可重试或已有后续任务，请刷新恢复详情")
	}
	raw, err := json.Marshal([]any{parent.Run["copy"], parent.Run["origin"], parent.Run["state"], parent.Scope, parent.NextRetry["id"]})
	return parent, string(raw), err
}

func (c *Console) validateRetry(s session, p archivePreview) error {
	if p.RetryOf == "" {
		return nil
	}
	parent, stamp, err := c.retrySource(s, p.RetryOf)
	if err != nil {
		return err
	}
	source := p.Copy
	if p.Reference != "" {
		source = p.Reference
	}
	if stamp != p.retryStamp || source != parent.Run["copy"] || p.Origin != parent.Run["origin"] {
		return problem("原恢复任务或范围已变化，请重新预览")
	}
	return nil
}
