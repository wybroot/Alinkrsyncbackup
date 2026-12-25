package console

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

const auditBatch = 1000

type auditPart struct {
	File   string
	Rows   int
	SHA256 string
}

type auditManifest struct {
	Format     string
	ID         string
	StartedUTC string
	Actor      string
	Role       string
	Filters    map[string]string
	Rows       int
	Parts      []auditPart
}

// Capture both high water marks in one statement, before adding our own
// audit event. Never hold a transaction or the console mutex across writes.
func (c *Console) beginAuditArchive(r *http.Request, q url.Values) (session, auditCeilings, auditManifest, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var end auditCeilings
	var m auditManifest
	s, ok := c.current(r)
	if !ok || r.Header.Get("X-CSRF-Token") != s.CSRF {
		return s, end, m, errReadRevoked
	}
	m = auditManifest{Format: "alink-audit-v1", ID: token(), StartedUTC: time.Now().UTC().Format(time.RFC3339Nano), Actor: s.Name, Role: s.Role, Filters: map[string]string{}, Parts: []auditPart{}}
	for key, values := range q {
		if len(values) != 1 {
			return s, end, m, errAuditFilter
		}
		switch key {
		case "actor", "action", "target", "outcome", "from", "until":
			if values[0] != "" {
				m.Filters[key] = values[0]
			}
		default:
			return s, end, m, errAuditFilter
		}
	}
	rows, err := c.db.Query("SELECT coalesce(max(seq),0),(SELECT coalesce(max(seq),0) FROM audit) FROM activity")
	if err != nil {
		return s, end, m, err
	}
	end = auditCeilings{rows[0][0], rows[0][1]}
	return s, end, m, audit(c.db, s.Name, "开始归档操作审计", m.ID)
}

func (c *Console) archivePage(r *http.Request, s session, q url.Values, end auditCeilings) ([]record, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	active, ok := c.current(r)
	if !ok || active != s {
		return nil, "", errReadRevoked
	}
	return c.auditPageThrough(s, q, auditBatch, &end)
}

func (c *Console) writeAuditArchive(w io.Writer, r *http.Request, s session, q url.Values, end auditCeilings, m *auditManifest) error {
	archive := zip.NewWriter(w)
	for {
		if err := r.Context().Err(); err != nil {
			return err
		}
		rows, next, err := c.archivePage(r, s, q, end)
		if err != nil {
			return err
		}
		if len(rows) > 0 {
			name := fmt.Sprintf("events-%06d.jsonl", len(m.Parts)+1)
			f, err := archive.Create(name)
			if err != nil {
				return err
			}
			sum := sha256.New()
			enc := json.NewEncoder(io.MultiWriter(f, sum))
			for _, row := range rows {
				if err := enc.Encode(row); err != nil {
					return err
				}
			}
			if err := archive.Flush(); err != nil {
				return err
			}
			m.Rows += len(rows)
			m.Parts = append(m.Parts, auditPart{name, len(rows), hex.EncodeToString(sum.Sum(nil))})
		}
		if next == "" {
			break
		}
		q.Set("before", next)
	}
	if err := r.Context().Err(); err != nil {
		return err
	}
	if !c.stillAuthorized(r, s) {
		return errReadRevoked
	}
	f, err := archive.Create("manifest.json")
	if err != nil {
		return err
	}
	if err = json.NewEncoder(f).Encode(m); err != nil {
		return err
	}
	return archive.Close()
}

type auditStream struct {
	w       http.ResponseWriter
	allowed func() bool
	started bool
}

func (a *auditStream) Write(buf []byte) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	if !a.allowed() {
		return 0, errReadRevoked
	}
	a.started = true
	return a.w.Write(buf)
}

func (c *Console) archiveAudit(w http.ResponseWriter, r *http.Request) {
	if !decode(w, r, &struct{}{}) {
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		fail(w, 400, errAuditFilter.Error())
		return
	}
	s, end, m, err := c.beginAuditArchive(r, q)
	stream := &auditStream{w: w, allowed: func() bool { return r.Context().Err() == nil && c.stillAuthorized(r, s) }}
	if err == nil {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(30 * time.Minute))
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", `attachment; filename="audit-`+m.ID+`.zip"`)
		sum := sha256.New()
		err = c.writeAuditArchive(io.MultiWriter(stream, sum), r, s, q, end, &m)
		status, target := "failed", m.ID
		if err == nil {
			status = "succeeded"
			target = fmt.Sprintf("%s · %d 条 · SHA-256 %x", m.ID, m.Rows, sum.Sum(nil))
		}
		c.mu.Lock()
		logErr := auditResult(c.db, s.Name, "归档操作审计", target, status)
		c.mu.Unlock()
		if logErr != nil {
			err = logErr
		}
	}
	switch {
	case err == nil:
		return
	case stream.started:
		// A normal HTTP EOF would let a browser save an incomplete ZIP as a success.
		panic(http.ErrAbortHandler)
	default:
		w.Header().Del("Content-Disposition")
		w.Header().Del("Content-Type")
		switch {
		case errors.Is(err, errReadRevoked):
			fail(w, 403, err.Error())
		case errors.Is(err, errAuditFilter):
			fail(w, 400, err.Error())
		default:
			internal(w, err)
		}
	}
}
