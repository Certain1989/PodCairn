package podcairn

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"time"
)

func rssElement(name string) xml.StartElement { return xml.StartElement{Name: xml.Name{Local: name}} }
func rssEncodeValue(enc *xml.Encoder, name string, v any) error {
	return enc.EncodeElement(v, rssElement(name))
}

func beginRSSDocument(enc *xml.Encoder, doc rssDocument) error {
	root := rssElement("rss")
	root.Attr = []xml.Attr{{Name: xml.Name{Local: "version"}, Value: doc.Version}, {Name: xml.Name{Local: "xmlns:itunes"}, Value: doc.ITunes}, {Name: xml.Name{Local: "xmlns:podcast"}, Value: doc.PodcastNS}, {Name: xml.Name{Local: "xmlns:content"}, Value: "http://purl.org/rss/1.0/modules/content/"}, {Name: xml.Name{Local: "xmlns:psc"}, Value: simpleChaptersNamespace}, {Name: xml.Name{Local: "xmlns:dc"}, Value: dublinCoreNS}, {Name: xml.Name{Local: "xmlns:media"}, Value: mediaRSSNamespace}}
	if e := enc.EncodeToken(root); e != nil {
		return e
	}
	if e := enc.EncodeToken(rssElement("channel")); e != nil {
		return e
	}
	if site := publisherWebsite(doc.Channel.PublisherMetadata); site != "" {
		doc.Channel.Link = site
	}
	for _, v := range []struct{ name, value string }{{"title", doc.Channel.Title}, {"link", doc.Channel.Link}, {"description", doc.Channel.Description}, {"itunes:summary", doc.Channel.Summary}, {"content:encoded", doc.Channel.Encoded}, {"itunes:block", doc.Channel.Block}} {
		if v.value == "" && v.name != "description" {
			continue
		}
		if e := rssEncodeValue(enc, v.name, v.value); e != nil {
			return e
		}
	}
	if e := encodePublisherMetadata(enc, doc.Channel.PublisherMetadata, true, doc.Channel.supplements); e != nil {
		return e
	}
	if e := doc.Channel.supplements.encode(enc); e != nil {
		return e
	}
	if doc.Channel.Image != nil {
		if e := rssEncodeValue(enc, "image", doc.Channel.Image); e != nil {
			return e
		}
	}
	if doc.Channel.ITunesImage != nil {
		if e := rssEncodeValue(enc, "itunes:image", doc.Channel.ITunesImage); e != nil {
			return e
		}
	}
	if doc.Channel.MediaImage != nil {
		return rssEncodeValue(enc, "media:thumbnail", doc.Channel.MediaImage)
	}
	return nil
}
func endRSSDocument(enc *xml.Encoder) error {
	if e := enc.EncodeToken(rssElement("channel").End()); e != nil {
		return e
	}
	if e := enc.EncodeToken(rssElement("rss").End()); e != nil {
		return e
	}
	return enc.Flush()
}
func beginRSSItem(enc *xml.Encoder, item rssFile, base string) error {
	if e := enc.EncodeToken(rssElement("item")); e != nil {
		return e
	}
	if e := rssEncodeValue(enc, "title", item.title); e != nil {
		return e
	}
	if e := rssEncodeValue(enc, "guid", rssGUID{Value: "urn:podcairn:" + item.id}); e != nil {
		return e
	}
	if t := item.published.Time(); !t.IsZero() {
		if e := rssEncodeValue(enc, "pubDate", t.UTC().Format(time.RFC1123Z)); e != nil {
			return e
		}
	}
	return rssEncodeValue(enc, "enclosure", rssEnclosure{base + "/media/" + item.id, item.deliveredSize(), item.mime})
}
func encodeRSSCompanion(ctx context.Context, enc *xml.Encoder, base string, a companionRSSRef, p companionProof, meta *PodcastMeta, extra *rssSupplements, warning string) error {
	link := base + "/asset/" + a.id
	switch a.kind {
	case "notes":
		tag := "description"
		switch a.role {
		case "summary":
			tag = "itunes:summary"
		case "encoded":
			tag = "content:encoded"
		case "metadata":
			return encodePublisherMetadata(enc, p.excerpt, false, extra)
		}
		return rssEncodeValue(enc, tag, withNotesWarning(warning, presentNoteImages(p.excerpt, base, a.id, extra.linkedImages())))
	case "chapters":
		return rssEncodeValue(enc, "podcast:chapters", rssAssetRef{URL: link, MIME: p.mime})
	case "artwork":
		if a.artworkRoles&1 != 0 {
			if e := rssEncodeValue(enc, "itunes:image", rssAssetImage{Href: link}); e != nil {
				return e
			}
		}
		if a.artworkRoles&2 != 0 {
			return rssEncodeValue(enc, "media:thumbnail", rssThumbnail{URL: link})
		}
	case "transcript":
		return rssEncodeValue(enc, "podcast:transcript", companionRSSAsset(base, a, p, meta, ctx))
	}
	return nil
}

