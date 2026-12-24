package podcairn

import (
	"errors"
	"strconv"
)

// Resource budgets describe deployment capacity, not archive eligibility.
// They are resolved once from local preferences before runtime admission.
type resourceBudgets struct {
	OPMLBytes, OPMLFeeds                                        int
	FeedBytes, FeedItems, FeedWorkers                           int
	EpisodeMiB, ArtworkKiB, CompanionMiB                        int
	PassMiB, PassAttempts, PollFeeds, QueueJobs                 int
	RSSCacheEntries, RSSPartialEntries, RSSRequestsPerSecond    int
	RSSRequests, RSSStreams, RSSLongAssemblies, RSSProofWorkers int
	ManagementRequests, HTTPConnections, ManagementHashWorkers  int
}

func defaultResourceBudgets() resourceBudgets {
	return resourceBudgets{
		OPMLBytes: maxOPMLSize, OPMLFeeds: maxOPMLFeeds,
		FeedBytes: 64 << 20, FeedItems: 100000, FeedWorkers: 1,
		EpisodeMiB: int(defaultEpisodeBytes >> 20), ArtworkKiB: int(maxArtworkInputBytes >> 10), CompanionMiB: int(maxLargeCompanionBytes >> 20),
		PassMiB: int(maxPassBytes >> 20), PassAttempts: maxPassAttempts, PollFeeds: 25, QueueJobs: maxQueuedJobs,
		RSSCacheEntries: rssFileLimit, RSSPartialEntries: rssPartialLimit, RSSRequestsPerSecond: 8,
		RSSRequests: 32, RSSStreams: 16, RSSLongAssemblies: 2, RSSProofWorkers: 2,
		ManagementRequests: 16, HTTPConnections: 128, ManagementHashWorkers: 2,
	}
}

func (b resourceBudgets) episodeBytes() int64   { return int64(b.EpisodeMiB) << 20 }
func (b resourceBudgets) artworkBytes() int64   { return int64(b.ArtworkKiB) << 10 }
func (b resourceBudgets) companionBytes() int64 { return int64(b.CompanionMiB) << 20 }
func (b resourceBudgets) passBytes() int64      { return int64(b.PassMiB) << 20 }
func (b resourceBudgets) effective() resourceBudgets {
	if b == (resourceBudgets{}) {
		return defaultResourceBudgets()
	}
	return b
}

// The service owns one validated deployment configuration. Test-only HTTP
// seams without it use the same defaults, not ambient process environment.
func clientResourceBudgets(client HTTPClient) resourceBudgets {
	switch c := client.(type) {
	case *checkedClient:
		return c.budgets.effective()
	case *testableContextClient:
		return clientResourceBudgets(c.base)
	default:
		return defaultResourceBudgets()
	}
}

var errObjectCapacity = errors.New("the file is larger than the settings allow: ACQUISITION_MAX_EPISODE_MIB for an episode, ACQUISITION_MAX_ARTWORK_KIB for a picture, ACQUISITION_MAX_COMPANION_MIB for an extra")

// A lowered acquisition limit defers new work, not the qualification or
// repair of originals already admitted under the supported format ceiling.
func incomingCapacityError(limit, supported int64) error {
	if limit < supported {
		return errObjectCapacity
	}
	return errBodyLimit
}

var errFeedCapacity = errors.New("the publisher feed is larger than the settings allow: FEED_MAX_BYTES for its size, FEED_MAX_ITEMS for its episodes")

func (f *RSSFeed) feedLimits() resourceBudgets {
	if f.inputBudget.FeedBytes != 0 {
		return f.inputBudget
	}
	return resourceBudgets{FeedBytes: maxSupportedFeedBytes, FeedItems: maxSupportedFeedItems}
}

func (f *RSSFeed) releaseCapacity() {
	if f != nil && f.releaseInput != nil {
		f.releaseInput()
		f.releaseInput = nil
	}
}

func (c *checkedClient) feedBudget() resourceBudgets {
	return c.budgets.effective()
}

