package podcairn

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// syntheticMPEG returns n silent MPEG-1 Layer III frames of 417 bytes.
func syntheticMPEG(n int) []byte {
	frame := make([]byte, 417)
	copy(frame, []byte{0xff, 0xfb, 0x90, 0x64})
	return bytes.Repeat(frame, n)
}

func TestPlausibleMediaRetention(t *testing.T) {
	audio := syntheticMPEG(200)
	tag := []byte("ID3\x03\x00\x00\x00\x00\x00\x10TIT2\x00\x00\x00\x06\x00\x00\x00Hello")
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	for _, tc := range []struct {
		name string
		raw  []byte
		keep bool
	}{
		{"zeros at the end", join(tag, audio, make([]byte, 2048)), true},
		{"foreign bytes between frames", join(tag, audio[:417*50], []byte("foreign"), audio[417*50:]), true},
		{"cut frame in the middle", join(tag, audio[:417*50+200], audio[417*51:]), true},
		{"second tag", join(tag, tag, audio), true},
		{"tag inside", join(tag, audio, tag, audio), true},
		{"tag of the wrong size", join([]byte("ID3\x03\x00\x00\x7f\x7f\x7f\x7f"), audio), true},
		{"unusual frame name", join([]byte("ID3\x03\x00\x00\x00\x00\x00\x0cTCM \x00\x00\x00\x02\x00\x00\x00x"), audio), true},
		{"few frames", join(tag, syntheticMPEG(8), []byte("foreign")), false},
		{"mostly foreign", join(tag, syntheticMPEG(40), bytes.Repeat([]byte("text "), 20000)), false},
		{"error page", []byte("ID3 is not available. " + strings.Repeat("<p>Not found</p>", 500)), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, e := os.Create(filepath.Join(t.TempDir(), "raw"))
			catMust(t, e)
			defer src.Close()
			_, e = src.Write(tc.raw)
			catMust(t, e)
			dst, e := os.Create(filepath.Join(t.TempDir(), "stage"))
			catMust(t, e)
			defer dst.Close()
			j := catalogueJob{allowProtected: true, transfer: transferFramed, meta: PodcastMeta{metadataClassified: true, descriptiveMetadata: true}}
			q, e := qualifyCatalogueMedia(t.Context(), dst, src, int64(len(tc.raw)), mediaMPEG, j, nil)
			if !tc.keep {
				if !errors.Is(e, errMediaHeld) || q.format != "" {
					t.Fatal("unrecognizable file kept", q.format, e)
				}
				return
			}
			catMust(t, e)
			if q.format != "mp3" || !q.protected || q.protectedReason != "unqualified-media" {
				t.Fatalf("wrong disposition: %+v", q)
			}
			got, e := os.ReadFile(dst.Name())
			catMust(t, e)
			if !bytes.Equal(got, tc.raw) {
				t.Fatal("original bytes changed")
			}
			j.transfer = transferUnproven
			if _, e = qualifyCatalogueMedia(t.Context(), dst, src, int64(len(tc.raw)), mediaMPEG, j, nil); !errors.Is(e, errMediaHeld) {
				t.Fatal("possibly broken-off download kept", e)
			}
			j.transfer, j.allowProtected = transferFramed, false
			if _, e = qualifyCatalogueMedia(t.Context(), dst, src, int64(len(tc.raw)), mediaMPEG, j, nil); !errors.Is(e, errMediaHeld) {
				t.Fatal("kept although only a deliverable file was asked for", e)
			}
		})
	}
}

// requirePrivateOriginal checks a refused original that is kept but not
// delivered.
func requirePrivateOriginal(t *testing.T, r *archiveRoots, episode string) {
	t.Helper()
	v, e := loadVerificationTarget(t.Context(), r.catalogue, testPodcastID, episode)
	catMust(t, e)
	if !v.protected {
		t.Fatal("refused original delivered")
	}
}