const rssEpisodeBatch = 32

// Emit an already-qualified batch in the original stable episode order. The
// catalogue pages have the same ordering, so even a single episode with many
// transcript references is encoded incrementally, not collected in a slice.
func (d *rssDelivery) encodeRSSBatch(ctx context.Context, enc *xml.Encoder, podcast, base string, files []rssFile, meta *PodcastMeta, contextKey string) error {
	if len(files) == 0 {
		return nil
	}
	ids := make([]string, len(files))
	for i := range files {
		ids[i] = files[i].id
	}
	extra, e := d.supplements(ctx, podcast, base, ids, meta, contextKey)
	if e != nil {
		return e
	}
	i := 0
	opened := false
	var state companionRSSState
	start := func() error {
		state = companionRSSState{}
		opened = true
		return beginRSSItem(enc, files[i], base)
	}
	end := func() error {
		if warning := files[i].copy.notesWarning(); warning != "" && !state.notes["description"] && !state.notes["legacy"] && !state.notes["summary"] && !state.notes["encoded"] {
			if e := rssEncodeValue(enc, "description", warning); e != nil {
				return e
			}
		}
		if e := extra[files[i].id].encode(enc); e != nil {
			return e
		}
		if state.inlineChapters {
			// Keep the genuine inline declaration even when the publisher also
			// supplied a separate chapter document. Only one JSON reference is
			// needed; provide the generated local compatibility view if necessary.
			if !state.chapters {
				if e := encodeRSSCompanion(ctx, enc, base, state.inlineRef, state.inlineProof, meta, nil, ""); e != nil {
					return e
				}
			}
			var inline rssSimpleChapters
			if json.Unmarshal([]byte(state.inlineProof.excerpt), &inline) != nil {
				return errMediaHeld
			}
			if e := rssEncodeValue(enc, "psc:chapters", inline); e != nil {
				return e
			}
		}
		i++
		opened = false
		return enc.EncodeToken(rssElement("item").End())
	}
	e = visitCompanionRSSRefs(ctx, d.roots.catalogue, podcast, ids, func(page []companionRSSRow) error {
		return d.visitInlineProofInputs(ctx, podcast, page, func(row companionRSSRow, input *companionAsset) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			for {
				if i >= len(files) {
					return errAcquisitionHeld
				}
				if !opened {
					if e := start(); e != nil {
						return e
					}
				}
				if files[i].id == row.episode {
					break
				}
				if e := end(); e != nil {
					return e
				}
			}
			if e := d.emitCompanionRSS(ctx, podcast, base, row.episode, row.ref, &state, meta, contextKey, input, func(a companionRSSRef, p companionProof) error {
				if a.kind == "chapters" && a.role == "inline" {
					state.inlineRef = a
					state.inlineProof = p
					return nil
				}
				return encodeRSSCompanion(ctx, enc, base, a, p, meta, extra[row.episode], files[i].copy.notesWarning())
			}); e != nil {
				return e
			}
			return nil
		})
	})
	if e != nil {
		return e
	}
	for i < len(files) {
		if !opened {
			if e = start(); e != nil {
				return e
			}
		}
		if e = end(); e != nil {
			return e
		}
	}
	return ctx.Err()
}
