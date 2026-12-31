# Private archive RSS

[Operator guide](../operator-guide.md) · [Project overview](../../README.md)

**2.0.0 beta (schema 40).** For published v1.0.0, use its [tagged guide](https://github.com/Certain1989/PodCairn/blob/v1.0.0/docs/operator-guide.md).

[Optional private archive RSS](#optional-private-archive-rss)

## Optional private archive RSS

![Private RSS settings (synthetic browser capture).](../screenshots/private-rss.png)

This feature is disabled globally and for every podcast on initialization and
copied restore. Open **Settings → Private RSS** to enable distribution
globally. Open each archive’s **Private RSS** settings to enable that archive
and create its credentials.
Choose HTTP Basic Auth (the default) or a private RSS access URL. Both can
be used for the same archive, with separate grants per client.

### What your podcast app needs

- It can subscribe by entering a feed address, not only by searching a directory.
- It asks for a username and password and sends them for episodes and images too. If it
  doesn't, use a private address instead.
- It loads feeds from your device. A service that loads them with its own servers must be able to reach
  PodCairn from the internet, and then holds your login or private address.

Subscribe to one podcast and play one episode before you rely on an app.

Tested apps:

| App | Version | Login | Private address |
| --- | --- | --- | --- |
| [AntennaPod](https://antennapod.org) (Android) | 3.13.0 | Feed, notes and playback work, artwork is missing | Works, recommended |
| [Music Assistant](https://www.music-assistant.io) server, provider for podcast feeds | 2.11.2 | Not possible, it only takes an address | Works |

AntennaPod sends the login only for the feed and the audio, not for pictures, so PodCairn refuses
those. Chapters can be missing too while an episode is streamed. Use a private address there.

**Load a large podcast when its feed is ready.** After you turn on private RSS, PodCairn checks
every file once in the background. The podcast's *Private RSS* page shows how far it is. An app
that asks earlier may give up, AntennaPod for example after 30 seconds; try again when the page
says *Ready*. See [when a feed is ready](#when-a-feed-is-ready).

### Choose a credential type

For Basic Auth, use the displayed HTTPS feed address and supply the username
and password separately. The username is short and yours to choose: up to 32
letters, digits, dots, hyphens or underscores, unique within the archive and
not a secret; upper and lower case do not matter. The long password is always
generated. For a client that cannot send Basic Auth
on every request, choose Private RSS access URL and paste the complete HTTPS
URL into the client. No username/password prompt, cookie or custom header is
needed. The opaque capability is part of the archive path
(`/archive/<archive-id>/url/<grant-id>.<secret>/feed.xml`); all locally served
resources from that feed carry the same scoped capability. A dedicated path
segment avoids query-parameter merging and ambiguous authentication; it is
not protection against URL logging. Anyone possessing
such an address can read the corresponding archive, not other archives or
management. Prefer Basic Auth when the client sends it for every request, pictures
included, to avoid credentials in request URLs. Do not copy private URLs into messages, shared client exports,
logs or other untrusted services. Clients may retain or sync URLs and history;
PodCairn cannot control their handling of the secret.

### Manage client credentials

Store the password or private URL securely: the secret is shown once, stored
only as a verifier, and excluded from ordinary exports. Copy the displayed
value using the copy control or select it manually. Optionally name each
credential for its client (up to 40 characters; no passwords or URLs). The
username or, for a private URL, the credential ID distinguishes duplicate names. Up to eight independently
managed grants per archive are supported; there is no aggregate archive-count
limit imposed by credential issuance. Rotation preserves the type, client
name and username but issues a new secret, and a new identifier for a private URL. Update the client's subscription
and refresh its feed to obtain new resource addresses. Previously cached
private URL resource addresses cease to authorize new requests after rotation.
GUIDs, archive identities and retained files are unchanged. Revoke a grant
or rotate it on the archive's management page, then confirm the selected
archive, credential and action. Confirmation expires after ten minutes or
when the selected credential or activation changes; Cancel makes no changes.
Global and individual disable deny new admissions while retaining grants for
deliberate later re-enablement. Already admitted transfers may finish within
their bounded transfer time; previously downloaded bytes cannot be recalled.

Publishing, creating, rotating, revoking and disabling work while the archive
is downloading or being verified. While a download is opening its request to
the publisher the change waits up to five seconds; if that is not enough, the
page says so and nothing was changed.

The canonical schema retains verifier-only grants and private labels in both
full backup restore modes. On copied restore, global and per-archive distribution are disabled
and every restored grant requires explicit review, individually or for
several podcasts at once in [Bulk actions](../operator-guide.md#bulk-actions-and-local-labels). Re-enabling
distribution alone does not reactivate restored credentials. A backup may
predate a later revocation or rotation: revoke or rotate any grant whose
current trust is uncertain; explicitly reactivate only a known trusted grant.
No backup can establish changes that happened after it was taken. An [update](installation.md#updating) in place is
different: it keeps the archive's identities, credentials and distribution state.
Use **Settings → Private RSS** to export local archive OPML. It contains
local feed addresses without consumer grant secrets; authenticate the client
separately. This export is distinct from sensitive upstream-subscription OPML.

Only the configured HTTPS host and existing trusted TLS/proxy boundary are
accepted. A reverse proxy must allow the archive path to reach PodCairn's own
authentication, forwarding Authorization for Basic Auth and passing private
URL paths unchanged. Do not normalize, redirect or rewrite token-bearing
paths. Disable access/error logging for these paths or redact the entire
request target, including query strings and any original URI or referer
headers. Review tracing, metrics and proxy diagnostics as well; do not log
Authorization headers. Do not cache archive responses in shared proxies.
The application uses private/no-store and no-referrer responses, refuses
noncanonical or ambiguous archive credentials, and does not expose a static
media directory. External-management mode must independently authenticate
management paths and overwrite identity/TLS/client headers as documented.
There is no unauthenticated distribution mode or insecure fallback.

Local GUIDs and credential-free enclosure identities remain stable across
credential rotation; private URL resource addresses necessarily change. Feeds
include eligible archived history. Explicitly observed standard RSS and iTunes
show-cover roles are delivered separately when their current retained originals
qualify. Identical originals can share one asset identity. Absent or unqualified
roles are omitted, including when role evidence is unavailable. The management
JPEG sidecar is not an RSS resource. Physical namespace scans use bounded pages
without a fixed lifetime directory-entry limit. The upstream input-window
limits do not limit the accumulated history. XML is assembled in bounded
episode batches and companion-reference pages, with no separate lifetime companion-reference
ceiling. A complete response is staged before sending HTTP success: up to
1 MiB in memory, then an anonymous, mode-0600 file in the existing protected
media directory, subject to incremental shared disk reservations and checked
size arithmetic. There is no fixed aggregate response-size ceiling on this
staging path. Individual companion projections remain bounded. No named spool
files containing staged response bytes or persistent duplicate archives are created.
If O_TMPFILE is unavailable, the writer can create an exclusive empty inode in
its anchored private directory, check its identity, and unlink it before writing
any response bytes. An interruption before unlink can leave an empty unknown
entry; do not adopt or automatically remove it. Only when anonymous and
unlink-on-open staging are unsupported does the bounded 64 MiB memory fallback
remain. Insufficient time, storage or incomplete inventory evidence fails the
entire feed rather than silently truncating it. Missing, unowned, held,
prepared, aliased, mismatched or unverified entries are omitted. A damaged original is
delivered as its [repaired copy](storage.md#repaired-copies-for-podcast-apps), if there is one; the
feed then states the size of the copy, and a warning in front of the notes says how much audio
may be missing. Both feed
and media admission check the owned file's size, inode, permissions and digest.
If the main recording of an episode can't be opened or read for the moment, the
feed fails with 503 rather than silently omitting history. If a verification
finds that it still can't be read, **Problems** shows that, and the feed goes on
without this episode until a later verification can read it. If the folder with
the repaired copies of a podcast is missing or has other permissions, only the
episodes that need a copy are left out. A picture, a
transcript, a chapter file or an [archived other version](ingestion.md#other-languages-and-cuts)
of the audio that can't be read is only left out of that feed and returns with
a later one. An older version of a transcript, chapter file or chapter picture
takes the place of the current one only if that is missing, damaged or doesn't
pass its checks. Of the older ones, the first that can be read and passes is used.
The same applies to chapters that the publisher wrote into the feed itself.
Bounded in-memory least-recently-used caches retain completed digest and
metadata qualification evidence; the default limit is 131,584 entries per
completed audio evidence cache. Operators can adjust it with `RSS_CACHE_ENTRIES`.
Reuse of file-backed evidence requires the same checked file identity and
stat metadata, current Linux filesystem-change observations (inotify), and,
for metadata qualification, the current disclosure context. Directory watches
and tracked file names are bounded; watches are not allocated per file.
Relevant changes or loss of observation invalidate affected evidence even when
timestamps match. If observation cannot be established, file admission fails
closed rather than falling back to stat metadata alone. This avoids rehashing
or reinspecting unchanged files while their evidence remains valid.
Every audio file is checked against its recorded digest once before a feed names it.
A completed check is stamped in the catalogue, so later feeds, also after a
restart, do not read an unchanged file again. Being listed and being sent are
separate: directly after a start, a feed can still list a file that was changed or
removed meanwhile, but every request for a file checks it again first and
refuses such a file. See [when a feed is ready](#when-a-feed-is-ready). What was
found out about the audio itself is kept in the same way, so playback after a
restart reads only the tags and pictures again before it starts. Newly archived files are
stamped when they are published. The first feed after files were restored or
touched reads them once: allow roughly the time of copying them.
The stamp shows only that the bytes are unchanged. Tags, pictures and chapters
are qualified against the current private values before a feed lists the file,
and an episode that no longer qualifies is left out.

#### When a feed is ready

Reading the tags and pictures of a whole archive takes time, longer than many
apps wait. PodCairn therefore prepares each distributed podcast in the
background: when private RSS is switched on, at every start and after changes.
Preparation gives way to downloads, checks and apps that are loading something.
The podcast's *Private RSS* page says how many episodes and extras (transcripts,
chapter files and chapter pictures) are checked and when the feed is ready.
*Ready* with *Being rechecked* means that the results come from an earlier check, for example
before a restart, and the files are being looked at again: apps can load the feed, but it can
take longer where a result no longer fits. *Not rechecked yet* or *Not ready yet* means that
nothing is running at the moment, because the last attempt did not get through all files or new
ones have arrived. PodCairn looks for such podcasts every five minutes. If the check of a file
ends without a result again and again, for example because it can't be read, it waits longer,
up to an hour. It prepares one podcast after the other and waits while apps load feeds, so with
many or large podcasts, or with apps that keep loading, the next attempt can come much later. A
file that can't be read doesn't keep the others from being prepared. The numbers beside it leave
out some files, such as older versions of a picture; if all others are checked, the page says that
the last attempt was not completed. Until it succeeds, the
feed can lack episodes or extras whose files can't be read, or an app gets no feed; if it stays
like this, look at **Problems** and the log. If an app asks before the feed is ready, the feed
is completed in its request, and preparation continues if the app gives up.

The results are stored in the catalogue: for each file its recorded digest, its
state on disk, and the texts in it that were compared with private values. The
stored texts may contain private values, like the rest of the catalogue. The
finished feed is not stored. When private values change, for example after a
new episode or a new address, the stored texts are compared again with all
current values. A file is read again if it changed, if a comparison finds
anything, if a verification could not read an extra, or if a new version has
different rules. Switching RSS distribution off deletes the results; switching
it on prepares them again.

Directly after a start, a feed uses the stored results, and the files themselves
are looked at in the background. For that time a feed can still list a file that
was changed or removed while PodCairn was stopped, or shortly before if PodCairn
was killed or could not store that in time. Its download is refused: every
request for audio, artwork or an extra checks the file itself first. An app gets
404 for a file that is missing or has changed, and 503, which means to try again
later, for one that can't be read at the moment. The
same applies to changes made to a running archive if it has more files than
PodCairn can observe at a time; other changes are noticed at once.

Some podcast apps do not repeat a failed subscription by themselves, so a feed request is
answered when the feed is complete rather than refused early. An ordinary
assembly has eight seconds. A longer one continues in the same request, in one
of two separate large-assembly slots by default. That slot uses client/service
cancellation rather than a fixed whole-feed deadline; per-object limits
remain. A request waits about two minutes for a slot or for another holder of
the podcast. Downloads and verification lend the podcast to feed requests and
continue afterwards. A client may give up earlier than PodCairn does; finished
checks are kept, so its next attempt is faster. If the feed still cannot be
completed, the response is 503 with `Retry-After: 10` and the log names the
reason ("archive busy", or which check was incomplete). Partial history is
never delivered. A bounded in-memory hint that a feed is long is not
authorization. Large staged transfers
share the existing stream slots and release the podcast before sending
bytes; grant eligibility is checked again at admission. By default up to 16
incomplete hash prefixes remain in memory for subsequent requests, so even
a single slow file can make progress while its checked identity,
stat metadata and change-observation evidence remain valid.

The log also says when show notes, chapters, transcripts or pictures were left out of a
feed, and why: the file is missing or damaged, it did not pass its checks, or it
repeats a private address or value of the publisher's feed. It says so too
when an older version took the place. It also says when a client uses an unknown or revoked credential. It names the podcast,
never the withheld text or the credential.
Interleaved cold feeds share these bounded caches and may delay progress;
client retry behavior is not guaranteed. Repeated failures on large feeds
can indicate insufficient free disk, unavailable anonymous-file staging,
verification or assembly cost, unavailable filesystem-change observations, or
incomplete namespace evidence. Check storage and integrity status without
modifying archived originals. Local archive
access and previously known eligible authenticated media URLs remain available
when their own admission checks pass; no complete RSS result is claimed if
assembly exhausts its budget. Admission limits return HTTP 429
with `Retry-After: 1`; callers should respect the hint rather than retry in a
tight loop.
External archive writers are
unsupported. Filesystem-change observations supplement digest verification;
they do not replace fresh verification or make external modifications safe.

### Images in show notes

Images in the notes are delivered from `/archive/…/asset/…` with the same
credential as the feed. Each one is decoded and encoded again as a JPEG of at
most 3000 pixels per side, so no metadata, script or foreign data of the
original reaches a client. The publisher's image addresses never appear in the
notes. An image that is not archived, cannot be decoded or belongs to withheld
notes is left out, together with its place.

### Optional integrity hints

`VERIFY_RSS_HINTS` is off by default. When deliberately enabled together with
scheduled verification and an enabled, reviewed notification receiver, a
currently authorized RSS request may place a bounded in-memory hint after a
definite missing-file, size-mismatch or digest-mismatch observation. The request keeps its
existing response and does not change catalogue or notification state. The
native verification coordinator rechecks the current target before recording
integrity evidence; stale hints are discarded. Receiver eligibility is checked
against the current configuration at admission and dispatch. A receiver
revision change invalidates earlier queued hints; disabling and re-enabling
notifications does not revive them. Queue overflow is dropped, and
periodic verification remains the backstop. Hints use at most one quarter of
an interval's configured byte, object and time allowance (rounded down), and
only the remaining shared budget. After an ordinary pass completes, unused
capacity in that interval may still admit a hint; completion, cancellation,
clock rollback and restart do not replenish it. A restarted coordinator waits
for a fresh ordinary interval before admitting hints. Attempts reserve their
bounded read capacity before reading; interrupted or uncertain accounting
retains a conservative charge, not a successful observation. Hints contain archive-bound object
identity, expected baseline evidence and a receiver configuration revision,
never request, grant, path or
upstream locator data. Notification timing depends on coordinator availability
and normal notification delivery; this is not an immediate alert guarantee.
Read-only streaming supports GET, HEAD and one byte range,
with 16 concurrent stream slots by default and a 10-second write-idle deadline.
Feed requests cannot occupy all request slots reserved for resource access.
See [deployment resource budgets](installation.md#deployment-resource-budgets)
for configurable request, stream, assembly, proof, rate and cache limits. Individual
media and asset requests have 15 minutes in total. Of these, the checks before the first
byte may take 55 seconds for a recording and 25 seconds for an image; admitted complete feed transfers are idle-bounded rather than capped by
an aggregate feed duration. A response admitted before
revocation or deletion may finish within those bounds. No playback state,
tracking or client sync is implemented. Paused and unsubscribed archives can
remain available if explicitly enabled. Actual client interoperability must
be verified on the target client before deployment.
