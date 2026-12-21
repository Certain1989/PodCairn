# Feed ingestion reference

[Operator guide](../operator-guide.md) · [Project overview](../../README.md)

**2.0.0 beta (schema 35).** For published v1.0.0, use its [tagged guide](https://github.com/Certain1989/PodCairn/blob/v1.0.0/docs/operator-guide.md).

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
| Feed | 64 MiB / 100,000 items; adjustable |
| OPML import | 2 MiB / 200 feeds; adjustable |
| Incoming cover / external companion | 5 MiB / 256 MiB; adjustable downward |
| Image decode | 4096 per dimension, 16 million pixels per image; embedded tag pictures up to 528 per file and 256 million pixels in total; fixed |
| XML | Depth 64, element text 1 MiB, names/attributes/comments 64 KiB, locator 8 KiB; RSS token budget max(1,048,576, configured feed bytes / 8); OPML fixed 1,048,576 tokens |
| Metadata | 128 KiB per private observation; fixed |
| Regex filters | Up to 32, each at most 1024 bytes; fixed |
| Management input | Headers 16 KiB, ordinary form 32 KiB, OPML multipart configured import bytes + 32 KiB |
| HTTP concurrency | 128 connections, 32 RSS requests, 16 management requests; adjustable; one expensive management view and one cover decode at a time |
| Password hashing | Two Argon2id slots; adjustable; fixed 64 MiB, 3 passes, 2 lanes per hash |
| Rate limiting | Finite global/client limits, 256 client buckets; RSS rate adjustable |

Episodes above the 2 GiB default are supported up to 4 GiB. To accept them, raise
`ACQUISITION_MAX_EPISODE_MIB` and, if needed, `ACQUISITION_PASS_MIB` so that one
pass still covers its feed refreshes plus one full acquisition turn. Each episode
transfer must complete within 60 minutes (about 10 Mbit/s for 4 GiB). Full
decoding validation has a fixed CPU budget of 240 seconds per object. Long
lossless episodes fit within it on typical hardware, while very long low-bitrate
lossy files can exceed it at any size. An object that exceeds a bound is deferred
or held for review, never accepted unvalidated.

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
charsets, malformed surrogates, undefined Windows-1252 bytes and invalid XML
characters are refused. Both parser passes share the same bounded UTF-8
stream, with no silent replacement or guessed legacy charset. XML 1.1 is
accepted only in the XML 1.0-compatible subset. Processing instructions
are inert; no stylesheet, DTD, external entity or arbitrary named HTML
entity is fetched or expanded. The raw transfer and decoded and normalized document are
each bounded by `FEED_MAX_BYTES` (gzip wire overhead up to 64 KiB is allowed).
The item count is bounded by `FEED_MAX_ITEMS`. Resolved-reference expansion
and evidence also have a structural bound of four times the actual normalized
XML size (with the established 40 MiB allowance for small feeds), further
limited by four times `FEED_MAX_BYTES`. A larger configured allowance alone
cannot admit disproportionate expansion of a small document. A malformed or excessive
refresh preserves the prior accepted snapshot and archive; no prefix is
accepted. Raise the deployment limits only after considering available memory.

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

Publication dates accept full-input RFC-style dates with explicit supported
zones (including numeric colon offsets, English full month and weekday names,
and Sept), and ISO-style instants with explicit numeric offsets or Z. Up to
nine fractional digits are preserved; surplus precision, invalid calendar
values, inconsistent weekdays and unknown zones remain undated. Future dates
are not suppressed. The existing space-separated legacy timestamp without a
zone retains its UTC convention; other missing zones are not inferred. Dublin
Core dates are private provenance, never publication, filter or identity
witnesses. The raw publication declaration is retained separately from its
parsed instant; the first accepted identity date is immutable.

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
can retry when capacity returns. PodCairn never deletes or evicts archive
material to satisfy the reserve.

Native feed and media passes walk the subscription registry in bounded keyset
pages; each class has one pass, and companion discovery yields between pages.
One bounded acquisition worker processes a podcast turn while the coordinator
can poll or execute queued work for other archives. Same-archive work waits
for the worker; publication retains exclusive per-archive locking. Pause,
Unsubscribe, settings changes, feed requests and distribution changes do not
wait for the download to finish: the worker lends them the podcast. Pause is
stored at once and takes effect after the current episode; **Stop now** drops
the current download and its partial file. Shutdown cancels and joins the worker
before closing the archive roots. Durable retry records are looked up on demand. Active scheduling
and status state still grows with the number of active subscriptions. Manual
refresh/import/add queue bounded jobs and return status IDs. Pause and settings
changes invalidate stale work.

#### Audio format choice

Some feeds declare the same episode in several audio formats. The public
feed preview lists the formats such items offer and preselects the
recommended one: a lossless format (FLAC, WAV, AIFF) when offered, otherwise
the lossy format that is most often the largest file of the same item. The
choice is stored per podcast (schema 35) and can be changed in the podcast's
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
standard enclosures only; `podcast:alternateEnclosure` declarations keep
their existing role as a private fallback.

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
or dates alone are not equivalence. Conflicting, missing or competing evidence
remains unresolved. Independently
qualified historical resources remain accessible, subject to integrity and
privacy checks.

Use the archive settings' reconciliation preview to inspect the current feed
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
