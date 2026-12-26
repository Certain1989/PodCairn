package podcairn

import (
	"bytes"
	"database/sql"
	"encoding/binary"
	"errors"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// A reproducible synthetic MPEG-1 Layer I elementary stream authored from the
// ISO/IEC 11172-3 Layer I frame syntax (header, 32 four-bit allocations, six-bit
// scalefactors, 12 sample codes per allocated band). Not an encoder or imported
// implementation: two nonzero quantized subbands exercise real synthesis in
// FFmpeg's independent decoder. 125 mono frames x 384 samples = one second.
func syntheticLayerOne() []byte {
	out := make([]byte, 0, 125*128)
	for i := 0; i < 125; i++ {
		f := make([]byte, 128) // 128 kbit/s, 48 kHz, no padding, Layer I mono
		copy(f, []byte{0xff, 0xff, 0x44, 0xc0})
		at := 32
		put := func(v, bits int) {
			for b := bits - 1; b >= 0; b-- {
				if v&(1<<b) != 0 {
					f[at/8] |= 1 << uint(7-at%8)
				}
				at++
			}
		}
		for band := 0; band < 32; band++ {
			if band < 2 {
				put(4, 4)
			} else {
				put(0, 4)
			}
		}
		put(18, 6)
		put(21, 6)
		for s := 0; s < 12; s++ {
			put((i*3+s*7)%29+1, 5)
			put((i+s*3)%29+1, 5)
		}
		out = append(out, f...)
	}
	return out
}

type publicationVariant struct {
	name, mime string
	args       []string
	chain      bool
}

func TestOriginalPublicationVariants(t *testing.T) {
	t.Run("SpeexIdentificationBounds", func(t *testing.T) {
		// Independently construct the 80-byte narrowband identification header.
		// The complete independently encoded streams below qualify the audio itself.
		header := make([]byte, 80)
		copy(header, "Speex   ")
		copy(header[8:28], "synthetic encoder")
		for i, v := range []uint32{1, 80, 8000, 0, 4, 1, 0, 160, 0, 1, 0, 0, 0} {
			binary.LittleEndian.PutUint32(header[28+4*i:], v)
		}
		inspect := func(b []byte, protected bool) (*speexStream, error) {
			meta := PodcastMeta{metadataClassified: true, descriptiveMetadata: true, retentionOnly: protected}
			p := passthroughMetadata{ctx: t.Context(), meta: &meta}
			return parseSpeexHead(&p, b)
		}
		stream, err := inspect(header, true)
		catMust(t, err)
		if stream.rate != 8000 || stream.layers != 0 || stream.frames != 1 || stream.extra != 0 {
			t.Fatal("incorrect identification fields")
		}
		for _, tc := range []struct {
			name  string
			field int
			value uint32
		}{
			{"version", 0, 2}, {"length", 1, 79}, {"rate", 2, 16000},
			{"negative-mode", 3, ^uint32(0)}, {"large-mode", 3, 32},
			{"bitstream-version", 4, 3}, {"channels", 5, 0},
			{"frame-samples", 7, 159}, {"vbr", 8, 2}, {"frames", 9, 101},
			{"extra-headers", 10, 33}, {"reserved-first", 11, 1}, {"reserved-second", 12, 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				b := bytes.Clone(header)
				binary.LittleEndian.PutUint32(b[28+4*tc.field:], tc.value)
				for _, protected := range []bool{false, true} {
					if _, e := inspect(b, protected); !errors.Is(e, errMediaCodec) {
						t.Fatalf("invalid identification admitted or misclassified (protected=%t): %v", protected, e)
					}
				}
			})
		}
		if _, e := inspect(header[:79], true); !errors.Is(e, errMediaHeld) {
			t.Fatalf("short identification header: %v", e)
		}
	})

	testPublicationVariants(t, []publicationVariant{
		{"vorbis.webm", "audio/webm", []string{"-c:a", "libvorbis"}, false},
		{"opus.webm", "audio/webm", []string{"-c:a", "libopus"}, false},
		{"opus.mka", "audio/x-matroska", []string{"-c:a", "libopus"}, false},
		{"aac.mka", "audio/x-matroska", []string{"-c:a", "aac"}, false},
		{"mpeg.mka", "audio/x-matroska", []string{"-c:a", "libmp3lame"}, false},
		{"alac.mka", "audio/x-matroska", []string{"-c:a", "alac"}, false},
		{"alac-stereo.mka", "audio/x-matroska", []string{"-ac", "2", "-c:a", "alac"}, false},
		{"mpeg.mp4", "audio/mp4", []string{"-c:a", "libmp3lame"}, false},
		{"opus.mp4", "audio/mp4", []string{"-c:a", "libopus", "-strict", "experimental"}, false},
		{"flac.mp4", "audio/mp4", []string{"-c:a", "flac", "-strict", "experimental"}, false},
		{"ima4.caf", "audio/x-caf", []string{"-c:a", "adpcm_ima_qt"}, false},
		{"flac.mka", "audio/x-matroska", []string{"-c:a", "flac"}, false},
		{"pcm.mka", "audio/x-matroska", []string{"-c:a", "pcm_s16le"}, false},
		{"pcm-be.mka", "audio/x-matroska", []string{"-c:a", "pcm_s24be"}, false},
		{"float.mka", "audio/x-matroska", []string{"-c:a", "pcm_f32le"}, false},
		{"lossless.wv", "audio/x-wavpack", []string{"-c:a", "wavpack"}, false},
		{"publisher-brand.m4a", "audio/mp4", []string{"-c:a", "aac", "-brand", "zz01"}, false},
		{"aac.3g2", "audio/3gpp2", []string{"-c:a", "aac", "-f", "3g2"}, false},
		{"aac.3gp", "audio/3gpp", []string{"-c:a", "aac", "-f", "3gp"}, false},
		{"narrow.spx", "audio/speex", []string{"-ar", "8000", "-af", "apad=pad_dur=0.04", "-c:a", "libspeex", "-frames_per_packet", "3", "-f", "ogg"}, false},
		{"wide.spx", "audio/ogg", []string{"-ar", "16000", "-af", "apad=pad_dur=0.04", "-c:a", "libspeex", "-frames_per_packet", "3", "-f", "ogg"}, false},
		{"ultrawide.spx", "audio/ogg", []string{"-ar", "32000", "-af", "apad=pad_dur=0.04", "-c:a", "libspeex", "-frames_per_packet", "3", "-f", "ogg"}, false},
		{"stereo.spx", "audio/ogg", []string{"-ar", "16000", "-ac", "2", "-af", "apad=pad_dur=0.04", "-c:a", "libspeex", "-frames_per_packet", "3", "-f", "ogg"}, false},
		{"ogg-flac.oga", "audio/ogg", []string{"-c:a", "flac", "-f", "ogg"}, false},
		{"mpeg-layer1.mp1", "audio/mpeg", nil, false},
		{"mpeg-layer2.mp2", "audio/mpeg", []string{"-c:a", "mp2"}, false},
		{"companded.au", "audio/basic", []string{"-c:a", "pcm_mulaw", "-ar", "8000"}, false},
		{"ordinary-wma1.wma", "audio/x-ms-wma", []string{"-c:a", "wmav1", "-metadata", "title=Synthetic publication"}, false},
		{"ordinary-wma2.wma", "audio/x-ms-wma", []string{"-c:a", "wmav2", "-metadata", "album=Synthetic archive"}, false},
		{"ordinary-asf.asf", "application/vnd.ms-asf", []string{"-c:a", "wmav2"}, false},
		{"stereo-wma2.wma", "audio/x-ms-wma", []string{"-c:a", "wmav2", "-ac", "2", "-b:a", "320k"}, false},
		{"rf64.wav", "audio/wav", []string{"-c:a", "pcm_s16le", "-rf64", "always"}, false},
		{"bw64.wav", "audio/wav", []string{"-c:a", "pcm_s16le", "-rf64", "always"}, false},
		{"pcm.w64", "audio/x-w64", []string{"-c:a", "pcm_s16le", "-f", "w64"}, false},
		{"float.w64", "audio/x-w64", []string{"-c:a", "pcm_f32le", "-f", "w64"}, false},
		{"pcm24.w64", "audio/x-w64", []string{"-c:a", "pcm_s24le", "-f", "w64"}, false},
		{"lossless.tta", "audio/x-tta", []string{"-c:a", "tta"}, false},
		{"mpeg-layer3.wav", "audio/wav", []string{"-c:a", "libmp3lame"}, false},
		{"g711-mulaw.wav", "audio/wav", []string{"-c:a", "pcm_mulaw", "-ar", "8000"}, false},
		{"g711-alaw.wav", "audio/wav", []string{"-c:a", "pcm_alaw", "-ar", "8000"}, false},
		{"ima-adpcm.wav", "audio/wav", []string{"-c:a", "adpcm_ima_wav"}, false},
		{"ms-adpcm.wav", "audio/wav", []string{"-c:a", "adpcm_ms"}, false},
		{"indexed-tags.m4a", "audio/mp4", []string{"-c:a", "aac", "-movflags", "use_metadata_tags", "-metadata", "description=Ordinary publisher notes", "-metadata", "show=Synthetic Show"}, false},
		{"ordinary.aiff", "audio/aiff", []string{"-c:a", "pcm_s16be"}, false},
		{"ordinary.caf", "audio/x-caf", []string{"-c:a", "pcm_s16le"}, false},
		{"ordinary-float.caf", "audio/x-caf", []string{"-c:a", "pcm_f32le"}, false},
		{"fragmented.m4a", "audio/mp4", []string{"-c:a", "aac", "-movflags", "frag_keyframe+empty_moov+default_base_moof", "-frag_duration", "500000"}, false},
		{"fragmented-offset.m4a", "audio/mp4", []string{"-c:a", "aac", "-movflags", "frag_keyframe+empty_moov", "-frag_duration", "500000"}, false},
		{"surround.opus", "audio/opus", []string{"-ac", "6", "-c:a", "libopus", "-mapping_family", "1"}, false},
		{"chained.ogg", "audio/ogg", []string{"-c:a", "libvorbis"}, true},
		{"chained.opus", "audio/opus", []string{"-c:a", "libopus"}, true},
	})
}

