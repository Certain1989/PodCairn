package podcairn

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestRSSChangeObservation(t *testing.T) {
	// Exercise real filesystem notifications, independently of stat equality.
	// The full digest regression separately exercises checked archive opens.
	dir := t.TempDir()
	f, e := os.Open(dir)
	catMust(t, e)
	defer f.Close()
	c := rssChanges{dirs: rssEvidenceCache[[2]uint64, *rssWatchedDir]{limit: 1}, names: rssEvidenceCache[rssWatchedName, *rssChangeToken]{limit: 2}}
	defer c.reset()
	write := func(name string) { catMust(t, os.WriteFile(filepath.Join(dir, name), []byte("synthetic"), 0600)) }
	write("a")
	write("b")
	a, e := c.observe(f, "a")
	catMust(t, e)
	b, e := c.observe(f, "b")
	catMust(t, e)
	if len(c.byWD) != 1 || !c.valid(a) || !c.valid(b) {
		t.Fatal("unchanged names lost or per-file watches created")
	}
	// A completed write invalidates exactly that name, even without a new
	// timestamp. Unrelated archive objects retain their warm evidence.
	w, e := os.OpenFile(filepath.Join(dir, "a"), os.O_WRONLY, 0)
	catMust(t, e)
	_, e = w.WriteAt([]byte("S"), 0)
	catMust(t, e)
	catMust(t, w.Close())
	if c.valid(a) || !c.valid(b) {
		t.Fatal("ordinary write was not isolated to its name")
	}
	a2, e := c.observe(f, "a")
	catMust(t, e)
	if a == a2 || !c.valid(a2) {
		t.Fatal("fresh generation missing")
	}
	write("replacement")
	catMust(t, os.Rename(filepath.Join(dir, "replacement"), filepath.Join(dir, "a")))
	if c.valid(a2) || !c.valid(b) {
		t.Fatal("replacement inherited evidence")
	}
	// Name and directory eviction must never revive an old generation.
	a3, e := c.observe(f, "a")
	catMust(t, e)
	_, e = c.observe(f, "c")
	catMust(t, e)
	if c.valid(b) || !c.valid(a3) || len(c.names.entries) != 2 {
		t.Fatal("name eviction lost the bound or revived evidence")
	}
	other, e := os.Open(t.TempDir())
	catMust(t, e)
	defer other.Close()
	fresh, e := c.observe(other, "a")
	catMust(t, e)
	if len(c.byWD) != 1 || c.valid(a3) || !c.valid(fresh) {
		t.Fatal("directory eviction lost the bound or revived evidence")
	}
	// A queue-overflow event is not a valid incremental observation. The
	// real drain path resets the entire instance on this parser result.
	var overflow [unix.SizeofInotifyEvent]byte
	binary.NativeEndian.PutUint32(overflow[:], ^uint32(0))
	binary.NativeEndian.PutUint32(overflow[4:], unix.IN_Q_OVERFLOW)
	if c.events(overflow[:]) {
		t.Fatal("queue overflow treated as reliable observation")
	}
	c.reset()
	if c.valid(fresh) {
		t.Fatal("lost observation retained evidence")
	}
	again, e := c.observe(other, "a")
	catMust(t, e)
	if !c.valid(again) || c.valid(fresh) || c.valid(a3) {
		t.Fatal("reopened instance revived old generation")
	}
}
