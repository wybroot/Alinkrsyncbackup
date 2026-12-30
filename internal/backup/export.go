package backup

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

type Batch struct {
	ID, Database, Exported, Tool string
	Windows                      string `json:",omitempty"`
	ManifestSHA256               string `json:",omitempty"`
	VM                           string `json:",omitempty"`
}
type exportManifest struct {
	Batch
	Files []exportFile
}
type exportFile struct {
	Name   string
	Bytes  int64
	SHA256 string
}

var (
	ErrIncomplete = errors.New("导出批次未完成或清单无效")
	ErrExpired    = errors.New("导出时间超出最近 26 小时")
	ErrDuplicate  = errors.New("重复批次或数据时间没有更新")
	ErrMismatch   = errors.New("导出文件数量、大小或摘要不符")
)

// time.Parse also accepts a single-digit hour, comma fractions and
// offsets such as +00:60. Reject these before they can advance freshness.
var exportTimestamp = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]+)?(Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])$`)

// ParseTimestamp accepts the canonical RFC3339 forms used in signed catalog
// and export records. time.Parse alone also accepts offsets such as +00:60.
func ParseTimestamp(value string) (time.Time, error) {
	if !exportTimestamp.MatchString(value) {
		return time.Time{}, errors.New("invalid RFC3339 timestamp")
	}
	return time.Parse(time.RFC3339Nano, value)
}

// Validate the staged copy, never reopen a mutable business source.
func (s *Store) checkExport(tree, job string, entries []Entry, now time.Time) (*Batch, error) {
	files := map[string]Entry{}
	for _, e := range entries {
		if e.Mode&unix.S_IFMT != unix.S_IFREG {
			return nil, ErrIncomplete
		}
		files[string(e.Path)] = e
	}
	info, ok := files["ready.json"]
	if !ok || info.Size > 4<<20 {
		return nil, ErrIncomplete
	}
	data, err := readRegular(filepath.Join(tree, "ready.json"))
	if err != nil || digest(data) != info.SHA256 {
		return nil, ErrIncomplete
	}
	var m exportManifest
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&m) != nil || dec.Decode(new(any)) != io.EOF || m.Windows != "" || m.VM != "" || m.ManifestSHA256 != "" || len(m.Files) == 0 || !jobPattern.MatchString(m.ID) || strings.TrimSpace(m.Database) == "" || strings.TrimSpace(m.Tool) == "" {
		return nil, ErrIncomplete
	}
	t, err := ParseTimestamp(m.Exported)
	if err != nil {
		return nil, ErrIncomplete
	}
	if t.After(now) || now.Sub(t) > 26*time.Hour {
		return nil, ErrExpired
	}
	delete(files, "ready.json")
	for _, file := range m.Files {
		e, ok := files[file.Name]
		if !ok || e.Size == 0 || e.Size != file.Bytes || e.SHA256 != file.SHA256 {
			return nil, ErrMismatch
		}
		delete(files, file.Name)
	}
	if len(files) != 0 {
		return nil, ErrMismatch
	}
	return s.freshBatch(job, m.Batch, t)
}

func (s *Store) freshBatch(job string, m Batch, t time.Time) (*Batch, error) {
	rows, err := s.db.Query("SELECT batch,exported FROM batches WHERE job=? ORDER BY exported DESC LIMIT 1", job)
	if err != nil {
		return nil, err
	}
	m.Exported = t.UTC().Format("2006-01-02T15:04:05.000000000Z")
	if len(rows) > 0 && rows[0][1] >= m.Exported {
		return nil, ErrDuplicate
	}
	rows, err = s.db.Query("SELECT 1 FROM batches WHERE job=? AND batch=?", job, m.ID)
	if err != nil {
		return nil, err
	}
	if len(rows) > 0 {
		return nil, ErrDuplicate
	}
	return &m, nil
}