func TestAdditionalPublicationVariants(t *testing.T) {
	testPublicationVariants(t, []publicationVariant{
		{"pcm.mov", "audio/quicktime", []string{"-c:a", "pcm_s16le"}, false},
		{"pcm.mp4", "audio/mp4", []string{"-c:a", "pcm_s16le"}, false},
		{"gsm.wav", "audio/wav", []string{"-ar", "8000", "-c:a", "libgsm_ms"}, false},
		{"g722.wav", "audio/wav", []string{"-ar", "16000", "-c:a", "g722"}, false},
		{"float64.wav", "audio/wav", []string{"-c:a", "pcm_f64le"}, false},
		{"pcm24.wav", "audio/wav", []string{"-c:a", "pcm_s24le"}, false},
		{"mulaw.aiff", "audio/aiff", []string{"-ar", "8000", "-c:a", "pcm_mulaw"}, false},
		{"alaw.caf", "audio/x-caf", []string{"-ar", "8000", "-c:a", "pcm_alaw"}, false},
		{"mp2.mka", "audio/x-matroska", []string{"-c:a", "mp2"}, false},
		{"low.mp3", "audio/mpeg", []string{"-ar", "8000", "-c:a", "libmp3lame", "-b:a", "8k"}, false},
		{"96k.aac", "audio/aac", []string{"-ar", "96000", "-c:a", "aac"}, false},
		// MP4 sample entries cannot state rates above 65535 Hz; the codec
		// configuration and track clock carry them instead.
		{"hires-alac.m4a", "audio/mp4", []string{"-ar", "96000", "-ac", "2", "-c:a", "alac", "-sample_fmt", "s32p"}, false},
		{"alac-88k.m4a", "audio/mp4", []string{"-ar", "88200", "-c:a", "alac", "-sample_fmt", "s16p"}, false},
		{"hires-flac.mp4", "audio/mp4", []string{"-ar", "96000", "-c:a", "flac", "-sample_fmt", "s32", "-strict", "experimental"}, false},
		{"96k.m4a", "audio/mp4", []string{"-ar", "96000", "-c:a", "aac"}, false},
		{"stereo-aac.m4a", "audio/mp4", []string{"-ac", "2", "-c:a", "aac", "-movflags", "faststart"}, false},
		{"long-pcm.mp4", "audio/mp4", []string{"-c:a", "pcm_s16le", "-af", "apad=pad_dur=48"}, false},
	})
}

