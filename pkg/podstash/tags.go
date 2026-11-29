package podstash

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"sort"
	"strconv"

	"github.com/bogem/id3v2/v2"
)

const maxTagBytes = 5 << 20

var errMediaHeld = errors.New("media format or metadata not qualified for publication")

func syncSafe(b []byte) (int64, bool) {
	if len(b) != 4 {
		return 0, false
	}
	var n int64
	for _, v := range b {
		if v&0x80 != 0 {
			return 0, false
		}
		n = n<<7 | int64(v)
	}
	return n, true
}

// Skip bounded ID3v2 text/comment/URL frames, never retain them. Hold complex
// metadata (including pictures, chapters, private/unknown frames and extended
// or unsynchronised headers) until a qualified inspector can preserve it.
func mp3AudioRange(f *os.File, size int64) (int64, int64, error) {
	var h [10]byte
	if _, err := f.ReadAt(h[:], 0); err != nil {
		return 0, 0, errMediaHeld
	}
	var start int64
	if string(h[:3]) == "ID3" {
		if (h[3] != 3 && h[3] != 4) || h[4] != 0 || h[5] != 0 {
			return 0, 0, errMediaHeld
		}
		n, ok := syncSafe(h[6:])
		if !ok || n > maxTagBytes || n+10 >= size {
			return 0, 0, errMediaHeld
		}
		data := make([]byte, n)
		if _, err := f.ReadAt(data, 10); err != nil {
			return 0, 0, errMediaHeld
		}
		for len(data) > 0 {
			if data[0] == 0 {
				if len(bytes.Trim(data, "\x00")) != 0 {
					return 0, 0, errMediaHeld
				}
				break
			}
			if len(data) < 10 {
				return 0, 0, errMediaHeld
			}
			id := string(data[:4])
			for _, c := range id {
				if !(c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
					return 0, 0, errMediaHeld
				}
			}
			if !(id[0] == 'T' || id[0] == 'W' || id == "COMM") || data[8] != 0 || data[9] != 0 {
				return 0, 0, errMediaHeld
			}
			var length int64
			if h[3] == 4 {
				length, ok = syncSafe(data[4:8])
				if !ok {
					return 0, 0, errMediaHeld
				}
			} else {
				length = int64(binary.BigEndian.Uint32(data[4:8]))
			}
			if length <= 0 || length > int64(len(data)-10) {
				return 0, 0, errMediaHeld
			}
			data = data[10+length:]
		}
		start = n + 10
	}
	end := size
	if size-start >= 128 {
		var marker [3]byte
		if _, err := f.ReadAt(marker[:], size-128); err != nil {
			return 0, 0, errMediaHeld
		}
		if string(marker[:]) == "TAG" {
			end -= 128
		} // ID3v1 text is not copied.
	}
	if end <= start {
		return 0, 0, errMediaHeld
	}
	return start, end, nil
}

// Check a complete MPEG Layer III frame sequence, rejecting arbitrary trailing
// containers/tags and free-format or truncated frames. This is structural
// plausibility, not a full audio decode or a guarantee about ancillary data.
func mp3FrameLength(h []byte) int {
	if len(h) != 4 || h[0] != 0xff || h[1]&0xe0 != 0xe0 || h[1]&0x06 != 0x02 {
		return 0
	}
	version := (h[1] >> 3) & 3
	rateIdx := (h[2] >> 2) & 3
	bitIdx := (h[2] >> 4) & 15
	if version == 1 || rateIdx == 3 || bitIdx == 0 || bitIdx == 15 || h[3]&3 == 2 {
		return 0
	}
	rates := [3]int{44100, 48000, 32000}
	rate := rates[rateIdx]
	br1 := [16]int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0}
	br2 := [16]int{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0}
	factor, bitrate := 144000, br1[bitIdx]
	if version != 3 {
		factor, bitrate = 72000, br2[bitIdx]
		rate /= 2
		if version == 0 {
			rate /= 2
		}
	}
	return factor*bitrate/rate + int((h[2]>>1)&1)
}

func copyMP3Frames(ctx context.Context, dst io.Writer, src io.Reader, length int64) error {
	r := bufio.NewReaderSize(src, 64<<10)
	var header [4]byte
	var frames int
	for length > 0 {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := io.ReadFull(r, header[:]); err != nil {
			return errMediaHeld
		}
		n := mp3FrameLength(header[:])
		if n < 4 || int64(n) > length {
			return errMediaHeld
		}
		if _, err := dst.Write(header[:]); err != nil {
			return errBodyRead
		}
		if _, err := io.CopyN(dst, r, int64(n-4)); err != nil {
			return errMediaHeld
		}
		length -= int64(n)
		frames++
	}
	if frames == 0 {
		return errMediaHeld
	}
	return nil
}

// Write only an allowlisted new tag to an exclusively owned destination. No
// Tag.Save scratch rename, no remote description/comment or artwork frames.
func writeSafeMP3(ctx context.Context, dst, src *os.File, size int64, meta *PodcastMeta, ep *EpisodeEntry) error {
	return writeQualifiedMP3(ctx, dst, src, size, meta, ep, 0, "")
}

