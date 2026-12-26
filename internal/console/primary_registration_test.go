package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestRegisterPrimaryConfig(t *testing.T) {
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	state := path("state")
	must(t, backup.Init(state, path("pool")))
	for _, name := range []string{"source", "replica", "restore", "work"} {
		must(t, os.Mkdir(path(name), 0700))
	}
	config := func(name string, v any) string {
		raw, e := json.Marshal(v)
		must(t, e)
		must(t, os.WriteFile(path(name), raw, 0600))
		return path(name)
	}
	sources := config("sources.json", map[string]backup.Source{"docs": {Local: path("source")}})
	targets := config("targets.json", map[string]backup.Target{"copy": {Driver: "local", Root: path("replica")}})
	dest := config("destinations.json", map[string]backup.Destination{"isolated": {Root: path("restore"), Work: path("work"), Isolated: true, Allow: []string{"reader"}}})
	register := func(root string) error { return RegisterPrimary(state, "cold", root, sources, targets, "", dest) }
	for _, parent := range []string{"source", "replica", "restore", "work"} {
		root := path(parent + "/cold")
		if err := register(root); err == nil {
			t.Fatal("overlap", parent)
		}
		if _, err := os.Stat(root); !os.IsNotExist(err) {
			t.Fatal("created conflicting directory", root)
		}
	}
	must(t, register(path("cold")))
	store, err := backup.Open(state)
	must(t, err)
	defer store.Close()
	if store.Primaries["cold"].Root != path("cold") {
		t.Fatal("registration missing")
	}
}