func TestVariablePacketPublicationVariants(t *testing.T) {
	testPublicationVariants(t, []publicationVariant{
		{"opus.caf", "audio/x-caf", []string{"-c:a", "libopus"}, false},
		{"stereo-opus.caf", "audio/x-caf", []string{"-ac", "2", "-c:a", "libopus"}, false},
		{"tta.mka", "audio/x-matroska", []string{"-c:a", "tta", "-write_crc32", "0"}, false},
		{"wavpack.mka", "audio/x-matroska", []string{"-c:a", "wavpack", "-write_crc32", "0"}, false},
		{"stereo-wavpack.mka", "audio/x-matroska", []string{"-ac", "2", "-c:a", "wavpack", "-write_crc32", "0"}, false},
	})
}

func testPublicationVariants(t *testing.T, cases []publicationVariant) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			r, _, media := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			catMust(t, r.createMediaDirectory("Example"))
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
			dir := t.TempDir()
			input := filepath.Join(dir, tc.name)
			args := append([]string{"-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=2"}, tc.args...)
			if tc.name == "mpeg-layer1.mp1" {
				catMust(t, os.WriteFile(input, syntheticLayerOne(), 0600))
				// Decode independently with FFmpeg (which has no Layer I encoder).
				// Check the actual codec, complete non-silent PCM and sample count.
				codec := mediaTool(t, "ffprobe", "-v", "error", "-select_streams", "a:0", "-show_entries", "stream=codec_name", "-of", "default=noprint_wrappers=1:nokey=1", input)
				pcm := decodedPCM(t, input)
				if string(bytes.TrimSpace(codec)) != "mp1" || len(pcm) != 96000 || bytes.Equal(pcm, make([]byte, len(pcm))) {
					t.Fatalf("invalid independently decoded Layer I: %s %d bytes", codec, len(pcm))
				}
			} else {
				mediaTool(t, "ffmpeg", append(args, input)...)
			}
			raw, e := os.ReadFile(input)
			catMust(t, e)
			// FFmpeg creates the matching RF64 structure. BW64 differs in its
			// container identifier; independently decode the resulting original.
			if tc.name == "bw64.wav" {
				if !bytes.HasPrefix(raw, []byte("RF64")) {
					t.Fatal("not an RF64 fixture")
				}
				copy(raw[:4], "BW64")
				catMust(t, os.WriteFile(input, raw, 0600))
			}
			if tc.chain {
				second := filepath.Join(dir, "second-"+tc.name)
				mediaTool(t, "ffmpeg", append(args, second)...)
				b, e := os.ReadFile(second)
				catMust(t, e)
				raw = append(raw, b...)
				catMust(t, os.WriteFile(input, raw, 0600))
			}
			if bytes.HasPrefix(raw, []byte("OggS")) && !tc.chain {
				checkAudioScanReuse(t, raw)
			}
			item := sampleItem("variant", "Ordinary variant", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/"+tc.name)
			item.Enclosure.Type = tc.mime
			catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			client := fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, tc.mime), nil })
			catMust(t, ingestCatalogueEpisode(ctx, r, client, j))
			v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
			catMust(t, e)
			if v.protected {
				t.Fatal("ordinary variant protected")
			}
			out := filepath.Join(media, v.folder, v.name)
			repairBytes(t, out, raw)
			if !bytes.Equal(decodedPCM(t, input), decodedPCM(t, out)) {
				t.Fatal("decoded PCM changed")
			}
			g := newRSSNativeTLS(t, r)
			g.action(t, "/settings/distribution", "enable", "", 303)
			path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
			g.action(t, path, "enable", "", 303)
			cred := g.action(t, path, "create", "", 200)
			doc := g.feed(t, testPodcastID, cred, 1)
			code, headers, delivered := g.exchange(t, "GET", "/archive/"+testPodcastID+"/media/"+j.id, cred, nil, nil)
			if code != 200 || !bytes.Equal(raw, delivered) {
				t.Fatalf("RSS publication: %d", code)
			}
			if tc.name == "pcm.mov" || tc.name == "pcm.mp4" || tc.name == "long-pcm.mp4" {
				want := "audio/mp4"
				if tc.name == "pcm.mov" {
					want = "video/quicktime"
				}
				if filepath.Ext(v.name) != filepath.Ext(tc.name) || doc.Channel.Items[0].Enclosure.Type != want || headers.Get("Content-Type") != want {
					t.Fatal("incorrect PCM filename or MIME")
				}
			}
			catMust(t, os.Remove(out))
			switch tc.name {
			case "mpeg.mka", "alac.mka", "alac-stereo.mka", "mpeg.mp4", "opus.mp4", "flac.mp4", "ima4.caf", "mpeg-layer3.wav", "gsm.wav", "g722.wav", "pcm.mov", "pcm.mp4", "long-pcm.mp4", "opus.caf", "stereo-opus.caf", "tta.mka", "wavpack.mka", "stereo-wavpack.mka":
				truncated := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
					return syntheticResponse(req, raw[:len(raw)/2], tc.mime), nil
				})
				if _, e := previewRepair(ctx, r, testPodcastID, j.id, "", "missing-replacement", "upstream", localRepairAuthority(), truncated, qualifiedRepairExchange, nil); !errors.Is(e, errMediaHeld) {
					t.Fatalf("truncated container qualified: %v", e)
				}
				repairAbsent(t, out)
				catalogueCount(t, r.catalogue, "intents", 0)
			}
			var invalid [][]byte
			switch tc.name {
			case "opus.caf":
				// Mutate the table and actual packet separately. The extent
				// of every chunk remains unchanged in each negative control.
				bad := bytes.Clone(raw)
				at := bytes.LastIndex(bad, []byte("pakt"))
				if at < 0 || at+36 > len(bad) {
					t.Fatal("missing packet table")
				}
				bad[at+19] ^= 1
				invalid = append(invalid, bad)
				bad = bytes.Clone(raw)
				at = bytes.Index(bad, []byte("data"))
				if at < 0 || at+17 > len(bad) {
					t.Fatal("missing CAF data")
				}
				// Single-frame TOC declaring 2.5 ms instead of 20 ms.
				bad[at+16] = 0x80
				invalid = append(invalid, bad)
			case "tta.mka", "wavpack.mka":
				invalid = matroskaPacketNegatives(t, input, raw, tc.name == "tta.mka")
			}
			for _, bad := range invalid {
				badClient := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
					return syntheticResponse(req, bad, tc.mime), nil
				})
				if _, e := previewRepair(ctx, r, testPodcastID, j.id, "", "missing-replacement", "upstream", localRepairAuthority(), badClient, qualifiedRepairExchange, nil); !errors.Is(e, errMediaHeld) {
					t.Fatalf("inconsistent variable packet declaration qualified: %v", e)
				}
				repairAbsent(t, out)
				catalogueCount(t, r.catalogue, "intents", 0)
			}
			if tc.name == "long-pcm.mp4" {
				// Change the fixed sample size without changing the container extent.
				bad := bytes.Clone(raw)
				at := bytes.LastIndex(bad, []byte("stsz"))
				if at < 0 || at+12 > len(bad) || !bytes.Equal(bad[at+8:at+12], []byte{0, 0, 0, 2}) {
					t.Fatal("unexpected PCM sample table")
				}
				bad[at+11] = 4
				badClient := fixtureHTTP(func(req *http.Request) (*http.Response, error) {
					return syntheticResponse(req, bad, tc.mime), nil
				})
				if _, e := previewRepair(ctx, r, testPodcastID, j.id, "", "missing-replacement", "upstream", localRepairAuthority(), badClient, qualifiedRepairExchange, nil); !errors.Is(e, errMediaHeld) {
					t.Fatalf("inconsistent PCM sample table qualified: %v", e)
				}
				repairAbsent(t, out)
				catalogueCount(t, r.catalogue, "intents", 0)
			}
			preview, e := previewRepair(ctx, r, testPodcastID, j.id, "", "missing-exact", "upstream", localRepairAuthority(), client, qualifiedRepairExchange, nil)
			catMust(t, e)
			catMust(t, confirmExactRepair(ctx, r, testPodcastID, j.id, preview.Transaction, preview.Token, preview.Mode, qualifiedRepairExchange, nil))
			repairBytes(t, out, raw)
		})
	}
}

