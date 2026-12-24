package podcairn

import (
	"bytes"
	"database/sql"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// madeAudio encodes a synthetic tone.
func madeAudio(t *testing.T, name string, args ...string) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	args = append([]string{"-v", "error", "-f", "lavfi", "-i", "aevalsrc='0.4*sin(2*PI*(300+200*sin(t*3))*t)+0.2*random(0)*lt(mod(t,1),0.3)':s=44100:d=8", "-ac", "2", "-metadata", "title=Synthetic episode"}, args...)
	mediaTool(t, "ffmpeg", append(args, path)...)
	raw, e := os.ReadFile(path)
	catMust(t, e)
	return raw
}

func madeMP3(t *testing.T) []byte {
	return madeAudio(t, "a.mp3", "-c:a", "libmp3lame", "-b:a", "128k", "-write_xing", "0")
}

// mp3Frames returns where the frames of a sound file begin.
func mp3Frames(t *testing.T, raw []byte) (at []int) {
	t.Helper()
	start, _, _, e := inspectMP3Tag(bytes.NewReader(raw), int64(len(raw)))
	catMust(t, e)
	for p := int(start); p+4 <= len(raw); {
		n := mp3FrameLength(raw[p:][:4])
		if n == 0 {
			break
		}
		at = append(at, p)
		p += n
	}
	return at
}

func splice(raw []byte, from, to int, with ...byte) []byte {
	return bytes.Join([][]byte{raw[:from], with, raw[to:]}, nil)
}

type damagedAudio struct {
	name, mime string
	raw        func(*testing.T) []byte
	want       copyOutcome // empty for a file that is delivered as it is
	lost       bool        // the copy has to say that audio may be missing
	reference  bool        // the audio is the one of the undamaged source
	source     func(*testing.T) []byte
}

