package podcairn

import "container/list"

// A bounded LRU for completed evidence. Callers hold the RSS mutex. Use
// deterministic constant-time eviction: a cold feed cannot randomly evict a
// recently verified prefix just because another feed made progress.
type rssEvidenceCache[K comparable, V any] struct {
	limit   int
	entries map[K]*list.Element
	order   list.List
}
type rssEvidenceEntry[K comparable, V any] struct {
	key   K
	value V
}

func (c *rssEvidenceCache[K, V]) get(key K) (V, bool) {
	if e := c.entries[key]; e != nil {
		c.order.MoveToFront(e)
		return e.Value.(rssEvidenceEntry[K, V]).value, true
	}
	var zero V
	return zero, false
}
func (c *rssEvidenceCache[K, V]) remove(key K) {
	if e := c.entries[key]; e != nil {
		c.order.Remove(e)
		delete(c.entries, key)
	}
}
func (c *rssEvidenceCache[K, V]) put(key K, value V) {
	if c.entries == nil {
		c.entries = make(map[K]*list.Element)
	}
	if e := c.entries[key]; e != nil {
		e.Value = rssEvidenceEntry[K, V]{key, value}
		c.order.MoveToFront(e)
		return
	}
	limit := c.limit
	if limit == 0 {
		limit = rssFileLimit
	}
	if len(c.entries) >= limit {
		c.remove(c.order.Back().Value.(rssEvidenceEntry[K, V]).key)
	}
	c.entries[key] = c.order.PushFront(rssEvidenceEntry[K, V]{key, value})
}
