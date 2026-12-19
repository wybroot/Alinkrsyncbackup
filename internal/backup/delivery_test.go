package backup

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDelivery(t *testing.T) {
	s, src := setup(t)
	must(t, os.Mkdir(filepath.Join(src, "目录"), 0750))
	must(t, os.WriteFile(filepath.Join(src, "目录", "report"), []byte("A"), 0640))
	v := save(t, s, src)
	for _, policy := range []string{"skip", "rename", "replace"} {
		t.Run(policy, func(t *testing.T) {
			d := Destination{Root: t.TempDir(), Work: privateWork(t), Replace: []string{"boss"}}
			file := filepath.Join(d.Root, "keep")
			must(t, os.WriteFile(file, []byte("business"), 0600))
			must(t, os.WriteFile(filepath.Join(d.Root, "extra"), []byte("extra"), 0600))
			q := Delivery{ID: newID(), Target: "docs", Version: v.ID, Job: v.Job, Digest: v.Digest, Actor: "boss", Policy: policy, Expires: time.Now().Unix() + 600, Operation: "preview"}
			r, err := s.Deliver(t.Context(), d, q, nil)
			must(t, err)
			if r.Conflicts != 1 || r.Before == "" {
				t.Fatal(r)
			}
			q.Operation = "apply"
			q.Before = r.Before
			r, err = s.Deliver(t.Context(), d, q, nil)
			must(t, err)
			check := func(name, want string) {
				b, e := os.ReadFile(name)
				must(t, e)
				if string(b) != want {
					t.Fatal(name, string(b), want)
				}
			}
			check(filepath.Join(d.Root, "extra"), "extra")
			check(filepath.Join(d.Root, "目录", "report"), "A")
			if policy == "skip" && r.State != "partial" || policy != "skip" && r.State != "succeeded" {
				t.Fatal(r)
			}
			if policy == "rename" {
				check(file+".restored-"+q.ID, "keep")
			}
			if policy == "replace" {
				check(file, "keep")
				q.Operation = "rollback"
				_, err = s.Deliver(t.Context(), d, q, nil)
				must(t, err)
			}
			check(file, "business")
		})
	}
}
func TestDeliveryRefusesChanges(t *testing.T) {
	s, src := setup(t)
	v := save(t, s, src)
	d := Destination{Root: t.TempDir(), Work: privateWork(t), Replace: []string{"boss"}}
	path := filepath.Join(d.Root, "keep")
	must(t, os.WriteFile(path, []byte("old"), 0600))
	q := Delivery{ID: newID(), Target: "docs", Version: v.ID, Job: v.Job, Digest: v.Digest, Policy: "replace", Expires: time.Now().Unix() + 600, Operation: "preview"}
	run := func(wantOK bool) DeliveryReport {
		r, err := s.Deliver(t.Context(), d, q, nil)
		if (err == nil) != wantOK {
			t.Fatal(q.Operation, r, err)
		}
		return r
	}
	q.Before = run(true).Before
	must(t, os.WriteFile(path, []byte("changed"), 0600))
	q.Operation = "apply"
	run(false)
	q.Operation = "preview"
	q.Before = run(true).Before
	q.Operation = "apply"
	run(true)
	must(t, os.WriteFile(path, []byte("new"), 0600))
	q.Operation = "rollback"
	run(false)
	b, err := os.ReadFile(path)
	must(t, err)
	if string(b) != "new" {
		t.Fatal("overwrote newer data")
	}
	must(t, os.Remove(path))
	must(t, os.Symlink(filepath.Join(src, "keep"), path))
	q.Operation = "preview"
	run(false)
	q.Path = "../keep"
	run(false)
}
func TestForcedAgent(t *testing.T) {
	s, src := setup(t)
	v := save(t, s, src)
	p := AgentPolicy{Name: "remote", Root: t.TempDir(), Work: privateWork(t), Trust: filepath.Join(s.state, "config.json")}
	policy := filepath.Join(t.TempDir(), "restore.json")
	b, _ := json.Marshal(p)
	must(t, os.WriteFile(policy, b, 0600))
	q := Delivery{ID: newID(), Target: p.Name, Version: v.ID, Job: v.Job, Digest: v.Digest, Policy: "skip", Expires: time.Now().Unix() + 600, Operation: "preview"}
	entries, err := s.selected(t.Context(), q)
	must(t, err)
	priv, err := s.signer()
	must(t, err)
	run := func(payload string, tamper bool) DeliveryReport {
		e := envelope{Request: q, Entries: entries}
		e.Signature = ed25519.Sign(priv, e.message())
		if tamper {
			e.Request.Actor = "forged"
		}
		raw, _ := json.Marshal(e)
		var in, out bytes.Buffer
		must(t, binary.Write(&in, binary.BigEndian, uint32(len(raw))))
		in.Write(raw)
		in.WriteString(payload)
		must(t, RunAgent(context.Background(), policy, &in, &out))
		var report DeliveryReport
		must(t, json.Unmarshal(out.Bytes(), &report))
		return report
	}
	if run("", true).State != "failed" {
		t.Fatal("forged signature")
	}
	q.Expires = time.Now().Unix() - 1
	if run("", false).State != "failed" {
		t.Fatal("expired")
	}
	q.Expires = time.Now().Unix() + 600
	q.Before = run("", false).Before
	q.Operation = "apply"
	if run("ke", false).State != "failed" {
		t.Fatal("truncated")
	}
	if _, err = os.Stat(filepath.Join(p.Root, "keep")); !os.IsNotExist(err) {
		t.Fatal("partial write")
	}
	q.ID = newID()
	q.Operation = "preview"
	q.Before = run("", false).Before
	q.Operation = "apply"
	if r := run("keep", false); r.State != "succeeded" {
		t.Fatal(r)
	}
	if run("keep", false).State != "failed" {
		t.Fatal("replay")
	}
}

func privateWork(t *testing.T) string {
	path := t.TempDir()
	must(t, os.Chmod(path, 0700))
	return path
}