func damagedFixtures() []damagedAudio {
	mp3Case := func(name string, damage func(*testing.T, []byte) []byte) damagedAudio {
		return damagedAudio{name: name, mime: "audio/mpeg", raw: func(t *testing.T) []byte { return damage(t, madeMP3(t)) }, want: copyReady}
	}
	riff := func(raw []byte, id string) int { return bytes.Index(raw, []byte(id)) }
	return []damagedAudio{
		mp3Case("mp3 foreign bytes", func(t *testing.T, b []byte) []byte {
			at := mp3Frames(t, b)[100]
			return splice(b, at, at, []byte(strings.Repeat("foreign", 90))...)
		}),
		mp3Case("mp3 lost bytes", func(t *testing.T, b []byte) []byte {
			at := mp3Frames(t, b)[100]
			return splice(b, at+20, at+300)
		}).losing(),
		mp3Case("mp3 joined with a large tag", func(t *testing.T, b []byte) []byte {
			picture := append([]byte("\x00image/png\x00\x03\x00"), bytes.Repeat([]byte("pixel"), 1<<13)...)
			tag := append(id3FrameHeader(3, "APIC", int64(len(picture))), picture...)
			return bytes.Join([][]byte{b, id3Header(3, int64(len(tag))), tag, b[mp3Frames(t, b)[0]:]}, nil)
		}),
		mp3Case("mp3 joined files", func(t *testing.T, b []byte) []byte { return append(append([]byte{}, b...), b...) }),
		mp3Case("mp3 trailing bytes", func(t *testing.T, b []byte) []byte { return append(b, strings.Repeat("trailing", 40)...) }),
		mp3Case("mp3 leading bytes", func(t *testing.T, b []byte) []byte {
			return append([]byte("foreign"), b[mp3Frames(t, b)[0]:]...)
		}),
		mp3Case("mp3 damaged tag", func(t *testing.T, b []byte) []byte { b[4] = 9; b[25] ^= 0x80; return b }),
		mp3Case("mp3 tag size wrong", func(t *testing.T, b []byte) []byte { b[8], b[9] = 0x10, 0; return b }),
		mp3Case("mp3 linked picture", func(t *testing.T, b []byte) []byte {
			audio := b[mp3Frames(t, b)[0]:]
			picture := []byte("\x00-->\x00\x03\x00https://picture.example/track.png")
			body := append(append(id3FrameHeader(3, "TIT2", 5), "\x00Tone"...), append(id3FrameHeader(3, "APIC", int64(len(picture))), picture...)...)
			return append(append(id3Header(3, int64(len(body))), body...), audio...)
		}),
		{name: "aac foreign bytes", mime: "audio/aac", want: copyReady, raw: func(t *testing.T) []byte {
			b := madeAudio(t, "a.aac", "-c:a", "aac")
			w := &frameWindow{src: bytes.NewReader(b), size: int64(len(b))}
			at := int64(0)
			for range 60 {
				n, _ := w.frame(at)
				at += n
			}
			return splice(b, int(at), int(at), []byte("foreign bytes")...)
		}},
		{name: "flac damaged comment", mime: "audio/flac", want: copyReady, reference: true, raw: func(t *testing.T) []byte {
			b := madeAudio(t, "a.flac")
			b[riff(b, "title=")-1] = 0xff
			return b
		}, source: func(t *testing.T) []byte { return madeAudio(t, "a.flac") }},
		{name: "opus damaged comment", mime: "audio/ogg", want: copyReady, reference: true, raw: func(t *testing.T) []byte {
			b := madeAudio(t, "a.opus", "-c:a", "libopus")
			return patchOggPage(b, riff(b, "title=")-1, 0xff)
		}, source: func(t *testing.T) []byte { return madeAudio(t, "a.opus", "-c:a", "libopus") }},
		{name: "vorbis cut off", mime: "audio/ogg", want: copyReady, raw: func(t *testing.T) []byte {
			b := madeAudio(t, "a.ogg", "-c:a", "libvorbis", "-af", "aloop=loop=7:size=352800")
			return b[:len(b)-50]
		}, lost: true},
		{name: "vorbis trailing bytes", mime: "audio/ogg", want: copyReady, reference: true, raw: func(t *testing.T) []byte {
			return append(madeAudio(t, "a.ogg", "-c:a", "libvorbis"), "trailing bytes"...)
		}, source: func(t *testing.T) []byte { return madeAudio(t, "a.ogg", "-c:a", "libvorbis") }},
		{name: "m4a damaged metadata", mime: "audio/mp4", want: copyReady, reference: true, raw: func(t *testing.T) []byte {
			b := madeAudio(t, "a.m4a", "-c:a", "aac")
			b[riff(b, "ilst")-1] = 0xff
			return b
		}, source: func(t *testing.T) []byte { return madeAudio(t, "a.m4a", "-c:a", "aac") }},
		{name: "m4a unknown box", mime: "audio/mp4", want: copyReady, reference: true, raw: func(t *testing.T) []byte {
			return append(madeAudio(t, "a.m4a", "-c:a", "aac"), "\x00\x00\x00\x10uuidforeign!"...)
		}, source: func(t *testing.T) []byte { return madeAudio(t, "a.m4a", "-c:a", "aac") }},
		{name: "wav unknown size", mime: "audio/wav", want: copyReady, reference: true, raw: func(t *testing.T) []byte {
			b := madeAudio(t, "a.wav")
			copy(b[4:], "\xff\xff\xff\xff")
			copy(b[riff(b, "data")+4:], "\xff\xff\xff\xff")
			return b
		}, source: func(t *testing.T) []byte { return madeAudio(t, "a.wav") }},
		{name: "aiff foreign chunk", mime: "audio/aiff", want: copyReady, reference: true, raw: func(t *testing.T) []byte {
			b := append(madeAudio(t, "a.aiff"), "XTRA\x00\x00\x00\x04data"...)
			binary.BigEndian.PutUint32(b[4:], uint32(len(b)-8))
			return b
		}, source: func(t *testing.T) []byte { return madeAudio(t, "a.aiff") }},
		{name: "matroska damaged tags", mime: "audio/webm", want: copyReady, reference: true, raw: func(t *testing.T) []byte {
			b := madeAudio(t, "a.webm", "-c:a", "libopus")
			at := bytes.LastIndex(b, []byte("\x12\x54\xc3\x67")) + 4
			_, n, _ := ebmlVint(b[at:], false)
			b[at+n] = 0
			return b
		}, source: func(t *testing.T) []byte { return madeAudio(t, "a.webm", "-c:a", "libopus") }},
		// Leaving out audio of another kind would lose a part of the episode.
		mp3CaseRefused("mp3 two sample rates", func(t *testing.T, b []byte) []byte {
			other := madeAudio(t, "b.mp3", "-c:a", "libmp3lame", "-ar", "48000", "-write_xing", "0", "-t", "2")
			return append(b, other[mp3Frames(t, other)[0]:]...)
		}),
		mp3CaseRefused("mp3 few frames of another kind", func(t *testing.T, b []byte) []byte {
			other := madeAudio(t, "b.mp3", "-c:a", "libmp3lame", "-ar", "48000", "-write_xing", "0", "-t", "2")
			from, at := mp3Frames(t, other), mp3Frames(t, b)[100]
			return splice(b, at, at, other[from[4]:from[8]]...)
		}),
		mp3CaseRefused("mp3 long gap", func(t *testing.T, b []byte) []byte {
			b = bytes.Join([][]byte{b, b, b, b, b}, nil)
			at := mp3Frames(t, b[:len(b)/5])[100]
			return splice(b, at, at, bytes.Repeat([]byte("foreign!"), 25000)...)
		}),
		{name: "vorbis damaged page", mime: "audio/ogg", want: copyUnrepairable, raw: func(t *testing.T) []byte {
			// The last page is sound, but the copy would end before it.
			b := bytes.Repeat(madeAudio(t, "a.ogg", "-c:a", "libvorbis"), 4)
			last := bytes.LastIndex(b, []byte("OggS"))
			b[last-10] ^= 0xff
			return b
		}},
		{name: "wav shorter than it says", mime: "audio/wav", want: copyUnrepairable, raw: func(t *testing.T) []byte {
			b := madeAudio(t, "a.wav")
			return b[:len(b)-4]
		}},
		{name: "wav with more samples in fact", mime: "audio/wav", want: copyUnrepairable, raw: func(t *testing.T) []byte {
			b := madeAudio(t, "a.wav")
			at := riff(b, "data")
			b = splice(b, at, at, []byte("fact\x04\x00\x00\x00\x00\x00\x00\x01")...)
			binary.LittleEndian.PutUint32(b[4:], uint32(len(b)-8))
			return b
		}},
		{name: "wav with two parts", mime: "audio/wav", want: copyUnrepairable, raw: func(t *testing.T) []byte {
			b := append(madeAudio(t, "a.wav"), "data\x04\x00\x00\x00\x01\x02\x03\x04"...)
			binary.LittleEndian.PutUint32(b[4:], uint32(len(b)-8))
			return b
		}},
		{name: "flac damaged audio", mime: "audio/flac", want: copyUnrepairable, raw: func(t *testing.T) []byte {
			b := madeAudio(t, "a.flac")
			b[len(b)/2] ^= 0xff
			return b
		}},
	}
}

