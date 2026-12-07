package podcairn

import (
	"errors"
	"fmt"
	"strconv"
)

// Resource budgets describe deployment capacity, not archive eligibility.
// They are read once before admission and are not saved in portable settings.
type resourceBudgets struct {
	FeedBytes, FeedItems, FeedWorkers                           int
	RSSRequests, RSSStreams, RSSLongAssemblies, RSSProofWorkers int
	ManagementRequests, HTTPConnections, ManagementHashWorkers  int
}

func defaultResourceBudgets() resourceBudgets {
	return resourceBudgets{
		FeedBytes: 64 << 20, FeedItems: 100000, FeedWorkers: 1,
		RSSRequests: 32, RSSStreams: 16, RSSLongAssemblies: 2, RSSProofWorkers: 2,
		ManagementRequests: 16, HTTPConnections: 128, ManagementHashWorkers: 2,
	}
}

var errFeedCapacity = errors.New("publisher feed exceeds deployment capacity; review FEED_MAX_BYTES or FEED_MAX_ITEMS")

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
	if c.budgets.FeedBytes != 0 {
		return c.budgets
	}
	return defaultResourceBudgets()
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
		{"FEED_MAX_BYTES", &b.FeedBytes, 1 << 20, maxSupportedFeedBytes},
		{"FEED_MAX_ITEMS", &b.FeedItems, 1, maxSupportedFeedItems},
		{"FEED_MAX_WORKERS", &b.FeedWorkers, 1, 4},
		{"RSS_MAX_REQUESTS", &b.RSSRequests, 3, 128},
		{"RSS_MAX_STREAMS", &b.RSSStreams, 1, 64},
		{"RSS_MAX_LONG_ASSEMBLIES", &b.RSSLongAssemblies, 1, 8},
		{"RSS_PROOF_WORKERS", &b.RSSProofWorkers, 1, 8},
		{"MANAGEMENT_MAX_REQUESTS", &b.ManagementRequests, 1, 64},
		{"HTTP_MAX_CONNECTIONS", &b.HTTPConnections, 4, 512},
		{"MANAGEMENT_HASH_WORKERS", &b.ManagementHashWorkers, 1, 4},
	}
}

func loadResourceBudgets(lookup func(string) (string, bool)) (resourceBudgets, error) {
	b := defaultResourceBudgets()
	for _, field := range b.fields() {
		if raw, present := lookup(field.name); present {
			// Parse before narrowing to int. A present empty, zero, signed or
			// overflowing value is not an implicit request for defaults.
			n, err := strconv.ParseUint(raw, 10, 32)
			if err != nil || n < uint64(field.min) || n > uint64(field.max) {
				return resourceBudgets{}, field.invalid()
			}
			*field.value = int(n)
		}
	}
	return b.checked()
}

func (f resourceBudgetField) invalid() error {
	return fmt.Errorf("%s must be an integer in %d..%d", f.name, f.min, f.max)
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
	if int64(b.FeedBytes)*int64(b.FeedWorkers) > 256<<20 || b.FeedItems > b.FeedBytes/32 {
		return resourceBudgets{}, errors.New("FEED_MAX_BYTES, FEED_MAX_ITEMS and FEED_MAX_WORKERS exceed the combined feed capacity")
	}
	if b.RSSRequests <= b.RSSStreams+b.RSSLongAssemblies {
		return resourceBudgets{}, errors.New("RSS_MAX_REQUESTS must exceed RSS_MAX_STREAMS plus RSS_MAX_LONG_ASSEMBLIES")
	}
	if b.HTTPConnections < b.RSSRequests+b.ManagementRequests {
		return resourceBudgets{}, errors.New("HTTP_MAX_CONNECTIONS must cover RSS_MAX_REQUESTS plus MANAGEMENT_MAX_REQUESTS")
	}
	if b.ManagementHashWorkers > b.ManagementRequests {
		return resourceBudgets{}, errors.New("MANAGEMENT_HASH_WORKERS must not exceed MANAGEMENT_MAX_REQUESTS")
	}
	return b, nil
}
