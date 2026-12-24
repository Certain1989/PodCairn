package podcairn

import (
	"strings"
	"testing"
)

func TestSettingErrorsNameTheProblem(t *testing.T) {
	for _, tc := range []struct {
		name  string
		saved preferenceValues
		want  []string // the whole message, or its parts
	}{
		{"one round too small", preferenceValues{"ACQUISITION_MAX_EPISODE_MIB": "4096"}, []string{
			"“Data downloaded in one round” (ACQUISITION_PASS_MIB) is 4 GiB but must be at least 6018 MiB: it has to hold ",
			"“Podcasts looked at in one round” (POLL_PASS_FEEDS, 25) times “Largest publisher feed” (FEED_MAX_BYTES, 64 MiB), plus “Largest episode” (ACQUISITION_MAX_EPISODE_MIB, 4 GiB), ",
		}},
		{"needed value accepted", preferenceValues{"ACQUISITION_MAX_EPISODE_MIB": "4096", "ACQUISITION_PASS_MIB": "6018"}, nil},
		{"out of range size", preferenceValues{"ACQUISITION_MAX_COMPANION_MIB": "999999"}, []string{"“Largest extra” (ACQUISITION_MAX_COMPANION_MIB) is 999999 MiB but must be from 1 MiB to 256 MiB"}},
		{"no number", preferenceValues{"ACQUISITION_PASS_MIB": "4 <GiB>"}, []string{"“Data downloaded in one round” (ACQUISITION_PASS_MIB) must be a whole number of MiB, from 64 MiB to 128 GiB"}},
		{"too often", preferenceValues{"VERIFY_INTERVAL": "10m"}, []string{"“Check archived files every” (VERIFY_INTERVAL) is 10m but must be from 1h to 8760h, or off"}},
		{"no upper bound", preferenceValues{"POLL_INTERVAL": "5s"}, []string{"“Look for new episodes every” (POLL_INTERVAL) is 5s but must be at least 1m"}},
		{"no duration", preferenceValues{"POLL_INTERVAL": "daily"}, []string{"“Look for new episodes every” (POLL_INTERVAL) must be a duration such as 90m or 24h, at least 1m"}},
		{"yes or no", preferenceValues{"DIRECTORY_APPLE": "maybe"}, []string{"“Search podcasts by name (Apple Podcasts)” (DIRECTORY_APPLE) must be true or false"}},
		{"streams", preferenceValues{"RSS_MAX_STREAMS": "64"}, []string{"“RSS requests at the same time” (RSS_MAX_REQUESTS) is ", " but must be at least ", "one more than “Episodes played at the same time” (RSS_MAX_STREAMS, 64) and "}},
		{"feeds together", preferenceValues{"FEED_MAX_BYTES": "134217728", "FEED_MAX_WORKERS": "4", "ACQUISITION_PASS_MIB": "131072"}, []string{
			"“Largest publisher feed” (FEED_MAX_BYTES, 128 MiB) times “Feeds read at the same time” (FEED_MAX_WORKERS, 4) is 512 MiB but must be at most 256 MiB."}},
		{"beyond the highest value", preferenceValues{"FEED_MAX_BYTES": "134217728", "POLL_PASS_FEEDS": "1000", "ACQUISITION_PASS_ATTEMPTS": "1003", "ACQUISITION_MAX_EPISODE_MIB": "4096"}, []string{
			"(ACQUISITION_PASS_MIB) would have to be at least ", "more than its highest value 128 GiB", "Lower one of the others."}},
		{"all at once", preferenceValues{"POLL_PASS_FEEDS": "1000", "MANAGEMENT_HASH_WORKERS": "4", "MANAGEMENT_MAX_REQUESTS": "2"}, []string{
			"“Data downloaded in one round”", "“Downloads tried in one round” (ACQUISITION_PASS_ATTEMPTS) is ", " but must be at least 1,003", "“Page requests at the same time” (MANAGEMENT_MAX_REQUESTS) is 2 but must be at least 4"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, e := resolveLocalPreferences(tc.saved, nil)
			if tc.want == nil {
				catMust(t, e)
				return
			}
			if e == nil {
				t.Fatal("accepted")
			}
			t.Log(e)
			for _, part := range tc.want {
				if !strings.Contains(e.Error(), part) {
					t.Errorf("%q is missing in %q", part, e)
				}
			}
			if strings.Contains(e.Error(), "<") || len(e.Error()) > 4096 {
				t.Error("the message can not be shown")
			}
		})
	}
	_, _, e := resolveLocalPreferences(nil, preferenceValues{"ACQUISITION_MAX_EPISODE_MIB": "4096"})
	if e == nil || !strings.HasPrefix(e.Error(), "together with the values set by environment variables: “Data downloaded") {
		t.Error(e)
	}
}

func TestSettingTitlesComplete(t *testing.T) {
	p := defaultLocalPreferences()
	for _, f := range p.fields() {
		if settingTitle(f.name) == f.name {
			t.Error("no title:", f.name)
		}
	}
}
