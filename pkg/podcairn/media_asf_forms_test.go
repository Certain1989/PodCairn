package podcairn

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"unicode/utf16"
)

func asfTestObject(id string, body ...[]byte) []byte {
	b := append([]byte(id), make([]byte, 8)...)
	payload := bytes.Join(body, nil)
	binary.LittleEndian.PutUint64(b[16:], uint64(24+len(payload)))
	return append(b, payload...)
}

func asfTestText(s string) []byte {
	var b []byte
	for _, u := range utf16.Encode([]rune(s + "\x00")) {
		b = binary.LittleEndian.AppendUint16(b, u)
	}
	return b
}

func asfTestMetadataRecord(stream uint16, name string, kind uint16, data []byte) []byte {
	n := asfTestText(name)
	b := binary.LittleEndian.AppendUint16(nil, 0)
	b = binary.LittleEndian.AppendUint16(b, stream)
	b = binary.LittleEndian.AppendUint16(b, uint16(len(n)))
	b = binary.LittleEndian.AppendUint16(b, kind)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(data)))
	return append(append(b, n...), data...)
}

type asfEncoderForm struct {
	extension      [][]byte // objects placed in the header extension
	bitrateStream  uint16
	streamReserved uint32
}

// asfEncoderOriginal rewrites an independently encoded WMA2 file into the form
// that ordinary Windows Media encoders write: objects in the header extension,
// a stream bitrate object and a nonzero reserved stream-properties field.
func asfEncoderOriginal(t *testing.T, f asfEncoderForm) string {
	t.Helper()
	dir := t.TempDir()
	input := filepath.Join(dir, "plain.wma")
	mediaTool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=44100:duration=2", "-c:a", "wmav2", "-fflags", "+bitexact", input)
	b, e := os.ReadFile(input)
	catMust(t, e)
	end := int(binary.LittleEndian.Uint64(b[16:]))
	count := binary.LittleEndian.Uint32(b[24:])
	header := []byte{}
	pos := 30
	for range count {
		id := string(b[pos : pos+16])
		n := int(binary.LittleEndian.Uint64(b[pos+16:]))
		obj := append([]byte{}, b[pos:pos+n]...)
		switch id {
		case asfExtension:
			ext := bytes.Join(f.extension, nil)
			body := append(append([]byte{}, obj[24:42]...), make([]byte, 4)...)
			binary.LittleEndian.PutUint32(body[18:], uint32(len(ext)))
			obj = asfTestObject(asfExtension, body, ext)
		case asfStream:
			binary.LittleEndian.PutUint32(obj[24+50:], f.streamReserved)
		}
		header = append(header, obj...)
		pos += n
	}
	if pos != end {
		t.Fatal("unexpected fixture header")
	}
	if f.bitrateStream != 0 {
		v := binary.LittleEndian.AppendUint16(nil, 1)
		v = binary.LittleEndian.AppendUint16(v, f.bitrateStream)
		v = binary.LittleEndian.AppendUint32(v, 128000)
		header = append(header, asfTestObject(asfBitrate, v)...)
		count++
	}
	out := append(append([]byte{}, b[:30]...), header...)
	binary.LittleEndian.PutUint64(out[16:], uint64(len(out)))
	binary.LittleEndian.PutUint32(out[24:], count)
	out = append(out, b[end:]...)
	i := bytes.Index(out, []byte(asfFile))
	binary.LittleEndian.PutUint64(out[i+24+16:], uint64(len(out)))
	name := filepath.Join(dir, "encoder.wma")
	catMust(t, os.WriteFile(name, out, 0o600))
	return name
}

func TestASFWindowsMediaEncoderForms(t *testing.T) {
	streamExtended := func(stream uint16, extensions uint16) []byte {
		v := make([]byte, 64)
		binary.LittleEndian.PutUint32(v[16:], 128000)
		binary.LittleEndian.PutUint32(v[44:], 2)
		binary.LittleEndian.PutUint16(v[48:], stream)
		binary.LittleEndian.PutUint16(v[62:], extensions)
		return asfTestObject(asfStreamExtended, v)
	}
	metadata := func(records ...[]byte) []byte {
		return asfTestObject(asfMetadataObject, binary.LittleEndian.AppendUint16(nil, uint16(len(records))), bytes.Join(records, nil))
	}
	language := asfTestText("en-us")
	ordinary := [][]byte{
		asfTestObject(asfCompatibility, []byte{2, 1}),
		asfTestObject(asfLanguageList, []byte{1, 0, byte(len(language))}, language),
		metadata(asfTestMetadataRecord(1, "IsVBR", 2, []byte{0, 0}), asfTestMetadataRecord(1, "DeviceConformanceTemplate", 0, asfTestText("L1"))),
		asfTestObject(asfPadding, make([]byte, 64)),
		streamExtended(1, 0),
		asfTestObject(asfIndexPlaceholder, make([]byte, 10)),
	}
	private := append([][]byte{}, ordinary...)
	private[2] = metadata(asfTestMetadataRecord(0, "WM/Provider", 0, asfTestText("synthetic-private-token")))
	for _, tc := range []struct {
		name            string
		form            asfEncoderForm
		public, retains bool
	}{
		{"encoder", asfEncoderForm{extension: ordinary, bitrateStream: 1, streamReserved: 0x03c6fe88}, true, true},
		{"private-attribute", asfEncoderForm{extension: private, bitrateStream: 1}, false, true},
		{"payload-extension-system", asfEncoderForm{extension: [][]byte{streamExtended(1, 1)}, bitrateStream: 1}, false, false},
		{"other-stream-bitrate", asfEncoderForm{extension: ordinary, bitrateStream: 2}, false, false},
		{"other-stream-properties", asfEncoderForm{extension: [][]byte{streamExtended(2, 0)}}, false, false},
		{"nonzero-placeholder", asfEncoderForm{extension: [][]byte{asfTestObject(asfIndexPlaceholder, []byte{1})}}, false, false},
		{"unknown-extension-object", asfEncoderForm{extension: [][]byte{asfTestObject(asfSimpleIndex, make([]byte, 8))}}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := asfEncoderOriginal(t, tc.form)
			for _, retention := range []bool{false, true} {
				f, e := os.Open(name)
				catMust(t, e)
				st, e := f.Stat()
				catMust(t, e)
				m := PodcastMeta{metadataClassified: true, descriptiveMetadata: true, retentionOnly: retention, privateMetadata: []string{"synthetic-private-token"}}
				e = inspectASF(t.Context(), f, st.Size(), &m)
				f.Close()
				if want := tc.public || retention && tc.retains; (e == nil) != want {
					t.Fatalf("retention=%v: err=%v, want accepted=%v", retention, e, want)
				}
			}
		})
	}
}
