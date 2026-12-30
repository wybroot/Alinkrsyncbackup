package backup

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestTransferDiagnosticLimit(t *testing.T) {
	const size = 1 << 20
	var dst limitedError
	n, err := io.Copy(&dst, struct{ io.Reader }{strings.NewReader(strings.Repeat("x", size))})
	must(t, err)
	if n != size || dst.n > 4096 {
		t.Errorf("streamed %d, kept %d", n, dst.n)
	}
	var log limitedError
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", `head -c 1048576 /dev/zero >&2; echo 'Permission denied (publickey) private-sample' >&2; exit 30`)
	cmd.Stderr = &log
	var exit *exec.ExitError
	err = cmd.Run()
	if !errors.As(err, &exit) || exit.ExitCode() != 30 {
		t.Fatal(err)
	}
	failure := log.rsyncFailure(err)
	if log.n > 4096 || !errors.Is(failure, exit) || !strings.Contains(failure.Error(), "Permission denied (publickey") || strings.Contains(failure.Error(), "private-sample") {
		t.Errorf("subprocess retained %d bytes, error length %d", log.n, len(failure.Error()))
	}
}

func TestTransferDiagnosticBoundaries(t *testing.T) {
	exit := errors.New("exit status 30")
	// A truncated line must not be mistaken for a full quota diagnostic.
	prefix := "rsync: [receiver] "
	for _, size := range []int{4096, 8192, 65536} {
		line := prefix + strings.Repeat("x", size-len(prefix)-len(quotaSuffix)) + quotaSuffix
		for _, suffix := range []string{"", "\nother", " not a quota failure\n"} {
			var b limitedError
			for _, s := range []string{line[:size-10], line[size-10:], suffix} {
				_, err := io.WriteString(&b, s)
				must(t, err)
			}
			if got := errors.Is(b.rsyncFailure(exit), ErrQuota); got != (suffix != " not a quota failure\n") {
				t.Fatal(size, suffix, got)
			}
		}
	}
	var b limitedError
	b.missing = `File "/test/` + strings.Repeat("sub/", 100) + `sample" not found.`
	_, err := io.WriteString(&b, strings.Repeat("x", 3900)+b.missing+"\n"+strings.Repeat("y", 4092)+"Host key veri")
	must(t, err)
	_, err = io.WriteString(&b, "fication failed\n"+strings.Repeat("private-sample\n", 8192))
	must(t, err)
	if !b.hostKeyFailure() || !b.notFound || strings.Contains(b.rsyncFailure(exit).Error(), "private-sample") {
		t.Fatal("lost SFTP evidence or exposed filename")
	}
	for _, s := range transferMarkers {
		if len(s) > 64 {
			t.Fatal("increase diagnostic overlap for", s)
		}
	}
}

func TestTransferDiagnosticCatalog(t *testing.T) {
	s, src := setup(t)
	private := src + "-private-sample"
	must(t, os.Rename(src, private))
	s.Progress = func(stage string) {
		if stage == "估算传输容量" {
			must(t, os.Rename(private, src))
		}
	}
	v, err := s.Backup(t.Context(), "docs", Source{Local: private})
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 23 {
		t.Fatal("expected a missing source", err)
	}
	rows, e := s.db.Query("SELECT state,error FROM runs WHERE id=?", v.ID)
	must(t, e)
	if len(rows) != 1 || rows[0][0] != "failed" || !strings.Contains(rows[0][1], "change_dir") || strings.Contains(rows[0][1], "private-sample") || strings.Contains(err.Error(), "private-sample") {
		t.Fatal("missing diagnosis or leaked path")
	}
}