func (c *checkedClient) reserveFeed() (func(), error) {
	if c.feedSlots == nil {
		return func() {}, nil
	}
	if c.ctx.Err() != nil {
		return nil, c.ctx.Err()
	}
	select {
	case c.feedSlots <- struct{}{}:
		return func() { <-c.feedSlots }, nil
	case <-c.ctx.Done():
		return nil, c.ctx.Err()
	default:
		return nil, errWriterBusy
	}
}

// Feed input acquisition must not retain an admission slot after an error.
func feedRequestBudget(client HTTPClient) (resourceBudgets, func(), error) {
	if c, ok := client.(*checkedClient); ok {
		release, e := c.reserveFeed()
		return c.feedBudget(), release, e
	}
	return defaultResourceBudgets(), func() {}, nil
}

type resourceBudgetField struct {
	name     string
	value    *int
	min, max int
}

func (b *resourceBudgets) fields() []resourceBudgetField {
	return []resourceBudgetField{
		{"OPML_MAX_BYTES", &b.OPMLBytes, 64 << 10, 16 << 20},
		{"OPML_MAX_FEEDS", &b.OPMLFeeds, 1, 2000},
		{"FEED_MAX_BYTES", &b.FeedBytes, 1 << 20, maxSupportedFeedBytes},
		{"FEED_MAX_ITEMS", &b.FeedItems, 1, maxSupportedFeedItems},
		{"FEED_MAX_WORKERS", &b.FeedWorkers, 1, 4},
		{"ACQUISITION_MAX_EPISODE_MIB", &b.EpisodeMiB, 1, int(maxEpisodeBytes >> 20)},
		{"ACQUISITION_MAX_ARTWORK_KIB", &b.ArtworkKiB, 64, int(maxArtworkInputBytes >> 10)},
		{"ACQUISITION_MAX_COMPANION_MIB", &b.CompanionMiB, 1, int(maxLargeCompanionBytes >> 20)},
		{"ACQUISITION_PASS_MIB", &b.PassMiB, 64, 131072},
		{"ACQUISITION_PASS_ATTEMPTS", &b.PassAttempts, 4, 10000},
		{"POLL_PASS_FEEDS", &b.PollFeeds, 1, 1000},
		{"MANAGEMENT_QUEUE_JOBS", &b.QueueJobs, 1, 2000},
		{"RSS_CACHE_ENTRIES", &b.RSSCacheEntries, 1024, 524288},
		{"RSS_PARTIAL_CACHE_ENTRIES", &b.RSSPartialEntries, 4, 256},
		{"RSS_REQUESTS_PER_SECOND", &b.RSSRequestsPerSecond, 1, 128},
		{"RSS_MAX_REQUESTS", &b.RSSRequests, 3, 128},
		{"RSS_MAX_STREAMS", &b.RSSStreams, 1, 64},
		{"RSS_MAX_LONG_ASSEMBLIES", &b.RSSLongAssemblies, 1, 8},
		{"RSS_PROOF_WORKERS", &b.RSSProofWorkers, 1, 8},
		{"MANAGEMENT_MAX_REQUESTS", &b.ManagementRequests, 1, 64},
		{"HTTP_MAX_CONNECTIONS", &b.HTTPConnections, 4, 512},
		{"MANAGEMENT_HASH_WORKERS", &b.ManagementHashWorkers, 1, 4},
	}
}

func (f resourceBudgetField) invalid() error {
	return preferenceField{name: f.name, minimum: int64(f.min), maximum: int64(f.max)}.outOfRange(strconv.Itoa(*f.value))
}

func (b resourceBudgets) checked() (resourceBudgets, error) {
	// The zero Config value is used by callers that supply no deployment
	// budgets. Explicit environment values are validated before this point.
	if b == (resourceBudgets{}) {
		b = defaultResourceBudgets()
	}
	for _, field := range b.fields() {
		if *field.value < field.min || *field.value > field.max {
			return resourceBudgets{}, field.invalid()
		}
	}
	if e := b.conflicts(); e != nil {
		return resourceBudgets{}, e
	}
	return b, nil
}
