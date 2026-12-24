package backup

import (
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
	if err = s.checkPool(); err != nil {
		return out, err
	}
	args := []string{"-rln", "--one-file-system", "--debug=FILTER", "--out-format=ENTRY:%n"}
	args = append(args, o.flags()...)
	args = append(args, "--", source, filepath.Join(s.root(o.Primary), "work", "preview-"+newID())+"/")
	var log limitedError
	if err = runRsync(ctx, args, &log); err != nil {
		return out, errors.New("预览失败，请检查来源权限或缩小范围")
	}
	out.Truncated = log.Len() >= 4096
	lines := strings.Split(log.String(), "\n")
	for _, line := range lines[:len(lines)-1] {
		if line == "ENTRY:./" {
			continue
		}
		if path, ok := strings.CutPrefix(line, "ENTRY:"); ok {
			if len(out.Included) < 10 {
				out.Included = append(out.Included, samplePath(path))
			} else {
				out.Truncated = true
			}
		} else if strings.HasPrefix(line, "[sender] hiding ") {
			text := strings.TrimPrefix(line, "[sender] hiding ")
			_, text, _ = strings.Cut(text, " ")
			if len(out.Excluded) < 10 {
				out.Excluded = append(out.Excluded, samplePath(strings.SplitN(text, " because of pattern ", 2)[0]))
			} else {
				out.Truncated = true
			}
		}
	}
	return out, nil
}