// Nonzero ordinal is the immutable catalogue sequence. Complex frames are
// held by mp3AudioRange until a qualified preservation path exists; we do
// not silently discard chapters or artwork merely to publish a file.
func writeQualifiedMP3(ctx context.Context, dst, src *os.File, size int64, meta *PodcastMeta, ep *EpisodeEntry, ordinal uint32, publisher string) error {
	return writeQualifiedMP3WithFault(ctx, dst, src, size, meta, ep, ordinal, publisher, nil)
}
func writeQualifiedMP3WithFault(ctx context.Context, dst, src *os.File, size int64, meta *PodcastMeta, ep *EpisodeEntry, ordinal uint32, publisher string, fault acquisitionFault) error {
	start, end, err := mp3AudioRange(src, size)
	if err != nil {
		return err
	}
	tag := id3v2.NewEmptyTag()
	tag.SetDefaultEncoding(id3v2.EncodingUTF8)
	tag.SetVersion(4)
	if !meta.metadataAttempted {
		classifyMetadata(meta, &EpisodeIndex{Episodes: []EpisodeEntry{*ep}})
	}
	tag.SetTitle(episodeLabel(meta, ep))
	tag.SetAlbum(podcastLabel(meta))
	artist := publicText(meta, meta.Author, "")
	tag.SetArtist(artist)
	tag.SetGenre("Podcast")
	if !ep.PubDate.IsZero() {
		if ordinal != 0 {
			tag.AddTextFrame("TDRC", id3v2.EncodingUTF8, ep.PubDate.UTC().Format("2006-01-02"))
		} else {
			tag.SetYear(ep.PubDate.Format("2006"))
		}
	}
	if ordinal != 0 {
		tag.AddTextFrame("TRCK", id3v2.EncodingUTF8, strconv.FormatUint(uint64(ordinal), 10))
		if artist != "" {
			tag.AddTextFrame("TPE2", id3v2.EncodingUTF8, artist)
		}
		if p := publicText(meta, publisher, ""); p != "" {
			tag.AddTextFrame("TPUB", id3v2.EncodingUTF8, p)
		}
	}
	if e := tripAcquisition(fault, "before-tag-write"); e != nil {
		return e
	}
	if err := writeDeterministicTag(dst, tag); err != nil {
		return errMediaHeld
	}
	if e := tripAcquisition(fault, "after-tag-prefix"); e != nil {
		return e
	}
	if err := copyMP3Frames(ctx, &limitWriter{w: dst, remaining: maxEpisodeBytes - int64(tag.Size())}, io.NewSectionReader(src, start, end-start), end-start); err != nil {
		return err
	}
	st, err := dst.Stat()
	if err != nil || st.Size() > maxEpisodeBytes {
		return errMediaHeld
	}
	// Read back the complete required tag allowlist before publication.
	if e := tripAcquisition(fault, "before-tag-readback"); e != nil {
		return e
	}
	if _, err := dst.Seek(0, io.SeekStart); err != nil {
		return errMediaHeld
	}
	readback, err := id3v2.ParseReader(dst, id3v2.Options{Parse: true})
	if err != nil {
		return errMediaHeld
	}
	for id, frames := range tag.AllFrames() {
		actual := readback.GetFrames(id)
		if len(frames) != 1 || len(actual) != 1 {
			return errMediaHeld
		}
		want, ok := frames[0].(id3v2.TextFrame)
		got, ok2 := actual[0].(id3v2.TextFrame)
		if !ok || !ok2 || want.Text != got.Text {
			return errMediaHeld
		}
	}
	if len(readback.AllFrames()) != len(tag.AllFrames()) {
		return errMediaHeld
	}
	if readback.Title() != tag.Title() || readback.Album() != tag.Album() || readback.Artist() != tag.Artist() || readback.Genre() != tag.Genre() || readback.Year() != tag.Year() || len(readback.GetFrames("COMM")) != 0 || len(readback.GetFrames("APIC")) != 0 {
		return errMediaHeld
	}
	return nil
}

// The library serializes frames from maps. Canonical ordering of the exact
// serialized frames makes future final hashes reproducible without changing
// the frame payloads, tag policy, or any existing archived bytes.
func writeDeterministicTag(dst io.Writer, tag *id3v2.Tag) error {
	if tag.Size() < 10 || tag.Size() > maxTagBytes || tag.Version() != 4 {
		return errMediaHeld
	}
	var buf bytes.Buffer
	n, e := tag.WriteTo(&buf)
	if e != nil || n != int64(tag.Size()) || buf.Len() != tag.Size() {
		return errMediaHeld
	}
	data := buf.Bytes()
	if !bytes.Equal(data[:6], []byte{'I', 'D', '3', 4, 0, 0}) {
		return errMediaHeld
	}
	size, ok := syncSafe(data[6:10])
	if !ok || size != int64(len(data)-10) {
		return errMediaHeld
	}
	var frames [][]byte
	for remaining := data[10:]; len(remaining) > 0; {
		if len(remaining) < 10 || len(frames) >= 16 || remaining[8] != 0 || remaining[9] != 0 {
			return errMediaHeld
		}
		length, ok := syncSafe(remaining[4:8])
		if !ok || length <= 0 || length > int64(len(remaining)-10) {
			return errMediaHeld
		}
		frames = append(frames, remaining[:10+length])
		remaining = remaining[10+length:]
	}
	sort.Slice(frames, func(i, j int) bool { return bytes.Compare(frames[i][:4], frames[j][:4]) < 0 })
	for i := 1; i < len(frames); i++ {
		if bytes.Equal(frames[i-1][:4], frames[i][:4]) {
			return errMediaHeld
		}
	}
	for _, part := range append([][]byte{data[:10]}, frames...) {
		if n, e := dst.Write(part); e != nil || n != len(part) {
			return errMediaHeld
		}
	}
	return nil
}
