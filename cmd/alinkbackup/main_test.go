package main

import (
	"alinkbackup/internal/backup"
	"context"
	"testing"
	"time"
)

func TestCommandDeadline(t *testing.T) {
	for _, tc := range []struct {
		op           string
		hours        int
		defaultLimit bool
	}{
		{"backup", 0, true}, {"backup", 1, false}, {"backup", 24, false}, {"backup", 168, false}, {"verify", 24, true},
	} {
		start := time.Now()
		ctx, cancel := commandContext(t.Context(), tc.op, backup.PlanOptions{BackupHours: tc.hours})
		deadline, ok := ctx.Deadline()
		cancel()
		if ok != tc.defaultLimit || ok && (deadline.Before(start.Add(6*time.Hour)) || deadline.After(time.Now().Add(6*time.Hour))) {
			t.Fatalf("unexpected outer deadline for %+v: %v", tc, deadline)
		}
	}
	parent, stop := context.WithTimeout(t.Context(), time.Minute)
	defer stop()
	ctx, cancel := commandContext(parent, "backup", backup.PlanOptions{BackupHours: 24})
	defer cancel()
	a, _ := parent.Deadline()
	b, _ := ctx.Deadline()
	if a != b {
		t.Fatal("caller deadline lost")
	}
	stop()
	if ctx.Err() != context.Canceled {
		t.Fatal("caller cancellation lost")
	}
}