// These independently encoded Matroska fixtures have no outer EBML CRC,
// allowing the inner codec checks to be exercised without changing lengths.
func matroskaPacketNegatives(t *testing.T, path string, raw []byte, tta bool) [][]byte {
	t.Helper()
	f, e := os.Open(path)
	catMust(t, e)
	defer f.Close()
	p := ebmlInspector{ctx: t.Context(), f: f}
	h, e := p.element(0, int64(len(raw)))
	catMust(t, e)
	seg, e := p.element(h.end, int64(len(raw)))
	catMust(t, e)
	var duration, packet ebmlElement
	catMust(t, p.children(seg, 100, func(c ebmlElement) error {
		switch c.id {
		case 0x1549a966:
			return p.children(c, 100, func(v ebmlElement) error {
				if v.id == 0x4489 {
					duration = v
				}
				return nil
			})
		case 0x1f43b675:
			return p.children(c, 100, func(v ebmlElement) error {
				if packet.end == 0 && v.id == 0xa3 {
					packet = v
				}
				return nil
			})
		}
		return nil
	}))
	if duration.end == 0 || packet.end-packet.start < 16 {
		t.Fatal("missing fixture duration or block")
	}
	clock := bytes.Clone(raw)
	switch duration.end - duration.start {
	case 4:
		binary.BigEndian.PutUint32(clock[duration.start:], math.Float32bits(4000))
	case 8:
		binary.BigEndian.PutUint64(clock[duration.start:], math.Float64bits(4000))
	default:
		t.Fatal("unexpected fixture duration width")
	}
	bad := bytes.Clone(raw)
	if tta {
		bad[packet.end-1] ^= 1 // encoded TTA frame CRC
	} else {
		_, n, ok := ebmlVint(bad[packet.start:packet.end], false)
		if !ok || bad[packet.start+int64(n)+2]&6 != 0 {
			t.Fatal("expected unlaced block")
		}
		bad[packet.start+int64(n)+3+4] ^= 8 // illegal hybrid flag in self-contained profile
	}
	return [][]byte{clock, bad}
}

