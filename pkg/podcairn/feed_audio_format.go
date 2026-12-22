package podcairn

import (
	"encoding/json"
	"mime"
	"net/url"
	"path"
	"slices"
	"strings"
)

// Audio formats an operator can prefer when an item declares the same
// episode in several standard enclosures. The order is the recommendation
// order among lossless formats; lossy formats are ranked by evidence below.
var audioFormats = []string{"flac", "wav", "aiff", "opus", "m4a", "ogg", "mp3"}

var losslessAudioFormats = map[string]bool{"flac": true, "wav": true, "aiff": true}

var audioFormatLabels = map[string]string{
	"flac": "FLAC (lossless)",
	"wav":  "WAV (lossless)",
	"aiff": "AIFF (lossless)",
	"opus": "Opus",
	"m4a":  "M4A / AAC",
	"ogg":  "Ogg Vorbis",
	"mp3":  "MP3",
}

func validAudioFormat(f string) bool {
	_, ok := audioFormatLabels[f]
	return ok
}

var audioFormatExtensions = map[string]string{
	".flac": "flac", ".wav": "wav", ".aif": "aiff", ".aiff": "aiff",
	".opus": "opus", ".m4a": "m4a", ".mp4": "m4a", ".aac": "m4a",
	".ogg": "ogg", ".oga": "ogg", ".mp3": "mp3",
}

var audioFormatMIME = map[string]string{
	"audio/flac": "flac", "audio/x-flac": "flac",
	"audio/wav": "wav", "audio/x-wav": "wav", "audio/wave": "wav", "audio/vnd.wave": "wav",
	"audio/aiff": "aiff", "audio/x-aiff": "aiff",
	"audio/opus": "opus",
	"audio/mp4":  "m4a", "audio/x-m4a": "m4a", "audio/aac": "m4a", "audio/aacp": "m4a",
	"audio/ogg": "ogg", "audio/vorbis": "ogg",
	"audio/mpeg": "mp3", "audio/mp3": "mp3", "audio/mpeg3": "mp3",
}

// declaredAudioFormat classifies a declaration by its publisher evidence
// only. The file name suffix wins over the MIME declaration, which real feeds
// often copy from another edition. The result only selects which declaration
// to acquire; the acquired bytes are still qualified independently and never
// trusted to match this label.
func declaredAudioFormat(d RSSEnclosure) string {
	if u, e := url.Parse(d.URL); e == nil {
		if f, ok := audioFormatExtensions[strings.ToLower(path.Ext(u.Path))]; ok {
			return f
		}
	}
	typ, _, e := mime.ParseMediaType(d.Type)
	if e != nil {
		return ""
	}
	return audioFormatMIME[typ]
}

// preferredStandardEnclosure returns the index of the first usable
// declaration of the preferred format, or 0 for the publisher's first
// declaration when none matches.
func preferredStandardEnclosure(ds []RSSEnclosure, format string) int {
	if format == "" {
		return 0
	}
	for i, d := range ds {
		if declaredAudioFormat(d) == format && validNewLocator(d.URL) {
			return i
		}
	}
	return 0
}

// applyAudioFormat selects the preferred edition of every item that declares
// several distinct standard enclosures. GUID-less items keep the first
// declaration, because their identity is the enclosure locator. The applied
// preference is recorded in the item so that later validation of the accepted
// snapshot reproduces the same selection.
func applyAudioFormat(feed *RSSFeed, format string) error {
	if feed == nil || format == "" {
		return nil
	}
	if !validAudioFormat(format) {
		return errSettings
	}
	for i := range feed.Channel.Items {
		item := &feed.Channel.Items[i]
		if item.StandardEnclosuresJSON == "" || item.GUID == "" {
			continue
		}
		var ds []RSSEnclosure
		if len(item.StandardEnclosuresJSON) > maxPrivateObservation || json.Unmarshal([]byte(item.StandardEnclosuresJSON), &ds) != nil {
			return errXMLBounds
		}
		if preferredStandardEnclosure(ds, format) == 0 {
			continue
		}
		enc, _, e := primaryStandardEnclosureFor(ds, format)
		if e != nil {
			return e
		}
		item.Enclosure, item.AudioFormat = enc, format
	}
	return nil
}

type audioFormatOffer struct {
	Value       string
	Label       string
	Items       int
	Recommended bool
	Selected    bool
}

// AudioFormatChoices lists the formats this podcast's feed offers a choice of,
// marking the current preference. A saved preference stays listed when the feed
// no longer offers it. The result is empty when there is nothing to choose.
func (m PodcastMeta) AudioFormatChoices() []audioFormatOffer {
	offered := strings.Split(m.OfferedAudioFormats, ",")
	var out []audioFormatOffer
	for _, f := range audioFormats {
		if in := slices.Contains(offered, f); in || f == m.AudioFormat {
			label := audioFormatLabels[f]
			if !in {
				label += " (not offered by the current feed)"
			}
			out = append(out, audioFormatOffer{Value: f, Label: label, Selected: f == m.AudioFormat})
		}
	}
	return out
}

func offeredAudioFormatList(feed *RSSFeed) string {
	var names []string
	for _, f := range offeredAudioFormats(feed) {
		names = append(names, f.Value)
	}
	return strings.Join(names, ",")
}

// AudioFormatLabel names the current preference.
func (m PodcastMeta) AudioFormatLabel() string {
	if m.AudioFormat == "" {
		return "publisher's first enclosure"
	}
	return audioFormatLabels[m.AudioFormat]
}

// offeredAudioFormats summarises the formats that items with several
// standard enclosures declare, and recommends the best: a lossless format if
// any is offered, otherwise the lossy format whose declaration is most often
// the largest in the same item (the same episode, so a larger file means a
// higher bitrate). Advisory sizes only inform the recommendation; the
// operator decides, and the acquired file is qualified on its own.
func offeredAudioFormats(feed *RSSFeed) []audioFormatOffer {
	if feed == nil {
		return nil
	}
	items := map[string]int{}
	largest := map[string]int{}
	for _, item := range feed.Channel.Items {
		if item.StandardEnclosuresJSON == "" || item.GUID == "" {
			continue
		}
		var ds []RSSEnclosure
		if len(item.StandardEnclosuresJSON) > maxPrivateObservation || json.Unmarshal([]byte(item.StandardEnclosuresJSON), &ds) != nil {
			continue
		}
		seen := map[string]bool{}
		best, size := "", int64(-1)
		for _, d := range ds {
			f := declaredAudioFormat(d)
			if f == "" || !validNewLocator(d.URL) || seen[f] {
				continue
			}
			seen[f] = true
			if n, ok := advisoryEnclosureLength(d.Length); ok && n > 0 && !losslessAudioFormats[f] && n > size {
				best, size = f, n
			}
		}
		if len(seen) < 2 {
			continue
		}
		for f := range seen {
			items[f]++
		}
		if best != "" {
			largest[best]++
		}
	}
	if len(items) < 2 {
		return nil
	}
	recommended := ""
	for _, f := range audioFormats {
		if items[f] > 0 && losslessAudioFormats[f] {
			recommended = f
			break
		}
	}
	if recommended == "" {
		for _, f := range audioFormats {
			if items[f] > 0 && (recommended == "" || largest[f] > largest[recommended]) {
				recommended = f
			}
		}
	}
	var out []audioFormatOffer
	for _, f := range audioFormats {
		if items[f] > 0 {
			out = append(out, audioFormatOffer{Value: f, Label: audioFormatLabels[f], Items: items[f], Recommended: f == recommended})
		}
	}
	return out
}
