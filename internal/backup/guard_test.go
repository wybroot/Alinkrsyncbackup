package backup

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestChangeWarning(t *testing.T) {
	old := make([]Entry, 100)
	for i := range old {
		old[i] = Entry{Path: []byte(fmt.Sprint(i)), SHA256: "old"}
	}
	for _, x := range []struct {
		n, changed  int
		warn, block bool
	}{{70, 0, false, false}, {69, 0, true, true}, {100, 79, false, false}, {100, 80, true, false}, {0, 0, true, true}} {
		entries := append([]Entry{}, old[:x.n]...)
		for i := 0; i < x.changed; i++ {
			entries[i].SHA256 = "new"
		}
		m, b := changeWarning(old, entries, true)
		if (m != "") != x.warn || b != x.block {
			t.Fatal(x, m, b)
		}
	}
}
func TestGuardRewrite(t *testing.T) {
	s, src := setup(t)
	write := func(content string) {
		for i := 0; i < 100; i++ {
			must(t, os.WriteFile(filepath.Join(src, fmt.Sprint(i)), []byte(content), 0600))
		}
	}
	write("original")
	v := save(t, s, src)
	write("changed files")
	save(t, s, src)
	plan, e := Plan(s.db, v.Job, Policy{Zone: "UTC", Enabled: true}, time.Now())
	must(t, e)
	if len(plan.Versions) != 2 || plan.Versions[1].Candidate {
		t.Fatal(plan)
	}
	rows, e := s.db.Query("SELECT id FROM protection JOIN version_guards USING(id) WHERE locked=1 AND warning<>''")
	must(t, e)
	if len(rows) != 1 || rows[0][0] != v.ID {
		t.Fatal(rows)
	}
	for i := 0; i < 50; i++ {
		must(t, os.Remove(filepath.Join(src, fmt.Sprint(i))))
	}
	if _, e = s.Backup(t.Context(), v.Job, Source{Local: src}); e == nil {
		t.Fatal("published after mass deletion")
	}
	rows, e = s.db.Query("SELECT id FROM protection JOIN version_guards USING(id) WHERE locked=1 AND warning<>''")
	must(t, e)
	if len(rows) != 2 {
		t.Fatal(rows)
	}
}