func TestNativeFLACCueSheet(t *testing.T) {
	d := t.TempDir()
	input := filepath.Join(d, "audio.flac")
	cue := filepath.Join(d, "audio.cue")
	mediaTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=4", "-ac", "2", "-c:a", "flac", input)
	catMust(t, os.WriteFile(cue, []byte("FILE \"audio.flac\" WAVE\n  TRACK 01 AUDIO\n    INDEX 01 00:00:00\n  TRACK 02 AUDIO\n    INDEX 01 00:02:00\n"), 0600))
	mediaTool(t, "metaflac", "--import-cuesheet-from="+cue, input)
	raw, e := os.ReadFile(input)
	catMust(t, e)
	ctx := t.Context()
	r, _, media := syntheticArchive(t)
	seedCatalogue(t, r.catalogue)
	catMust(t, r.createMediaDirectory("Example"))
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
	item := sampleItem("cue", "Episode", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/audio.flac")
	item.Enclosure.Type = "audio/flac"
	catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
	j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
	catMust(t, e)
	catMust(t, ingestCatalogueEpisode(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, "audio/flac"), nil }), j))
	v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
	catMust(t, e)
	if v.protected {
		t.Fatal("ordinary cuesheet protected")
	}
	out := filepath.Join(media, v.folder, v.name)
	repairBytes(t, out, raw)
	if !bytes.Equal(decodedPCM(t, input), decodedPCM(t, out)) {
		t.Fatal("PCM changed")
	}
	a := mediaTool(t, "ffprobe", "-v", "error", "-show_chapters", "-of", "json", input)
	b := mediaTool(t, "ffprobe", "-v", "error", "-show_chapters", "-of", "json", out)
	if !bytes.Equal(a, b) || !bytes.Contains(b, []byte("2.000000")) {
		t.Fatal("cuesheet chapters lost")
	}
}

