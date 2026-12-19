package podcairn

import (
	"maps"
	"testing"
	"time"
)

func TestLocalPreferenceDefinition(t *testing.T) {
	defaults := defaultLocalPreferences()
	values := defaults.values()
	if len(values) != 32 {
		t.Fatalf("got %d distinct preference names", len(values))
	}
	fallback, effective, err := resolveLocalPreferences(values, nil)
	if err != nil || fallback != defaults || effective != defaults {
		t.Fatalf("default vector did not round-trip: %v", err)
	}
	for name := range values {
		t.Run(name, func(t *testing.T) {
			if _, _, err := resolveLocalPreferences(preferenceValues{name: ""}, nil); err == nil {
				t.Fatal("accepted explicit empty value")
			}
		})
	}
	for _, input := range []preferenceValues{
		{"UNKNOWN": "1"}, {"POLL_INTERVAL": "59s"}, {"VERIFY_INTERVAL": "30m"}, {"VERIFY_INTERVAL": "8761h"},
		{"VERIFY_BYTES": "67108863"}, {"VERIFY_BYTES": "68719476737"}, {"VERIFY_OBJECTS": "0"}, {"VERIFY_OBJECTS": "4097"}, {"VERIFY_DURATION": "30s"}, {"VERIFY_DURATION": "31m"},
		{"DIRECTORY_APPLE": "yes"}, {"VERIFY_RSS_HINTS": "yes"}, {"LOG_FORMAT": "raw"}, {"DISK_RESERVE_BYTES": "2147483647"},
		{"DISK_RESERVE_PERCENT": "100"}, {"DISK_RESERVE_BYTES": "9223372036854775808"},
		{"FEED_MAX_BYTES": "134217729"}, {"FEED_MAX_WORKERS": "0"}, {"RSS_MAX_STREAMS": "-1"},
	} {
		if _, _, err := resolveLocalPreferences(input, nil); err == nil {
			t.Fatalf("accepted invalid preference: %v", input)
		}
	}
}

func TestLocalPreferencePrecedence(t *testing.T) {
	saved := preferenceValues{"POLL_INTERVAL": "2m", "VERIFY_INTERVAL": "off", "DISK_RESERVE_PERCENT": "0", "DIRECTORY_APPLE": "true"}
	original := maps.Clone(saved)
	overrides := preferenceValues{"POLL_INTERVAL": "5m", "DIRECTORY_APPLE": "false"}
	fallback, effective, err := resolveLocalPreferences(saved, overrides)
	if err != nil || fallback.poll != 2*time.Minute || effective.poll != 5*time.Minute || !fallback.directoryApple || effective.directoryApple || effective.reserve.percent != 0 || effective.verify != 0 {
		t.Fatalf("incorrect preference precedence: %v", err)
	}
	if !maps.Equal(original, saved) {
		t.Fatal("overlay mutated saved input")
	}
	if _, _, err := resolveLocalPreferences(preferenceValues{"RSS_MAX_REQUESTS": "3"}, preferenceValues{"RSS_MAX_REQUESTS": "32"}); err == nil {
		t.Fatal("invalid fallback hidden by environment")
	}
	if _, _, err := resolveLocalPreferences(nil, preferenceValues{"RSS_MAX_REQUESTS": "3"}); err == nil {
		t.Fatal("invalid effective combination accepted")
	}
	if _, _, err := resolveLocalPreferences(preferenceValues{"RSS_MAX_STREAMS": "4", "RSS_MAX_LONG_ASSEMBLIES": "1", "RSS_MAX_REQUESTS": "8"}, nil); err != nil {
		t.Fatalf("valid atomic combined change rejected: %v", err)
	}
}
