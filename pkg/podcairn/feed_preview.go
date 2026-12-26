package podcairn

import (
	"context"
	"database/sql"
	"html"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// A preview identifies the selected feed before confirmation. It is built
// once, from the checked feed parser output and the same privacy
// classification a subscription uses, for both direct and directory
// selections. It never fetches artwork or other referenced resources.
type feedPreviewView struct {
	Title, Author, Description string
	TitleMissing, Strict       bool
	MorePages                  bool
	Episodes, Dated            int
	Newest, Oldest             time.Time
	Recent                     []feedPreviewEpisode
	Artwork                    bool
	Token, Source              string
	// The permanent folder name, which can be changed before confirming.
	Folder string
	// Existing subscriptions whose accepted feed declares the same
	// podcast:guid. A hint only; it never blocks the subscription.
	SameShow []feedPreviewMatch
	// Audio formats offered by items with several enclosures, with the
	// recommended one preselected.
	AudioFormats []audioFormatOffer
}
type feedPreviewMatch struct {
	Folder, Link string
}
type feedPreviewEpisode struct {
	Title string
	Date  time.Time
}

const (
	previewDescriptionRunes = 280
	previewRecentEpisodes   = 3
)

func buildFeedPreview(meta *PodcastMeta, feed *RSSFeed) *feedPreviewView {
	ch := &feed.Channel
	v := &feedPreviewView{
		Title:        publicText(meta, ch.Title, "Podcast"),
		TitleMissing: strings.TrimSpace(ch.Title) == "",
		Author:       publicText(meta, ch.Author(), ""),
		Strict:       !meta.descriptiveMetadata,
		Episodes:     len(ch.Items),
		Artwork:      strings.TrimSpace(ch.ImageURL()) != "",
	}
	summary := ch.ITunesSummary
	if strings.TrimSpace(summary) == "" {
		summary = ch.Description
	}
	if meta.descriptiveMetadata {
		v.Description = publicText(meta, previewPlainText(summary, previewDescriptionRunes), "")
	}
	type dated struct {
		index int
		at    time.Time
	}
	var items []dated
	for i := range ch.Items {
		at := ParsePubDate(ch.Items[i].PubDate)
		if at.IsZero() {
			continue
		}
		items = append(items, dated{i, at})
	}
	v.Dated = len(items)
	// Stable ordering keeps equal publication instants in feed order.
	sort.SliceStable(items, func(a, b int) bool { return items[a].at.After(items[b].at) })
	if len(items) > 0 {
		v.Newest, v.Oldest = items[0].at, items[len(items)-1].at
	}
	for _, it := range items {
		if len(v.Recent) == previewRecentEpisodes {
			break
		}
		v.Recent = append(v.Recent, feedPreviewEpisode{Title: publicText(meta, ch.Items[it.index].Title, "Episode"), Date: it.at})
	}
	return v
}

// previewPlainText turns publisher show-note markup into one short line of
// text. Markup and link targets are dropped rather than rendered; the result is
// escaped again by the template and is still subject to publicText.
func previewPlainText(s string, limit int) string {
	if len(s) > 64<<10 {
		s = s[:64<<10]
	}
	var b strings.Builder
	depth := 0
	for _, r := range s {
		switch {
		case r == '<':
			depth++
		case r == '>' && depth > 0:
			depth--
			b.WriteByte(' ')
		case depth == 0:
			b.WriteRune(r)
		}
	}
	var words []string
	for _, w := range strings.FieldsFunc(html.UnescapeString(b.String()), func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) {
		lw := strings.ToLower(w)
		if strings.Contains(lw, "://") || strings.Contains(lw, "www.") || strings.Contains(lw, "%3a") {
			continue
		}
		words = append(words, w)
	}
	text := strings.Join(words, " ")
	if !utf8.ValidString(text) {
		return ""
	}
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	cut := []rune(text)[:limit]
	if i := strings.LastIndexByte(string(cut), ' '); i > limit/2 {
		return string(cut)[:i] + "…"
	}
	return string(cut) + "…"
}

// previewFeed fetches only the original feed through the ordinary checked
// parser, applies the subscription privacy classification and renders the
// confirmation step. The caller has already admitted the locator.
func (app *App) previewFeed(w http.ResponseWriter, r *http.Request, locator string, opts subscriptionOptions, source string) {
	strict := opts.strict
	ctx, cancel := context.WithTimeout(r.Context(), directoryTimeout)
	defer cancel()
	existing, e := app.directoryDuplicate(ctx, locator)
	if e != nil {
		app.unavailablePage(w, r, "Your podcasts could not be read.")
		return
	}
	if existing {
		app.managementRefusal(w, r, "This feed is already subscribed.", 409, "/add")
		return
	}
	// This is the ordinary checked feed parser and observation validator, not
	// directory-supplied metadata or a new acquisition implementation.
	client := scopedClient(ctx, app.Client, nil)
	if opts.plainHTTP {
		client = allowPlainHTTP(client)
	}
	// Older pages of a paged feed are read after subscribing; the preview has
	// only a few seconds.
	feed, effective, _, e := fetchFeedPages(client, locator, FeedValidators{}, 1, nil)
	defer feed.releaseCapacity()
	if e != nil || feed == nil || ctx.Err() != nil || directoryPrivateLocator(effective) {
		app.managementRefusal(w, r, "The feed could not be read. Check the address.", 422, "/add")
		return
	}
	if e = prepareFeedIdentities(ctx, nil, "", feed, true); e != nil {
		app.managementRefusal(w, r, "This address did not return a podcast feed that can be read.", 422, "/add")
		return
	}
	if _, _, _, e = validatedFeedObservations(feed); e != nil {
		app.managementRefusal(w, r, "This address did not return a podcast feed that can be read.", 422, "/add")
		return
	}
	// The preview contains only independently qualified publisher metadata.
	meta := PodcastMeta{Title: feed.Channel.Title, FeedURL: locator, ImageURL: feed.Channel.ImageURL(), descriptiveMetadata: !strict}
	privacy := collectFeedPrivacy(feed, locator, effective)
	if privacy.refusal != nil {
		app.managementRefusal(w, r, "The feed is larger than the settings allow.", 422, "/add")
		return
	}
	classifyFeedPrivacy(&meta, privacy)
	// The name is permanent, so the suggestion is one that is free now.
	folder, e := availableFolder(ctx, app.Roots, publicFolderName(&meta))
	if e != nil {
		app.unavailablePage(w, r, "Your podcasts could not be read.")
		return
	}
	data := app.directoryAddData(r)
	token, e := app.choices.putChoice(data.CSRF, locator, true, opts, app.directory.providerSecrets()...)
	if e != nil {
		app.unavailablePage(w, r, "The preview could not be made.")
		return
	}
	data.Preview = buildFeedPreview(&meta, feed)
	data.Preview.Folder = folder
	data.Preview.MorePages = feed.morePages
	data.Preview.AudioFormats = offeredAudioFormats(feed)
	for i := range data.Preview.AudioFormats {
		f := &data.Preview.AudioFormats[i]
		f.Selected = opts.audioFormat == "" && f.Recommended || f.Value == opts.audioFormat
	}
	data.Preview.Token, data.Preview.Source = token, source
	if data.Preview.SameShow, e = app.sameShowSubscriptions(ctx, feed.Channel.show.guid()); e != nil {
		app.unavailablePage(w, r, "Your podcasts could not be read.")
		return
	}
	app.render(w, r, "add.html", data)
}

// handleRSSPreview offers the directory confirmation step for a directly
// entered public feed. Credential-bearing subscription locators are never
// held in the preview store; they keep the direct add route.
func (app *App) handleRSSPreview(w http.ResponseWriter, r *http.Request) {
	if !app.requireBoundCatalogue(w) {
		return
	}
	u := field(r, "url")
	opts, fields, ok := subscriptionForm(r)
	if !ok || len(r.PostForm["url"]) != 1 || len(r.PostForm["csrf"]) != 1 || len(r.PostForm) != 2+fields || !validNewLocator(u) {
		app.managementRefusal(w, r, "This is not a complete https:// address.", 400, "/add")
		return
	}
	if opts.login != nil || !validPublicLocator(u) || directoryPrivateLocator(u) || directoryContainsSecret(u, app.directory.providerSecrets()...) {
		app.managementRefusal(w, r, "Only public feeds have a preview. Add a private feed address directly, without a preview.", 422, "/add")
		return
	}
	if !app.choices.enter() {
		app.managementRefusal(w, r, "PodCairn is busy with other previews. Try again shortly.", 429, "/add")
		return
	}
	defer app.choices.leave()
	app.previewFeed(w, r, u, opts, "direct")
}

// sameShowSubscriptions lists a bounded number of subscriptions whose
// accepted snapshot declared the same show identifier.
func (app *App) sameShowSubscriptions(ctx context.Context, guid string) ([]feedPreviewMatch, error) {
	if guid == "" {
		return nil, nil
	}
	var out []feedPreviewMatch
	e := app.Roots.catalogue.read(ctx, func(c *sql.Conn) error {
		rows, e := c.QueryContext(ctx, `SELECT podcast_id,folder_name FROM podcasts WHERE show_guid=? ORDER BY folder_name LIMIT 4`, guid)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var id, folder string
			if e = rows.Scan(&id, &folder); e != nil {
				return e
			}
			out = append(out, feedPreviewMatch{Folder: folder, Link: "/podcasts/" + publicID(id)})
		}
		return rows.Err()
	})
	return out, e
}
