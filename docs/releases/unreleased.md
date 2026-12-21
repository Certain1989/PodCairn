# Unreleased

Changes since the [2.0.0-beta.1 notes](v2.0.0-beta.1.md), from the first real
beta installation. The catalogue moves to schema 33 (local settings format 3
is unchanged). There is no conversion: archives created with 2.0.0-beta.1 are
refused, so testers reinstall into empty roots and subscribe again.

- Podcast and episode titles are kept when a show-note link query contains
  `;`; such feeds previously fell back to generic names and the folder
  `podcast`. Existing folder names are not renamed.
- Common publisher ID3 forms qualify (comment and lyrics language codes in any
  case or left unspecified, Exif sub-IFD technical tags), and refusals name
  the specific tag reason.
- Publisher material in a structurally valid original (tag frames in every
  supported tag system, artwork and its embedded metadata) is delivered unless
  it contains a known private value of the feed; credential-bearing or active
  links and linked ID3 pictures stay refused, and **Conservative metadata
  redaction** keeps the strict allow-list. See [storage](../guides/storage.md).
- Schema 32 records whether each retained feed address is a private locator
  or an ordinary published link, so tags that repeat the publisher's own
  show-note or website links (for example with a tracking query) are
  delivered; feed, media, artwork, companion and redirect addresses and
  credential-like links stay private.
- Schema 33 keeps the feed's `podcast:guid` show identifier (canonical UUID
  only; contradictory declarations keep none). The public feed preview links
  an existing subscription with the same identifier as a possible duplicate,
  and the relocation preview says whether the current and prospective feeds
  declare the same one. Both are hints, never authority, and the identifier
  is not delivered in archive RSS.
- Large real feeds with chapter art and messy show notes work: element text
  (show notes) up to 1 MiB instead of 64 KiB; ID3 tags up to 64 MiB with one
  embedded picture per chapter; malformed note HTML and publisher typing
  errors in links no longer leave the privacy context incomplete (which fell
  back to generic names); one-letter tracking parameters such as Google
  redirect `sa=t` no longer hide titles on ordinary subscriptions.
- `podcast:chapters` declared with `href` instead of `url` is acquired; `url`
  wins when both are present.
- A publisher's plain `http://` feed, media or artwork address is requested as
  `https://` on the same host, path and query; nothing is sent in cleartext,
  and an address without HTTPS still fails with an outbound-policy problem.
- An off-by-default, per-podcast **unencrypted HTTP fallback** (schema 33)
  retries a declared `http://` address in cleartext when its HTTPS connection
  fails, for servers without working HTTPS. It is chosen at Add or in the
  podcast's settings with an explicit warning, never applies to credential-
  named query parameters, and redirects must still lead to HTTPS. See
  [authentication](../guides/authentication.md).
- Real Opus, FLAC and M4A originals qualify: Vorbis-comment and FLAC picture
  blocks with zero advisory width, height and depth; MPEG-4 timed-text
  chapter titles with a JPEG chapter-picture track (common podcast production
  output, previously held without even private retention); zero entries in
  the compatible-brand list; stale bytes in MP4 free space (retained
  privately, delivered only when they hold no private value).
- WMA files from Windows Media encoders qualify: their header extension
  objects (compatibility, language list, metadata attributes, extended stream
  properties, index placeholder) and stream bitrate record were held before.
- An episode title or tag that contains the episode's own GUID (for example
  `EP-280-2026-12-11`) no longer keeps the original private.
- SRT captions declared as `application/srt`, as the podcast namespace
  documents, are qualified and delivered like other SRT; they were held.
- An item with several distinct standard enclosures archives the first, as
  clients play it, instead of refusing the whole feed; the other declarations
  are retained privately.
- A show-note link that wraps complete addresses in malformed markup (for
  example Markdown pasted into an `href`) no longer falls back to generic
  names; the embedded addresses are protected in full.
- Direct RSS Add offers **Preview public feed** with the same preview as
  directory results (title, author, description, item count, dates, recent
  items, artwork indication).
- Management pages wait up to five seconds for the catalogue while archive
  work writes, then show a themed temporarily unavailable page; views changed
  while being read show a themed notice instead of plain-text errors.
- Byte-size settings are shown and entered in readable units with an exact
  byte count; environment, command-line and stored values stay exact.
