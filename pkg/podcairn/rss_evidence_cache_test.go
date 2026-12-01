package podcairn

import "testing"

func TestRSSCompletedEvidenceWorkingSets(t *testing.T) {
	// Model four complete feeds at the maximum episode count without creating
	// tens of thousands of files. The real file/stat/partial tests remain.
	var c rssEvidenceCache[int, int]
	for i := range 4 * maxFeedItems {
		c.put(i, i)
	}
	for i := range 4 * maxFeedItems {
		if v, ok := c.get(i); !ok || v != i {
			t.Fatal("interleaved feed evidence evicted", i)
		}
	}
	// Reach the exact bound, then make the first key most-recently-used.
	for i := 4 * maxFeedItems; i < rssFileLimit; i++ {
		c.put(i, i)
	}
	if _, ok := c.get(0); !ok {
		t.Fatal("first working set lost")
	}
	c.put(rssFileLimit, rssFileLimit)
	if _, ok := c.get(1); ok {
		t.Fatal("oldest entry was not evicted")
	}
	if _, ok := c.get(0); !ok || len(c.entries) != rssFileLimit || c.order.Len() != rssFileLimit {
		t.Fatal("wrong LRU bound")
	}
	c.remove(0)
	if _, ok := c.get(0); ok {
		t.Fatal("invalidated evidence reused")
	}
}
