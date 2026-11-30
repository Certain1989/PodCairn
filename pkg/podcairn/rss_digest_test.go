package podcairn

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestRSSDigestResumesAndInvalidates(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dfd, e := os.Open(dir)
	catMust(t, e)
	defer dfd.Close()
	data := bytes.Repeat([]byte("synthetic audio bytes"), 12000)
	name := "sample.mp3"
	path := filepath.Join(dir, name)
	catMust(t, os.WriteFile(path, data, 0640))
	item := rssFile{name: name, size: int64(len(data)), hash: catalogueDigest(data)}
	d := newRSSDelivery(ctx, nil, "https://example.invalid")
	step := func(budget int64) error {
		f, e := rssOpenAt(dfd, item)
		catMust(t, e)
		defer f.close()
		return d.verifyStep(ctx, f, item.hash, budget)
	}
	// Multiple opens must advance, not restart or admit an incomplete prefix.
	for i := 0; i < 3; i++ {
		if e := step(65536); !errors.Is(e, errRSSVerificationIncomplete) {
			t.Fatalf("step %d: %v", i, e)
		}
		if len(d.verified) != 0 || len(d.partial) != 1 {
			t.Fatal("prefix treated as verified or lost")
		}
		for _, p := range d.partial {
			if p.offset != int64(i+1)*65536 || p.busy {
				t.Fatal("wrong retained offset")
			}
		}
	}
	catMust(t, step(65536))
	if len(d.partial) != 0 || len(d.verified) != 1 {
		t.Fatal("complete digest was not cached")
	}
	catMust(t, step(1)) // Complete evidence may be reused.
	// Change a byte in the already hashed prefix. The new same-size file must
	// never inherit either a complete or an incomplete digest from before.
	modified := bytes.Clone(data)
	modified[0] ^= 1
	catMust(t, os.WriteFile(path, modified, 0640))
	if e := step(65536); !errors.Is(e, errRSSVerificationIncomplete) {
		t.Fatalf("changed file: %v", e)
	}
	if len(d.verified) != 0 {
		t.Fatal("stale complete evidence")
	}
	modified[1] ^= 1
	catMust(t, os.WriteFile(path, modified, 0640))
	if e := step(65536); !errors.Is(e, errRSSVerificationIncomplete) {
		t.Fatalf("changed prefix: %v", e)
	}
	for _, p := range d.partial {
		if p.offset != 65536 {
			t.Fatal("changed file inherited prior prefix")
		}
	}
	if e := step(int64(len(data))); !errors.Is(e, errRSSDigestMismatch) {
		t.Fatalf("corruption: %v", e)
	}
	if len(d.partial) != 0 || len(d.verified) != 0 {
		t.Fatal("failed evidence retained")
	}
}

func TestRSSPartialDigestCacheBound(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dfd, e := os.Open(dir)
	catMust(t, e)
	defer dfd.Close()
	d := newRSSDelivery(ctx, nil, "https://example.invalid")
	for i := 0; i < rssPartialLimit+3; i++ {
		name := string(rune('a'+i)) + ".mp3"
		data := []byte("synthetic bytes")
		catMust(t, os.WriteFile(filepath.Join(dir, name), data, 0640))
		f, e := rssOpenAt(dfd, rssFile{name: name, size: int64(len(data))})
		catMust(t, e)
		e = d.verifyStep(ctx, f, catalogueDigest(data), 1)
		f.close()
		if !errors.Is(e, errRSSVerificationIncomplete) {
			t.Fatal(e)
		}
		if len(d.partial) > rssPartialLimit || len(d.verified) != 0 {
			t.Fatal("unbounded or falsely verified cache")
		}
	}
	if len(d.partial) != rssPartialLimit {
		t.Fatal("cache should retain bounded progress")
	}
}