// Generate real SBR/PS packets with an independent test-only encoder. FFmpeg's
// native AAC encoder does not produce independently decodable HE-AAC packets.
func TestNativeHEAACPublication(t *testing.T) {
	if _, e := exec.LookPath("xaacenc"); e != nil {
		if os.Getenv("PODCAIRN_REQUIRE_HEAAC_ENCODER") == "1" {
			t.Fatal("required independent HE-AAC encoder not installed")
		}
		t.Skip("independent HE-AAC encoder not installed")
	}
	for _, tc := range []struct{ name, profile, bitrate string }{{"he-aac", "5", "64000"}, {"he-aac-v2", "29", "32000"}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			wav := filepath.Join(dir, "synthetic.wav")
			encoded := filepath.Join(dir, "encoded.aac")
			input := filepath.Join(dir, "publication.m4a")
			mediaTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "aevalsrc=0.1*sin(2*PI*440*t)|0.1*sin(2*PI*660*t):s=48000:d=2", "-ac", "2", "-c:a", "pcm_s16le", wav)
			mediaTool(t, "xaacenc", "-ifile:"+wav, "-ofile:"+encoded, "-aot:"+tc.profile, "-br:"+tc.bitrate, "-adts:1", "-esbr:0", "-drc:0")
			// Remux independently encoded AAC packets in the standard publisher
			// container; no transcoding or modification by the archive itself.
			mediaTool(t, "ffmpeg", "-v", "error", "-i", encoded, "-map", "0:a:0", "-map_metadata", "-1", "-c", "copy", input)
			profile := mediaTool(t, "ffprobe", "-v", "error", "-select_streams", "a:0", "-show_entries", "stream=profile", "-of", "default=noprint_wrappers=1:nokey=1", input)
			if !bytes.Contains(profile, []byte("HE-AAC")) || tc.profile == "29" && !bytes.Contains(profile, []byte("v2")) {
				t.Fatalf("unexpected independent profile: %s", profile)
			}
			pcm := decodedPCM(t, input)
			if len(pcm) == 0 {
				t.Fatal("empty decoded audio")
			}
			raw, e := os.ReadFile(input)
			catMust(t, e)
			ctx := t.Context()
			r, _, media := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			catMust(t, r.createMediaDirectory("Example"))
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
			item := sampleItem(tc.name, "Synthetic AAC", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/audio.m4a")
			item.Enclosure.Type = "audio/mp4"
			catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			if e := ingestCatalogueEpisode(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, "audio/mp4"), nil }), j); e != nil {
				// This input is exclusively the independently generated sine
				// fixture; log only its codec and timing information.
				t.Logf("independent stream: %s", mediaTool(t, "ffprobe", "-v", "error", "-show_entries", "stream=codec_name,profile,sample_rate,channels,time_base,duration_ts,extradata", "-show_data", "-of", "json", input))
				for _, kind := range []string{"esds", "stts", "mdhd", "mp4a", "elst"} {
					if at := bytes.Index(raw, []byte(kind)); at >= 4 && at+4 <= len(raw) {
						n := int(mp4U32(raw[at-4:]))
						if n >= 8 && n <= 512 && at-4+n <= len(raw) {
							t.Logf("%s: %x", kind, raw[at-4:at-4+n])
						}
					}
				}
				t.Fatal(e)
			}
			v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
			catMust(t, e)
			if v.protected {
				t.Fatal("ordinary HE-AAC publication protected")
			}
			out := filepath.Join(media, v.folder, v.name)
			repairBytes(t, out, raw)
			if !bytes.Equal(pcm, decodedPCM(t, out)) {
				t.Fatal("decoded HE-AAC changed")
			}
		})
	}
}

