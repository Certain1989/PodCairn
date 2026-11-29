package podstash

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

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
	start, end, err := mp3AudioRange(src, size)
	if err != nil {
		return err
	}
	tag := id3v2.NewEmptyTag()
	tag.SetDefaultEncoding(id3v2.EncodingUTF8)
	tag.SetVersion(4)
	tag.SetTitle(episodeLabel(meta, ep))
	tag.SetAlbum(podcastLabel(meta))
	artist := safeMetadata(meta.Author, "", meta.FeedURL, meta.ImageURL, ep.EnclosureURL, ep.GUID)
	if meta.SourceGeneration != 0 {
		artist = ""
	}
	tag.SetArtist(artist)
	tag.SetGenre("Podcast")
	if !ep.PubDate.IsZero() {
		tag.SetYear(ep.PubDate.Format("2006"))
	}
	if _, err := tag.WriteTo(dst); err != nil {
		return errMediaHeld
	}
	if err := copyMP3Frames(ctx, &limitWriter{w: dst, remaining: maxEpisodeBytes - int64(tag.Size())}, io.NewSectionReader(src, start, end-start), end-start); err != nil {
		return err
	}
	st, err := dst.Stat()
	if err != nil || st.Size() > maxEpisodeBytes {
		return errMediaHeld
	}
	// B checks the written allowlist through the bounded tag reader. C adds
	// complete final metadata/ordinal qualification.
	if _, err := dst.Seek(0, io.SeekStart); err != nil {
		return errMediaHeld
	}
	readback, err := id3v2.ParseReader(dst, id3v2.Options{Parse: true})
	if err != nil {
		return errMediaHeld
	}
	if readback.Title() != tag.Title() || readback.Album() != tag.Album() || readback.Artist() != tag.Artist() || readback.Genre() != tag.Genre() || readback.Year() != tag.Year() || len(readback.GetFrames("COMM")) != 0 || len(readback.GetFrames("APIC")) != 0 {
		return errMediaHeld
	}
	return nil
}

// TagMP3 operates only on a caller-owned scratch file, never an archived
// episode. It is retained as a focused helper for tests and later staging.
func TagMP3(filePath string, meta *PodcastMeta, ep *EpisodeEntry, coverPath string) error {
	if !isMP3(filePath) {
		return errMediaHeld
	}
	dir, err := openArchiveDir(filepath.Dir(filePath))
	if err != nil {
		return err
	}
	defer dir.Close()
	src, err := openRegularAt(dir, filepath.Base(filePath), os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer src.Close()
	st, err := src.Stat()
	if err != nil || st.Size() > maxEpisodeBytes {
		return errMediaHeld
	}
	name, err := randomName(".podstash-tag-")
	if err != nil {
		return errMediaHeld
	}
	out, err := openRegularAt(dir, name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return errMediaHeld
	}
	// This helper is scratch-only. The acquisition path never replaces a
	// final name; it calls writeSafeMP3 on separate exclusive stage files.
	path := fdPrefix + itoaFD(dir) + "/" + name
	defer os.Remove(path)
	err = writeSafeMP3(context.Background(), out, src, st.Size(), meta, ep)
	if err != nil {
		_ = out.Close()
		return err
	}
	if out.Sync() != nil {
		_ = out.Close()
		return errMediaHeld
	}
	if out.Close() != nil {
		return errMediaHeld
	}
	if err := os.Rename(path, fdPrefix+itoaFD(dir)+"/"+filepath.Base(filePath)); err != nil {
		return errMediaHeld
	}
	return dir.Sync()
}

func isMP3(path string) bool { return strings.EqualFold(filepath.Ext(path), ".mp3") }
