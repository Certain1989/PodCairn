package podcairn

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// A refused setting is explained with the title the settings pages show, the
// name an environment variable has, the value at hand and the value it takes.
// The page and the log at the start use the same sentences.

func settingTitle(name string) string {
	for _, label := range settingsLabels {
		if label.name == name {
			return "“" + label.title + "” (" + name + ")"
		}
	}
	return name
}

// settingText presents a stored value the way the settings pages do.
func settingText(name, value string) string {
	if base, ok := sizeSettingBase[name]; ok {
		text, _ := sizeText(value, base)
		return text
	}
	if n, e := strconv.ParseInt(value, 10, 64); e == nil && n >= 0 {
		return groupDigits(value)
	}
	if d, e := time.ParseDuration(value); e == nil {
		return shortDuration(d)
	}
	return value
}

// shortDuration leaves out what is zero, and is accepted as input again.
func shortDuration(d time.Duration) string {
	text := d.String()
	if strings.HasSuffix(text, "m0s") {
		text = strings.TrimSuffix(text, "0s")
	}
	if strings.HasSuffix(text, "h0m") {
		text = strings.TrimSuffix(text, "0m")
	}
	return text
}

// outOfRange explains a number or a duration that the setting does not take.
// Only a value that was read as such is repeated.
func (f preferenceField) outOfRange(value string) error {
	bound := func(n int64) string {
		if f.duration != nil {
			return shortDuration(time.Duration(n))
		}
		return settingText(f.name, strconv.FormatInt(n, 10))
	}
	allowed := "from " + bound(f.minimum) + " to " + bound(f.maximum)
	if f.maximum == math.MaxInt64 {
		allowed = "at least " + bound(f.minimum)
	}
	if f.allowOff {
		allowed += ", or off"
	}
	if value != "" {
		return fmt.Errorf("%s is %s but must be %s", settingTitle(f.name), settingText(f.name, value), allowed)
	}
	kind := "a whole number"
	if f.duration != nil {
		kind = "a duration such as 90m or 24h"
	} else if unit := map[sizeBase]string{sizeBytes: "bytes", sizeKiB: "KiB", sizeMiB: "MiB"}[sizeSettingBase[f.name]]; unit != "" {
		kind += " of " + unit
	}
	return fmt.Errorf("%s must be %s, %s", settingTitle(f.name), kind, allowed)
}

func lockedSetting(name string) error {
	return fmt.Errorf("%s is set by an environment variable and can only be changed there", settingTitle(name))
}

// Feeds that are read at the same time share this much memory.
const maxFeedBytesTogether = int64(256 << 20)

// conflicts names every combination of limits that does not work together,
// with the values that are set and the value that would do.
func (b resourceBudgets) conflicts() error {
	value := make(map[string]int64)
	highest := make(map[string]int64)
	for _, f := range b.fields() {
		value[f.name], highest[f.name] = int64(*f.value), int64(f.max)
	}
	text := func(name string, n int64) string { return settingText(name, strconv.FormatInt(n, 10)) }
	set := func(name string) string {
		return strings.TrimSuffix(settingTitle(name), ")") + ", " + text(name, value[name]) + ")"
	}
	var found []string
	least := func(name string, need int64, reason string) {
		switch {
		case value[name] >= need:
		case need > highest[name]:
			found = append(found, fmt.Sprintf("%s would have to be at least %s, more than its highest value %s: %s. Lower one of the others.",
				settingTitle(name), text(name, need), text(name, highest[name]), reason))
		default:
			found = append(found, fmt.Sprintf("%s is %s but must be at least %s: %s.",
				settingTitle(name), text(name, value[name]), text(name, need), reason))
		}
	}
	if total := int64(b.FeedBytes) * int64(b.FeedWorkers); total > maxFeedBytesTogether {
		found = append(found, fmt.Sprintf("%s times %s is %s but must be at most %s.", set("FEED_MAX_BYTES"), set("FEED_MAX_WORKERS"),
			text("FEED_MAX_BYTES", total), text("FEED_MAX_BYTES", maxFeedBytesTogether)))
	}
	least("FEED_MAX_BYTES", int64(b.FeedItems)*32, "32 bytes for each episode of "+set("FEED_MAX_ITEMS"))
	// A worst-case feed pass must leave room for at least one full
	// acquisition turn (cover, companion and episode), including the
	// detection byte and bounded compressed wire overhead.
	feedWire := int64(b.FeedBytes) + 1 + (64 << 10)
	need := int64(b.PollFeeds)*feedWire + b.episodeBytes() + b.artworkBytes() + b.companionBytes() + 3
	least("ACQUISITION_PASS_MIB", (need+(1<<20)-1)>>20, "it has to hold "+set("POLL_PASS_FEEDS")+" times "+set("FEED_MAX_BYTES")+
		", plus "+set("ACQUISITION_MAX_EPISODE_MIB")+", "+set("ACQUISITION_MAX_ARTWORK_KIB")+", "+set("ACQUISITION_MAX_COMPANION_MIB")+" and a small reserve")
	least("ACQUISITION_PASS_ATTEMPTS", int64(b.PollFeeds)+3, "three more than "+set("POLL_PASS_FEEDS"))
	least("RSS_PARTIAL_CACHE_ENTRIES", int64(b.RSSProofWorkers), "as many as "+set("RSS_PROOF_WORKERS"))
	least("RSS_MAX_REQUESTS", int64(b.RSSStreams)+int64(b.RSSLongAssemblies)+1, "one more than "+set("RSS_MAX_STREAMS")+" and "+set("RSS_MAX_LONG_ASSEMBLIES")+" together")
	least("HTTP_MAX_CONNECTIONS", int64(b.RSSRequests)+int64(b.ManagementRequests), "as many as "+set("RSS_MAX_REQUESTS")+" and "+set("MANAGEMENT_MAX_REQUESTS")+" together")
	least("MANAGEMENT_MAX_REQUESTS", int64(b.ManagementHashWorkers), "as many as "+set("MANAGEMENT_HASH_WORKERS"))
	if found == nil {
		return nil
	}
	return errors.New(strings.Join(found, " "))
}
