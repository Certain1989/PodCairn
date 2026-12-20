package podcairn

import (
	"bytes"
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// Under the owner rule, bounded publisher metadata that no structural parser
// interprets is delivered in every tag system unless it holds a known private
// value of the feed; conservative-redaction subscriptions keep it private.
func TestOwnerRuleUnknownTagsNative(t *testing.T) {
	const secret = "SyntheticOpaqueSecret123"
	for _, tc := range []struct {
		name, file, mime string
		value            string
		strict           bool
		public           bool
	}{
		{"asf-attribute", "opaque.wma", "audio/x-ms-wma", "Ordinary publisher value", false, true},
		{"asf-attribute-secret", "opaque.wma", "audio/x-ms-wma", "Ordinary " + secret, false, false},
		{"asf-attribute-strict", "opaque.wma", "audio/x-ms-wma", "Ordinary publisher value", true, false},
		{"mp4-item", "unknown.m4a", "audio/mp4", "Ordinary publisher value", false, true},
		{"mp4-item-secret", "unknown.m4a", "audio/mp4", "Ordinary " + secret, false, false},
		{"mp4-item-strict", "unknown.m4a", "audio/mp4", "Ordinary publisher value", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			input := filepath.Join(t.TempDir(), tc.file)
			if tc.file == "opaque.wma" {
				mediaTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=2", "-c:a", "wmav2", "-metadata", "synthetic-opaque="+tc.value, input)
			} else {
				mediaTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=2", "-c:a", "aac", "-metadata", "title="+tc.value, input)
			}
			raw, e := os.ReadFile(input)
			catMust(t, e)
			if tc.file == "unknown.m4a" {
				// Rename the title item to an unknown, equally sized item.
				if bytes.Count(raw, []byte("\xa9nam")) != 1 {
					t.Fatal("fixture lacks a single title item")
				}
				raw = bytes.Replace(raw, []byte("\xa9nam"), []byte("\xa9zzz"), 1)
			}
			r, _, media := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			catMust(t, os.Mkdir(filepath.Join(media, "Example"), 0750))
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
				if _, e := tx.Exec(`DELETE FROM episodes`); e != nil {
					return e
				}
				strict := 0
				if tc.strict {
					strict = 1
				}
				_, e := tx.Exec(`UPDATE podcasts SET strict_metadata=? WHERE podcast_id=?`, strict, testPodcastID)
				return e
			}))
			// The item GUID is a private identifier; keep it out of the tag values.
			item := sampleItem("ownerrule-item", "Opaque metadata", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/"+tc.file+"?token="+secret)
			item.Enclosure.Type = tc.mime
			catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, tc.mime), nil })
			catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
			v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
			catMust(t, e)
			if v.protected == tc.public {
				t.Fatalf("protected=%t, want %t", v.protected, !tc.public)
			}
			out := filepath.Join(media, v.folder, v.name)
			if v.protected {
				out = filepath.Join(media, archivePrivate, protectedFolder(testPodcastID), v.name)
			}
			repairBytes(t, out, raw)
		})
	}
}

// Unknown Matroska elements follow the same rule at the element level.
func TestOwnerRuleMatroskaOpaqueElement(t *testing.T) {
	const secret = "SyntheticOpaqueSecret123"
	meta := PodcastMeta{FeedURL: "https://example.invalid/feed?token=" + secret, descriptiveMetadata: true}
	classifyMetadata(&meta, &EpisodeIndex{})
	strict := PodcastMeta{FeedURL: meta.FeedURL}
	classifyMetadata(&strict, &EpisodeIndex{})
	for _, tc := range []struct {
		name string
		meta PodcastMeta
		data string
		ok   bool
	}{
		{"ordinary", meta, "Ordinary publisher element", true},
		{"secret", meta, "Element " + secret, false},
		{"utf16-secret", meta, string(utf16LE("Element " + secret)), false},
		{"strict", strict, "Ordinary publisher element", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "element")
			catMust(t, os.WriteFile(path, []byte(tc.data), 0600))
			f, e := os.Open(path)
			catMust(t, e)
			defer f.Close()
			m := tc.meta
			p := ebmlInspector{ctx: t.Context(), f: f, p: passthroughMetadata{ctx: t.Context(), meta: &m}}
			e = p.opaque(ebmlElement{id: 0x7fff, start: 0, end: int64(len(tc.data))})
			if (e == nil) != tc.ok {
				t.Fatalf("opaque=%v, want ok=%t", e, tc.ok)
			}
		})
	}
	m := PodcastMeta{retentionOnly: true}
	p := passthroughMetadata{ctx: t.Context(), meta: &m}
	if !(&passthroughMetadata{ctx: t.Context(), meta: &meta}).ownerOpaque([]byte("x")) || p.ownerOpaque([]byte("x")) {
		t.Fatal("owner rule applied outside ordinary descriptive delivery")
	}
}

func utf16LE(s string) []byte {
	b := make([]byte, 0, 2*len(s))
	for i := 0; i < len(s); i++ {
		b = append(b, s[i], 0)
	}
	return b
}
