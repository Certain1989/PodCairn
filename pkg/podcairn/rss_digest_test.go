package podcairn

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestRSSDigestResumesAndInvalidates(t *testing.T) {
	t.Run("ordinary", func(t *testing.T) { testRSSDigestResumesAndInvalidates(t, false) })
	t.Run("equal-metadata", func(t *testing.T) { testRSSDigestResumesAndInvalidates(t, true) })
}

func testRSSDigestResumesAndInvalidates(t *testing.T, collision bool) {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	dfd, e := os.Open(dir)
	catMust(t, e)
	defer dfd.Close()
	data := bytes.Repeat([]byte("synthetic audio bytes"), 12000)
	name := "sample.mp3"
	path := filepath.Join(dir, name)
	catMust(t, os.WriteFile(path, data, 0640))
	catMust(t, os.Chmod(path, sharedFileMode))
	item := rssFile{name: name, size: int64(len(data)), hash: catalogueDigest(data)}
	d := newRSSDelivery(ctx, nil, "https://example.invalid")
	forceEqual := false
	step := func(budget int64) error {
		f, e := d.openRSSFileAt("", dfd, item, sharedFileMode)
		catMust(t, e)
		defer f.close()
		if collision && forceEqual {
			// Simulate the metadata returned by a filesystem whose change
			// timestamps collide. Mutate actual bytes with ordinary syscalls;
			// only the previous evidence's stat fields are substituted.
			var st unix.Stat_t
			catMust(t, unix.Fstat(int(f.file.Fd()), &st))
			key := rssDigestKey{f.id, item.hash}
			d.mu.Lock()
			old, complete := d.verified.get(key)
			if complete {
				old.stat = st
				d.verified.put(key, old)
			}
			p := d.partial[key]
			if p != nil {
				p.stat = st
			}
			d.mu.Unlock()
			if !complete && p == nil {
				t.Fatal("missing prior evidence for collision control")
			}
		}
		forceEqual = false
		return d.verifyStep(ctx, f, item.hash, budget)
	}
	// Multiple opens must advance, not restart or admit an incomplete prefix.
	for i := 0; i < 3; i++ {
		if e := step(65536); !errors.Is(e, errRSSVerificationIncomplete) {
			t.Fatalf("step %d: %v", i, e)
		}
		if len(d.verified.entries) != 0 || len(d.partial) != 1 {
			t.Fatal("prefix treated as verified or lost")
		}
		for _, p := range d.partial {
			if p.offset != int64(i+1)*65536 || p.busy {
				t.Fatal("wrong retained offset")
			}
		}
	}
	catMust(t, step(65536))
	if len(d.partial) != 0 || len(d.verified.entries) != 1 {
		t.Fatal("complete digest was not cached")
	}
	catMust(t, step(1)) // Complete evidence may be reused.
	// Change a byte in the already hashed prefix. The new same-size file must
	// never inherit either a complete or an incomplete digest from before.
	modified := bytes.Clone(data)
	modified[0] ^= 1
	catMust(t, os.WriteFile(path, modified, 0640))
	forceEqual = true
	if e := step(65536); !errors.Is(e, errRSSVerificationIncomplete) {
		t.Fatalf("changed file: %v", e)
	}
	if len(d.verified.entries) != 0 {
		t.Fatal("stale complete evidence")
	}
	modified[1] ^= 1
	catMust(t, os.WriteFile(path, modified, 0640))
	forceEqual = true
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
	if len(d.partial) != 0 || len(d.verified.entries) != 0 {
		t.Fatal("failed evidence retained")
	}
	catMust(t, os.WriteFile(path, data, 0640))
	catMust(t, step(int64(len(data))))
	// Atomic replacement is a different file even if the size is the same.
	replacement := filepath.Join(dir, "replacement.mp3")
	catMust(t, os.WriteFile(replacement, modified, 0640))
	catMust(t, os.Chmod(replacement, sharedFileMode))
	catMust(t, os.Rename(replacement, path))
	if e := step(int64(len(data))); !errors.Is(e, errRSSDigestMismatch) {
		t.Fatalf("replacement: %v", e)
	}
}

func TestRSSPartialDigestCacheBound(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dfd, e := os.Open(dir)
	catMust(t, e)
	defer dfd.Close()
	d := newRSSDelivery(ctx, nil, "https://example.invalid")
	for i := 0; i < rssPartialLimit+3; i++ {
		name := string(rune('a'+i)) + ".mp3"
		data := []byte("synthetic bytes")
		catMust(t, os.WriteFile(filepath.Join(dir, name), data, 0640))
		f, e := d.openRSSFileAt("", dfd, rssFile{name: name, size: int64(len(data))}, sharedFileMode)
		catMust(t, e)
		e = d.verifyStep(ctx, f, catalogueDigest(data), 1)
		f.close()
		if !errors.Is(e, errRSSVerificationIncomplete) {
			t.Fatal(e)
		}
		if len(d.partial) > rssPartialLimit || len(d.verified.entries) != 0 {
			t.Fatal("unbounded or falsely verified cache")
		}
	}
	if len(d.partial) != rssPartialLimit {
		t.Fatal("cache should retain bounded progress")
	}
}

// Model two cold feeds making alternating bounded verification requests. Use
// real, distinct files (even identical contents need separate inode evidence).
// Neither feed can publish a complete snapshot while any digest is partial.
func TestRSSInterleavedDigestProgress(t *testing.T) {
	ctx := t.Context()
	d := newRSSDelivery(ctx, nil, "https://example.invalid")
	data := bytes.Repeat([]byte("synthetic digest evidence"), 10000)
	const filesPerFeed = 3
	var dirs [2]*os.File
	var items [2][]rssFile
	for feed := range dirs {
		path := t.TempDir()
		fd, e := os.Open(path)
		catMust(t, e)
		defer fd.Close()
		dirs[feed] = fd
		for i := range filesPerFeed {
			name := string(rune('a'+i)) + ".mp3"
			catMust(t, os.WriteFile(filepath.Join(path, name), data, 0640))
			items[feed] = append(items[feed], rssFile{name: name, size: int64(len(data)), hash: catalogueDigest(data)})
		}
	}
	var finished [2]bool
	for pass := 0; pass < filesPerFeed*5; pass++ {
		for feed, dir := range dirs {
			complete := true
			for _, item := range items[feed] {
				f, e := d.openRSSFileAt("", dir, item, sharedFileMode)
				catMust(t, e)
				e = d.verifyStep(ctx, f, item.hash, 64<<10)
				f.close()
				if errors.Is(e, errRSSVerificationIncomplete) {
					complete = false
					break
				}
				catMust(t, e)
			}
			if finished[feed] && !complete {
				t.Fatal("interleaving discarded complete feed evidence")
			}
			finished[feed] = complete
			if len(d.partial) > 2 || len(d.verified.entries) > 2*filesPerFeed {
				t.Fatal("unexpected cache growth")
			}
		}
		if finished[0] && finished[1] {
			break
		}
	}
	if !finished[0] || !finished[1] || len(d.verified.entries) != 2*filesPerFeed || len(d.partial) != 0 {
		t.Fatal("bounded interleaved feeds did not converge")
	}
}
