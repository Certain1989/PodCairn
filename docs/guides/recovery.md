# Integrity verification and recovery

[Operator guide](../operator-guide.md) · [Project overview](../../README.md)

**Version 2.0.0 (schema 40).** For version 1.0.0, use its [tagged guide](https://github.com/Certain1989/PodCairn/blob/v1.0.0/docs/operator-guide.md).

[Review a restored archive](#review-a-restored-archive-before-resuming-service) · [Integrity verification](#integrity-verification) · [Controlled repair](#controlled-repair) · [Operational recovery and retry limits](#operational-recovery-and-retry-limits)

## Review a restored archive before resuming service

A restored catalogue is deliberately sealed for review. Before enabling
distribution, notifications, trusted-network rules or scheduled work, inspect
the archive through the supported management pages and the offline `list`,
`show` and `restore-review` management actions. Confirm the archive binding, root ownership and
mounts on the host independently; catalogue identity does not prove that the
intended volumes are mounted.

After a successful restore and normal reopen, **Problems** derives its review
checklist from the restored catalogue's canonical review flags and held state.
The authenticated `/status.json` and stopped read-only management action
`{"action":"restore-review"}` expose the same task projection. Counts are exact
through 1000; 1001 means more than 1000. Ordinary paused subscriptions and a
configured but disabled backup schedule are operator choices, not evidence
of unresolved restore review. External credentials and host mounts are not
observable from catalogue state.
Rendering the checklist does not clear those flags or authorize an action. A
pending or invalid restore transaction marker still blocks normal startup and
must be resolved through the supported recovery path; it is not a substitute
for the post-restore review state.

Review paused and retired subscriptions individually. Check publisher identity
and credentials before resuming an eligible subscription. Restored RSS grants
remain pending until explicitly reactivated; rotate or revoke grants that should
not survive the restore. Distribution stays disabled until its global and
per-subscription settings are deliberately reviewed. Restored trusted-network
rules require review and remain inactive. Notification destinations require
review, and restored credentials are cleared. Do not copy secrets from an old
deployment into a new one without validating their authority.

Inspect unresolved acquisition, repair and deletion transactions through the
linked actions under **Problems**. Preserve their recorded state and use the
scoped plan/preview/confirmation flow where available; do not remove files or
edit catalogue rows to force progress. Review recorded verification results
separately from distribution eligibility: a matching digest is evidence about
the observed bytes, not proof of codec health or publisher correctness.

What runs again by itself depends on the way of restoring:

- **A complete restore** (`restore`, `restore-logical`) keeps every podcast as it was. Active
  ones load their feeds and download at the first start.
- **A catalogue-only restore or a move** pauses all podcasts and ends the work that was
  under way during the backup, see
  [what happens to it](backup-and-restore.md#explicit-catalogue-only-recovery).

After either, scheduled verification follows the saved settings and the environment; if
neither says anything, it runs daily. Scheduled catalogue backups, notifications and private
RSS stay off until you turn them on, and every login waits for your approval.

To keep a complete restore from contacting publishers, for example beside the original,
[pause its podcasts before the first start](backup-and-restore.md#try-your-own-backup). Set
`VERIFY_INTERVAL=off` if it should not read its files on a schedule either.
Check external deployment references, TLS/identity-provider configuration,
service UID/GID, consumer read-only access and mount options on the host; these
cannot be confirmed by a catalogue checklist. Keep the writer stopped until
the intended configuration and both archive roots have been checked. Start the
service normally and let its checked recovery path resolve eligible journals.
Never initialize a restored or incomplete archive to make it start.

## Integrity verification

Verification observes native, catalogue-owned archive paths without changing
media, ownership or the original acquisition digest. A verified observation
means the bytes matched the recorded SHA-256 and size at the time of a stable
read; it does not establish upstream correctness or decodability. Missing,
damaged, unreadable, unstable/ambiguous, held and unchecked/stale observations
are distinct from ownership. Pages show the recorded size, not a live disk scan.
Fresh means checked within the past seven days, or within the time that one full
round needs in a [large archive](#schedule-and-run-checks). Verification never repairs or
registers a new baseline. Offline verification does not run inventory or
interrupted publication recovery, and refuses to open a catalogue with a
remaining SQLite journal. Use normal writer startup for reconciliation.
Native crash recovery assumes the original database and its matching journal
remain together. Manually mixing independently copied generations is unsupported
and can silently alter catalogue or settings state; follow the
[database and journal backup precautions](backup-and-restore.md#complete-backup).

### Schedule and run checks

Verification is on by default and runs once a day. Change it or
switch it off under **Settings**, or with the variables below; a change
applies after a restart. The podcast page says when it is off.

| Variable | Default | Range |
|---|---|---|
| `VERIFY_INTERVAL` | `24h` | `off`, or `1h` to `8760h` |
| `VERIFY_BYTES` | 8 GiB per pass | 64 MiB–64 GiB |
| `VERIFY_OBJECTS` | 512 files per pass | 1–4096 |
| `VERIFY_DURATION` | `10m` per pass | `1m`–`30m` |

New files do not wait for a pass. Soon after they were archived, recordings,
covers and companions that were never verified are checked one at a time while
no download is ready. This includes the whole back catalogue of a newly added
podcast and does not count against the limits above.

A scheduled pass shares the
native coordinator and media lane with acquisition, taking one bounded object
turn at a time while the coordinator continues polling and servicing management.
Durable class cursors and a round-robin rotor cover archived audio, owned covers,
and retained companions. Each pass is limited by the configured byte, observation,
and elapsed-time budgets; each object turn has a 10-minute deadline and stable-read checks.
When the first audio object in a pass exceeds its remaining byte budget, it may receive an
isolated turn of up to 4 GiB with the same deadline and stable-read checks. A
partially used pass defers an object that exceeds its remaining byte budget; its
cursor is retained for a later pass.

**Verify files** works through the whole podcast, oldest observations first,
in bounded steps. The job page shows how far it is and can cancel it; finished
checks are kept. The result covers every file observed since the job started,
including files that an automatic check reached first. Downloads continue between the steps.
A manual single episode check can read up to 4 GiB in 10 minutes. Cancelled or incomplete reads
never create a verified observation. The offline `verify` management action takes an
opaque archive ID and optional episode ID from `show`. A
completed check can report degraded health;
its result distinguishes coverage from observed audio, cover, and companion outcomes.

A check counts as fresh for seven days. The defaults read at most 56 GiB and
3,584 files in that time, so in a larger archive files merely wait for their turn.
There, a check stays fresh for as long as one full round of the scheduled
verification needs, with a quarter on top, but never longer than 90 days. PodCairn
works that out from the size of the archive and the limits above, and the pages
name the number of days. With the defaults it is about 8 weeks for 200 GiB in
10,000 files. A file that is older than that is really overdue. For a
shorter round raise the limits or shorten the interval. If scheduled
verification is off, or one round would take longer than 90 days, files become due
for verification: that is a statement about age, not damage. Media and
source locators are not exposed.

The catalogue schema is checked against the exact embedded schema at open and
restore. The previous schema is upgraded at the first start, and all others are refused
unchanged; see [older archives](installation.md#older-archives).

Manual and scheduled verification also check retained companion originals, including those belonging to episodes whose audio has not been acquired. Missing, unreadable or mismatched file-backed material and BLOB mismatches degrade completeness status, without replacing its recorded digest. Missing or mismatched material is excluded from private RSS. An extra that could not be read is read again before a feed lists it and for every request, and an episode whose recording could not be read is left out of the feed until a verification can read it. Exact restoration followed by successful verification clears the mismatch. A recording, cover or extra that could not be read or clearly assigned, or that changed while it was read, does not wait for the next round: it can be verified again after an hour, as soon as no download and no regular verification is waiting, unless scheduled verification is off. A file that can't be verified, or takes longer than ten minutes, does not keep the others from it: a scheduled check goes on after it, and a requested one says at the end that not every file could be checked. After a scheduled one, *Problems* says that the scheduled verification is incomplete, until the file has had its turn again, or after a restart until the next round through the archive begins. A file whose podcast is in use at that moment, for example because an app is downloading an episode, is passed over by a scheduled check and verified as soon as the podcast is free. If it is larger by then than PodCairn recorded, it waits for the next scheduled check that comes to it. While the whole podcast is held, for example because of its folder, nothing is recorded about its files, extras included, and they keep their earlier result. Oldest-first manual verification and alternating scheduled priority prevent either kind of material from permanently monopolizing a pass.

### Controlled repair

Repair is never scheduled. The authenticated management UI offers per-episode
repair through a read-only plan, a private candidate preview, and an explicit
confirmation. All mutations use CSRF-protected POSTs and the existing bounded
job coordinator. Reports and approval are bound to the same browser session;
refresh job status to see the result. A session change or service restart may
require waiting for an unapproved preview to expire. Approved durable work
reconciles on restart. Paths that cannot be displayed under the current privacy
context cannot be confirmed in the browser.

Alternatively stop the writer and use the explicit headless bootstrap in
[headless management](../operator-guide.md#headless-management). Submit
protected JSON through `MANAGEMENT_MODE=headless podcairn manage` using the
opaque archive and episode IDs from `show`:

- `repair-plan`: read-only examination, no recovery or catalogue writes.
- `repair-preview`: prepare and verify a private candidate; returns transaction,
  digest, size, mode, expiry and a private one-use confirmation token.
- `repair-confirm`: submit the same IDs, `transaction`, `confirmation_token`,
  the **returned** mode and `confirm: true` before expiry. Review the preview
  before confirming.
- `repair-cancel`: submit the same IDs and `transaction` to discard a proven
  unapproved candidate, or hold uncertain evidence for reconciliation.

Select `repair_source: "backup"` (default) for an operator-provisioned private
native backup root at `REPAIR_BACKUP_DIR`, separate from both archive roots.
The backup must belong to this archive and the entry must match the recorded
final digest and size. The backup itself is not changed. Select `repair_source:
"upstream"` to consider the current accepted, corroborated enclosure for this
episode. A plan does not promise that upstream media remains available. Preview
uses checked transport and qualified media preparation. The supported upstream
episode repair input ceiling is fixed at the 4 GiB episode ceiling; lowering the incoming episode
size or acquisition-pass budget for new downloads does not lower this repair
ceiling. Repair remains subject to its own bounds, current disk reserve and
reservation checks, and independent structure, full decoding, disclosure and
integrity qualification. Arbitrary source URLs and paths are not accepted.

Use `repair_mode: "missing-exact"` (default) for a missing owned path, or
explicitly `repair_mode: "damaged-exact"` for a damaged owned path. The latter
requires both folders on one mount and volume and an atomic Linux exchange; no
unlink-first fallback is provided. Exact repair retains original acquisition
provenance. An upstream preview whose final bytes differ returns
`missing-replacement` or `damaged-replacement` instead. These modes require
separate explicit approval; they establish a new verified baseline while
retaining the previous and candidate digests and provenance in repair history.

`repair_mode: "defective-replacement"` with `repair_source: "upstream"` is for a file that
is intact but that the publisher had already delivered damaged, so that it is kept as a
protected original. The candidate must pass every check without a protection of its own; see
[Replacing a damaged original](storage.md#replacing-a-damaged-original-with-a-healthy-version).

#### Files that the disk refuses to read

When a disk finds no good copy of a part of a file, it reports a read error instead of wrong
bytes. Nobody can tell then what is left of the file, so it is neither missing nor damaged in a
way that could be compared. `missing-exact` covers this case, too; in the browser, choose **The
file is missing or can't be read**. Until you approve, nothing is moved. The approval covers
exactly the file that the preview found: if it changes, disappears or another one takes its place,
PodCairn moves nothing, and you need a new preview. Otherwise it

1. moves the unreadable file to `podcairn-private/recovery/<transaction>.unreadable`, in one step
   that replaces nothing,
2. puts the good file in its place and verifies it, and
3. removes the unreadable file, but only if the good one is exactly the one that was archived.

If you approve a file that differs (`missing-replacement`), the unreadable one stays there, and
PodCairn never removes it. Delete it yourself when you no longer need it. While the disk can't read
it, a full backup stops at it. An interruption at any point loses neither file, and the next start goes on.
It first checks that the file set aside is still there and unchanged, and holds the repair if it is
not. If the interruption came right after the move, before PodCairn had recorded it, nothing proves
that the file is unchanged. Then it stays there after an exact repair, too, and the log names it.

No other program may write to the config or media directory during a repair. All of this, and that
only the approved file is removed, holds on that condition: PodCairn checks each file immediately
before it moves or removes it, but Linux can't do both in one step. Finish or
cancel open repairs before you go back to an older version: 2.0.0 can finish the one of an extra,
but leaves the file that was set aside where it is, without a word.
The plan and the preview name this case with `sets_unreadable_aside`.

PodCairn sets a file aside only for a read error of the disk. For a file whose owner or
permissions were changed, correct those instead. Look at the disk as well: other files may be
affected, and a good file on a failing disk does not last.

Qualified originals are retained byte for byte. The same decoded audio does not
establish that an upstream candidate is byte-identical to the archived original;
any different final bytes require separate replacement approval. PodCairn does
not synthesize new tags or retag existing media in place. The superseded damaged
inode stays private until final bytes and durable repair history are proved.

Keep the same service UID and physical mount identities from preview through
confirmation and recovery (including the container mount namespace). A
copied archive or changed identity is not authorization to publish or remove
files. Approval expires after 15 minutes if not started; durable approved
operations reconcile on restart rather than using the token again. At most two
repairs are active at a time. Each may set aside up to 4 GiB for the new file, so both
together 8 GiB. While a file is fetched from the publisher again, a little more than
8 GiB of the media disk and 64 MiB of the config disk are set aside for that one repair, in
addition to the space that always stays free. This is a worst case, not the size of the
result. Held private files
retain their recorded identities and occupy real disk space, but do not
reserve additional transfer slots indefinitely. A ready held preview may
resume when a slot is free; expired previews are eligible for safe cancellation. Ordinary failed or
cancelled previews release their reservation only after positively identified
private scratch is verified, cancellation is durably recorded and cleanup is
synced. Unknown or changed evidence retains its hold and recorded ownership.
The scheduler rechecks native journals in bounded passes; a restored exact
identity permits progress without a new approval for already-authorized work.
If the subscription changes before publication, a proven unpublished private
candidate is cancelled; a fresh repair requires a fresh approval. Stop
the writer and preserve a complete protected backup for verified reconciliation
on a separate clone; do not remove held files or edit catalogue rows to force
retries. A plan or preview is not a repair,
and a failed job or command does not imply that publication never started.

Retained companions have an additional stopped-writer headless exact repair
path. Use `companion-list` with the archive ID and optional `after` cursor to
find opaque companion IDs, storage kind, verification status and unresolved
repair transactions. Use `companion-repair-plan`, then
`companion-repair-preview` with `companion` set to the selected ID and the
configured private `REPAIR_BACKUP_DIR`. Select `repair_mode: "damaged-exact"`
for a damaged catalogue BLOB or file, or `"missing-exact"` for a missing
file-backed original in its existing owned directory. Neither replacement
with different bytes nor arbitrary paths/URLs are permitted.

For catalogue BLOBs the backup database must match its unique manifest entry,
archive binding and retained original digest. The candidate size comes from
the verified backup because inline BLOB claims have no separate original
length column. Preview bytes are private and bounded by the BLOB limit;
restoration, verification, repair history and token consumption commit in one
SQLite transaction. Copied restores invalidate pending BLOB approval tokens.
For file-backed originals the manifest entry must match both recorded digest
and length. The existing private staging directory holds the verified preview;
missing originals use no-replace rename, and damaged originals use qualified
atomic exchange. The old inode is retained until exact publication,
directory sync and immutable history commit have been proved. A copied file
repair journal remains held, not automatically authorized on a new mount.

To reconcile a copied companion acquisition or file-repair journal, stop the
writer and supply the **original in-flight backup used for the restore**, not a
new backup of the held clone, in the private `REPAIR_BACKUP_DIR`. First issue
`companion-clone-plan` with `archive`, `repair_mode: "acquisition"` (one journal
per podcast; `transaction` may be omitted for discovery) or `repair_mode:
"repair"` with the original `companion` and `transaction` from `companion-list`.
The plan verifies the complete backup inventory and its original catalogue,
recorded inode ownership, exact affected bytes, absence and single-link
names. It returns an opaque transaction identifier and a confirmation token.
Use `companion-clone-confirm` with the same fields, the returned `subject` as
`transaction`, `confirmation_token` and `confirm: true`. Recheck the plan if
anything changes. The new ownership mapping and manifest evidence commit
before the native recovery operation. An unpublished copied repair preview
is cancelled, never reauthorized by its old token; already-approved exact
repairs may finish under fresh confirmation, including qualified exchange.
An original unidentified scratch file, changed backup/clone bytes, unexpected
occupant or unproven topology stays held. A verified prepublication repair
backup preserves its recorded damaged or missing target without changing the
original baseline. Other mismatched file-backed companion claims fail backup
qualification. Full-bundle inventory digests verify the bytes actually copied;
for archived audio, this is distinct from verification against the recorded
original digest. A successful backup does not repair damaged media or certify
that every audio object still matches that baseline. The copied-companion
reconciliation commands, including their full backup verification scans, are
cancellable with SIGINT or SIGTERM, not subject to a fixed whole-operation
deadline. Per-object and network bounds
still apply. Use a verified quiescent backup when reconciliation cannot
establish proof.

`companion-repair-confirm` requires the same archive, companion, mode,
transaction, confirmation token and `confirm: true` before expiry;
`companion-repair-cancel` discards an unapproved preview using its transaction.
The local UID, prior observed bytes, source and catalogue generations,
original digest and candidate are rechecked. File repairs additionally bind
both directory and file identities. Both paths share the two repair reservation
slots with episode repairs. Unidentified scratch remains held; approved work
reconciles at restart, and unresolved file repair journals block destructive
archive removal. Confirmed history survives backup and restore. No browser
companion-repair operation or automatic repair is currently provided.

### Operational recovery and retry limits

Ordinary refresh, verification and startup recheck previously held folder and
file namespaces. A temporary obstruction is not an enduring archive decision, and a folder that
could not be listed to its end, for example because files were just being copied into it,
holds nothing.
Known episode conflicts can clear only when a fresh current feed independently
corroborates the original identity; original ordinals, claims and hashes remain
unchanged. An entry that can't be assigned to an episode waits alone: the other
entries of the feed are accepted. A small, fixed
number of its descriptions is kept as evidence; beyond that it simply stays undecided. Unallocated ambiguous identities retain bounded independent evidence
(200,000 observations or 64 MiB per subscription, whichever comes first).
At raw-history exhaustion, a compact tier retains full-width identity digests
and separate title, date, and locator evidence. Its growth is governed by
checked disk reservation and actual catalogue storage, not a second fixed
identity-count ceiling. Missing fields are not contradictions; incomplete GUID
evidence can recover with a sufficiently corroborated singleton in the same source and
locator scope. Conflicting known fields remain held. Proven resolutions release
capacity before new reservations are counted. No truncated fingerprint buckets
are used. If actual resource admission fails, a snapshot requiring another
reservation is rejected atomically: no new identities, ordinals, locators,
metadata or validators are accepted. A bounded current proof permits only
existing exact locators independently corroborated by the rejected response;
contradictory, changed or absent items do not gain that authority. Full refresh
is required until a complete snapshot can be accepted again. Stable root inventory releases absent unowned unknown names in
bounded batches, but retains owned, ambiguous and physically present names.
Empty-only subscription removal does not delete the directory; its name remains
reserved while present. Unrelated private scratch does not prohibit otherwise
qualified operations. Startup preserves native journals and their recorded physical topology,
namespace and authority, including interrupted acquisition, approved repair
and deletion. Copied journals remain held until their original authority can
be positively verified. Unknown private scratch is reserved without granting
ownership and does not block unrelated qualified operations. A restored acquisition that never created any file may be
abandoned after anchored absence checks; actual copied physical authority is
not rebound by digest alone.
No past observation alone authorizes a duplicate or replacement archive file.

Feed, media and cover failures use per-subscription exponential backoff from
one minute to one hour, with bounded Retry-After handling for HTTP 429 and 503.
A recording that the publisher's server doesn't have (HTTP 404 or 410) waits alone, for as
long as its download has been failing, between a minute and six hours, and for a day once the
server has given no other answer for a week; the other episodes go on.
HTTP 429 and 503 also defer other upstream operations for the affected subscription,
including manual refresh, explicit requalification and upstream repair previews.
At most four current retry records per subscription survive restart; successful
work clears elapsed corresponding records without shortening newer upstream
holds. The native scheduler reads these rows by subscription instead of
loading the entire retry registry into memory. Ordinary scheduler refresh can
requalify one eligible never-published held episode per subscription every 15 minutes,
if the current checks have not decided about its audio yet. An answer without
recognizable audio is asked for again after a day and then less and less often.

#### Access that has ended

If a publisher's server refuses a feed with HTTP 401 or 403 for three days without a
single success, PodCairn asks for it only once a day, and as rarely for covers,
recordings and extras of that podcast that were refused too. **Problems** then says
**Access may have ended**. Pause the podcast there, or enter its new address or login.
PodCairn never pauses, unsubscribes or deletes by itself, archived recordings stay
in your private RSS, and **Try now** asks at once. The first success, another
answer, a new address or a new login brings back the ordinary interval.

User pause, filtering, retirement and explicit archive actions remain separate
from operational recovery. Restore copies with changed physical identities,
unknown files and genuinely contradictory evidence still need investigation.

### Local settings recovery

If the local settings store is absent or corrupt, normal startup refuses admission.
Keep both roots intact and stop the writer. Prefer a verified independent local
settings copy. Only after verifying an intact bound catalogue may the owner use
`podcairn configure recover-defaults` with JSON containing the exact `archive_id`
and `"confirm":true`. The operation preserves a corrupt private store under a
unique visible recovery directory before creating a bound default record. A
valid store must instead be reset through ordinary preference editing. An
identifiable unsupported settings version is not corruption: use a compatible
writer, not `recover-defaults`. Unsafe files, journals, recovery scratch and
interrupted recovery markers are held for
explicit investigation; do not remove them to force admission. Never initialize
over an existing archive. External bootstrap is not changed by this operation.
