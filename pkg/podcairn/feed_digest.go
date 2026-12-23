package podcairn

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// Hash the exact existing accepted JSON representation without allocating a
// second whole-feed buffer. Keep field order, nil/empty slice and omission
// semantics stable: existing validators and reconciliation tokens depend on it.
func acceptedFeedDigest(feed *RSSFeed, limit int) (string, error) {
	ch := feed.Channel
	prefix, e := json.Marshal(struct {
		Title, Author, Description, Image, ITunesImage string
		MediaImage                                     string `json:",omitempty"`
	}{ch.Title, ch.Author(), ch.Description, ch.Image.URL, ch.ITunesImage, ch.MediaImage})
	if e != nil {
		return "", errXMLBounds
	}
	suffix, e := json.Marshal(struct {
		ContentEncoded, ITunesSummary, PublisherMetadata string             `json:",omitempty"`
		ReferenceDigest                                  string             `json:",omitempty"`
		NoteBases                                        publisherNoteBases `json:",omitzero"`
		// The same items read completely tell more: the rest is gone.
		Partial bool `json:",omitempty"`
		Omitted int  `json:",omitempty"`
	}{ch.ContentEncoded, ch.ITunesSummary, ch.PublisherMetadata, feed.privateRefs.digest(), ch.NoteBases, feed.partial, feed.omitted})
	if e != nil {
		return "", errXMLBounds
	}
	h := sha256.New()
	remaining := limit
	write := func(b []byte) error {
		if len(b) > remaining {
			return errFeedCapacity
		}
		remaining -= len(b)
		_, _ = h.Write(b)
		return nil
	}
	if e = write(prefix[:len(prefix)-1]); e != nil {
		return "", e
	}
	if e = write([]byte(`,"Items":`)); e != nil {
		return "", e
	}
	if ch.Items == nil {
		if e = write([]byte("null")); e != nil {
			return "", e
		}
	} else {
		if e = write([]byte("[")); e != nil {
			return "", e
		}
		for i, item := range ch.Items {
			raw, e := json.Marshal(item)
			if e != nil || len(raw) > maxAcceptedItem {
				return "", errXMLBounds
			}
			if i > 0 {
				if e = write([]byte(",")); e != nil {
					return "", e
				}
			}
			if e = write(raw); e != nil {
				return "", e
			}
		}
		if e = write([]byte("]")); e != nil {
			return "", e
		}
	}
	if len(suffix) > 2 {
		if e = write([]byte(",")); e != nil {
			return "", e
		}
	}
	if e = write(suffix[1:]); e != nil {
		return "", e
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
