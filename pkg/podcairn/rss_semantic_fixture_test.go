package podcairn

import (
	"encoding/json"
	"os"
	"testing"
)

// The expected consumer semantics are authored independently of the feed
// renderer. This test checks the source fixture and its expectation inventory;
// end-to-end acquisition, qualification and projection use the same fixtures.
func TestRSSSemanticFixtureSource(t *testing.T) {
	const dir = "testdata/rss-semantics/"
	raw, err := os.ReadFile(dir + "source.xml")
	if err != nil {
		t.Fatal(err)
	}
	feed, err := ParseFeed(raw)
	if err != nil {
		t.Fatal(err)
	}
	expected, err := os.ReadFile(dir + "expected.json")
	if err != nil {
		t.Fatal(err)
	}
	var want struct {
		Channel  struct{ Title, Language, Author string }
		Episodes []struct {
			GUID               string `json:"publisher_guid"`
			Title, Description string
			EnclosureType      string `json:"enclosure_type"`
		}
	}
	if err := json.Unmarshal(expected, &want); err != nil {
		t.Fatal(err)
	}
	if feed.Channel.Title != want.Channel.Title || feed.Channel.Language != want.Channel.Language || feed.Channel.ITunesAuthor != want.Channel.Author || len(feed.Channel.Items) != len(want.Episodes) {
		t.Fatal("source channel differs from the semantic fixture")
	}
	for i, item := range feed.Channel.Items {
		e := want.Episodes[i]
		if item.GUID != e.GUID || item.Title != e.Title || item.Description != e.Description || item.Enclosure.Type != e.EnclosureType {
			t.Fatalf("source episode %d differs from the semantic fixture", i)
		}
	}
}