func (v damagedAudio) losing() damagedAudio { v.lost = true; return v }

func mp3CaseRefused(name string, damage func(*testing.T, []byte) []byte) damagedAudio {
	return damagedAudio{name: name, mime: "audio/mpeg", raw: func(t *testing.T) []byte { return damage(t, madeMP3(t)) }, want: copyUnrepairable}
}

// patchOggPage changes one byte and renews the checksum of its page.
func patchOggPage(b []byte, at int, v byte) []byte {
	from := bytes.LastIndex(b[:at], []byte("OggS"))
	to := from + 27 + int(b[from+26])
	for _, n := range b[from+27 : to] {
		to += int(n)
	}
	b[at] = v
	clear(b[from+22 : from+26])
	binary.LittleEndian.PutUint32(b[from+22:], oggCRC(b[from:to]))
	return b
}

func ingestDamaged(t *testing.T, r *archiveRoots, media, mime string, raw []byte) catalogueJob {
	t.Helper()
	nativeIngestFixture(t, r, media, 1)
	catMust(t, os.Remove(filepath.Join(media, "Example", "retained.mp3")))
	j, e := nextCatalogueJob(t.Context(), r.catalogue, testPodcastID)
	catMust(t, e)
	j.ep.EnclosureLength = 0
	catMust(t, ingestCatalogueEpisode(t.Context(), r, sizedClient(mime, raw), j))
	return j
}

func sizedClient(mime string, raw []byte) HTTPClient {
	return fixtureHTTP(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Request: req, ContentLength: int64(len(raw)), Header: http.Header{"Content-Type": {mime}}, Body: io.NopCloser(bytes.NewReader(raw))}, nil
	})
}

func sweepOnce(t *testing.T, r *archiveRoots) (steps int) {
	t.Helper()
	p := promotionSweep{before: time.Now().Add(time.Minute).UnixMilli()}
	for ; ; steps++ {
		v, ok := p.next(t.Context(), r.catalogue, time.Now())
		if !ok {
			return steps
		}
		if got := tryProtectedPromotion(t.Context(), r, v); got != promotionExamined {
			t.Fatal("original not examined:", got)
		}
		p.apply(v, promotionExamined, time.Now())
	}
}

func copyOutcomeOf(t *testing.T, r *archiveRoots, episode string) (v copyOutcome) {
	t.Helper()
	e := r.catalogue.read(t.Context(), func(q *sql.Conn) error {
		return q.QueryRowContext(t.Context(), `SELECT outcome FROM delivery_copies WHERE episode_id=?`, episode).Scan(&v)
	})
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		t.Fatal(e)
	}
	return v
}

func pcmOf(t *testing.T, raw []byte) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "decode")
	catMust(t, os.WriteFile(path, raw, 0600))
	return decodedPCM(t, path)
}

