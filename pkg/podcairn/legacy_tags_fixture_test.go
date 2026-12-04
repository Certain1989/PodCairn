package podcairn

// Historical fixture writer for pre-catalogue unit tests only. Runtime
// qualification retains original bytes and cannot invoke this writer.
import (
	"bufio"
	"bytes"
	"context"
	"io"
	"os"
	"sort"
	"strconv"

	"github.com/bogem/id3v2/v2"
)

func copyMP3Frames(ctx context.Context, dst io.Writer, src io.Reader, length int64) error {
	r := bufio.NewReaderSize(src, 64<<10)
	var header [4]byte
	var frames int
	var clock byte
	for length > 0 {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := io.ReadFull(r, header[:]); err != nil {
			return errMediaHeld
		}
		n := mp3FrameLength(header[:])
		currentClock := (header[1] & 0x18) | (header[2] & 0x0c)
		if frames != 0 && currentClock != clock {
			return errMediaHeld
		}
		clock = currentClock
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
// Tag.Save scratch rename, no remote description/comment or linked artwork.
func writeSafeMP3(ctx context.Context, dst, src *os.File, size int64, meta *PodcastMeta, ep *EpisodeEntry) error {
	return writeQualifiedMP3(ctx, dst, src, size, meta, ep, 0, "")
}

// Nonzero ordinal is the immutable catalogue sequence. Preserve qualified
// chapters and decoded/reencoded artwork alongside canonical feed text.
func writeQualifiedMP3(ctx context.Context, dst, src *os.File, size int64, meta *PodcastMeta, ep *EpisodeEntry, ordinal uint32, publisher string) error {
	return writeQualifiedMP3WithFault(ctx, dst, src, size, meta, ep, ordinal, publisher, nil)
}
func writeQualifiedMP3WithFault(ctx context.Context, dst, src *os.File, size int64, meta *PodcastMeta, ep *EpisodeEntry, ordinal uint32, publisher string, fault acquisitionFault) error {
	start, end, frames, err := inspectMP3Tag(src, size)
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
	var canonical bytes.Buffer
	if err := writeDeterministicTag(&canonical, tag); err != nil {
		return errMediaHeld
	}
	prefix, err := preserveID3(ctx, src, start, end, frames, meta, canonical.Bytes())
	if err != nil {
		return err
	}
	if n, err := dst.Write(prefix); err != nil || n != len(prefix) {
		return errMediaHeld
	}
	if e := tripAcquisition(fault, "after-tag-prefix"); e != nil {
		return e
	}
	if err := copyMP3Frames(ctx, &limitWriter{w: dst, remaining: maxEpisodeBytes - int64(len(prefix))}, io.NewSectionReader(src, start, end-start), end-start); err != nil {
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
	// Read back the exact canonical prefix, including every chapter, TOC,
	// image and nested frame, before the final file is eligible for hashing.
	actualPrefix := make([]byte, len(prefix))
	if _, err := dst.ReadAt(actualPrefix, 0); err != nil || !bytes.Equal(actualPrefix, prefix) {
		return errMediaHeld
	}
	if st.Size() != int64(len(prefix))+end-start {
		return errMediaHeld
	}
	var textIDs []string
	for id := range tag.AllFrames() {
		textIDs = append(textIDs, id)
	}
	readback, err := id3v2.ParseReader(dst, id3v2.Options{Parse: true, ParseFrames: textIDs})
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
