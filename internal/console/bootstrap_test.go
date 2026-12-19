package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstalledAdminAndPlan(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "source")
	must(t, os.Mkdir(source, 0700))
	must(t, os.WriteFile(filepath.Join(source, "合同.txt"), []byte("hello"), 0600))
	opts := Setup{Home: filepath.Join(root, "instance"), Source: source, Admin: "owner", Port: 18888}
	result, err := opts.Install(t.Context(), "temporary-passphrase")
	must(t, err)
	if _, err = opts.Install(t.Context(), "changed-password"); err == nil {
		t.Fatal("existing instance replaced")
	}
	state := filepath.Join(opts.Home, "state")
	store, err := backup.Open(state)
	must(t, err)
	defer store.Close()
	c, err := Open(t.Context(), state, filepath.Join(opts.Home, "sources.json"), store)
	must(t, err)
	defer c.Close()
	must(t, c.ConfigureDestinations(filepath.Join(opts.Home, "destinations.json")))
	f := &fixture{c: c, handler: c.Handler()}
	a := &client{f: f, key: token()}
	a.call(t, "POST", "sessions", `{"Name":"owner","Password":"temporary-passphrase"}`, 200)
	view := a.call(t, "GET", "dashboard", "", 200)
	if !strings.Contains(view, `"due":"0"`) || !strings.Contains(view, result.Plan) || !strings.Contains(view, "sandbox") {
		t.Fatal(view)
	}
	id := a.post(t, "jobs/"+result.Plan+"/runs", "{}")
	_, err = c.runOne(t.Context())
	must(t, err)
	_, _, err = store.Verify(t.Context(), id)
	must(t, err)
	live := filepath.Join(source, "合同.txt")
	must(t, os.WriteFile(live, []byte("changed"), 0600))
	input := `{"Version":"` + id + `","Target":"sandbox"}`
	var preview struct{ ID string }
	must(t, json.Unmarshal([]byte(a.call(t, "POST", "restores/preview", input, 200)), &preview))
	if preview.ID == "" {
		t.Fatal("missing restore preview")
	}
	a.call(t, "POST", "restores/apply", `{"ID":"`+preview.ID+`","Confirm":"sandbox"}`, 200)
	for path, want := range map[string]string{
		live: "changed",
		filepath.Join(opts.Home, "recovered", preview.ID, "合同.txt"): "hello",
	} {
		got, err := os.ReadFile(path)
		must(t, err)
		if string(got) != want {
			t.Fatalf("unexpected result in %s", path)
		}
	}
}
