package podcairn

import (
	"html/template"
	"testing"
	"time"
)

func TestFormatTimeLabelsZoneOnlyForRecordedTimes(t *testing.T) {
	format := templateFuncs["formatTime"].(func(time.Time) template.HTML)
	if got := format(time.Time{}); got != "never" {
		t.Fatalf("missing time = %q, want never", got)
	}
	berlin := time.FixedZone("CET", 3600)
	const want = `<time datetime="2026-12-20T00:30:00Z">2026-12-20 00:30 UTC</time>`
	if got := format(time.Date(2026, 12, 20, 1, 30, 0, 0, berlin)); got != want {
		t.Fatalf("recorded time = %q", got)
	}
}
