# Archive storage and media qualification

[Operator guide](../operator-guide.md) · [Project overview](../../README.md)

**2.0.0 beta (schema 40).** For published v1.0.0, use its [tagged guide](https://github.com/Certain1989/PodCairn/blob/v1.0.0/docs/operator-guide.md).

[Data layout](#data-layout) · [Media qualification](#media-qualification)

## Data layout

```
/config/                      # private, never shared
  settings.sqlite
  podcairn.sqlite
  writer.lock
/media/
  podcairn-private/          # never scan or expose
    archive-id
    writer.lock
    staging/
    recovery/
    owned-<podcast-id>/      # protected originals and retained companion assets
  example-podcast/
    2026-01-01-episode-title.mp3
    2026-01-01-episode-title-2.mp3
    cover.jpg
```

The embedded catalogue is the sole authority for subscription metadata,
identities, assigned relative paths, claims, digests and durable operation
intents. No per-podcast metadata or episode index files are maintained. The
media filesystem contains original publication bytes, retained external
companion bytes, qualified cover artwork and private operation files. The
archive ID sentinel binds the media root to its catalogue; neither the
sentinel nor the lock files are disposable caches. Saved deployment settings
are independent of catalogue metadata. Poll progress, reusable disclosure
indexes and management sessions are transient, not alternate archive stores.

### Stable episode paths

New episodes use the UTC publication date (or `undated`), a sanitized title,
and the qualified extension. A numeric suffix starting at `-2` is added only
when the name or stem is already occupied, including by an unrelated file.
The full episode ID and exact assigned filename remain in the private
catalogue; a reserved or archived filename never changes automatically.

Podcast folders and episode files keep the letters, combining marks and digits
of every script in lower case and composed Unicode form (NFC): *Große Straße*
becomes `große-straße`. Apostrophes are dropped and all other characters become a
single hyphen, so *AC/DC* becomes `ac-dc`. Control, invisible and
bidirectional characters, path separators and dots are never part of the title
in a name. The title part is limited to 80 bytes for folders and 100 bytes for
episodes and is never cut inside a character; letters outside ASCII take two to four
bytes each. Names that differ only in letter case, or only as `ß` and `ss`, count as
the same name, and names Windows reserves for devices are not used as folders.

The preview of a public feed shows the folder name and lets you change it, by
the same rules. The folder is permanent once the podcast is added. A name that
is already taken is refused; without a preview, and for OPML imports, the name
comes from the title and gets the next free number.

Public and premium subscriptions use descriptive podcast and episode titles by
default, even when ordinary title slugs or episode numbers also appear in RSS
or signed media URLs. URLs themselves stay private. Metadata redaction checks
query credentials, userinfo, recognizable opaque path tokens and explicit
credential path markers, including historical values; non-URL GUIDs are
protected except ordinary numeric identifiers. This is a best-effort filter,
not a guarantee against arbitrary unmarked path secrets or publisher text
that reproduces them. Ordinary numeric non-credential query values do not
suppress titles. Select **Careful names** when you add a podcast for
sensitive feeds requiring all URL path components to be treated as private;
this can produce generic names. Unknown or unqualifiable protected contexts
also fall back. Existing paths are not renamed. The choice persists when
the subscription URL changes. Observed effective media redirect locators are
retained as private protection history before following them, not as new
acquisition authority. Before either acquisition or upstream repair makes its
media request, a durable intent temporarily blocks distribution (503 for valid
read credentials) and descriptive classification.
Successful retention of all observed redirect context clears that marker.
A proven pre-request interruption or retained-context interruption is recovered
without a lasting restriction. If an interruption genuinely loses protection
context, recovery uses generic labels and permits only media whose independence
from that missing context can be established. Incomplete historical evidence
is not restored by obtaining a new URL. Files that cannot be safely qualified
remain undistributed; existing archive paths and bytes are not changed.
Unknown-history flags remain recorded. Incomplete metadata history
selects generic output, not a subscription-wide work ban. Missing historical
index or locator identity cannot be guessed from a replacement URL. A current
accepted singleton that independently corroborates a known episode's original
identity can authorize its current enclosure, without clearing the historical
flag. Owned archived bytes can be verified and exactly repaired independently
of locator history; private RSS still requires safe generic file qualification.
If historical index identities are genuinely missing, new unallocated items
remain visibly unresolved until that evidence is restored; known episodes
continue.
Locator history is retained without a fixed aggregate count or byte ceiling, with
one exception: some publishers sign their audio addresses anew at every check. An
audio address is forgotten two days after another one replaced it, if PodCairn
never requested it and no stored text or file contains it. Addresses recorded
before schema 38 and every address that was ever used are kept for good.
Large disclosure contexts use a bounded-memory, anonymous private
disk-backed index. Durable incomplete-history restrictions remain in force;
a failed qualification cannot authorize disclosure. Rebuilding the reusable
index takes time and scratch space. The native management overview and OPML
labels compare just the requested title and author against the complete
retained evidence without building a reusable index. Overview pages contain
up to 64 subscriptions and may yield earlier, after a complete archive, to
preserve the existing response budget. Follow the continuation link to see
remaining archives. Individual archive details, complete exports and RSS
still require sufficient time and resources for complete qualification.

Use a read-only media consumer mount with the private subtree independently
masked. Existing owned filenames are not renamed or retagged.
Keep complete stopped backups of both mounts.

### Media qualification

Native acquisitions preserve the qualified original byte-for-byte. MP3 tags
are not synthesized or canonicalized. The initial supported archive format
does not include historical normalized MP3 baselines. Exact repair restores verified original bytes, not a
reconstruction of an older tagging algorithm.

| Format | Inspected variants |
| --- | --- |
| MPEG audio | MPEG Layer I/II/III with bounded ID3v2.2/2.3/2.4, chapters and TOCs |
| Audio-only MP4 | AAC/ALAC/Opus/FLAC and supported MPEG-1/2 Layer III sample entries, self-contained fragmented audio, bounded chapter structures (QuickTime or MPEG-4 timed-text chapter titles, optionally with a JPEG chapter-picture track whose pictures are inspected as embedded artwork), indexed publisher metadata, zero-padded compatible-brand lists and free space (non-zero free-space bytes are delivered only under the publisher disclosure rule below); up to two independently validated nonfragmented audio tracks without chapter structures, with complete nonoverlapping sample maps; self-contained fixed-frame 16-bit ISO PCM and audio-only version-zero mono/stereo QuickTime PCM; 3GP/3G2 AAC and single-channel AMR/AMR-WB samples in ordinary and self-contained fragmented files |
| FLAC | Native FLAC, Vorbis comments, pictures (declared size and colour depth are advisory and may be zero) and bounded CUESHEET |
| Ogg | Vorbis/Opus/FLAC, Speex narrowband/wideband/ultrawideband and mono/stereo framing, supported multichannel mappings and sequential same-codec chains |
| WAV | RIFF, RF64/BW64 PCM, IEEE float, MPEG Layer III, G.711, GSM WAV49, 64 kbit/s G.722 and IMA/MS ADPCM; Wave64 PCM and float |
| Raw AAC | ADTS frames, including bounded ID3 prefix and metadata; single-program/single-layer LOAS/LATM AAC with supported version-0 configuration |
| RIFX | PCM8 only, with exact bounded `fmt ` followed by `data` chunks and complete declared extents; ancillary chunks and other sample encodings remain unqualified |
| Raw AMR / AMR-WB | Single-channel file storage frames, including ordinary speech modes |
| AC-3 / E-AC-3 | Protected retention only: raw AC-3 and independent-substream E-AC-3 with complete frame extents and CRCs; ordinary self-contained AC-3 in MP4 and Matroska with consistent codec configuration and sample/frame structure |
| AIFF / AIFC | Bounded PCM, float and companded audio representations |
| CAF | Bounded constant-packet PCM, float, companded audio and IMA4 ADPCM with complete packet extents; ALAC with consistent magic cookie and complete variable-packet accounting; mono/stereo Opus with fixed packet duration and checked packet table |
| AU | Fixed-width PCM, float and G.711 |
| TTA | Unencrypted TTA1, seek-table and frame CRCs |
| Audio-only ASF / WMA | Single-stream WMA1/WMA2, fixed-size packets, bounded metadata attributes (see publisher disclosure below), complete media-object extents; the header extension may hold compatibility flags, a language list, metadata attributes, the audio stream's extended properties (no stream names or payload extension systems), index placeholders and padding, plus one stream bitrate record; no encrypted streams, video or other ASF extensions |
| WavPack | Self-contained lossless and playable hybrid block streams, encoded-block checksums where present, bounded APEv2 tags; explicit correction companions retained privately, never guessed |
| Audio-only Matroska / WebM | Single-track Opus/Vorbis; Matroska also AAC, FLAC, MPEG Layers I–III, mono/stereo ALAC, TTA with consistent sample clock and frame CRCs, ordinary 16-bit mono/stereo single-block lossless WavPack and bounded PCM/float tracks; unlaced, Xiph, fixed and EBML-laced blocks, inspected text tags and bounded other elements (see publisher disclosure below) |

Ordinary inspected embedded JPEG/PNG artwork and publisher notes remain in
original media, including independently tested ID3v2.3/v2.4 chapter-local
pictures and comments. Publisher material in a structurally valid original
(ID3 and Vorbis-comment frames, artwork and its embedded image metadata) is the
publisher's own disclosure: for ordinary subscriptions it is delivered unless
it contains a known private value of that feed, such as a token, a credentialed
URL or a private identifier, in plain, case-folded or UTF-16 form. The
episode's own GUID is not private for its file, also inside longer text such
as a title that embeds it; a private value reaching beyond the GUID still
counts. A publisher that places a subscriber token inside item GUIDs
therefore discloses it in those episodes' own tags; choose **Careful
names** for such a feed. The catalogue records a role
for every retained feed address: ordinary links the publisher showed in its
notes or link fields (for example a show-note page with a tracking query) may
appear in tags, while fetchable addresses (feed, media, artwork, companions,
redirects), identities and links with user information, credential-named
parts, an e-mail address or a nested address with any of these stay private; an
address seen in both roles is private. An opaque-looking identifier in an
ordinary show-note link (a channel, post or recording number) is public,
because the publisher printed it for every reader, also when the publisher ran
the link together with the next word. A private value from the subscription's
own addresses is still protected wherever it appears. Several separated,
readable words in an ordinary parameter of a media, artwork or page address,
such as the show's own name, are not treated as a private value. In the feed's
own address, including earlier ones and its redirects, they are, because they
may be the access key. Links carrying user
information, credential parameters or active schemes, and linked (not embedded)
ID3 pictures, stay refused. The same applies to unknown bounded tag items in
every supported tag system (ID3, Vorbis comments, MP4 items and keys, Matroska
and WebM elements, ASF attributes and APEv2 items). **Careful
names** subscriptions keep the strict structural allow-list. Unknown data
inside the audio stream structure itself (for example AC-3 auxiliary data,
WavPack block metadata or unknown Wave64 chunks) is not publisher tag material
and stays private. On subscriptions with **Careful names**, bounded opaque
metadata, including other picture representations, is retained without being
qualified for delivery; notes beyond the qualified size bound are retained
privately on every subscription. Where audio
structure is qualified but decoding is unsuccessful or indeterminate, or
metadata cannot be safely exposed, the original is retained once under `podcairn-private/owned-<id>`;
its catalogue identity, digest, verification, exact repair and approved deletion
remain available. Management displays the initial qualification reason, without
source values. AC-3-family auxiliary and skip data are not yet qualified for
consumer disclosure; even decodable originals remain protected rather than
being discarded or transcoded. Private RSS never delivers protected files as they are, and they must
not be visible to read-only media consumers. Local reconciliation requalifies
protected originals against the current metadata context, including paused and
retired subscriptions without network requests. Eligible originals are published
under the reserved name by a journaled no-replace rename, preserving bytes and
digest. Unknown credential history, conflicting destinations and uncertain
identity remain held. Copied in-flight promotion journals require reconciliation;
copying files does not establish physical identity. No automatic rewrite of
originals is performed. Metadata or container variants not yet structurally understood
can still be held; an unrecognized representation is reported separately from
failed structural qualification, not diagnosed as corruption. Diagnostics distinguish unrecognized representations, unqualified structure,
codec configuration, publisher metadata, embedded artwork, disclosure, and
inspection limits where the failure is established at that boundary. Some
malformed or unsupported structures still share the general qualification hold;
none of those diagnostics include source metadata values. Structural inspection and actual decoding establish different properties.
Audio-only MP4 recognition also permits one leading 16-byte `free` box only
when its payload is all zero; the complete existing top-level and sample-map
checks still apply. Other leading free-box layouts remain unqualified. RIFX
support is limited to the exact PCM8 layout in the table; it is not a general
RIFF/RIFX compatibility promise.

The separately invoked, confined FFmpeg CLI checks the completed local audio
bytes before ordinary acquisition, upstream repair or protected-original
promotion. It discards decoded samples and never creates a derivative.
The independent container and metadata inspectors still prove completeness,
chapter relationships, and disclosure qualification; a successful decoder exit
alone does not authorize distribution. Decoder failure or unavailability never
qualifies an ordinary publication. A normal nonzero decoder exit cannot reliably
distinguish malformed audio, unsupported features and resource failures. Such
an exit is recorded as indeterminate in the sanitized service log and uses the
general media qualification hold, not a codec-specific diagnosis. Observed
decoder deadlines or CPU-limit signals retain the inspection-limit reason;
other signals indicate interrupted execution without asserting a cause.
Decoder unavailability has its own log outcome. None of these outcomes
authorize ordinary delivery, and local requalification can retry the preserved
original.

These departures from a clean file do not keep an episode out of its podcast
folder when the full decode passes:

- up to four stray zero bytes between two MP3 frames, which some encoders leave
  where recordings are joined;
- an MP3 file that ends in the middle of its last frame, when the transfer
  itself proved that the file was received completely;
- a server that declares another type than the file has. Only the bytes decide;
- chapters that start or end after the audio, as when an intro was cut after
  the chapters were made.

A file is only delivered when something proves that it was received to its end.
That is the transfer itself (a stated length or chunked encoding), or a size
that equals the one in the feed to the byte. Without either, an intact file is
kept as a protected original with the reason `unproven-transfer`: a recording that
breaks off between two frames looks complete. Files that were stored before
schema 37 have no such record. They leave private storage after a full check, but
not when their last frame is cut off.

The file itself is never changed. The episode page lists what was noticed.

A file whose exact structure is refused, for example because of foreign bytes,
a damaged tag or an unusual header, is kept as a protected original when it is
recognizably audio in a supported format and the transfer proved that it was
received completely. Formats with an identifying header are recognized by it;
MP3, MP2, MP1, raw AAC, LATM, AC-3 and E-AC-3 need three quarters of the file
to be consecutive frames of one kind. Protected originals are not offered in private
RSS themselves, only as a [repaired copy](#repaired-copies-for-podcast-apps), and do not count
towards a quota. A file that is not recognizably audio is
held and not stored.

The catalogue records which revision of these checks examined an episode. After
an update with changed checks, held episodes are downloaded again at the first
feed check, and protected originals are examined again without a download and
move to their podcast folder when they qualify. This happens once, not after
every start. What the current checks have decided about the audio itself is not asked
again before they change. If they found no audio in the answer, or did not finish, the
episode is tried again after a day, and then after ever longer intervals of up to 30
days, because servers also send an error page in place of the audio. At most one held
episode per podcast is tried every 15 minutes. Protected
originals without a result, for example because the decoder did not run, are
examined again every six hours. This takes turns with downloads and with the
verification of stored files.

### Repaired copies for podcast apps

For a protected original that is complete but damaged, PodCairn tries to make a
copy that podcast apps can play. This happens right after the download and
without another one. The original stays in `podcairn-private`, unchanged.

| Format | What is repaired |
|---|---|
| MP3, MP2, MP1, raw AAC (ADTS) | Foreign bytes and incomplete frames between the sound ones are left out. An MP3 frame that needs data from a lost one becomes silent. Unusable parts of the ID3 tag, or the parts with a private value, are left out; if nothing usable remains, the tag holds only the archive's title |
| FLAC | Damaged comments, pictures and other information blocks are left out |
| Ogg (Vorbis, Opus, FLAC, Speex) | Damaged comments are replaced by the title (not for Speex), and foreign bytes or a page that was cut off at the end are left out |
| MP4, M4A, M4B | Unknown parts are blanked out; if that is not enough, also the descriptive information, then the chapters |
| WAV, AIFF | Everything but the audio and its format is left out, except sound WAV information, and a size that the recording program left open is filled in |
| Matroska, WebM | Tags, chapters and attachments are blanked out |

Nothing is encoded again, so the audio that is kept is exactly the publisher's.
The copy has to pass the same checks as an intact file: structure, search for
private values and complete decoding. There is no copy when

- the decoder does not get through the audio, or audio data inside a format with
  checksums is wrong. Such an original stays held back;
- more than 30 seconds of audio could be missing or silent in total. For a recording
  shorter than 10 minutes the limit is 5 percent of its length, and where the format does not
  tell the length, 10 seconds;
- audio that the copy can't contain is recognizable in what would be left out, for
  example frames with another sample rate or a later sound page of an Ogg file;
- the file itself names more audio than it has, such as a WAV file that ends early;
- it is not proven that the end of the file was received;
- the repair needs more than 65,536 parts or a description larger than 1 MiB;
- the format is not in the table. AC-3, WMA, WavPack, TTA, AU, CAF and AMR are
  not repaired.

The copy is not stored as a second file. The catalogue holds a description of what
to take from the original and what to put in between, and the copy is assembled while it
is delivered. It therefore needs no additional space, except while it is
decoded once in an unnamed private file. It is not written to the podcast
folder, where media servers read; the episode page says that the original is kept
privately and shows the size of the version for apps.

The episode page also says how many seconds of audio may be missing or silent in the
copy. This is an estimate on the safe side: bytes between MP3 frames count as audio
unless they belong to a tag. Chapters and transcripts keep the publisher's times,
because apps skip the same damage when they play the original.

If audio may be missing or silent in the copy, the notes that apps get begin with a
short warning that says how much. The warning is only written into the generated
feed. The stored notes stay as the publisher wrote them, and the warning is gone as soon as
the episode has a healthy file.

A file that the decoder did not get through is tried again once a day and after a
restart, because the reason can also be the host.

The decoder does not set its own limit on the number of processes, because
Linux counts that limit per user ID across the whole host. Use the container's
`pids_limit` to bound PodCairn and the decoder together.

### Replacing a damaged original with a healthy version

Publishers sometimes correct a file later. The page of an episode whose original is
kept privately therefore offers **Look for a healthy version**. PodCairn then downloads the
file that the current feed names for this episode, privately and beside the stored one, and
puts it through every check. If it passes, the page shows both checksums and sizes,
and **Replace the file** makes the exchange. The approval is valid for 15 minutes.

- The episode stays the same entry in private RSS and keeps its file name. The new file
  moves to the podcast folder; the repaired copy and its warning go.
- The damaged file is removed only after the new one is stored and verified. An
  interruption at any point leaves one of the two complete files in place, and the next
  start finishes the exchange. The old checksum stays in the repair history.
- Nothing changes when the publisher still offers the same file, when the new one
  does not pass every check or did not provably arrive completely, or when it has another
  audio format, because the file name would no longer fit. The page says which it is.
- PodCairn never looks or replaces on its own. A healthy original can't be
  replaced this way; for that, a changed recording can be kept as an additional version.

Like every repair of an existing file this needs ext4 or XFS. An episode that is held, so
that no file is stored, has **Try again** instead.

### Other material

Video, encryption and external media
references remain outside the supported archive profile. FFprobe and the full
independent FFmpeg test installation are not runtime dependencies.

Publisher-declared WavPack correction material (`audio/x-wavpack-correction`)
is a private companion, not playable alternate audio. An explicit supporting
source must identify a unique typed WavPack base in the same item. Ambiguous
associations remain incomplete; no guessed `.wvc` URL is requested. Qualified
correction originals are retained independently, before the base arrives if
necessary. A matching ordered block envelope is tied to the exact acquired
base digest and source locator. This establishes structural association, not
runtime proof of lossless decoding; the synthetic tests independently decode
hybrid pairs using Python and libwavpack. Previously archived bases lacking
this acquisition evidence remain unconfirmed rather than being guessed paired.
Corrections use the same immutable version, integrity, exact backup repair,
restore and confirmed deletion lifecycle as other companions, including
file-backed original retention. They are never exposed as RSS audio or
consumer asset URLs. Recover original pairs through authorized private
backup/restore, not from consumer projections.

Publisher-declared artwork, chapter JSON, inline Podlove Simple Chapters, chapter images, transcripts and notes
are retained with immutable digest evidence. Inline publisher notes and supported
inline Podlove Simple Chapters use the private SQLite catalogue (up to 10 MiB
per inline asset). Downloaded external originals, including small ones, use the
same file-backed retention lifecycle in `podcairn-private/owned-<podcast>/`, with
opaque owned object names and identity, length and digest claims in SQLite.
Supported transcript encodings include UTF-8, BOM-qualified or explicitly
charset-declared UTF-16, ISO-8859-1 and Windows-1252. Retained external objects
include supported transcripts, chapter JSON and bounded raster originals.
Acquisition is streamed with a 256 MiB transfer bound and a ten-minute request
deadline; small chapter documents use bounded parsing, larger ones are parsed
one bounded member at a time (10 MiB per member, 10,000 entries). The 10 MiB
small-document parsing threshold is not a storage-selection threshold. The
raster dimension/pixel and JPEG derivative limits remain applicable.

**Large transcripts and chapter documents.** Large qualified plain-text transcripts with these
encodings can be delivered as a complete UTF-8 projection, with byte ranges and a
representation-specific digest. The projection is staged privately in bounded memory/anonymous
temporary storage, with no persistent second copy. The same disclosure policy checks the decoded
stream, including sensitive values crossing a processing window. Large JSON transcripts in
supported encodings and chapter documents are projected record by record into the same bounded
staging mechanism. All qualified segment times, speakers, text and chapter
titles/notes/descriptions are retained in the consumer representation, with local chapter-image
links, qualified chapter locations and supported descriptive extensions; unknown fields remain
in the exact private original. Explicit, unambiguous publisher caption relationships are emitted
for the qualified current transcript version, not inferred from its MIME type. A malformed
timeline or late unsafe member cannot produce a partial successful response.

**Subtitles.** SRT declared as `application/x-subrip`, `text/srt` or `application/srt` (the
podcast namespace form) is the same format and is delivered as `application/x-subrip`. Qualified
SRT and WebVTT subtitles retain complete cue lines in UTF-8, including their line endings,
ordered timestamps, supported cue settings and balanced inert markup, including supported WebVTT
voice/language/class annotations, internal cue timestamps and region definitions/references (64
KiB maximum line); malformed, active or unsupported syntax remains private.

**Plain text and HTML transcripts.** Plain transcript proof checks complete text tokens, decoded
percent escapes and ordinary qualified links in bounded overlapping windows. Qualified
HTML/XHTML transcripts receive a bounded visible-text projection, excluding active/hidden
elements and all attributes (1 MiB maximum token, 1 million tokens, depth 64). The original
markup, formatting and metadata remain in the exact private original. Unsupported or unsafe
presentation syntax is not served.

**Text encodings.** The transcript encoding evidence is the publisher declaration, a Unicode
BOM, or an explicit compatible HTTP Content-Type charset. Only supported, normalized
representation types are recorded; unrelated header parameters are discarded. The feed
declaration and original bytes remain unchanged. A changed interpretation of identical bytes is
a distinct immutable version; a conflicting charset or changed encoding on a 304 requires a
fresh complete response, not reinterpretation of the stored original. Other unlabelled legacy
encodings are not guessed. Other large formats remain unqualified rather than silently dropping
content. There are at most 256 explicit chapter/transcript declarations per episode. These
per-input limits do not impose a lifetime companion identity quota. Duplicate chapter/transcript
declarations are counted once.

**Selection for the feed.** RSS selects current companion representations in bounded catalogue
pages, not a fixed lifetime reference quota. Ineligible rows and obsolete single-valued notes,
chapters and artwork do not inflate the selected presentation. Older qualified candidates remain
available as fallback. Response assembly has its own time and storage budgets (see private RSS
delivery below); exhaustion fails the whole feed rather than truncating it. Pending companion
work retries separately from audio, including selected episodes not yet published, with backoff
and shared upstream throttling; previous declarations remain eligible after withdrawal within
the same accepted source generation.

**Later checks and corrections.** Retained external declarations are rechecked while still
declared, first after a day and then after as long as the file has been unchanged, at the latest
after 30 days, or at once on a changed publisher observation, with conditional validators scoped
to the unchanged source and direct locator. Corrected content is retained as a new immutable
version (see [Versions of changed extras](#versions-of-changed-extras)); exact duplicate bytes
within the same episode and representation share storage. Failed refreshes preserve the last
original, and private RSS selects the current qualified version with historical fallback.
Withdrawn originals are not periodically re-fetched.

**Declarations beyond the limit.** Distinct declarations omitted by the per-episode limit are
tracked by bounded private fingerprints (up to 4,096 per observation, with no accumulated
witness-count ceiling). A subsequent corroborated observation of the exact declaration in the
same source scope resolves its witness; withdrawal or unrelated observations do not. Unknown
legacy or per-observation exhausted evidence stays incomplete, and resolution does not relax
confidentiality restrictions. Retained companion originals also prevent empty-only subscription
removal. Incomplete material is visible in integrity status.

Recognizable external chapter JSON is retained with explicitly declared chapter
images even if its timeline cannot be qualified for delivery. Mixed XML markup
in publisher notes is retained rather than dropping nested text.
The original remains private; eligible RSS grants receive qualified local asset
links, complete qualified description, summary and encoded-content notes in
their respective RSS fields (including inert formatting and qualified ordinary
hyperlinks), qualified JSON transcripts, bounded HTML-to-text transcripts,
bounded UTF-8 derivatives of supported encoded transcripts and subtitles, and
bounded JPEG derivatives of JPEG, PNG, GIF or still WebP artwork (first image for
GIF; complete original retained after frame/container validation; transparent
parts become white). Raw originals are never served. Recognized RSS, iTunes
and Podcasting 2.0 metadata and qualified Podlove inline chapters can be
presented; unknown extensions remain private. Optional unavailable material is
omitted, without inventing fields or adding operational diagnostics to the feed.
Unqualified markup and unsafe chapter metadata remain private rather than being emitted as active
content. Description links are not crawled. A unique audio alternate enclosure can
be selected when no ordinary enclosure is declared or when a primary is missing
or structurally unqualified before publication. Authentication failures,
throttling and explicit retry deadlines do not trigger fallback. Ambiguous
alternatives remain unresolved rather than selecting a different edition
arbitrarily; successful alternatives have private repair provenance.
Large plain-text transcripts can be streamed through qualified authenticated
asset links, including byte ranges, after a bounded content and digest check.
Large qualified JPEG/PNG/GIF/WebP artwork can receive a bounded metadata-free JPEG
derivative; the complete original is preserved.
Large non-UTF-8 transcripts, structured transcripts and chapter JSON remain private when consumer
transformation cannot be qualified; their original bytes and explicitly declared
chapter-image associations remain owned. No raw image or unsafe text is served.
File-backed acquisition journals record scratch identity before receiving bytes,
prepare the exact digest before no-replace publication, and reconcile only
provably owned files on restart. Unknown occupants remain untouched. Both
archive mounts are required for complete backup and restore; backup and restore
check file-backed claims against the media manifest. Copied in-flight companion
journals remain held. Whole-archive deletion explicitly confirms the number of
file-backed companions as well as episodes, with the original identity/digest
checks. Empty-only removal never discards protected material.

An HTTP declaration or filename alone never qualifies media. Complete identity-encoded
responses are inspected whatever type they declare; partial responses are
refused. To retry a held never-published
episode, choose **Try again** and confirm the single episode. The operation
checks the local namespace and requires a fresh unconditionally accepted feed
snapshot. A rotated GUID locator requires independently matching original title
and publication time, no contradictory length, and consistent same-generation
retained locator records; private history is preserved. Unconfirmed rotation,
unknown history or names, publication evidence,
repair/deletion/staging holds, paused/retired archives and unavailable identities
remain held. No archived bytes are replaced. Headless equivalents are
`requalify-plan` and `requalify` with `archive`, `episode` and `confirm: true`
for the latter. A requeue is not a promise of acquisition success.

### Versions of changed extras

When a publisher changes a picture, a chapter file, a transcript or show notes
under the same address or in the same place of the feed, the new version is
stored next to the old one. The first version always stays, together with the
newest three others. The number can be changed under **Settings → Storage**
(1 to 1000), or all versions can be kept.

Surplus versions are deleted for good when another version of the same file
arrives; neither saving the setting nor an upgrade deletes anything. A stored
file is only deleted if its bytes still match the archived digest, and never
while it is the current version, serves as a fallback for a cover, or a repair,
download or deletion of that podcast is unfinished. The pictures of a chapter
file go together with the version of the chapters they belong to.

Audio is not affected, whatever the setting: neither episodes nor additional
recordings nor WavPack correction files.
