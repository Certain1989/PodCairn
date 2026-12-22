package podcairn

import (
	"strings"
	"testing"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

func TestReadableName(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"The Daily", "the-daily"},
		{"Dan Carlin's Hardcore History", "dan-carlins-hardcore-history"},
		{"What’s Up? #42", "whats-up-42"},
		{"WTF with Marc Maron!", "wtf-with-marc-maron"},
		{"  Spaces   Everywhere  ", "spaces-everywhere"},
		{"already-kebab", "already-kebab"},
		{"snake_case", "snake-case"},
		{"AC/DC", "ac-dc"},
		{"12/2026", "12-2026"},
		{`a/b\c:d`, "a-b-c-d"},
		{"Über Podcast — Große Straße", "über-podcast-große-straße"},
		{"U\u0308ber", "über"},
		{"Подкаст о науке №7", "подкаст-о-науке-7"},
		{"歴史を面白く学ぶ！コテンラジオ", "歴史を面白く学ぶ-コテンラジオ"},
		{"はひふへほ\u3099", "はひふへぼ"},
		{"विज्ञान की बात", "विज्ञान-की-बात"},
		{"بودكاست ٢٠٢٦", "بودكاست-٢٠٢٦"},
		{"\U0001f399\ufe0f Live", "live"},
		{"Top 1\ufe0f\u20e3", "top-1"},
		{"\u0301stray", "stray"},
		{"..hidden.", "hidden"},
		{"trailing. ", "trailing"},
		{"\u202egnp.exe", "gnp-exe"},
		{"a\u200bb\u2066c\u00add\ufeff", "abcd"},
		{"\u3164\u115f\u034f", ""},
		{"line\nbreak\x00", "line-break"},
		{"bad\xffbyte", "bad-byte"},
		{"---", ""},
		{"", ""},
	} {
		if got := readableName(tc.in, 100); got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.in, got, tc.want)
		}
	}
	for in, want := range map[string]string{"CON": "con-podcast", "Com1": "com1-podcast", "Lpt9": "lpt9-podcast", "Console": "console", "com": "com"} {
		if got := folderName(in); got != want {
			t.Errorf("%q: folder %q, want %q", in, got, want)
		}
	}
}

func TestReadableNameLimit(t *testing.T) {
	for _, s := range []string{strings.Repeat("ß", 100), strings.Repeat("歴", 100), strings.Repeat("कि", 100), strings.Repeat("x\u0323\u0301", 100), strings.Repeat("ab-", 100), strings.Repeat("\u1112\u1161\u11ab\u1100\u1161\u11f0", 50)} {
		full := readableName(s, 1<<20)
		for n := 1; n <= 100; n++ {
			got := readableName(s, n)
			if len(got) > n || !utf8.ValidString(got) || !norm.NFC.IsNormalString(got) || !strings.HasPrefix(full, got) || strings.HasSuffix(got, "-") {
				t.Fatalf("limit %d: %q", n, got)
			}
			if rest := full[len(got):]; got != "" && norm.NFC.String(got)+norm.NFC.String(rest) != full {
				t.Fatalf("limit %d split a character: %q", n, got)
			}
		}
	}
	if got := readableName("aaक\u093f", 6); got != "aa" {
		t.Fatalf("vowel sign separated from its letter: %q", got)
	}
}

// A name that spells a private value of the feed is replaced, also when it
// uses letters that only look like or normalize to that value.
func TestReadableNamesNeverSpellPrivateValues(t *testing.T) {
	m := &PodcastMeta{FeedURL: "https://example.invalid/auth/synthetic-uber-path?token=synthetictoken12345", descriptiveMetadata: true}
	classifyMetadata(m, &EpisodeIndex{})
	for _, title := range []string{"Synthetic Uber Path", "Synthetic Über Path", "Ｓｙｎｔｈｅｔｉｃ Ｕｂｅｒ Ｐａｔｈ", "synthetic.token.12345", "ｓｙｎｔｈｅｔｉｃtoken12345"} {
		m.Title = title
		if got := publicFolderName(m); got != "podcast" {
			t.Errorf("%q: folder %q", title, got)
		}
		if got := publicFileName(m, &EpisodeEntry{Title: title}); got != "episode" {
			t.Errorf("%q: file %q", title, got)
		}
	}
	for title, want := range map[string]string{"Ünrelated Straße": "ünrelated-straße", "PodCairn private": "podcast", "???": "podcast"} {
		m.Title = title
		if got := publicFolderName(m); got != want {
			t.Errorf("%q: folder %q, want %q", title, got, want)
		}
	}
}
