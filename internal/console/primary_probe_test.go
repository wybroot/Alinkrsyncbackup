package console

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrimaryProbe(t *testing.T) {
	f := setupWithPrimary(t, "cold")
	a := f.login(t, "boss", "admin", "")
	op := f.login(t, "ops", "operator", "web")
	route := "primaries/cold/probe"
	op.call(t, "POST", route, "{}", 403)
	a.call(t, "POST", "primaries/unknown/probe", "{}", 403)
	root := f.c.store.Primaries["cold"].Root
	path := filepath.Join(root, "work", "keep")
	must(t, os.WriteFile(path, []byte("keep"), 0600))
	data := a.call(t, "POST", route, "{}", 200)
	for _, field := range []string{"Cleaned", "ReadBack", "Written", "Identity", "HardLink"} {
		if !strings.Contains(data, `"`+field+`":true`) {
			t.Fatal(data)
		}
	}
	entries, e := os.ReadDir(filepath.Dir(path))
	must(t, e)
	if len(entries) != 1 || entries[0].Name() != "keep" {
		t.Fatal(entries)
	}
	if strings.Contains(op.call(t, "GET", "dashboard", "", 200), "primaryChecks") {
		t.Fatal("probe exposed")
	}
	if !strings.Contains(a.call(t, "GET", "dashboard", "", 200), "检测通过") {
		t.Fatal("missing probe result")
	}
	must(t, os.Rename(root, root+".offline"))
	bad := a.call(t, "POST", route, "{}", 200)
	if strings.Contains(bad, root) || !strings.Contains(bad, `"Written":false`) {
		t.Fatal(bad)
	}
	if !strings.Contains(a.call(t, "POST", "primaries/default/probe", "{}", 200), "检测通过") {
		t.Fatal("unrelated probe blocked")
	}
	must(t, os.Rename(root+".offline", root))
}
