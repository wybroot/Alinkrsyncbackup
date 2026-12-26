package catalog

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestReadOnlyInterrupt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "catalog.db")
	w, err := Open(path, true)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err = w.Exec("CREATE TABLE events(id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ready := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		result <- ReadOnly(ctx, path, func(db *DB) error {
			if db.Exec("INSERT INTO events VALUES(1)") == nil {
				return errors.New("reader wrote to database")
			}
			close(ready)
			return db.Exec("WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<100000000) SELECT sum(i) FROM n")
		})
	}()
	select {
	case <-ready:
	case err := <-result:
		t.Fatal(err)
	case <-time.After(5 * time.Second):
		t.Fatal("reader did not start")
	}
	time.Sleep(20 * time.Millisecond)
	if err = w.Exec("INSERT INTO events VALUES(2)"); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("scan still running after cancel")
	}
	rows, err := w.Query("SELECT id FROM events")
	if err != nil || len(rows) != 1 || rows[0][0] != "2" {
		t.Fatal(rows, err)
	}
}
