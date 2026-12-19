package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestStageHomeInterruption(t *testing.T) {
	parent := t.TempDir()
	src := t.TempDir()
	home := filepath.Join(parent, "instance")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := StageHome(ctx, home, src, func(tmp string) error {
		if _, e := HealthCheck(filepath.Join(tmp, "state")); e != nil {
			return e
		}
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(parent)
	must(t, err)
	if len(entries) != 0 {
		t.Fatal("interrupted installation left partial state", entries)
	}
	err = StageHome(t.Context(), home, src, func(tmp string) error {
		return os.WriteFile(home, []byte("concurrent writer"), 0600)
	})
	if err == nil {
		t.Fatal("overwrote concurrent creation")
	}
	body, err := os.ReadFile(home)
	must(t, err)
	if string(body) != "concurrent writer" {
		t.Fatal("unexpected final contents")
	}
}

func TestBootstrapPathValidation(t *testing.T) {
	base := t.TempDir()
	source := filepath.Join(base, "data")
	must(t, os.Mkdir(source, 0700))
	alias := filepath.Join(base, "alias")
	must(t, os.Symlink(source, alias))
	for _, pair := range [][2]string{{source, source}, {filepath.Join(source, "home"), source}, {filepath.Join(base, "new"), alias}, {filepath.Join(alias, "test"), base}, {"relative", source}} {
		if _, err := CheckHome(pair[0], pair[1]); err == nil {
			t.Fatal("accepted", pair)
		}
	}
}
