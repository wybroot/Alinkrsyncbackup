package backup

import (
	"testing"
	"time"
)

func TestParseTimestampRejectsNonCanonicalOffsets(t *testing.T) {
	for _, value := range []string{
		"2026-12-31T01:00:00+00:60",
		"2026-12-31T01:00:00+24:00",
		"2026-12-31T1:00:00Z",
		"2026-12-31T01:00:00,1Z",
	} {
		if _, err := ParseTimestamp(value); err == nil {
			t.Fatalf("accepted non-canonical timestamp %q", value)
		}
	}
	if got, err := ParseTimestamp("2026-12-31T01:00:00.123456789+08:00"); err != nil || !got.Equal(time.Date(2026, 12, 30, 17, 0, 0, 123456789, time.UTC)) {
		t.Fatalf("valid timestamp changed: %v %v", got, err)
	}
}