// Every supported format is kept when its structure is refused.
func TestPlausibleFormats(t *testing.T) {
	fixture := func(name string) []byte {
		raw, e := os.ReadFile("testdata/media/" + name)
		catMust(t, e)
		if strings.HasSuffix(name, ".b64") {
			raw, e = base64.StdEncoding.DecodeString(strings.Join(strings.Fields(string(raw)), ""))
			catMust(t, e)
		}
		return raw
	}
	adts := make([]byte, 200)
	copy(adts, []byte{0xff, 0xf1, 0x50, 0x80, 200 >> 3, 200&7<<5 | 0x1f, 0xfc})
	ac3 := make([]byte, 768)
	copy(ac3, []byte{0x0b, 0x77, 0, 0, 0x14, 0x40, 0x40})
	eac3 := make([]byte, 768)
	copy(eac3, []byte{0x0b, 0x77, 0x01, 0x7f, 0x34, 0x86, 0})
	loas := make([]byte, 103)
	copy(loas, []byte{0x56, 0xe0, 100})
	mp2 := make([]byte, 417)
	copy(mp2, []byte{0xff, 0xfd, 0x80, 0})
	ogg := func(packet string) []byte {
		page := append([]byte("OggS"), make([]byte, 22)...)
		page = append(append(page, 1, byte(len(packet))), packet...)
		return append(page, make([]byte, 64)...)
	}
	box := func(name string, body []byte) []byte {
		return append(append(binary.BigEndian.AppendUint32(nil, uint32(8+len(body))), name...), body...)
	}
	movie := func(handler, codec string) []byte {
		hdlr := box("hdlr", append(make([]byte, 8), handler+strings.Repeat("\x00", 12)...))
		stsd := box("stsd", append(make([]byte, 8), box(codec, make([]byte, 28))...))
		return append(append(box("ftyp", []byte("isom\x00\x00\x00\x00")), box("free", make([]byte, 40))...), box("moov", append(hdlr, stsd...))...)
	}
	matroska := func(doctype, codec string) []byte {
		return append([]byte("\x1a\x45\xdf\xa3\x8f\x42\x82\x00"+doctype+"\x86"), append([]byte{0x80 | byte(len(codec))}, codec+strings.Repeat("\x00", 40)...)...)
	}
	const asfAudio, asfVideo = "\x40\x9e\x69\xf8\x4d\x5b\xcf\x11\xa8\xfd\x00\x80\x5f\x5c\x44\x2b", "\xc0\xef\x19\xbc\x4d\x5b\xcf\x11\xa8\xfd\x00\x80\x5f\x5c\x44\x2b"
	pad := strings.Repeat("\x00", 64)
	for _, tc := range []struct {
		name, format string
		raw          []byte
	}{
		{"m4a", "m4a", fixture("aac.m4a")}, {"m4b pictures", "m4a", fixture("chapters-cover.m4b")},
		{"flac", "flac", fixture("audio.flac")}, {"opus", "opus", fixture("audio.opus")}, {"vorbis", "ogg", fixture("vorbis.ogg")},
		{"wavpack", "wv", fixture("hybrid.wv.b64")}, {"amr", "amr", fixture("speech.amr.b64")}, {"amr-wb", "awb", fixture("speech.awb.b64")},
		{"mp3", "mp3", fixture("plain.mp3")}, {"mp2", "mp2", bytes.Repeat(mp2, 20)},
		{"adts", "aac", bytes.Repeat(adts, 20)}, {"ac3", "ac3", bytes.Repeat(ac3, 20)}, {"eac3", "eac3", bytes.Repeat(eac3, 20)}, {"loas", "loas", bytes.Repeat(loas, 20)},
		{"adts stray", "aac", append(append(bytes.Repeat(adts, 20), 0), bytes.Repeat(adts, 20)...)},
		{"loas cut", "loas", bytes.Repeat(loas, 20)[:103*20-7]},
		{"few adts", "", bytes.Repeat(adts, 8)},
		{"speex", "spx", ogg("Speex   1.2")}, {"ogg flac", "oga", ogg("\x7fFLAC\x01")}, {"theora", "", ogg("\x80theora")},
		{"video", "", movie("vide", "avc1")}, {"video and audio", "", append(movie("soun", "avc1"), 0)}, {"movie audio", "m4a", movie("soun", "mp4a")},
		{"webm", "webm", matroska("webm", "A_OPUS")}, {"mka", "mka", matroska("matroska", "A_FLAC")}, {"mkv", "", matroska("matroska", "V_VP9")},
		{"wma", "wma", []byte(asfHeader + pad + asfAudio + pad)}, {"wmv", "", []byte(asfHeader + pad + asfAudio + asfVideo + pad)},
		{"wav", "wav", []byte("RIFF\x00\x00\x00\x00WAVE" + pad)}, {"rf64", "wav", []byte("RF64\x00\x00\x00\x00WAVE" + pad)}, {"riff other", "", []byte("RIFF\x00\x00\x00\x00AVI " + pad)},
		{"w64", "w64", []byte(wave64RIFF + pad)}, {"aiff", "aiff", []byte("FORM\x00\x00\x00\x00AIFC" + pad)}, {"caf", "caf", []byte("caff\x00\x01" + pad)},
		{"au", "au", []byte(".snd" + pad)}, {"tta", "tta", []byte("TTA1" + pad)},
		{"page", "", []byte("<!DOCTYPE html>" + strings.Repeat("<p>Sign in</p>", 400))}, {"zeros", "", make([]byte, 8192)}, {"short", "", []byte("fLaC")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, e := os.Create(filepath.Join(t.TempDir(), "raw"))
			catMust(t, e)
			defer f.Close()
			_, e = f.Write(tc.raw)
			catMust(t, e)
			got, e := plausibleFormat(t.Context(), f, int64(len(tc.raw)))
			if got != tc.format || (e == nil) != (tc.format != "") || e != nil && !errors.Is(e, errMediaHeld) {
				t.Fatal("wrong recognition", got, e)
			}
			if q := mediaForFormat(got); tc.format != "" && q.format == "" {
				t.Fatal("unsupported format", got)
			}
		})
	}
}
