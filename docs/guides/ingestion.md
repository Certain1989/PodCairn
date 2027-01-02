# Feed ingestion reference

[Operator guide](../operator-guide.md) · [Project overview](../../README.md)

**Version 2.0.0 (schema 40).** For version 1.0.0, use its [tagged guide](https://github.com/Certain1989/PodCairn/blob/v1.0.0/docs/operator-guide.md).

[Feed compatibility and acquisition limits](#feed-compatibility-and-acquisition-limits)

## Feed compatibility and acquisition limits

Feed validators are used only for a durably accepted direct resource scope. Redirects strip conditionals; unknown and rotated scopes require full responses.

### Acquisition and interface limits

| Resource | Default / fixed safety bound |
|---|---|
| Management jobs | 200 queued jobs; adjustable |
| Per acquisition pass | 25 feed refreshes, 100 total network attempts, 4 GiB transfer; adjustable |
| Incoming episode | 2 GiB; adjustable from 1 MiB up to the supported 4 GiB episode ceiling; worst-case disk reservation three times the configured limit |
| Default disk reserve | Greater of 2 GiB and 5% of capacity; configurable with a fixed 2 GiB floor |
| Feed | 64 MiB / 100,000 items; adjustable. Elements and attributes also count with what they take in memory, up to 24 MiB for one item; an item beyond that is left out |
| OPML import | 2 MiB / 200 feeds; adjustable |
| Incoming cover / external companion | 64 MiB / 256 MiB; adjustable downward |
| Image decode | 16,384 per dimension, 64 million pixels per image; delivered copies at most 3000 per dimension; embedded tag pictures 256 million pixels in total; fixed. A JPEG can take as many passes as are common for the largest picture. An original beyond that is archived without a delivered copy |
| Tags inside audio | 64 MiB for one ID3 tag, 32 MiB for one item, 4096 chapters; fixed |
| Show notes | Archived up to the size of the feed; up to 1 MiB of visible text is delivered; 4096 linked images per episode; fixed |
| RSS XML | Depth 64, 1024 attributes per element, addresses 32 KiB; text, attributes and comments only by the feed size; token budget max(1,048,576, configured feed bytes / 8); fixed |
| OPML XML | Depth 64, names/attributes/comments 64 KiB, 1,048,576 tokens; fixed |
| Metadata | 8 MiB per private observation; fixed |
| Regex filters | Up to 32, each at most 1024 bytes; fixed |
| Management input | Headers 16 KiB, ordinary form 32 KiB, OPML multipart configured import bytes + 32 KiB |
| HTTP concurrency | 128 connections, 32 RSS requests, 16 management requests; adjustable; one expensive management view and one cover decode at a time |
| Password hashing | Two Argon2id slots; adjustable; fixed 64 MiB, 3 passes, 2 lanes per hash |
| Rate limiting | Finite global/client limits, 256 client buckets, one for each IPv4 address or IPv6 /64 network; RSS rate adjustable |

Episodes above the 2 GiB default are supported up to 4 GiB. To accept them, raise
`ACQUISITION_MAX_EPISODE_MIB` and, if needed, `ACQUISITION_PASS_MIB` so that one
pass still covers its feed refreshes plus one full acquisition turn. Each episode
transfer must complete within 60 minutes (about 10 Mbit/s for 4 GiB) and, after five
minutes, have kept up 4 KiB per second on average. A podcast whose turn took longer than
five minutes lets others with work go first, for three times as long. The
structure check and the complete decoding each have five minutes plus one second
for every 128 KiB, at most one hour; the wait for another file's decoding does not
count. A fully received original that runs out of this time is kept privately and
checked again later. It is never published unvalidated.

A feed beyond its limits is not read at all, because a part of it would look as
if episodes had been withdrawn. The podcast page and **Problems** then name the
limit to raise. Archived episodes are not affected.

A document type without declarations of its own, as in RSS 0.91, is accepted and
never fetched, and HTML's names for characters, such as `&nbsp;`, are
understood. Documents that declare entities are refused.

See the [deployment resource budgets](installation.md#deployment-resource-budgets)
for ranges and coupled validation. These are operation and working-set limits,
not subscription, episode-history or archive-size quotas.

Hashes are cached only for a short bounded interval using process-keyed credential
digests. Directory collision scans use bounded pages and are cancellable;
incomplete namespace evidence is held, never truncated. Metadata temporary
writes and new archive directories share the disk reservation ledger.
Management forms use short-lived authenticated session tokens and origin validation.

### Feed parsing and encoding

Feed ingestion accepts unqualified RSS 2.0 and compatible RSS 0.91/0.92 or
missing-version documents with one direct channel. Unknown namespace elements
are private publisher metadata, not extra episodes or acquisition authority.
The item limit counts direct unqualified channel items. Expanded attribute
names must be unique; undeclared or reserved-prefix rebinding is refused.

The feed body may use one identity or gzip content coding (ASCII
case-insensitive). The bounded decoded XML is UTF-8, UTF-16LE/BE with a BOM
or explicit endian declaration, or declared ISO-8859-1/Windows-1252. An
explicit compatible HTTP charset may identify an encoding without an XML
encoding declaration only for an XML media type. A generic UTF-16 label
requires a BOM. BOM, declaration and HTTP charset must agree; unsupported
charsets, malformed surrogates and undefined Windows-1252 bytes are refused.
Both parser passes share the same bounded UTF-8 stream, with no guessed legacy
charset. XML 1.1 is
accepted only in the XML 1.0-compatible subset. Processing instructions
are inert; no stylesheet, DTD or external entity is fetched, and nothing but the
names of characters in HTML is expanded. The raw transfer and decoded and normalized document are
each bounded by `FEED_MAX_BYTES` (gzip wire overhead up to 64 KiB is allowed).
The item count is bounded by `FEED_MAX_ITEMS`. Resolved-reference expansion
and evidence also have a structural bound of four times the actual normalized
XML size (with the established 40 MiB allowance for small feeds), further
limited by four times `FEED_MAX_BYTES`. A larger configured allowance alone
cannot admit disproportionate expansion of a small document. An excessive or
unreadable refresh preserves the prior accepted snapshot and archive; no prefix is
accepted. Raise the deployment limits only after considering available memory.

**Damaged feeds.** If a feed is refused as it is, PodCairn reads it once more in
two steps, so that one slip does not keep every other episode from being archived:

1. Slips in the text with only one possible reading are repaired: an `&` that starts
   no known character name stands for itself. In titles, descriptions and similar
   texts, control characters are dropped, and in a UTF-8 feed an undecodable byte
   becomes the replacement character `�`. Such a feed is complete, and the log says
   that it was repaired. A GUID, address or date is never changed like this: its
   entry is left out instead.
2. Entries that are still damaged are left out, for example one with two different
   GUIDs, titles or dates, broken tags or an unusable audio address. An entry that
   has the same GUID or audio address as one that is left out waits with it. For a
   relative address, the same file name and query are enough. The
   other entries are read as usual. The podcast then appears under **Problems**
   until a check finds the feed intact.

While entries are left out, no missing episode is taken for withdrawn. Entries that
are repaired or left out still count towards the limits of the feed. A feed that is
damaged outside its entries, ends early, exceeds a limit or would take too much work
to repair is still refused.

**Withdrawn episodes.** When a complete reading no longer shows an episode, its
page says when that was first noticed. Its archived files stay. Episodes that were
already gone before schema 37 have no such date.

**Episodes that share a GUID.** Some publishers give several episodes the same GUID.
When every one of them has its own title and its own audio address, they are
certainly different, and each is archived as an episode of its own. The first
keeps the publisher's GUID, the others get a stable one derived from it and from
their address. Entries that agree in title or address could be the same episode
twice; they stay held under **Problems** as before.

### What the server said about a recording

With every episode audio file PodCairn stores what the server answered: when it was
received, the media type, length, file date and entity tag it stated, and the
address that finally delivered it. These facts can't be asked for later, because
servers replace files and disappear. They are private, never part of the RSS feed,
and exist for files downloaded with schema 37 or later. PodCairn also records what
proves that the file is complete. The episode page shows the date of receipt, the file
date and the type.

### What a feed entry declares

For every episode the catalogue also keeps the audio type that the feed declares and
whether it marks the GUID as a permanent link (`isPermaLink`), or does not say so.
Both follow the feed, stay when the episode leaves it, and decide nothing: the
downloaded file is judged by its content. For episodes recorded before schema 39
the type is taken from the stored feed, and the first check after the update
reads the feed in full once to complete them.

### Relative locators and identity

Relative RSS acquisition references are resolved under the final response URI
and the inherited XML-namespace `xml:base` declarations. This applies to
standard and alternate enclosures, show and episode artwork, chapter and
transcript documents, and inline chapter images. The base itself is never
fetched. Absolute locator spelling, including signed path and query escapes,
is preserved. Lexical declarations and base context remain private evidence;
only the resolved acquisition locator reaches the checked transport. An
unresolved or policy-ineligible relative acquisition reference rejects the
snapshot rather than falling back to another origin. Equivalent enclosure
URLs can share a resource only after this resolution. When an item declares
several distinct standard enclosures, the first is the publisher's primary
edition, as clients play it; the other declarations are retained privately
and an unusable first declaration is never replaced by a later one, unless
the podcast has an audio format choice (see below). Repeated
items of the same identity may share advisory consensus only when all
non-advisory fields and acquisition provenance agree. The accepted snapshot
preserves every raw item. Repair and requalification use that same bounded
consensus, not a first/last item choice. Differences in other metadata or
alternative-source evidence remain identity conflicts.
Relative publisher-note hyperlinks can be projected only under their retained
publisher reference scope and the existing safe-link qualification.
The original note body is unchanged; scope is bound to the retained note
identity, including when identical bytes occur under different bases.
Invalid or ambiguous bases and unqualified links provide no relative-link
authority. HTML base elements, embeds and images are not fetched or used to
change scope. No note link is emitted relative to the archive URL.

Publication dates accept RFC-style dates with English month names (also *Sept*)
and ISO-style dates, each with a numeric offset or a customary zone name such as
GMT, CET, CEST, BST, EST or AEST. Because a date becomes a permanent part of the
file name, small mistakes are tolerated: a wrong or non-English weekday is
ignored, a missing or unknown zone counts as UTC, and a missing time as midnight.
In these cases the publisher's original text is kept in the private metadata.
Up to nine fractional digits are preserved; surplus precision and invalid
calendar values remain undated. Future dates are not suppressed. Dublin
Core dates are private provenance, never publication, filter or identity
witnesses. The first accepted identity date is immutable.

The two supported historical extension namespace aliases are
`http://www.itunes.com/DTDs/Podcast-1.0.dtd` and
`https://github.com/Podcastindex-org/podcast-namespace/blob/main/docs/1.0.md`.
Their exact expanded names, not prefixes, determine the supported roles;
raw namespace declarations are preserved privately and qualified RSS uses
the canonical namespaces. Conflicting singleton title, author, artwork,
notes and other metadata observations provide no new authoritative value.
Independent repeatable roles (such as categories and contributors) remain
separate. Previously qualified historical material is retained, not erased
or replaced by contradictory current declarations. Explicitly scoped safe
metadata hyperlinks can be resolved for projection without acquiring them.

Item-scoped Media RSS content with an explicit audio medium or audio MIME
can supply an enclosure when no standard enclosure was declared. Direct
content and direct content within a media group are recognized; a unique
exact checked resolved locator must agree with other audio declarations.
The publisher's default-edition flag never selects a resource. Duplicate
advisory sizes are reconciled without inventing a positive witness; a
contradictory candidate set rejects the refresh and preserves prior history.
The normal media transport, completeness, decoding and disclosure checks
still apply. Direct, unambiguous untimed Media RSS thumbnails have separate
show or episode artwork roles. Original image bytes are retained through the
same qualified companion pipeline as other artwork, and only qualified local
references are emitted as `media:thumbnail`. Distinct RSS and iTunes roles
remain independent; identical originals may share a retained asset within the
same scope. The management cover prefers iTunes, then RSS, then Media RSS.
Explicit absence or contradiction suppresses that role, not the original bytes.
Withdrawn episodes retain their last associated roles. Group/content and timed
thumbnails remain private evidence rather than unrelated cover art. A safe,
plain direct Media RSS description may be projected as its own element, never
as a replacement for canonical notes. No general media or video crawler is used.

Disk reserve is a local Storage preference: set `DISK_RESERVE_BYTES` to a decimal byte
count of at least 2147483648 (2 GiB), and `DISK_RESERVE_PERCENT` to an integer
from 0 to 99. Omitted environment overrides use the saved preference or the default of 2 GiB and 5%. Empty,
invalid or out-of-range values refuse startup. The effective reserve is the
larger value on each actual device; a zero percentage cannot remove the
absolute floor. These settings apply to service and stopped-writer commands,
are saved explicitly via Settings or stopped `configure`, and runtime overrides
are never persisted. Full restore normally uses destination defaults; a catalogue-only
restore keeps the local preferences it finds, or takes those of the backup when the config directory is empty. Existing
transaction, staging and recovery headroom reservations remain additional.
Unknown capacity or insufficient headroom defers admission; existing work
can retry when capacity returns. The reserve is kept from downloads, backups, repairs and
prepared copies. What keeps the archive usable may use it, down to 64 MiB: starting, saving
and settings, sending feeds, and deleting a podcast, each with free space of its own and
more of it for saving a large feed. PodCairn never deletes or evicts archive material to
satisfy the reserve.

Native feed and media passes walk the subscription registry in bounded keyset
pages; each class has one pass, and companion discovery yields between pages.
One bounded acquisition worker processes a podcast turn while the coordinator
can poll or execute queued work for other archives. Same-archive work waits
for the worker; publication retains exclusive per-archive locking. Pause,
Unsubscribe, settings changes, feed requests and distribution changes do not
wait for the download to finish: the worker lends them the podcast. Pause is
stored at once and takes effect after the current episode; **Stop now** drops
the current download and its partial file. Resume checks the feed at once
instead of at the next interval. Shutdown cancels and joins the worker
before closing the archive roots. Durable retry records are looked up on demand. Active scheduling
and status state still grows with the number of active subscriptions. Manual
refresh/import/add queue bounded jobs and return status IDs. Pause and settings
changes invalidate stale work.

#### Audio format choice

Some feeds declare the same episode in several audio formats. The public
feed preview lists the formats such items offer and preselects the
recommended one: a lossless format (FLAC, WAV, AIFF) when offered, otherwise
the lossy format that is most often the largest file of the same item. The
choice is stored per podcast and can be changed in the podcast's
settings, which list only the formats the accepted feed declares and keep a
saved choice visible if the feed drops it. With a single format there is
nothing to choose. For each item with a GUID, the first declaration of the chosen
format is archived; items without it, and GUID-less items, keep the first
declaration. The format is read from the file name suffix, then the declared
type, because feeds often copy a MIME type from another edition; the
downloaded file is still qualified independently and is archived as what it
actually is. A change applies from the next feed refresh to episodes that
are not archived yet. Archived episodes keep their file; a later repair from
the publisher would offer the newly selected edition only as a replacement
that needs separate approval. Adding a podcast without the preview keeps the
publisher's first declaration until a format is chosen. The choice covers
standard enclosures; for `podcast:alternateEnclosure` see
[other languages and cuts](#other-languages-and-cuts).

#### Check interval per podcast

Every podcast follows the general `POLL_INTERVAL` unless its settings name an
interval of its own, from five minutes to a week. The scheduler wakes at the
shortest interval in use and skips feeds that are not due. A changed setting,
a changed source and a failed refresh do not wait for the interval; retry
backoff applies as usual. When a check is due while an episode of the same podcast
is downloading, it follows right after that download.

#### Feeds with a username and password

Enter the login when adding a feed, or later in the podcast's settings. It is
sent only over HTTPS and only to the scheme, host and port of the feed's own
address; every redirect is decided anew, and the optional HTTP fallback never
carries it. Changing the subscription to another server removes the login.
Media on the same origin receives it too. The stored password is never shown
again, but it is part of the catalogue and therefore of every backup: protect
backups accordingly. Username and password count as private values of this
archive and are never delivered in feeds, notes or files.

#### Paged feeds

A feed that names an older page with `atom:link rel="next"` is read to its end,
so the whole history is archived rather than its newest part. At most 5000
pages are followed; `FEED_MAX_BYTES` and `FEED_MAX_ITEMS` apply to all pages
together. When the publisher's server doesn't deliver a further page, or a page can't
be read, the pages before it are accepted and the next refresh reads the feed in full
again. The episodes that were not shown do not count as withdrawn. If new episodes appear
meanwhile, a page can repeat an earlier one: the pages after it are still read, and what
the publisher added to an episode in between, such as a transcript, is kept. Only after
three such pages in a row does PodCairn take a feed to be at its end. When the feed exceeds
one of these limits, or PodCairn itself ends the refresh, because it is being stopped or its
transfer budget is used up, nothing of that refresh is accepted and the earlier state stays. A feed's validators cover only
its first page. If they say that nothing changed, the older pages are not
requested, except about once a day and after a start, so that a correction on an
older page arrives too. That takes longer while the podcast is paused or its feed can't be loaded. Page addresses are kept as private as the
feed's own address.

#### Images in show notes

The images that the show notes of a podcast or an episode link to are archived
once per podcast as unchanged originals, after the audio, with the exceptions below. An image embedded
in the notes themselves is kept with them. The private feed shows both in their
original place as re-encoded copies from this server, so a podcast app contacts
nobody else. See [private RSS](private-rss.md#images-in-show-notes).

Images declared with a width or height of one pixel or less only report that the
notes were opened. They are neither fetched nor shown. The images of episodes
that your filters skip are not fetched. Pictures in old notes often no longer
exist: the podcast page counts them, they are no problem of the archive, and
PodCairn asks for them less and less often, at last once a week. An archived
image is not requested again.

PNG, JPEG, GIF and still WebP images are shown. Animated WebP, AVIF, HEIC, SVG,
BMP and TIFF originals are archived but not delivered.

#### Banner images, photos of people and trailers

`podcast:image`, `podcast:person` photos and `podcast:trailer` audio are
archived as companion files and offered in the private feed at local
addresses. Moving images and the superseded `podcast:images` form are not
archived.

#### Other languages and cuts

A feed can name further audio versions of an episode with
`podcast:alternateEnclosure`, for example another language, another cut or
another sound quality. They are not archived unless you choose **Archive other
versions too** in the podcast's settings. Every version is a complete further
file, so this can multiply the storage a podcast needs. Video versions are
never downloaded. Archived versions appear on the episode page and in the
private feed next to the episode's own recording. Stopping keeps what is
already archived.

#### Replaced audio

When a feed names a new audio file for an archived episode, PodCairn keeps the
original and downloads nothing. If the new address is still there at a
successful check at least 24 hours later, the podcast and the episode show a
note with what the feed says: when the change was seen, how many episodes
changed at the same time, how often this one changed, whether title or notes
changed too, and the stated sizes. Changing query values and tracking prefixes
are not a change. PodCairn cannot tell a correction from new advertising.

**Keep new version** downloads the newer file as an additional one; the
original stays the episode's recording and the private feed offers both.
**Keep only the original** closes the note until the address changes again.
Both apply only to the version the page showed. If the publisher replaced it
in the meantime, nothing is changed and you decide again.
**Remove this version** deletes an additional file after confirmation, never
the original. For another language or cut this is possible once the podcast no
longer archives other versions. A backup taken before such a removal names a
file that is gone: restoring only the catalogue then stops and needs
[`--accept-missing`](backup-and-restore.md#explicit-catalogue-only-recovery), so take a
new backup after removing files.

### Publisher feed changes and source rotation

The archive's local episode IDs, paths, original media digests and acquisition
chronology do not change when a publisher changes its feed. Normal polls
continue to accept independently corroborated identities. Suspicious new GUIDs
or locator-based identities are deferred before duplicate acquisition; a unique
exact locator with consistent title and date, or several independently
corroborated title/date/positive-length pairs in a broader migration, can be
proposed as mappings. Exact locator overlap can indicate suspicious turnover
even if titles and dates have both changed; conflicting entries remain deferred
rather than becoming automatic acquisitions or mappings. Similar titles, bytes
or dates alone are not equivalence. An archived episode whose GUID returns with a
different title and a different file is treated as a new recording and held for
review, even when the date is the same. Conflicting, missing or competing evidence
remains unresolved. Independently
qualified historical resources remain accessible, subject to integrity and
privacy checks.

Use **Compare feed and archive** in the podcast's settings to inspect the current feed
or explicitly validate a prospective HTTPS locator. Permanent redirects and
publisher relocation declarations are indications, not authority to replace
subscription settings. The preview does not adopt a source. Confirming the
proposed set associates only its eligible unambiguous publisher identities
with existing episodes. Changed snapshots, source settings or evidence require
a fresh preview. For a prospective source, the preview also says whether both
feeds declare the same `podcast:guid` show identifier, different ones, or
whether either declares none; this is corroboration only and never maps or
adopts anything. Resolve exceptions by confirming a later corroborated mapping
or explicitly permitting distinct acquisition; neither action merges existing
archives or proves remote byte equivalence. Cancellation leaves the archive
unchanged. A distinct subscription instead creates a new archive and pauses the
old one.

Original title, publisher evidence and dates remain historical; the current
corroborated title, notes and show metadata can have a separate presentation.
Actual local size/type and stable publication chronology remain authoritative.
Established qualified artwork, chapters and transcripts stay independently
qualified. During confirmed migrations, changed companion locators with prior
qualified material can be deferred instead of fetched en masse. They are not
represented as new-version proof. Use the explicit resource action to permit
bounded ordinary retrieval of the currently deferred companions; unchanged
resources continue their ordinary periodic checks. Historical originals and
versions remain owned and protected, including after a replacement fails.

Rotation holds uncorroborated old locators, uses generic display/tag labels to
avoid old credential leakage, and never rebinds archived files. A sticky index privacy flag suppresses
new descriptive labels if known artwork or other locator history cannot be
reconstructed, including when a refresh saves observations but fails to save
metadata. Existing paths and bytes remain unchanged.
Uncertain names and interrupted publications are held rather than adopted or
redownloaded; no archive deletion. A pending publication commits its stable claim and exact prepared inode and digest before linking. A durable cleanup intent survives interruption. Do not remove the marker or reservation to force a retry;
retain the affected archive for investigation. Portable-name aliases are held. New media is restricted to the
[structurally qualified profiles](storage.md#media-qualification).
Ordinary publication additionally requires successful confined audio decoding.
Neither structural inspection nor decoding establishes provenance. Every acquired episode has a
final digest baseline; known metadata risks remain held rather than silently
exposed.
