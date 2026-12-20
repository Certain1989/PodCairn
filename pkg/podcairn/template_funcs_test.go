package podcairn

import (
	"testing"
	"time"
)

func TestFormatTimeLabelsZoneOnlyForRecordedTimes(t *testing.T) {
	format := templateFuncs["formatTime"].(func(time.Time) string)
	if got := format(time.Time{}); got != "never" {
		t.Fatalf("missing time = %q, want never", got)
	}
	berlin := time.FixedZone("CET", 3600)
	if got := format(time.Date(2026, 12, 20, 1, 30, 0, 0, berlin)); got != "2026-12-20 00:30 UTC" {
		t.Fatalf("recorded time = %q", got)
	}
}
