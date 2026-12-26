package backup

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type PlanOptions struct {
	Primary               string
	Exclude               []string
	RsyncKiB, BackupHours int
}

func (s *Store) ValidatePlan(src Source, o PlanOptions) error {
	if o.Primary != "" && s.root(o.Primary) == "" {
		return errors.New("主池未登记")
	}
	if o.RsyncKiB < 0 || o.RsyncKiB > 1048576 || o.BackupHours < 0 || o.BackupHours > 168 {
		return errors.New("任务速率或超时超出范围")
	}
	if len(o.Exclude) > 0 && (src.Windows != "" || src.SMB != "" || src.Export || src.Database != nil || src.VM != "") {
		return errors.New("只有普通文件目录可以设置排除规则")
	}
	if len(o.Exclude) > 64 {
		return errors.New("最多设置 64 条排除规则")
	}
	for _, pattern := range o.Exclude {
		if pattern == "" || len(pattern) > 256 || !utf8.ValidString(pattern) || strings.TrimSpace(pattern) != pattern || strings.ContainsAny(pattern, "\r\n\x00") || strings.HasPrefix(pattern, "+ ") || strings.HasPrefix(pattern, "- ") || pattern == "!" || strings.Contains("/"+pattern+"/", "/../") {
			return errors.New("无效排除规则，请填写单行 rsync 排除模式")
		}
	}
	return nil
}

func (o PlanOptions) flags() []string {
	var flags []string
	for _, p := range o.Exclude {
		flags = append(flags, "--exclude="+p)
	}
	return flags
}

func (s *Store) BackupOptions(ctx context.Context, job string, src Source, o PlanOptions) (Version, error) {
	if o.BackupHours > 0 && o.BackupHours <= 168 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(o.BackupHours)*time.Hour)
		defer cancel()
	}
	return s.BackupPlan(WithBandwidth(ctx, o.RsyncKiB), job, src, newID(), o)
}

// Bound diagnostic output independently of the size of the source tree.
// rsync escapes control and non-ASCII bytes as \#ooo in the C locale.
type RuleSample struct {
	Included, Excluded []string
	Truncated          bool
}

var octalEscape = regexp.MustCompile(`\\#([0-3][0-7]{2})`)

func samplePath(s string) string {
	v := octalEscape.ReplaceAllStringFunc(s, func(x string) string {
		n, _ := strconv.ParseUint(x[2:], 8, 8)
		if n < 32 || n == 127 {
			return x
		}
		return string([]byte{byte(n)})
	})
	if !utf8.ValidString(v) {
		return s
	}
	return v
}

func (s *Store) SampleRules(ctx context.Context, src Source, o PlanOptions) (RuleSample, error) {
	var out RuleSample
	if src.Local == "" || src.Export || src.Database != nil || src.Windows != "" || src.VM != "" {
		return out, errors.New("样本预览仅支持本机普通文件来源")
	}
	if err := s.ValidatePlan(src, o); err != nil {
		return out, err
	}
	source, _, err := s.source(src)
	if err != nil {
		return out, err
	}
	if err = s.checkPrimary(o.Primary); err != nil {
		return out, err
	}
	args := []string{"-rln", "--one-file-system", "--debug=FILTER", "--out-format=ENTRY:%n"}
	args = append(args, o.flags()...)
	args = append(args, "--", source, filepath.Join(s.root(o.Primary), "work", "preview-"+newID())+"/")
	log := sampleWriter{sample: &out}
	if err = runRsync(ctx, args, &log); err != nil {
		return out, errors.New("预览失败，请检查来源权限或缩小范围")
	}
	if len(log.pending) > 0 || log.skipping {
		out.Truncated = true
	}
	return out, nil
}

// FILTER can print thousands of exclusions before the first included name.
// Keep independent quotas and only buffer one incomplete diagnostic line.
type sampleWriter struct {
	sample   *RuleSample
	pending  []byte
	skipping bool
}

func (w *sampleWriter) Write(buf []byte) (int, error) {
	size := len(buf)
	for len(buf) > 0 {
		if len(w.sample.Included) >= 10 && len(w.sample.Excluded) >= 10 && w.sample.Truncated {
			break
		}
		n := bytes.IndexByte(buf, '\n')
		done := n >= 0
		if !done {
			n = len(buf)
		}
		if len(w.pending)+n > 16384 {
			w.skipping = true
			w.sample.Truncated = true
		}
		if !w.skipping {
			w.pending = append(w.pending, buf[:n]...)
		}
		if !done {
			break
		}
		if !w.skipping {
			w.line(string(w.pending))
		}
		w.pending = w.pending[:0]
		w.skipping = false
		buf = buf[n+1:]
	}
	return size, nil
}

func (w *sampleWriter) line(line string) {
	if line == "ENTRY:./" {
		return
	}
	group := &w.sample.Included
	path, entry := strings.CutPrefix(line, "ENTRY:")
	if !entry {
		text, ok := strings.CutPrefix(line, "[sender] hiding ")
		if !ok {
			return
		}
		_, text, ok = strings.Cut(text, " ")
		if !ok {
			return
		}
		path, _, ok = strings.Cut(text, " because of pattern ")
		if !ok {
			return
		}
		group = &w.sample.Excluded
	}
	if len(*group) >= 10 {
		w.sample.Truncated = true
		return
	}
	*group = append(*group, samplePath(path))
}
