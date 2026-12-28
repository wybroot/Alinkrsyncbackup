package console

import (
	"alinkbackup/internal/backup"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWebPoolRegistrationAndCopy(t *testing.T) {
	f := setup(t)
	c := f.c
	target := backup.Target{Driver: "local", Root: t.TempDir()}
	config := filepath.Join(t.TempDir(), "targets.json")
	raw, err := json.Marshal(map[string]backup.Target{"vault": target})
	must(t, err)
	must(t, os.WriteFile(config, raw, 0600))
	must(t, c.ConfigureTargets(config))
	a := f.login(t, "boss", "admin", "")
	op := f.login(t, "ops", "operator", "web")
	a.post(t, "hosts", `{"Host":"web","Name":"文档"}`)
	register := "targets/vault/register"
	view := a.call(t, "GET", "dashboard", "", 200)
	if strings.Contains(view, target.Root) || !strings.Contains(view, target.Fingerprint()) || !strings.Contains(view, "待登记") {
		t.Fatal(view)
	}
	payload := `{"Target":"vault","Name":"本地二号","Token":"` + target.Fingerprint() + `"}`
	op.call(t, "POST", register, payload, 403)
	a.call(t, "POST", register, "{}", 409)
	file := filepath.Join(target.Root, "unrelated")
	must(t, os.WriteFile(file, []byte("keep"), 0600))
	a.call(t, "POST", register, payload, 409)
	must(t, os.Remove(file))
	a.call(t, "POST", register, payload, 200)
	a.call(t, "POST", register, payload, 409)
	registered := c.targets["vault"]
	if !c.selectable("vault") || registered.ID == "" || c.probes["vault"].Total == nil {
		t.Fatal(registered)
	}
	// Simulate the marker reaching the target just before a process crash.
	must(t, c.db.Exec("UPDATE web_pools SET ready=0 WHERE name='vault'"))
	// A matching ID in the config cannot complete an interrupted registration.
	alias, err := json.Marshal(map[string]backup.Target{"alias": registered})
	must(t, err)
	must(t, os.WriteFile(config, alias, 0600))
	if c.ConfigureTargets(config) == nil {
		t.Fatal("pending ID accepted under a different name")
	}
	known, err := json.Marshal(map[string]backup.Target{"vault": registered})
	must(t, err)
	must(t, os.WriteFile(config, known, 0600))
	must(t, c.ConfigureTargets(config))
	if c.targets["vault"].ID != "" {
		t.Fatal("configured ID made a pending pool ready")
	}
	a.call(t, "POST", "targets/vault/probe", "{}", 409)
	a.call(t, "POST", register, payload, 200)
	if c.targets["vault"] != registered {
		t.Fatal("identity changed")
	}
	must(t, c.ConfigureTargets(config))
	if c.targets["vault"] != registered {
		t.Fatal("explicit ID rejected after completed registration")
	}
	must(t, os.WriteFile(config, raw, 0600))
	must(t, c.ConfigureTargets(config))
	if c.targets["vault"] != registered || c.selectable("vault") || c.poolLabels["vault"] != "本地二号" {
		t.Fatal("reload")
	}
	plan := strings.TrimSuffix(planBody, "}") + `,"Target":"vault","Token":"` + registered.ID + `"}`
	a.call(t, "POST", "jobs", plan, 403)
	a.call(t, "POST", "targets/vault/probe", "{}", 200)
	op.call(t, "POST", "jobs", plan, 403)
	c.probeTimes["vault"] -= 901
	a.call(t, "POST", "jobs", plan, 403)
	rows, err := c.db.Query("SELECT id FROM plans")
	must(t, err)
	if len(rows) > 0 {
		t.Fatal("failed creation left partial plan")
	}
	a.call(t, "POST", "targets/vault/probe", "{}", 200)
	job := a.post(t, "jobs", plan)
	id := a.post(t, "jobs/"+job+"/runs", "{}")
	_, err = c.runOne(t.Context())
	must(t, err)
	must(t, os.RemoveAll(f.src))
	_, err = c.copyOne(t.Context())
	must(t, err)
	rows, err = c.db.Query("SELECT state FROM copies WHERE origin=?", id)
	must(t, err)
	if len(rows) != 1 || rows[0][0] != "succeeded" {
		t.Fatal(rows)
	}
	_, err = registered.ReadArchive(t.Context(), filepath.Join(f.state, "config.json"), id, "", false)
	must(t, err)
	// Changing the server-side path cannot silently redirect existing copies.
	target.Root = t.TempDir()
	raw, err = json.Marshal(map[string]backup.Target{"vault": target})
	must(t, err)
	must(t, os.WriteFile(config, raw, 0600))
	if c.ConfigureTargets(config) == nil {
		t.Fatal("accepted changed pool")
	}
}