// Independently encoded multichannel FLAC must remain exact and distributable
// when the only extra comment is a valid technical speaker mask. Paired
// controls change only that comment, not the audio frames or stream info.
func TestFLACChannelMaskQualification(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "surround.flac")
	mediaTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=2", "-ac", "6", "-c:a", "flac", input)
	original, e := os.ReadFile(input)
	catMust(t, e)
	tag := []byte("WAVEFORMATEXTENSIBLE_CHANNEL_MASK=0x3f")
	if !bytes.Contains(original, tag) {
		t.Fatal("encoder omitted expected technical mask")
	}
	pcm := decodedPCM(t, input)
	for _, tc := range []struct {
		name, replacement string
		protected         bool
	}{
		{"standard", string(tag), false},
		{"inconsistent", "WAVEFORMATEXTENSIBLE_CHANNEL_MASK=0x03", true},
		// An unknown publisher comment holds no private value: owner rule.
		{"unknown", "SYNTHETIC_UNQUALIFIED_FIELD______=0x3f", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := bytes.Replace(original, tag, []byte(tc.replacement), 1)
			if len(raw) != len(original) {
				t.Fatal("fixture changed comment length")
			}
			local := filepath.Join(t.TempDir(), "audio.flac")
			catMust(t, os.WriteFile(local, raw, 0600))
			if tc.name != "inconsistent" && !bytes.Equal(decodedPCM(t, local), pcm) {
				t.Fatal("comment changed decoded audio")
			}
			ctx := t.Context()
			r, _, media := syntheticArchive(t)
			seedCatalogue(t, r.catalogue)
			catMust(t, r.createMediaDirectory("Example"))
			catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM episodes`); return e }))
			item := sampleItem("surround", "Synthetic surround", "Mon, 05 Jan 2026 00:00:00 GMT", "https://example.invalid/surround.flac")
			item.Enclosure.Type = "audio/flac"
			catMust(t, mergeCatalogueFeed(ctx, r.catalogue, testPodcastID, testCatalogueFeedScope(0), feedWith(item)))
			j, e := nextCatalogueJob(ctx, r.catalogue, testPodcastID)
			catMust(t, e)
			catMust(t, ingestCatalogueEpisode(ctx, r, fixtureHTTP(func(req *http.Request) (*http.Response, error) { return syntheticResponse(req, raw, "audio/flac"), nil }), j))
			v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
			catMust(t, e)
			if v.protected != tc.protected {
				t.Fatalf("protected=%t want %t", v.protected, tc.protected)
			}
			if v.protected {
				return
			}
			repairBytes(t, filepath.Join(media, v.folder, v.name), raw)
			g := newRSSNativeTLS(t, r)
			g.action(t, "/settings/distribution", "enable", "", 303)
			path := "/podcasts/" + publicID(testPodcastID) + "/distribution"
			g.action(t, path, "enable", "", 303)
			cred := g.action(t, path, "create", "", 200)
			g.feed(t, testPodcastID, cred, 1)
			code, _, delivered := g.exchange(t, "GET", "/archive/"+testPodcastID+"/media/"+j.id, cred, nil, nil)
			if code != 200 || !bytes.Equal(raw, delivered) {
				t.Fatal("incorrect RSS publication", code)
			}
		})
	}
}
