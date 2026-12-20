package backup

import "testing"

func TestArchiveBudgetBoundaries(t *testing.T) {
	v := Volume{Status: "ok", Total: 100000, Free: 20000, Inodes: 100, FreeInodes: 10}
	scope := ArchiveScope{Entries: 1, Files: 1, Bytes: 6807}
	b, e := archiveBudget(v, scope)
	if e != nil || b.Estimate != 14999 || b.Inodes != 2 {
		t.Fatal(b, e)
	}
	scope.Bytes++
	if _, e = archiveBudget(v, scope); e != ErrArchiveSpace {
		t.Fatal(e)
	}
	scope.Bytes = 0
	v.FreeInodes = 7
	if _, e = archiveBudget(v, scope); e != ErrArchiveSpace {
		t.Fatal(e)
	}
	v.FreeInodes = 8
	v.Status = "warning"
	if b, e = archiveBudget(v, scope); e != nil || !b.Warning {
		t.Fatal(b, e)
	}
}
