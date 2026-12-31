package podcairn

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
)

// passesJPEG is a complete container whose header announces a number of passes.
func passesJPEG(w, h uint16, passes int) []byte {
	b := []byte{0xff, 0xd8, 0xff, 0xc2, 0, 17, 8}
	b = binary.BigEndian.AppendUint16(b, h)
	b = binary.BigEndian.AppendUint16(b, w)
	b = append(b, 3, 1, 0x22, 0, 2, 0x11, 0, 3, 0x11, 0)
	for range passes {
		b = append(b, 0xff, 0xda, 0, 12, 3, 1, 0, 2, 0, 3, 0, 0, 0, 0, 0x55)
	}
	return append(b, 0xff, 0xd9)
}

func TestRasterWork(t *testing.T) {
	ctx := context.Background()
	count := func(b []byte) int64 {
		blocks, e := completeRasterExtent(ctx, bytes.NewReader(b), "jpeg")
		catMust(t, e)
		return blocks
	}
	var ordinary bytes.Buffer
	catMust(t, jpeg.Encode(&ordinary, image.NewRGBA(image.Rect(0, 0, 100, 50)), nil))
	// 7 by 4 units of 16 by 16 pixels, each with 4 + 1 + 1 blocks, in one pass.
	if n := count(ordinary.Bytes()); n != 7*4*6 {
		t.Fatal("wrong count for an ordinary picture", n)
	}
	if n := count(passesJPEG(100, 50, 5)); n != 5*7*4*6 {
		t.Fatal("not every pass counted", n)
	}
	// The largest picture that is decoded, with all the passes that are common.
	if n := count(passesJPEG(8000, 8000, 14)); n > maxRasterBlocks {
		t.Fatal("a common picture takes too much", n)
	}
	if _, e := safeCoverBounded(ctx, ordinary.Bytes(), 1<<20); e != nil {
		t.Fatal(e)
	}

	large := passesJPEG(8000, 8000, 20)
	if _, e := safeCoverBounded(ctx, large, 1<<20); !errors.Is(e, errCoverWork) || !errors.Is(e, errCover) {
		t.Fatal("decoded without a limit", e)
	}
	// The original is complete, so it is kept; only the derivative is missing.
	path := filepath.Join(t.TempDir(), "picture")
	catMust(t, os.WriteFile(path, large, 0600))
	file, e := os.Open(path)
	catMust(t, e)
	defer file.Close()
	f := &intentFile{file: file, size: int64(len(large))}
	if _, e = largeArtwork(ctx, f, false); e != nil {
		t.Fatal("a complete original was refused", e)
	}
	if _, e = largeArtwork(ctx, f, true); !errors.Is(e, errCover) {
		t.Fatal("a derivative of a picture that isn't decoded", e)
	}
	if _, e = completeJPEGExtent(bufio.NewReader(bytes.NewReader(large[:len(large)-2]))); e == nil {
		t.Fatal("an incomplete original counts as complete")
	}
}