// A damaged but complete original stays private and unchanged, while apps get
// a repaired copy that plays from beginning to end.
func TestDeliveryCopiesNative(t *testing.T) {
	for _, tc := range damagedFixtures() {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			raw := tc.raw(t)
			r, _, media := syntheticArchive(t)
			j := ingestDamaged(t, r, media, tc.mime, raw)
			requirePrivateOriginal(t, r, j.id)
			if n := sweepOnce(t, r); n != 1 {
				t.Fatal("examined", n)
			}
			if got := copyOutcomeOf(t, r, j.id); got != tc.want {
				t.Fatal("outcome", got)
			}
			if n := sweepOnce(t, r); n != 0 {
				t.Fatal("examined again")
			}
			g := newRSSNativeTLS(t, r)
			manage := "/podcasts/" + publicID(testPodcastID) + "/distribution"
			g.action(t, "/settings/distribution", "enable", "", 303)
			g.action(t, manage, "enable", "", 303)
			cred := g.action(t, manage, "create", "", 200)
			v, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
			catMust(t, e)
			dir, e := protectedDirectory(ctx, r, testPodcastID, false)
			catMust(t, e)
			defer dir.Close()
			stored, e := os.ReadFile(filepath.Join(anchorDir(dir), v.name))
			if e != nil || !bytes.Equal(stored, raw) {
				t.Fatal("original changed", e)
			}
			path := "/archive/" + testPodcastID + "/media/" + j.id
			if tc.want != copyReady {
				g.feed(t, testPodcastID, cred, 0)
				if code, _, _ := g.exchange(t, "GET", path, cred, nil, nil); code != 404 {
					t.Fatal("damaged original delivered", code)
				}
				return
			}
			doc := g.feed(t, testPodcastID, cred, 1)
			code, head, body := g.exchange(t, "GET", path, cred, nil, nil)
			if code != 200 || int64(len(body)) != doc.Channel.Items[0].Enclosure.Length || head.Get("ETag") != `"`+catalogueDigest(body)+`"` || head.Get("Content-Type") != doc.Channel.Items[0].Enclosure.Type {
				t.Fatal("wrong copy", code, len(body), doc.Channel.Items[0].Enclosure, head)
			}
			for _, at := range []int{0, len(body) / 2, len(body) - 10} {
				code, _, part := g.exchange(t, "GET", path, cred, http.Header{"Range": {"bytes=" + strconv.Itoa(at) + "-" + strconv.Itoa(at+9)}}, nil)
				if code != 206 || !bytes.Equal(part, body[at:at+10]) {
					t.Fatal("wrong range", code, at)
				}
			}
			pcm := pcmOf(t, body)
			if tc.reference && !bytes.Equal(pcm, pcmOf(t, tc.source(t))) {
				t.Fatal("audio changed")
			}
			if len(pcm) < 7*44100*4 {
				t.Fatal("audio lost", len(pcm))
			}
			view, e := readEpisodeInspection(ctx, r.catalogue, testPodcastID, j.id, "")
			catMust(t, e)
			if view.Copy == nil || view.Copy.Size != int64(len(body)) || !strings.Contains(view.RSSState, "repaired copy") {
				t.Fatal("episode page", view.Copy, view.RSSState)
			}
			if tc.lost && view.Copy.Lost == "" || tc.reference && view.Copy.Lost != "" {
				t.Fatal("missing audio", view.Copy.Lost)
			}
			if notes := doc.Channel.Items[0].Description; (view.Copy.Lost != "") != strings.Contains(notes, "about "+view.Copy.Lost+" seconds") || view.Copy.Lost == "" && notes != "" {
				t.Fatal("warning in the notes", view.Copy.Lost, notes)
			}
			catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) error {
				var problem bool
				e := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM episodes e WHERE `+undeliveredOriginalSQL+`)`).Scan(&problem)
				if problem {
					t.Error("delivered episode shown as a problem")
				}
				return e
			}))
		})
	}
}

func repairedForTest(t *testing.T, raw []byte, name string, meta PodcastMeta) []byte {
	t.Helper()
	j := catalogueJob{reserved: name, meta: meta}
	src := bytes.NewReader(raw)
	recipes, e := repairMedia(t.Context(), src, int64(len(raw)), "Archived title", j)
	catMust(t, e)
	for _, r := range recipes {
		encoded, e := r.encode()
		catMust(t, e)
		stored, e := decodeRecipe(encoded, int64(len(raw)))
		catMust(t, e)
		if _, e = inspectCatalogueMedia(t.Context(), assembledMedia{src, stored}, stored.size, mediaGeneric, j); e != nil {
			continue
		}
		out, e := io.ReadAll(io.NewSectionReader(assembledMedia{src, stored}, 0, stored.size))
		catMust(t, e)
		return out
	}
	t.Fatal("not repaired")
	return nil
}

func classifiedMeta(private ...string) PodcastMeta {
	return PodcastMeta{metadataClassified: true, descriptiveMetadata: true, privateMetadata: private}
}

func tagFrame(version byte, id, body string) string {
	return string(id3FrameHeader(version, id, int64(len(body)))) + body
}

// Only the frame with a private value, or with a defect, goes. Chapters stay
// and lose their file positions, which no longer hold.
func TestRepairedTagKeepsSoundFrames(t *testing.T) {
	const secret = "synthetic-private-value"
	audio := syntheticMPEG(40)
	chapter := func(v byte, sub string) string {
		return tagFrame(v, "CHAP", "one\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x00\x10\x00\x00\x00\x20"+sub)
	}
	for _, v := range []byte{3, 4} {
		body := tagFrame(v, "TIT2", "\x00Publisher title") + tagFrame(v, "TXXX", "\x00token\x00"+secret) +
			tagFrame(v, "TPE1", "\x07broken encoding") + chapter(v, tagFrame(v, "TIT2", "\x00Chapter one")+tagFrame(v, "WXXX", "\x00\x00https://media.invalid/"+secret))
		raw := append(append(id3Header(v, int64(len(body))), body...), audio...)
		out := repairedForTest(t, raw, "a.mp3", classifiedMeta(secret))
		if bytes.Contains(out, []byte(secret)) || bytes.Contains(out, []byte("broken")) {
			t.Fatal("unfit frame kept")
		}
		for _, want := range []string{"Publisher title", "Chapter one", "\xff\xff\xff\xff\xff\xff\xff\xff"} {
			if !bytes.Contains(out, []byte(want)) {
				t.Fatalf("version %d lost %q", v, want)
			}
		}
		if !bytes.HasSuffix(out, audio) {
			t.Fatal("audio changed")
		}
	}

	// Chapters that contradict each other go; the rest stays.
	body := tagFrame(3, "TIT2", "\x00Publisher title") + chapter(3, "") + chapter(3, "")
	raw := append(append(id3Header(3, int64(len(body))), body...), audio...)
	out := repairedForTest(t, raw, "a.mp3", classifiedMeta())
	if bytes.Contains(out, []byte("CHAP")) || !bytes.Contains(out, []byte("Publisher title")) || !bytes.HasSuffix(out, audio) {
		t.Fatal("contradicting chapters")
	}

	// Without any usable frame the copy has the title of the archive.
	body = tagFrame(3, "TPE1", "\x07broken encoding")
	raw = append(append(id3Header(3, int64(len(body))), body...), audio...)
	out = repairedForTest(t, raw, "a.mp3", classifiedMeta())
	_, _, frames, e := inspectMP3Tag(bytes.NewReader(out), int64(len(out)))
	catMust(t, e)
	if len(frames) != 1 || frames[0].id != "TIT2" {
		t.Fatal("title missing", frames)
	}

	// Older tags, and numbers in the form of version 3 inside version 4.
	body = "TT2\x00\x00\x05\x00Tone" + "TP1\x00\x00\x02\x07x"
	raw = append(append(id3Header(2, int64(len(body))), body...), audio...)
	if out = repairedForTest(t, raw, "a.mp3", classifiedMeta()); !bytes.Contains(out, []byte("\x00Tone")) {
		t.Fatal("version 2 title lost")
	}
	long := "\x00" + strings.Repeat("long text ", 30)
	body = "COMM\x00\x00" + string([]byte{byte((len(long) + 4) >> 8), byte(len(long) + 4)}) + "\x00\x00\x00eng" + long + tagFrame(4, "TIT2", "\x00Later title")
	raw = append(append(id3Header(4, int64(len(body))), body...), audio...)
	if out = repairedForTest(t, raw, "a.mp3", classifiedMeta()); !bytes.Contains(out, []byte("Later title")) {
		t.Fatal("frames behind a plain number lost")
	}
}

// A frame that lacks what it borrows from lost ones is silent, not noise, and
// takes the same time.
func TestRepairedReservoir(t *testing.T) {
	raw := madeMP3(t)
	at := mp3Frames(t, raw)
	cut := splice(raw, at[100]+30, at[103])
	out := repairedForTest(t, cut, "a.mp3", classifiedMeta())
	frames := mp3Frames(t, out)
	if len(frames) != len(at)-3 {
		t.Fatal("frames", len(frames), len(at))
	}
	borrowed := func(b []byte, p int) int { return int(b[p+4])<<1 | int(b[p+5]>>7) }
	silent := 0
	for i := 100; i < 104; i++ {
		p, q := frames[i], at[i+3]
		if bytes.Equal(out[p:p+36], raw[q:q+36]) {
			continue
		}
		silent++
		if borrowed(raw, q) == 0 || !allZero(out[p+4:p+36]) || !bytes.Equal(out[p+36:frames[i+1]], raw[q+36:at[i+4]]) {
			t.Fatal("wrong frame changed", i)
		}
	}
	if silent == 0 || !bytes.Equal(out[frames[104]:], raw[at[107]:]) {
		t.Fatal("silent frames", silent)
	}
	if crc := mpegCRC(mpegCRC(0xffff, []byte{0x90, 0x64}), make([]byte, 32)); crc == 0 {
		t.Fatal("checksum")
	}
}

func TestDeliveryRecipeBounds(t *testing.T) {
	original := bytes.Repeat([]byte("0123456789"), 100)
	r := &deliveryRecipe{}
	r.keep(0, 10)
	r.keep(10, 25)
	r.literal([]byte("ab"))
	r.literal([]byte("cd"))
	r.fill('.', 1000)
	r.keep(990, 1000)
	if len(r.parts) != 4 {
		t.Fatal("parts not joined", len(r.parts))
	}
	want := append(append(append(bytes.Clone(original[:25]), "abcd"...), bytes.Repeat([]byte{'.'}, 1000)...), original[990:]...)
	encoded, e := r.encode()
	catMust(t, e)
	r, e = decodeRecipe(encoded, int64(len(original)))
	catMust(t, e)
	v := assembledMedia{bytes.NewReader(original), r}
	for from := 0; from <= len(want); from += 7 {
		for _, n := range []int{1, 3, 40, len(want)} {
			b := make([]byte, n)
			got, e := v.ReadAt(b, int64(from))
			end := min(from+n, len(want))
			if !bytes.Equal(b[:got], want[from:end]) || (got < n) != (e == io.EOF) {
				t.Fatal(from, n, got, e)
			}
		}
	}
	if _, e = decodeRecipe(encoded, 999); e == nil {
		t.Fatal("range outside the original accepted")
	}
	for i := range encoded {
		if _, e = decodeRecipe(encoded[:i], 1000); i != 0 && e == nil {
			if cut, _ := decodeRecipe(encoded[:i], 1000); cut.size >= r.size {
				t.Fatal("incomplete recipe accepted", i)
			}
		}
	}
	for _, bad := range [][]byte{nil, {9, 1}, {recipeKeep, 0, 0}, {recipeLiteral, 5, 'a'}, {recipeFill, 1}, append([]byte{recipeFill}, bytes.Repeat([]byte{0xff}, 10)...)} {
		if _, e = decodeRecipe(bad, 1000); e == nil {
			t.Fatal("accepted", bad)
		}
	}
	// The bounds hold while a recipe is collected.
	many, long := &deliveryRecipe{}, &deliveryRecipe{}
	for i := int64(0); i <= maxRecipeParts; i++ {
		many.keep(i*2, i*2+1)
		long.literal(make([]byte, 100))
	}
	for _, r := range []*deliveryRecipe{many, long} {
		all := &deliveryRecipe{}
		all.keep(0, 5)
		all.append(r)
		if _, e = r.encode(); !errors.Is(e, errMediaInspectionLimit) || !r.over || len(r.parts) != 0 || !all.over || all.size != 0 {
			t.Fatal("unbounded recipe", e)
		}
	}
	// Two recipes that begin with the same bytes don't share them.
	tag := &deliveryRecipe{}
	tag.literal([]byte("tag"))
	tag.parts[0].data = append(make([]byte, 0, 64), "tag"...)
	one, two := &deliveryRecipe{}, &deliveryRecipe{}
	one.append(tag)
	two.append(tag)
	one.literal([]byte("1"))
	two.literal([]byte("2"))
	if string(one.parts[0].data) != "tag1" || string(two.parts[0].data) != "tag2" {
		t.Fatal("shared bytes")
	}
	// The original became shorter.
	if _, e = io.ReadAll(io.NewSectionReader(assembledMedia{bytes.NewReader(original[:500]), r}, 0, r.size)); !errors.Is(e, io.ErrUnexpectedEOF) {
		t.Fatal("missing bytes not noticed", e)
	}
}

// No recipe and no crash for arbitrary damage: every offered copy is well
// formed, whatever the file contains.
func TestRepairArbitraryDamage(t *testing.T) {
	names := []string{"plain.mp3", "audio.flac", "vorbis.ogg", "audio.opus", "aac.m4a", "chapters-cover.m4b", "chapters-v4.mp3"}
	for _, name := range names {
		raw, e := os.ReadFile("testdata/media/" + name)
		catMust(t, e)
		for i := range 150 {
			b := bytes.Clone(raw)
			at := i * 7919 % len(b)
			if i%3 == 0 {
				at = i % min(len(b), 600)
			}
			b[at] ^= byte(i*37 + 1)
			if i%5 == 0 {
				b = b[:len(b)-i%len(b)/2]
			}
			recipes, _ := repairMedia(t.Context(), bytes.NewReader(b), int64(len(b)), "Title", catalogueJob{meta: classifiedMeta()})
			for _, r := range recipes {
				encoded, e := r.encode()
				if e != nil {
					continue
				}
				if _, e = decodeRecipe(encoded, int64(len(b))); e != nil {
					t.Fatal(name, i, e)
				}
			}
		}
	}
}

// The copy lives as long as its original: it survives a backup, is never
// offered with a private value, and goes with the original.
func TestDeliveryCopyLifecycleNative(t *testing.T) {
	ctx := t.Context()
	r, config, media := syntheticArchive(t)
	raw := madeMP3(t)
	at := mp3Frames(t, raw)[100]
	const marker = "Marker 48151623"
	body := tagFrame(3, "TIT2", "\x00"+marker) + tagFrame(3, "TPE1", "\x00Publisher")
	raw = append(append(id3Header(3, int64(len(body))), body...), splice(raw[mp3Frames(t, raw)[0]:], at, at, []byte(strings.Repeat("foreign", 90))...)...)
	j := ingestDamaged(t, r, media, "audio/mpeg", raw)
	requirePrivateOriginal(t, r, j.id)
	examineStoredOriginal(ctx, r, j.id)
	if copyOutcomeOf(t, r, j.id) != copyReady || sweepOnce(t, r) != 0 {
		t.Fatal("no copy after the download")
	}
	read := func(r *archiveRoots) (v *deliveryCopy) {
		catMust(t, r.catalogue.read(ctx, func(q *sql.Conn) (e error) {
			v, e = storedDeliveryCopy(ctx, q, j.id, catalogueDigest(raw), int64(len(raw)))
			return e
		}))
		return v
	}
	v := read(r)
	out, e := io.ReadAll(io.NewSectionReader(assembledMedia{bytes.NewReader(raw), v.recipe}, 0, v.size))
	if e != nil || catalogueDigest(out) != v.hash || !bytes.Contains(out, []byte(marker)) {
		t.Fatal("stored copy", e)
	}

	// What the decoder could not get through is tried again after a day, and
	// after a restart.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		return recordDeliveryCopy(ctx, tx, j.id, &deliveryCopy{outcome: copyUndecoded, original: catalogueDigest(raw)})
	}))
	next := func(now time.Time, started int64) bool {
		p := promotionSweep{before: now.UnixMilli() + 1, started: started}
		_, ok := p.next(ctx, r.catalogue, now)
		return ok
	}
	if now := time.Now(); next(now, 0) || !next(now.Add(undecodedRetryInterval+time.Minute), 0) || !next(now, now.Add(time.Minute).UnixMilli()) {
		t.Fatal("undecoded original")
	}
	if e = r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`UPDATE delivery_copies SET outcome='invented'`)
		return e
	}); !errors.Is(e, errCatalogue) {
		t.Fatal("unknown outcome accepted", e)
	}
	// A late result, about other bytes or while the original is being moved,
	// changes nothing.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { return forgetDeliveryCopy(ctx, tx, j.id) }))
	if sweepOnce(t, r) != 1 || copyOutcomeOf(t, r, j.id) != copyReady {
		t.Fatal("no new copy")
	}
	late := func(original string) {
		t.Helper()
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			return recordDeliveryCopy(ctx, tx, j.id, &deliveryCopy{outcome: copyUnrepairable, original: original})
		}))
		if w := read(r); w.hash != v.hash {
			t.Fatal("late result recorded")
		}
	}
	late(catalogueDigest(nil))
	moving := func(statement string) {
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { _, e := tx.Exec(statement); return e }))
	}
	moving(`INSERT INTO protected_promotions(episode_id,private_mount,private_device,private_inode,public_mount,public_device,public_inode,file_mount,file_device,file_inode,size,sha256) SELECT episode_id,1,1,1,1,1,2,1,1,3,final_size,final_sha256 FROM episodes WHERE final_sha256 IS NOT NULL`)
	late(catalogueDigest(raw))
	moving(`DELETE FROM protected_promotions`)

	cfg := remapConfig(config, media, "shared")
	catMust(t, r.Close())
	bundle := privateTestDir(t, filepath.Join(t.TempDir(), "backup"))
	catMust(t, backupArchive(ctx, cfg, bundle, false))
	for _, logical := range []bool{false, true} {
		target := emptyRestoreTargets(t, cfg)
		catMust(t, restoreArchiveMode(ctx, target, bundle, false, logical))
		r, _, e = openStartupArchive(ctx, target, false, false)
		catMust(t, e)
		if w := read(r); w.hash != v.hash || w.size != v.size || w.scan != v.scan {
			t.Fatal("copy changed by the backup")
		}
		requirePrivateOriginal(t, r, j.id)
		catMust(t, r.Close())
	}

	r, _, e = openStartupArchive(ctx, cfg, false, false)
	catMust(t, e)
	defer r.Close()
	g := newRSSNativeTLS(t, r)
	manage := "/podcasts/" + publicID(testPodcastID) + "/distribution"
	g.action(t, "/settings/distribution", "enable", "", 303)
	g.action(t, manage, "enable", "", 303)
	cred := g.action(t, manage, "create", "", 200)
	g.feed(t, testPodcastID, cred, 1)
	path := "/archive/" + testPodcastID + "/media/" + j.id
	restrict := func(value string) {
		catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
			return retainPrivateLocators(ctx, tx, testPodcastID, map[string]bool{"https://media.invalid/x?token=" + value: true})
		}))
	}
	restrict("unrelated-value")
	g.feed(t, testPodcastID, cred, 1)
	// The value becomes known after the copy was proven, before it is sent.
	g.delivery.beforeBody = func() { restrict("another-value") }
	if code, _, _ := g.exchange(t, "GET", path, cred, nil, nil); code != 503 {
		t.Fatal("sent with an older proof", code)
	}
	g.delivery.beforeBody = func() { r.catalogue.commits.Add(1) }
	if code, _, _ := g.exchange(t, "GET", path, cred, nil, nil); code != 200 {
		t.Fatal("refused without a change", code)
	}
	g.delivery.beforeBody = nil
	restrict("48151623")
	g.feed(t, testPodcastID, cred, 0)
	if code, _, _ := g.exchange(t, "GET", path, cred, nil, nil); code != 404 {
		t.Fatal("private value delivered", code)
	}
	// Examined under the new context, the copy lacks only that frame.
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error { return forgetDeliveryCopy(ctx, tx, j.id) }))
	sweepOnce(t, r)
	g.feed(t, testPodcastID, cred, 1)
	code, _, b := g.exchange(t, "GET", path, cred, nil, nil)
	if code != 200 || bytes.Contains(b, []byte("48151623")) || !bytes.Contains(b, []byte("Publisher")) {
		t.Fatal("renewed copy", code)
	}

	// A changed original is not delivered in any form.
	dir, e := protectedDirectory(ctx, r, testPodcastID, false)
	catMust(t, e)
	defer dir.Close()
	target, e := loadVerificationTarget(ctx, r.catalogue, testPodcastID, j.id)
	catMust(t, e)
	f, e := os.OpenFile(filepath.Join(anchorDir(dir), target.name), os.O_WRONLY, 0)
	catMust(t, e)
	_, e = f.WriteAt([]byte{raw[len(raw)-1] ^ 1}, int64(len(raw)-1))
	catMust(t, errors.Join(e, f.Close()))
	if code, _, _ = g.exchange(t, "GET", path, cred, nil, nil); code == 200 {
		t.Fatal("changed original delivered")
	}
	catMust(t, r.catalogue.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.Exec(`DELETE FROM protected_originals`)
		return e
	}))
	catalogueCount(t, r.catalogue, "delivery_copies", 0)
}

// The end of a transfer that is not proven complete is never taken for damage.
func TestDeliveryCopyNeedsWholeEndNative(t *testing.T) {
	for _, framed := range []bool{true, false} {
		r, _, media := syntheticArchive(t)
		raw := madeMP3(t)
		at := mp3Frames(t, raw)[100]
		raw = splice(raw[:len(raw)-100], at, at, []byte(strings.Repeat("foreign", 90))...)
		j := ingestDamaged(t, r, media, "audio/mpeg", raw)
		if !framed {
			catMust(t, r.catalogue.write(t.Context(), func(tx *sql.Tx) error { _, e := tx.Exec(`DELETE FROM media_receipts`); return e }))
		}
		sweepOnce(t, r)
		want := copyUnrepairable
		if framed {
			want = copyReady
		}
		if got := copyOutcomeOf(t, r, j.id); got != want {
			t.Fatal(framed, got)
		}
		if sweepOnce(t, r) != 0 {
			t.Fatal("examined again")
		}
	}
}

func TestLostAudioLimit(t *testing.T) {
	for length, want := range map[int64]int64{0: 10_000, 60_000: 3_000, 600_000: 30_000, 8 * 3600_000: 30_000} {
		if got := lostAudioLimit(length); got != want {
			t.Error(length, got)
		}
	}
}

// How much audio a copy may lack is stated, and tags are not taken for audio.
func TestRepairStatesMissingAudio(t *testing.T) {
	const frame = 27 // milliseconds, rounded up
	audio := syntheticMPEG(1000)
	at := 100 * 417
	picture := append(id3Header(3, 400<<10), make([]byte, 400<<10)...)
	ape := append([]byte("APETAGEX\xd0\x07\x00\x00\x20\x03\x00\x00\x01\x00\x00\x00\x00\x00\x00\xa0"), make([]byte, 8+800)...)
	for name, c := range map[string]struct {
		raw      []byte
		min, max int64
	}{
		"sound":          {audio, 0, 0},
		"tag between":    {splice(audio, at, at, picture...), 0, 0},
		"tag at the end": {append(append([]byte{}, audio...), ape...), 0, 0},
		"foreign bytes":  {splice(audio, at, at, bytes.Repeat([]byte("x"), 4170)...), 10 * frame, 13 * frame},
		"cut frame":      {audio[:len(audio)-10], 1, 3 * frame},
		"many gaps":      {bytes.Repeat(append(append([]byte{}, audio[:41700]...), "gap"...), 20), 19 * frame, 30 * frame},
	} {
		r, _, e := repairFrames(t.Context(), bytes.NewReader(c.raw), 0, 0, int64(len(c.raw)))
		if e != nil {
			t.Error(name, e)
			continue
		}
		if r.lost < c.min || r.lost > c.max {
			t.Error(name, r.lost, c.min, c.max)
		}
	}
	// More than the limit is not offered.
	raw := splice(syntheticMPEG(5000), at, at, bytes.Repeat([]byte("x"), 500<<10)...)
	recipes, e := repairMedia(t.Context(), bytes.NewReader(raw), int64(len(raw)), "Title", catalogueJob{meta: classifiedMeta()})
	if e != nil || len(recipes) != 0 {
		t.Fatal("offered with a long gap", e, len(recipes))
	}
}

// A hostile file can ask for many small changes. They are not collected beyond
// the bounds of a recipe.
func TestRepairKeepsMemoryBounds(t *testing.T) {
	var page []byte
	for i := range 2 {
		packet := []byte("OpusHead\x01\x02\x00\x00\x80\xbb\x00\x00\x00\x00\x00")
		if i == 1 {
			packet = append([]byte("OpusTags"), bytes.Repeat([]byte("ab"), 100)...)
		}
		b := append([]byte("OggS\x00\x02"), make([]byte, 20)...)
		b[5] = byte(2 - 2*i)
		b = append(append(b, 1, byte(len(packet))), packet...)
		binary.LittleEndian.PutUint32(b[22:], oggCRC(b))
		page = append(page, b...)
	}
	raw := bytes.Repeat(page, 20000)
	recipes, e := repairMedia(t.Context(), bytes.NewReader(raw), int64(len(raw)), "Title", catalogueJob{meta: classifiedMeta()})
	for _, r := range recipes {
		if r.literals > maxRecipeBytes || len(r.parts) > maxRecipeParts {
			t.Fatal("bounds", r.literals, len(r.parts))
		}
	}
	if len(recipes) != 1 { // the end is marked, the comments are not rewritten
		t.Fatal("recipes", len(recipes), e)
	}

	matroska := append([]byte{0x1a, 0x45, 0xdf, 0xa3, 0x80, 0x18, 0x53, 0x80, 0x67, 0x01}, 0, 0, 0, 0, 0, 0, 0)
	void := bytes.Repeat([]byte{0xbf, 0x80}, maxRecipeParts)
	binary.BigEndian.PutUint32(matroska[13:], uint32(len(void)))
	raw = append(matroska, void...)
	if recipes, e := repairMedia(t.Context(), bytes.NewReader(raw), int64(len(raw)), "Title", catalogueJob{meta: classifiedMeta()}); !errors.Is(e, errMediaInspectionLimit) || len(recipes) != 0 {
		t.Fatal("unbounded changes", e, len(recipes))
	}
}

// A check of the copy that runs out of time says nothing about the file.
func TestDeliveryCopyOutOfTimeNative(t *testing.T) {
	limit := mediaCheckLimit
	defer func() { mediaCheckLimit = limit }()
	r, _, media := syntheticArchive(t)
	raw := append(madeMP3(t), "trailing bytes"...)
	mediaCheckLimit = func(size int64) time.Duration {
		if size != int64(len(raw)) {
			return time.Nanosecond
		}
		return limit(size)
	}
	j := ingestDamaged(t, r, media, "audio/mpeg", raw)
	sweepOnce(t, r)
	if got := copyOutcomeOf(t, r, j.id); got != copyUndecoded {
		t.Fatal(got)
	}
}
