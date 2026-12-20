package podcairn

import (
	"errors"
	"testing"
)

// Under the owner rule, links the feed never showed that may carry a private
// value, and active schemes, stay refused in every text path, including ID3
// frames whose structural reading falls back to the opaque rule.
func TestOwnerRuleRefusesCredentialLinks(t *testing.T) {
	meta := PodcastMeta{FeedURL: "https://example.invalid/feed?token=SyntheticSecretValue123", descriptiveMetadata: true}
	classifyMetadata(&meta, &EpisodeIndex{})
	refused := []string{
		"https://thirdparty.example/track?token=unseensecret",
		"https://thirdparty.example/track?a=1;token=unseensecret",
		"https://thirdparty.example/track?a=1;b=%ZZ",
		"https://thirdparty.example/track?a=%ZZ",
		"https://user:pass@thirdparty.example/track",
		"https://thirdparty.example/token=abc/track",
		"javascript:alert(1)",
	}
	admitted := []string{
		"Ordinary prose with https://thirdparty.example/article?id=7;page=2",
		"Recorded 2020, Data: synthetic survey",
	}
	p := passthroughMetadata{ctx: t.Context(), meta: &meta}
	for _, s := range refused {
		if p.notes(s) {
			t.Errorf("notes admitted %q", s)
		}
		if p.ownerOpaque([]byte(s)) || p.ownerOpaque(utf16LE(s)) {
			t.Errorf("opaque metadata admitted %q", s)
		}
	}
	for _, s := range admitted {
		if !p.notes(s) || !p.ownerOpaque([]byte(s)) {
			t.Errorf("publisher text refused: %q", s)
		}
	}
	frames := func(s string) []inspectedID3Frame {
		latin := []byte(s)
		return []inspectedID3Frame{
			{id: "TXXX", version: 3, data: append(append([]byte{0}, "desc\x00"...), latin...)},
			{id: "WXXX", version: 3, data: append(append([]byte{0}, "desc\x00"...), latin...)},
			{id: "WOAR", version: 3, data: latin},
			{id: "TIT2", version: 3, data: append([]byte{0}, latin...)},
			{id: "COMM", version: 3, data: append(append([]byte{0}, "eng\x00"...), latin...)},
			{id: "USLT", version: 3, data: append(append([]byte{0}, "ENG\x00"...), latin...)},
			// Proprietary frame: only the opaque fallback can judge it.
			{id: "XPRV", version: 3, data: latin},
		}
	}
	for _, s := range refused {
		for _, f := range frames(s) {
			o := originalID3{metadata: passthroughMetadata{ctx: t.Context(), meta: &meta}}
			if e := o.frame(f); e == nil {
				t.Errorf("%s admitted %q", f.id, s)
			}
		}
	}
	for _, f := range frames("Ordinary synthetic publisher text") {
		o := originalID3{metadata: passthroughMetadata{ctx: t.Context(), meta: &meta}}
		if e := o.frame(f); e != nil {
			t.Errorf("%s refused ordinary text: %v", f.id, e)
		}
	}
	// A picture outside the artwork bound is not opaque metadata.
	o := originalID3{metadata: passthroughMetadata{ctx: t.Context(), meta: &meta, pictures: maxID3Pictures}}
	f := inspectedID3Frame{id: "APIC", version: 3, data: append([]byte("\x00image/png\x00\x03\x00"), "\x89PNG\r\n\x1a\nnot-decoded"...)}
	if e := o.frame(f); !errors.Is(e, errMediaPicture) {
		t.Fatalf("picture beyond the count bound: %v", e)
	}
	// An over-long note keeps its bound under the owner rule.
	long := make([]byte, maxMediaNoteBytes+1)
	for i := range long {
		long[i] = 'a'
	}
	o = originalID3{metadata: passthroughMetadata{ctx: t.Context(), meta: &meta}}
	if e := o.frame(inspectedID3Frame{id: "COMM", version: 3, data: append([]byte("\x00eng\x00"), long...)}); e == nil {
		t.Fatal("over-long note admitted")
	}
}
