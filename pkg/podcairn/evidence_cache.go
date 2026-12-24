package podcairn

import (
	"context"
	"database/sql"
	"runtime"
	"sync"
)

// Everything private about a podcast is compared with whatever leaves
// PodCairn. Collecting it reads every address of the podcast, which one
// download, one picture or one request for a file would each do several times.
// The result is therefore kept until something it was made from changes.
//
// Reads and writes exclude each other through the catalogue's mutex, which
// guards the cache as well. A write drops what it may have changed before it
// is committed, so no reader can get a result older than the catalogue.
type evidenceCache struct {
	entries map[string]*classifiedEvidence // by podcast
	turn    uint64
}

type classifiedEvidence struct {
	feed, image string // from the podcast's own row, part of the evidence
	descriptive bool
	result      PodcastMeta // only what the classification sets
	weight      int
	used        uint64
	key         func() string // see archiveProofContext
}

const (
	evidenceCacheBytes   = 48 << 20 // estimate of the memory held
	evidenceCacheEntries = 64
)

func (c *evidenceCache) clear() {
	for id := range c.entries {
		c.drop(id)
	}
}

func (c *evidenceCache) drop(podcast string) {
	if v := c.entries[podcast]; v != nil {
		delete(c.entries, podcast)
		if i := v.result.metadataIndex; i != nil {
			i.release()
		}
	}
}

// classify is classifyCatalogue for use inside of c.read, with the connection
// of that read. It is not for a transaction, which can see its own changes.
func (c *catalogue) classify(ctx context.Context, q *sql.Conn, podcast string, m *PodcastMeta) error {
	allowed, e := catalogueMetadataPolicy(ctx, q, podcast, m)
	if e != nil || !allowed {
		return e
	}
	defer func() {
		if !m.metadataClassified {
			m.MetadataContextRestricted = true
		}
	}()
	cache := &c.evidence
	cache.turn++
	if v := cache.entries[podcast]; v != nil && v.feed == m.FeedURL && v.image == m.ImageURL && v.descriptive == m.descriptiveMetadata {
		v.used = cache.turn
		if v.apply(ctx, m) {
			return nil
		}
	}
	cache.drop(podcast)
	if e = classifyNativeEvidence(ctx, q, podcast, m); e != nil || !m.metadataClassified {
		return e
	}
	cache.keep(podcast, m)
	return nil
}

func (c *evidenceCache) keep(podcast string, m *PodcastMeta) {
	v := &classifiedEvidence{feed: m.FeedURL, image: m.ImageURL, descriptive: m.descriptiveMetadata, used: c.turn}
	v.result = PodcastMeta{metadataClassified: true, metadataAttempted: m.metadataAttempted, descriptiveMetadata: m.descriptiveMetadata, privateMetadata: m.privateMetadata, metadataMatcher: m.metadataMatcher, privateNoteURLs: m.privateNoteURLs}
	if i := m.metadataIndex; i != nil {
		v.result.metadataIndex = i.share(context.Background())
		if v.result.metadataIndex == nil {
			return
		}
		v.weight = 2 * metadataBloomWords * 8
	}
	for _, s := range v.result.privateMetadata {
		v.weight += 2*len(s) + 96 // the value, and its places in the matcher
	}
	for s := range v.result.privateNoteURLs {
		v.weight += len(s) + 48
	}
	v.key = sync.OnceValue(func() string { return hashProofContext(&v.result) })
	m.evidence = v
	if c.entries == nil {
		c.entries = make(map[string]*classifiedEvidence)
	}
	c.entries[podcast] = v
	for {
		total, oldest := 0, ""
		for id, e := range c.entries {
			total += e.weight
			if oldest == "" || e.used < c.entries[oldest].used {
				oldest = id
			}
		}
		if total <= evidenceCacheBytes && len(c.entries) <= evidenceCacheEntries {
			return
		}
		c.drop(oldest)
	}
}

// apply gives m the kept result. All of it is read-only for its users.
func (v *classifiedEvidence) apply(ctx context.Context, m *PodcastMeta) bool {
	if i := v.result.metadataIndex; i != nil {
		shared := i.share(ctx)
		if shared == nil || !shared.attach(ctx) {
			return false
		}
		m.metadataIndex = shared
	}
	m.privateMetadata, m.metadataMatcher, m.privateNoteURLs = v.result.privateMetadata, v.result.metadataMatcher, v.result.privateNoteURLs
	m.metadataAttempted, m.metadataClassified, m.evidence = v.result.metadataAttempted, true, v
	return true
}

// share gives another user of the same index its own lifetime and context.
func (i *metadataIndex) share(ctx context.Context) *metadataIndex {
	if !i.retain() {
		return nil
	}
	v := &metadataIndex{db: i.db, parent: i, ctx: ctx, prefix: i.prefix, values: i.values, short: i.short, longest: i.longest, digest: i.digest}
	v.refs.Store(1)
	v.cleanup = runtime.AddCleanup(v, func(parent *metadataIndex) { parent.release() }, i)
	return v
}

// Tables from which the evidence is made, see nativeEvidencePage. What else
// decides about it is read each time, see catalogueMetadataPolicy.
var evidenceTables = map[string][]string{
	"private_locators":         {"podcast_id", "value", "role"},
	"episodes":                 {"podcast_id", "guid"},
	"observations":             {"podcast_id", "identity_guid"},
	"publisher_identity_links": {"podcast_id", "kind", "value"},
	"publisher_deferrals":      {"podcast_id", "kind", "value"},
	"identity_overflow":        {"podcast_id", "identity_sha256"},
}

// forget drops the results that a write may have changed. SQLite reports every
// changed row, so a statement that found nothing to change costs nothing.
func (c *evidenceCache) forget(m *catalogueMutation) {
	if m == nil || m.full || m.wide && m.keys == nil {
		c.clear()
		return
	}
	for table, columns := range evidenceTables {
		changed := m.changed[table]
		hit := changed[""]
		for _, column := range columns {
			hit = hit || changed[column]
		}
		if !hit || !m.touched[table] {
			continue
		}
		k := m.keys[table]
		if k == nil || k.podcastUnknown {
			c.clear()
			return
		}
		for id := range k.podcasts {
			c.drop(id)
		}
	}
}
