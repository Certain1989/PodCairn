# PodCairn operator guide

[Quick start](../README.md#quick-start) · [Screenshots](guides/screenshots.md) · [Release notes](releases/README.md)

**Beta documentation.** This guide describes the 2.0.0 beta (canonical
schema 40), a pre-release for testing, not the published v1.0.0 release. For
v1.0.0 use the
[guide at its release tag](https://github.com/Certain1989/PodCairn/blob/v1.0.0/docs/operator-guide.md).
Archives of beta 6 and beta 7 (schema 39) are [upgraded at the first
start](guides/installation.md#updating); those of beta 3 to beta 5 need [one start with
beta 6](guides/installation.md#older-archives) first, and earlier formats are not admitted. Do not
initialize over existing data or attempt an implicit conversion. Preserve both roots and their backups.

[Project overview and attribution](../README.md#development-maintenance-and-licensing).

## Choose a task

| I want to… | Read |
|---|---|
| Get started on one page | [Quickstart](guides/quickstart.md) |
| Use it at home or over a VPN, without open ports | [At home or over a VPN](guides/home-network.md) |
| Installation and configuration | [Installation](guides/installation.md) |
| Change schedules, capacity or disk reserves | [Deployment configuration](guides/installation.md#deployment-configuration) · [Resource budgets](guides/installation.md#deployment-resource-budgets) |
| Management authentication and network policy | [Authentication](guides/authentication.md) |
| Feed compatibility and acquisition limits | [Ingestion](guides/ingestion.md) |
| Archive storage and media qualification | [Storage](guides/storage.md) |
| Backup and restore | [Backup and restore](guides/backup-and-restore.md) |
| Integrity verification and recovery | [Recovery](guides/recovery.md) |
| Private archive RSS | [Private RSS](guides/private-rss.md) |
| Add feeds, operate and monitor the archive | [Daily operation](#daily-operation) |
| Reconcile publisher changes or rotate a source | [Feed changes and source rotation](guides/ingestion.md#publisher-feed-changes-and-source-rotation) |
| Configure or test administrator notifications | [Administrator notifications](#administrator-notifications) |
| Maintain or release the software | [Maintenance](maintenance.md) · [Development](../DEVELOPMENT.md) |

## Daily operation

- [Management appearance and feedback](#management-appearance-and-feedback)
- [Optional public directory lookup](#optional-public-directory-lookup)
- [Operational monitoring](#operational-monitoring)
- [Headless management](#headless-management)
- [Exploring episodes and problems](#exploring-episodes-and-problems)
- [Acquisition activity and storage](#acquisition-activity-and-storage)
- [OPML](#opml)
- [Filtering episodes](#filtering-episodes)
- [Subscription lifecycle and acquisition](#subscription-lifecycle-and-acquisition)
- [Bulk actions and local labels](#bulk-actions-and-local-labels)
- [Administrator notifications](#administrator-notifications)

## Management appearance and feedback

Open **Menu** in the management header and use **Theme** to
select System, Light or Dark and apply the preference. System follows the browser's OS color scheme.
The preference is a validated, browser-local HTTPS cookie, not archive or
account data; it is retained across navigation and sign-out. The form works
without JavaScript. Theme changes return to a validated local document; a
transient directory search or confirmation is not replayed. Browser cookie
removal restores System.

Pause and Resume express a specific desired acquisition state. Repeating the
same state is harmless; a stale form that would reverse a newer acquisition
decision is refused. Reload the archive before changing the state again.
Skip rules retain stable identities rather than list positions. Script-enhanced
saved actions and completed jobs refresh the currently selected read-only
view, including its query filters. A section that
holds an entry you have not sent is kept as it is, and says so when there is something
newer; it follows again once you send or undo the entry. A refused save shows its reason
on the same page, with everything you entered still there. If the reason is that something
has changed in the meantime, the page shows the current state around your entries. Saving
one form keeps the entries in the others, except for confirmations, which you give again.
If the field of an entry is gone or no longer offers that choice, the entry is not carried
over, and the page says so. Reloading the page, for example to sign in again, removes entries.
Passwords and tokens stay in the browser for this; PodCairn never sends them back. Without
JavaScript, use ordinary form submissions and the returned job details.
Counts, episode states, verification and backup results, the settings of a podcast, the
page of an action and the result of a test notification keep themselves current as long as
the page is visible: every five seconds while work is running and for a minute after an
action of yours, otherwise every 20 seconds, and less often if a page takes long to put
together. A page in the background asks for nothing and catches up as
soon as you return to it. When PodCairn does not answer, the page says so and keeps
trying. A section is never replaced while you are typing or selecting text in it, or while it
holds something you have not sent. The other settings pages don't refresh at all. A
button or link keeps the focus when its section is updated. Each section shows the time it describes and a **Refresh** link,
which is also how it works without JavaScript.

Times appear in the time zone of your browser, and point at one to see it in
UTC. Without JavaScript every time is shown in UTC. Longer explanations and
rarely needed facts are behind small folds such as **All details** and **What this
list can and can’t tell you**. The number beside **Problems** counts the
podcasts, and problems of the installation itself, that wait for you.
Recorded problem counts are not a live filesystem scan or a certificate of
unobserved files. The Storage page links to the free space settings
and the backup status. Use Settings → Backups to edit the
snapshot policy.

Expired or stale management previews provide a themed refusal and safe return
navigation; they do not automatically repeat or authorize an action. Browser
management pages wait up to 30 seconds and actions up to 12 seconds for
catalogue access while background work writes; if it stays busy, a themed
**temporarily unavailable** page (HTTP 503 with `Retry-After: 5`) is shown. A view that changes while it is being read
is read once more in one piece, during which background writes wait for at most
five seconds. If that does not succeed either, a themed notice says that the
page can't be shown at the moment, with a link to the same view.
Large pages are read one after another. When several tabs ask for one at the same
time, the others wait up to 15 seconds for their turn before a page says that
PodCairn is busy.

## Optional public directory lookup

Direct RSS URL and OPML subscription remain available independently of every
external directory. Directory lookup is disabled by default and is available
only in authenticated browser management. Enable either or both providers:

| Deployment variable | Meaning |
|---|---|
| `DIRECTORY_APPLE` | `true` enables Apple Podcasts iTunes Search; default off; no key |
| `DIRECTORY_PODCAST_INDEX_KEY_FILE` | Absolute private file containing your Podcast Index API key |
| `DIRECTORY_PODCAST_INDEX_SECRET_FILE` | Absolute private file containing your Podcast Index API secret |

Supply both Podcast Index files, one credential per file, readable by the
service identity with no group/other access. Use separately provisioned
read-only mounts outside `/config`, `/media` and `/backup`. Do not put keys in
Compose YAML, archives, snapshots, repository files or browser scripts. Invalid
optional configuration disables the affected provider, with a fixed warning;
it does not prevent archive startup, acquisition, restoration or RSS delivery.

Use **Add podcast** and **Search for a podcast**, choose a provider (or all enabled), and
enter a **public show or publisher name**. For Apple, choose the two-letter
storefront country (default US). Submitted search terms and the server's IP
address go to the selected external services. Do not paste private subscription
URLs, tokens or other secrets into a search. The published [Podcast Index privacy policy](https://github.com/Podcastindex-org/legal/blob/main/PrivacyPolicy.md)
states that server logs are retained for 90 days. PodCairn does not send the
local catalogue, existing subscription information or grant credentials to a
directory; it keeps no query history, directory mirror or remote artwork.

Results identify their provider and whether an original public RSS locator was
returned. Text is escaped and known private locator/credential components are
filtered. A matching existing source URL is marked already subscribed; similar
names are not merged. Provider results are untrusted hints, not feed authority.
Select **Preview** to fetch and validate only the chosen feed
using the normal checked HTTPS/RSS path, then explicitly **Subscribe**
to queue the usual subscription job. It validates again at acquisition. If the
feed declares the same `podcast:guid` show identifier as an existing
subscription, the preview links that archive as a possible duplicate; it does
not block the subscription. The identifier is kept privately and is not
delivered in archive RSS. The optional **unencrypted connection when HTTPS fails** is only
for feeds whose server has no working HTTPS; see
[authentication](guides/authentication.md). When items offer the same episode
in several audio formats, the preview lets you choose which one to archive and
preselects the best quality offered; see
[ingestion](guides/ingestion.md#audio-format-choice). Short-lived
session-bound selection tokens expire after five minutes. No result or preview
alone subscribes, acquires or changes archive state. Use direct RSS for private
feeds or feeds not returned as usable public HTTPS locators.

**Add by feed address** offers the same **Preview first** step for a public HTTPS
feed URL: one checked fetch shows the escaped title, author, description, item
count, first and latest publication dates and whether the feed names artwork,
then **Subscribe** queues the subscription with the chosen
redaction mode. Directory and direct previews use one preview model. No
remote image is embedded. Private or credentialed feed URLs are not previewed;
subscribe to them directly.

The adapters use fixed [Apple iTunes Search](https://performance-partners.apple.com/search-api)
and [Podcast Index Search](https://podcastindex-org.github.io/docs-api/) endpoints,
no redirects, no public proxy, no crawling, and no retry loop. At most 25 results
per enabled provider, 512 KiB per response, seven seconds per search or preview,
one concurrent lookup and at most one request per provider per six seconds.
Temporary provider failure or rate admission is shown separately; a bounded
provider Retry-After deadline also defers later explicit requests. No directory
promotional images, previews or streaming media are used. Follow Apple's
published API terms and the [current Podcast Index terms](https://github.com/Podcastindex-org/terms-of-service)
when enabling these services; register your own Podcast Index credentials.
Search results are attributed to the respective provider, not an endorsement.
No external directory is required to maintain existing archives.

## Operational monitoring

Headless mode opens no HTTP listener: use the container/process state for
liveness. With browser management enabled, the configured HTTPS origin offers
minimal GET/HEAD probes `/livez` and `/readyz`. They still require the configured
host and TLS/trusted-proxy transport, and are subject to request admission.
They do not require a management credential and expose only a fixed status:
`live`, `ready`, or `unavailable` (HTTP 503 for readiness failure). No archive
identifiers, paths, credentials, or management session are returned. The
readiness check validates the retained root objects, binding and active
catalogue access, not all media bytes. Temporary catalogue contention can
make readiness unavailable. Do not use readiness as a restart trigger.

Authenticated GET `/status.json` supplies a bounded operational observation:
coordinator state and last progress, scheduled verification configuration and
current pass cursor/budget progress, per-device capacity and reservation observations, recorded incomplete work
and faults, and catalogue backup configuration. `recorded: null` means the
catalogue evidence could not be read, not an empty or healthy archive. The
recorded flags are indexed existence observations. `oldest_known_observation`
is the oldest nonfuture recorded audio, cover, inline or file companion
observation, including unsuccessful checks; null means none is known. It does
not imply that every object has been checked or that the observation succeeded.
Pass bytes and objects are charged budget (including outstanding reservations),
not a count of successful checks. The wrapped-class bitmask uses audio=1,
cover=2 and companion=4; 7 means the current sweep has traversed all classes.
Budget completion can occur without sweep completion, and neither proves health.
These observations do not prove absence
of unobserved damage. A check counts as fresh for 7 to 90 days, depending on the
[size of the archive](guides/recovery.md#schedule-and-run-checks). Missing measurements are unknown, not zero. Root roles sharing one
underlying device are reported together. The last denied reservation, when
present, is a transient per-device observation (requested bytes, reason and
time), not a count of pending jobs. A later successful reservation at least
as large clears it; restarting also clears it. The scheduler reports paused when
all non-retired subscriptions are paused and the coordinator is idle. A
stalled observation means the coordinator has missed its expected progress
window (including a generous 90-minute active-work window); byte and state
progress extend that window. It is advisory, never a request to restart.
Verification can be disabled. The catalogue backup status is a recorded result,
not a live mount or copy-integrity check. Existing authenticated `/healthz`
retains its compact staging and catalogue-recovery indication. None of these
reads downloads media, contacts an identity provider as part of the status
operation, starts work or inventories the archive. Authentication itself
continues to use the configured management trust boundary.

### Reading the log

The container log says what failed, why and, where there is something to do,
what to do. `LOG_FORMAT=json` writes the same fields as JSON. Lines name a
podcast by its opaque archive ID, the one in the address of its page. They never contain
passwords, tokens, private feed addresses, show notes or titles.

| Message | Meaning |
|---|---|
| `sign-in failed` | A sign-in through the identity provider was refused; see [sign-in problems](guides/authentication.md#sign-in-problems) |
| `access to the management pages refused` | Wrong password, or a request that did not come through the configured host, proxy or HTTPS |
| `management action not completed` | A button or form was refused; the reason is the one shown on the page |
| `private feed not delivered` | A podcast client got a 503; the reason says whether the archive was busy or files were still being checked |
| `private feed access denied` | A client uses an unknown, revoked or replaced credential |
| `item left out of the private feed` | Show notes, chapters, a transcript, a picture or another version of the audio were left out, because the file is missing or damaged or did not pass its checks; `reason` says which. An original that is there stays archived |
| `podcast title replaced by a general one` | The publisher's title cannot be told apart from a private feed value |
| `audio not downloaded`, `feed not read` | A download or poll failed and is retried; `reason` names the category |
| `verification ended`, `scheduled verification interrupted` | The result of a requested check, or a scheduled check that ended early and goes on later |
| `a file could not be verified` | A check ended without a result about this file, for example because its folder could not be opened. `podcast` and `kind` say where it belongs. The other files are verified all the same |
| `a podcast folder could not be listed completely` | Something was changing in the folder, for example because files were copied into it, or it could not be opened. The podcast stays as it is, and PodCairn lists the folder again |
| `a folder of the archive is missing or has another owner or other permissions`, `a folder that belongs to every archive is missing` | PodCairn does not start, or the restore stops. `path` names the folder and `action` says what to do |
| `private values could not be compared` | A read from temporary storage failed while a file or text was checked. That check has no result and is repeated |
| `backup not completed` | No new backup was recorded; `meaning` says why |
| `a backup did not complete, but its copy may be there` | The last step failed after the copy had got its name, `folder`. The backup counts as failed. The next complete backup verifies this copy like every older one |
| `older backup copy not removed` | `folder` is the present name of the copy and `reason` says why. The other older copies are removed all the same |
| `backup written and verified, but older copies are left over` | The new backup is complete. The lines before this one say which older copies stay |
| `a scheduled backup can't begin yet` | The database could not be read or saved to at that moment. PodCairn tries again every 15 seconds and repeats the line once an hour. After an hour this also counts as a failed backup for notifications |
| `the unfinished backup copy was not removed` | A failed or stopped backup left the named `folder`, for example because it holds files that the backup did not write; see [catalogue backups](guides/backup-and-restore.md#catalogue-backups) |
| `a transfer was too slow and was stopped` | A publisher's server sent less than the [lowest average speed](guides/ingestion.md#acquisition-and-interface-limits); the download is tried again |
| `a file or folder has another name now` | PodCairn renames what it removes from a backup or report folder first. This entry could not be removed and could not get its name back. `present` is its name now, and `from PodCairn` says whether PodCairn made it |
| `an incomplete file was not removed` | A report that failed is left as `file`. It is not complete, and you can delete it |
| `a file that PodCairn did not write has the name of its output`, `a folder that PodCairn did not write has the name of a backup copy` | Something else took the place of a finished file or copy in that moment. PodCairn leaves it alone |
| `results of file checks not stored` | The database could not save them; PodCairn tries again by itself |
| `a program fault was caught` | A fault in PodCairn. `during` and `place` say where. While a file or feed was checked, only that is held back; otherwise PodCairn may stop so that the next start can finish the work. Please report it with this line |
| `older backup copies kept` | How many older copies stay because they are unfinished or could not be verified. `folders` names up to 16 unfinished ones; see [catalogue backups](guides/backup-and-restore.md#catalogue-backups) |

Repeated refusals from outside are logged at most once a minute per reason, and
withheld items once a day per podcast. That a private feed was not prepared completely
is also logged once a day for each reason.

## Headless management

Headless mode exposes no listener. With the writer stopped, use the same
bound config and media roots, numeric service UID/GID and permission profile for local management via `podcairn manage` with bounded
JSON on protected stdin. Set `MANAGEMENT_MODE=headless` explicitly for each
invocation, even if the archive was previously run headlessly. Use the same
root paths and binding, required external repair/backup inputs and compatible
local preference overrides. Omit listener/authentication settings for this
operation, especially `AUTH_PASSWORD` (which conflicts with headless mode).
Local filesystem access is the authorization boundary; a running writer causes
refusal. For example, with the appropriate roots and service identity:

```bash
printf '%s\n' '{"action":"list"}' | MANAGEMENT_MODE=headless podcairn manage
```

`list` and `show` include a conservative `next_action_kind` and human-readable
`next_action` projection from the same checked integrity, retry and deletion
state shown on **Problems**. These fields are review guidance only; they grant
no operation and do not bypass the command's current eligibility checks.
After restore, use the canonical review checklist on **Problems** before
resuming policies; a projected next action never clears restored holds or
authorizes resumption. A pending restore transaction marker continues to block
normal startup.

Management mode is external bootstrap, not a saved local preference.
General actions are `list`, `show`, `add`, `refresh`, `verify`, `pause`, `resume`,
`unsubscribe`, `resubscribe`, `date`,
`filter-add`, `filter-remove`, `reconcile-preview`, `reconcile-confirm`,
`reconcile-companions`, `rotate`, `new` and `export`. Use `archive`
(the opaque ID from list), `locator`, `date` (YYYY-MM-DD or empty), `pattern`
or opaque `rule` ID (from `show` → `rule_ids`) as applicable. To retire a
subscription, send `{"action":"unsubscribe","archive":"ARCHIVE_ID"}` with the
opaque archive ID returned by `list`; this stops acquisition but preserves all
retained files and metadata. `{"action":"resubscribe","archive":"ARCHIVE_ID"}`
reactivates a retired subscription and resumes acquisition. Neither action
authorizes deletion. `reconcile-confirm`, `reconcile-companions`, `rotate`, `new`, and `export`
require `confirm: true`. Supply private locators from protected stdin, not shell
history or arguments. For source rotation or publisher identity reconciliation,
first submit `reconcile-preview` with the archive ID and optional prospective
`locator`. It validates the feed and returns counts, one bounded page of opaque
choices, a `next` cursor and a `confirmation_token`. Preview subsequent pages
with `after`. Submit `reconcile-confirm` (or `rotate`) with the same archive and
locator, `confirmation_token` set to the preview's confirmation token, and `confirm: true`.
The default `reconciliation_mode` is `apply` (unambiguous proposed mappings only); use
`distinct` with an opaque choice in `episode`, or `distinct-all` for eligible
unresolved distinct acquisitions. Recompute the preview after any stale
confirmation. Paused archives remain paused. No confirmation downloads audio
merely to prove a mapping. `reconcile-companions` with `confirm: true` releases
currently deferred companion declarations for ordinary bounded acquisition
under the exclusive stopped-writer lock. See [ingestion](guides/ingestion.md#publisher-feed-changes-and-source-rotation).
`MANAGEMENT_MODE=headless podcairn manage import` reads OPML from stdin
under the same stopped-writer admission rules;
confirmed export writes credential-bearing OPML to stdout and must be
redirected to a private destination. A failed new subscription may leave the
old one paused; inspect its state before resuming it. Private archive RSS
is optional and remains disabled until deliberately enabled. `show` returns up to 100 episode entries and, when more
exist, a `next` cursor; pass it as `after` in a subsequent `show` for the same
archive. The podcast page displays up to 100 episodes per page,
with **Older episodes**, **Newer episodes** and **Newest episodes** navigation as
applicable. It shows the number of episodes on this page and the total archive episode count,
not an absolute row rank.

![End of a long episode list and podcast settings (synthetic browser capture)](screenshots/episode-pagination.png)

For trusted network recovery in headless mode, first use the explicit private
settings listing (protect its output):

```bash
printf '%s\n' '{"action":"network-list"}' | MANAGEMENT_MODE=headless podcairn manage
```

The result includes `revision`, `review_required` and `rules`. With the writer
stopped and the same explicit headless bootstrap, submit a bounded JSON
object on protected stdin. Use `network-add`, `network-edit`, `network-remove`
or `network-review`, the current `network_revision` from the listing, and
`confirm: true`. `network-add` and `network-edit` take `network_rule` with
`name`, `cidr`, `hostname`, `ports`, `enabled`; `ports` is a text such as `"8443"` or
`"443,8443"`; editing additionally requires
its opaque `id` from the listing. Removal takes `network_rule` containing only
that `id`. Review has no rule object. An enabled wider CIDR or hostname-less
rule (including any such enabled rule in a restored policy) also requires
`acknowledge_broad_trust: true`. A stale revision must be refreshed and the
new state reviewed before retrying. Network settings actions do not scan or
modify media or contact publishers; a pending SQLite journal must be resolved
by normal writer recovery first. These actions share the browser policy,
validation, and confirmation requirements. Never edit SQLite manually. Never mix
SQLite database and journal files from different copies or generations; use
the [supported backup and recovery procedure](guides/backup-and-restore.md#complete-backup).

For a published version use an immutable verified image digest, not a moving tag.

## Exploring episodes and problems

Open **Episodes** from the management navigation, or **Search and filter** on a
podcast page for that podcast alone. Search spans safely presentable titles, publishers,
authors and descriptions, including withdrawn history and retained retired
subscriptions. Protected text is excluded from search and sorting. Combine date,
acquisition, integrity, companion, hold, subscription and recorded RSS
eligibility filters. Dates are inclusive; undated entries are excluded only
when a date filter is set. Sort by date, title, recorded audio size or integrity.
The complete matching count is computed in bounded catalogue pages; 50 results
are displayed at a time. Opening an episode and returning retains the filters.
A concurrent catalogue write can invalidate a read: return to the first page
and retry. Each page is a new observation, not a frozen search across requests.

**Problems** says in one sentence each what is wrong, first what needs you and
then what PodCairn settles by itself, with the action that fits. Kinds of
problem without a finding are listed in a fold. It summarizes current recorded evidence across subscriptions,
including refresh retry, recovery, missing/damaged audio, companion issues and
stale or unchecked verification. Counts have different units and may overlap;
never add them as a total number of affected episodes. Pausing or retiring an
archive is not itself a fault. Last successful refresh and failure observations
are process-local; persisted retry evidence remains after restart. Use the
linked archive/episode views and existing verification or repair actions.
Resolved observations cease appearing once their underlying evidence clears.
Each podcast is read at one moment, but not all of them at the same one, so the
page also loads while downloads and checks keep changing the catalogue.
Neither **Problems** nor **Episodes** scans or hashes the filesystem.

### What the publisher no longer has

If the publisher's server says that a cover or an extra doesn't exist (HTTP 404 or 410),
there is nothing for you to do. **Problems** lists
these in a section of their own, **Not available from the publisher**, without counting
them beside **Problems**, and no notification is sent. PodCairn keeps asking for them, and
the podcast still says that some extras are missing. If the server refuses access instead,
that is an ordinary problem. It stays one until a day has passed without a refusal, whatever
else the server answers meanwhile.

An episode whose recording still doesn't exist after an hour of attempts stands under
**Needs you**, because the audio is what the archive is for. Until then it only counts as
waiting, since publishers often announce an episode a little too early. **Try again** asks
for it with a look at the feed, as soon as the feed can be read and the server allows it.
With that, or if you press **Acknowledge**, it moves to **Not available from the publisher**
as well, for as long as the server gives that answer. After another one it stands under
**Acknowledged** until the server says the same again. **Undo** brings it back. If the server
refuses access to it later, that is raised again. While a feed can't be read, PodCairn
doesn't ask for its recordings.

PodCairn keeps asking for a missing recording by itself, wherever it is listed, and goes on
with the other episodes meanwhile. It asks again after as long as the download has been
failing, between a minute and six hours, and once a day when the server has given no other
answer for a week. A server that asks for fewer requests or reports that it is overloaded
still makes the whole podcast wait.

### Acknowledge a problem

Some problems stay, for example an extra that the publisher's server refuses.
**Acknowledge** keeps such a problem on the page, under **Acknowledged**, but it no
longer counts beside **Problems**, on the podcast list or for notifications, so that a
new and more serious one stands out. It covers exactly what the page showed: these
episodes or files, with this cause. Another episode, or another cause for the same
one, is raised again. A download that keeps failing stays acknowledged even if the server
answers each attempt differently; only refused access, or an address that PodCairn may
not use, is raised again. For extras, it covers the same kind of extra of the same episode,
because some feeds change the addresses at every check. If something changed since the
page was shown, nothing is acknowledged and you see the current state first. **Undo**
takes back exactly what its line showed, with the same precaution. When a problem is
solved, its acknowledgement ends, so it is raised again if it returns. A new address or
login of the podcast changes nothing about episodes and extras that you acknowledged. If the
feed itself is refused after that, you hear about it again, because you have just changed it,
and at a new address the cover counts as new, too.

Acknowledging changes nothing else: PodCairn keeps trying, verifies as before, and
the podcast does not count as completely archived. Decisions that wait for you, held
podcasts and interrupted deletions can't be acknowledged.

### Ready to leave?

Before you give up a subscription, open **Ready to leave?** in the settings of the
podcast and press **Check now**. PodCairn reads the whole feed once more, even if it has not
changed, and compares it with the archive. It says **Everything is here** only if a read
within the last hour proves it: every episode that the feed lists is archived and
verified, and so are the cover and the extras. Otherwise it lists what is
missing or uncertain, such as episodes that are not downloaded yet, are held back,
damaged or due for verification, or a page of the feed that failed. Episodes that your
filters skip are listed separately.

The check knows only what the feed lists. Many feeds list just their newest episodes.
The page therefore shows how many episodes the feed lists and from which date on;
compare that with what you know about the podcast.

Open an **episode** to inspect its local identity, recorded audio and digest
provenance, acquisition and verification states, publisher description and
associated assets. **Original file** says what the last recorded check found,
not that the file was looked at just now. Current declarations, retained versions and historical
versions are distinguished, with up to 20 asset records per page and further
asset pages when necessary. Only qualified safe note text is displayed; original bytes remain unchanged and
private links and active markup are not rendered. A zero material count means
no matching catalogue record, not proof that the upstream or embedded material
was absent. Recorded RSS eligibility is not a guarantee of live distribution;
consumer access continues to require the existing resource proofs.

## Acquisition activity and storage

![Activity page (synthetic browser capture)](screenshots/activity.png)

**Activity** combines scheduler observations, bounded recent outcomes and
management jobs with paged catalogue pending, held and retry counts. It does
not start acquisition. Running work refreshes every five seconds and the counts per podcast every 20 seconds while
visible. No JavaScript is needed for manual
reload. Times and recent outcomes describe the current process; persisted
retry evidence may survive restart. A scheduled tick is not an ETA for a
particular archive. A feed refresh can succeed while audio or companion
acquisition remains incomplete. Response bytes and average receipt rates are
observations, not publication evidence. Declared HTTP lengths and percentages
are advisory; absent or inconsistent lengths remain indeterminate. Repair
job details remain bound to their management session.

![Storage page with disk space and totals (synthetic browser capture)](screenshots/archive-storage.png)

**Storage** separates logical catalogue ownership (including protected audio,
retained companion versions and archive artwork) from physical allocations.
Shared companion records are counted once, not once per declaration. Missing
or damaged retained objects still contribute their recorded sizes. Sort the
paged archive totals by audio, retained bytes, companions or archived episode
count. Live root capacity is sampled via retained directory descriptors; the
same device is displayed only once. Outstanding device allowances and the
admission floor reduce approximate headroom, which is not a reservation.
Durable intent allowances are shown separately and may overlap the live ledger.
Catalogue file length and allocated blocks include present journal files and
BLOBs already represented in logical totals, so do not sum these figures.
Temporary, recovery, foreign and total physical archive allocations are not
measured separately; available filesystem capacity already reflects them.
Neither view walks the archive tree or changes admission, deletion or repair
policy. Concurrent catalogue changes may require a reload.

## OPML

Import subscriptions from another podcast app:
1. Export OPML from your current app
2. Open **Add podcast** on the Podcasts page and upload the file under **Import from another app**

Export upstream subscriptions deliberately using **Export subscriptions (OPML)** in
**Menu**, an authenticated CSRF-protected POST form. The file
contains original subscription locators, which may include private credentials;
protect the download. Separately, **Settings → Private RSS** exports local
archive RSS addresses without consumer grant secrets. Neither export is a
catalogue backup. Native exports assemble a complete consistent snapshot,
using private anonymous staging if needed. They retain the single expensive-operation
admission slot and the transmission idle deadline, but do not inherit the short
management-page assembly deadline. Disconnect or service shutdown cancels assembly.
Native exports capture exact outline and private disclosure evidence in bounded
read sections, yielding catalogue admission between sections. The separately
admitted export queues for a read section without extending ordinary foreground
wait budgets. Anonymous snapshot staging, label qualification and XML formatting
occur outside the catalogue lock.
A potentially export-relevant commit during capture invalidates that attempt:
the export retries from the beginning, never combines generations or transmits
an incomplete snapshot. Proven maintenance-only changes (poll timestamps,
validators, verification status/times and scheduler retry records) do not discard
progress. All unclassified changes still invalidate the capture. If relevant
state keeps changing, three failed attempts return a temporary busy result;
retry after activity settles. Individual database queries and actual disk and
memory admission can still constrain progress. These bounds do not impose an
aggregate subscription or export size limit.

## Offline snapshot inventory comparison

An operator can compare a retained media root with one exact catalogue snapshot
without adopting files or changing archive state. Mount both the media root and
the snapshot namespace read-only, then write the private JSON Lines report to a
separate, service-owned directory on a separate mount:

```sh
podcairn inventory-report /backup/catalogue/snapshot-ID /mnt/archive-media /mnt/report/inventory.jsonl
```

With the read-only container image, stop the writer, use the
[user that owns the archive](guides/installation.md#before-the-first-start) and
mount the inputs read-only and the report directory writable:

```bash
docker run --rm --user 12345:12345 --read-only --network none --cap-drop ALL --security-opt no-new-privileges \
  --mount type=bind,src=/path/to/private-backup,dst=/backup,readonly \
  --mount type=bind,src=/path/to/media,dst=/mnt/archive-media,readonly \
  --mount type=bind,src=/path/to/private-report,dst=/mnt/report \
  "$image" inventory-report /backup/catalogue/snapshot-ID /mnt/archive-media /mnt/report/inventory.jsonl
```

The comparison keeps bounded, anonymous SQLite scratch indexes on disk. They
use `SQLITE_TMPDIR` when set and otherwise the report directory, so the image
needs no `/tmp` mount. Scratch files are deleted as they are created and never
appear in the report directory listing.

The command verifies the snapshot manifest and archive identity, takes shared
read locks, and requires the snapshot parent and actual candidate to share a
read-only namespace. The media mount must also be read-only. It hashes
only files claimed by the snapshot; unknown paths are reported from checked
metadata without reading their contents. A stable individually unreadable
expected regular file has unknown byte evidence, not an invented digest.
Byte matches and namespace ownership are separate: missing required
directories or incorrect directory ownership/mode are reported, even when
retained file bytes match. Unsafe or incomplete traversal publishes no
report. The report gets its name only when it is complete, and a file that already has that
name is not replaced. On a filesystem without files that have no name yet, the report is called
`….partial` until it is complete, and an interrupted command can leave that file behind. A
filesystem that can't rename without the risk of replacing a file either, such as NFS, is
refused before anything is written; an empty file `….check` then stays, because it can't be
removed safely there. While a file has one of these two names, the command doesn't use it and
stops; look whether you still need it, or give the report another name. If a file stays after a
failure, the command names it and says whether it is complete. A file that has the name of the
report already is never replaced, and the command says that it is there. Protect the output as archive
metadata. This comparison is evidence for operator review and does not repair or certify the
mounted filesystem.

## Filtering episodes

Both filters are managed per-podcast via the podcast detail page in the web UI.

### Download after (date filter)

Exclude episodes with a known publication date strictly before the selected date (UTC). Episodes on that date and undated episodes are not excluded by the date filter alone. Older episodes are recorded in the index but not downloaded.

### Skip patterns (regex filter)

Regex filters matched against episode title and description. Matching episodes are recorded but not downloaded. Useful for filtering rebroadcasts, "best of" compilations, or ad-only episodes.

Example patterns:
- `(?i)best\s+of` -- skip "Best Of" episodes (case-insensitive)
- `(?i)rebroadcast` -- skip rebroadcasts
- `(?i)ad\s*break` -- skip ad break episodes

### Preview before applying filters

Open **Filters** and then **Preview a change first** on the podcast page. Select a date
change and/or add, remove or replace a skip pattern. The preview evaluates the
combined rules against known catalogue observations without fetching the feed,
queuing downloads or changing settings. It counts exclusions and shows paged
examples, including separately retained and not-retained episodes. Protected
metadata is not exposed or tested through the preview; if it could change the
result, the count is marked unknown. Newly published or changed upstream
items may produce different results on subsequent refreshes.

Apply explicitly to save the proposed settings. Proposals expire after ten
minutes, are private to the current session, and must be repeated if settings
change before application. Existing archive files are not removed by filters.
If the catalogue changes during evaluation, retry rather than relying on a
partial result.

## Subscription lifecycle and acquisition

Pause is reversible, survives a restart and is accepted at any time. During a
download the page shows **Pausing after this episode**: the current episode is
finished and kept, and nothing more is downloaded after it. **Stop now** pauses
and drops the download in progress with its partial file; Resume fetches that
episode again. Unsubscribe, like Pause, lets the current episode finish. It stops acquisition, retains all media and
metadata, and moves the subscription to **Unsubscribed, files kept**. Resubscribe
explicitly restores it. **Export subscriptions (OPML)** under **Menu**
exports private subscription URLs; store the file securely. OPML export contains
current subscriptions (including paused ones); a full catalogue backup retains unsubscribed archives. Do not
downgrade to an earlier writer that cannot recognize retirement.

An explicitly confirmed, retired empty subscription can be removed from the
catalogue if its folder is empty and it has no path claims, held state,
acquisition or repair intents. The directory and reserved name are retained;
no filesystem objects are deleted.

Either an active or an unsubscribed archive can be
deleted explicitly. Direct deletion of an active subscription commits retirement
and the deletion plan together. The confirmation binds the current generation
and owned episode count. Before unlinking anything, PodCairn records a durable
plan for exact claimed files,
directory and inode identities, sizes and expected digests. It checks the
namespace, verifies each selected file's digest and exact identity, and
rechecks its open inode and directory evidence immediately before unlinking.
The worker records the exact bounded batch as unlinking before mutation and
synchronizes the directory before recording removal. An interrupted batch
resumes using the original durable authorization. Previously approved work can
resume in bounded file-count and byte-count passes after restart. A single
scoped in-process deletion worker handles preflight, held proof and substantial
approved work separately from ordinary feed polling and acquisition. Small,
already approved continuations (at most one file-count pass and 4 MiB of
recorded bytes across the original journal) may complete in the ordinary
coordinator turn. This scheduling choice never rejects a larger archive.
Other eligible archives and queued work remain schedulable. Catalogue reads
are paged where practical. The worker
can wait for catalogue admission without extending the foreground wait budget;
shutdown joins the worker after the current catalogue holder releases admission. The atomic
approval and final catalogue cleanup can still temporarily contend with other
catalogue work. Complete namespace proof is required for each mutation pass;
no cached proof of a child namespace is trusted across passes. Thus very large
archives still require repeated scans, real I/O and time, rather than a fixed
aggregate limit. Preflight is cancellable on service shutdown. Unknown files,
aliases, changed identities or
unresolved intents block deletion; unknown contents are never recursively
removed. A file that is already gone, or a reserved name that never got a file, counts
as removed. Native approved deletion journals are rechecked automatically when
their original namespace and remaining exact evidence can be established.
A changed or copied identity does not authorize removal.
After all owned files are removed, PodCairn removes the verified empty
podcast directory (never recursively), synchronizes the media root, and
releases its name reservation. A new subscription can reuse that name.
Deletion journals of a complete restore are held, never automatically replayed on a clone.
A catalogue-only restore ends a confirmed deletion without removing files; what is still
there stays as unknown files.
Artwork without recorded digest evidence blocks deletion.

Fresh archives use catalogue schema 40. The previous schema 39 is
[upgraded at the first start](guides/installation.md#updating); which schemas a release
covers is a [fixed rule](guides/installation.md#older-archives). PodCairn first
writes a verified copy of the old catalogue, then changes it in one transaction
under both exclusive archive locks, and keeps the change only if every existing
record is still the same. Startup refuses all other schemas, older or newer, rather
than converting or resetting them. Do not use a different writer to change a
refused catalogue. Retain the original archive and its backups.
A database-only migration backup is not a complete archive backup.

Offline clone planning and confirmation independently verify the full backup;
allow time for both scans and stop the command with SIGINT or SIGTERM if
necessary. Per-object/network budgets remain in force. Stable unknown staging
entries are retained as scoped reservations; recovery neither adopts nor
removes them. Foreign basenames outside the portable naming domain (including
invalid UTF-8) are counted as opaque, non-openable evidence identified by their
exact byte digest. They do not block unrelated archive work; a matching valid
episode stem still prevents conflicting publication, and any unknown occupant
prevents whole-folder deletion. A stable complete inventory releases obsolete
reservations after external removal. An incomplete directory scan preserves
prior reservations; exact journal checks remain mandatory and the affected
folder cannot authorize work without a complete namespace check. The reserved
recovery directory is left untouched. Full offline tree backup requires
representable names; a refused backup does not modify or omit foreign bytes.
Retain independent verified backups of both roots. Never blindly replace a
catalogue with an older copy after new writes or mix SQLite databases and
journals from different points in time. See [complete backup](guides/backup-and-restore.md#complete-backup) for the supported recovery boundary.

Adding or refreshing a feed schedules acquisition promptly. The native
coordinator drains eligible backlogs in fair bounded passes, continues pending
work at one-minute intervals, and backs off failed podcasts without overlapping
acquisition turns or same-archive writes. Feed polling still uses `POLL_INTERVAL` or the podcast's own interval. The RSS enclosure size is advisory
when an independently framed HTTP response is complete; discrepancies are
logged, and incomplete transport, caps, identity conflicts and media validation
still cause refusal. Artwork uses bounded safe local reencoding and no-clobber
publication from private staging. An interrupted or occupied artwork path is
held, not adopted or overwritten.

## Bulk actions and local labels

Use **Select several** on the Podcasts page to select explicit subscriptions across pages, including
when filtering by a local label. Changing pages or filters does not select or
remove subscriptions implicitly. Preview refresh, verify, pause or resume,
then confirm the eligible targets. The scheduler retains its existing admission
and deduplication rules; each target reports its own outcome, including stale
or ineligible subscriptions and queue refusals. Refresh admission is not a
successful download. Verification examines current retained evidence; pause and
resume explicitly set the requested state rather than toggle it. **Add all podcasts
of this filter** selects everything the current filter shows, up to the limit. No bulk deletion,
repair approval or other destructive operation is offered. A batch is limited to
200 targets, independently of the configurable scheduler queue capacity.
Selections and results are private to the
management session, bounded to 16 sessions and expire ten minutes after the last selection or action change, or on process
restart. Re-select refused targets after reviewing outcomes.

**Turn on private RSS** enables the private feed of each selected podcast and
creates one new credential for it: a username with a generated password, or a
private access URL. A client name and a username can be given for all of them;
every podcast still gets its own password. The new credentials are shown once,
in the answer to the confirmation, and are not kept with the selection. Existing
credentials stay valid. Private RSS must already be enabled globally.

**Approve restored RSS logins** lets every waiting credential of the
selected podcasts work again after a move or copied restore. A backup may
predate a later rotation or revocation, so approve in bulk only if you still
trust all of them; otherwise review them on each podcast's Private RSS page.

Use **Labels** in the **More** menu of a podcast to change its assignments, and
**Edit label names** there to create, rename or remove private groups. Names are trimmed, valid UTF-8, at most
64 Unicode code points and 256 bytes; control and format characters are rejected.
Uniqueness uses Unicode lowercase, not locale-dependent or canonical Unicode
normalization. A maximum of 128 labels and 32 assignments per subscription is
supported. Concurrent assignment edits must be reviewed and retried. Removing a
label removes its assignments only. Labels filter **Podcasts**,
**Episodes**, **Problems** and **Select several**, including an unlabelled filter. They are
included in private physical and logical backups and removed from assignments
when an archive is deleted. They never alter publisher metadata, acquisition
policy, archive paths or consumer RSS/OPML. Do not put credentials in labels.

## Administrator notifications

![Notification settings (synthetic browser capture)](screenshots/notifications.png)

Open **Settings → Notifications**. Delivery is disabled by default;
select one receiver and save the exact HTTPS endpoint with explicit approval.
Gotify accepts a full `/message` endpoint and an application token in
`X-Gotify-Key`; ntfy accepts a complete topic URL with optional bearer token;
a generic webhook receives a [JSON POST](#webhook-fields).
Use dedicated receiver credentials. Do not put credentials in the URL.
Private destinations also require the existing trusted network authorization.
Redirects are refused; attempts use fresh checked DNS and TLS admission.

The native worker observes recorded actionable problems separately from archive
work. Known identity conflicts and integrity damage can open incidents directly;
transient acquisition failures require at least two recorded attempts and an
hour of impairment. Explicit authorization or network-policy rejection can
open immediately. Feed, audio, artwork and companion failures are evaluated
separately, using current source and selection evidence. Affected counts are
bounded counts of recorded evidence, not necessarily distinct episodes. Ordinary successes, routine polls and intentionally paused
acquisition do not generate alerts. Repeated evidence is grouped by affected
archive and rule, with an opening, at most one severity escalation, and optional
recovery. Uncertain evidence stops dispatch rather than claiming recovery.
Saving other settings for the same receiver keeps what it has been told and what still
waits for it. A receiver at another address, or one that was switched off in between, is
told of every problem that is still there. So is one with another token, because a token of
Gotify stands for an application there, and one of a webhook can do so too. For ntfy, the
topic in the address alone decides.
Inspect **Problems** for current detail and act there, not in the notification.

**Decisions and quiet podcasts** is a separate setting, off by default. It
reports a decision that waits for you: a publisher replaced the audio of an
archived episode, or restored logins need your approval. It also reports a
podcast whose feed loads normally but has had no new episode for far longer than
usual: at least 45 days, four times its usual gap and one and a half times its
longest recent gap, judged from at least five dated episodes. Paused, unsubscribed
and completed podcasts are left out, and so are podcasts that were already quiet
when added. Choose one summary a day at a time and zone of your choice, sent
only when something is new, or a message as it happens, at most one per podcast
and check. An unchanged decision is reported once. Titles are included only as
far as they may be disclosed. What already counts as an archive problem
is sent as such and not repeated here.

A message says what happened, whether PodCairn goes on by itself and where to
look, for example **Episodes could not be archived**: "3 episodes could not be
archived. PodCairn keeps trying where that can help. Look at Problems." When a
problem gets worse the text says so, and **Solved** tells that nothing is left to do.

#### Webhook fields

| Field | Content |
|---|---|
| `version` | `2`. It grows when a field changes its meaning or goes away |
| `id` | The same for every attempt to deliver this message |
| `kind` | `feed`, `feed-mismatch`, `episodes`, `cover`, `extras`, `repair`, `files`, `storage`, `regular-work`, `verification`, `backup`, `decision`, `quiet`, `summary` or `test` |
| `stage` | `new`, `worse`, `solved` or `test` |
| `urgency` | `low`, `normal` or `high` |
| `title`, `text` | The same words that Gotify and ntfy show |
| `count` | How many recorded findings are affected |
| `occurred_at` | UTC time |
| `podcast` | The title, only if you switched titles on and it may be shown |
| `podcasts`, `podcast_count` | Only in the daily summary: up to 20 entries with `podcast`, `new_audio`, `restored_logins` and `quiet`, and the full number of podcasts |

**Send test notification** sends a synthetic test using the saved destination,
even if operational delivery is disabled. Save changes first. Test status is
separate from operational delivery status. Receiver acceptance does not prove
phone delivery. Attempts have a 10-second deadline; operational failures retry
with bounded backoff (up to one hour); permanent receiver rejection and rate
limiting defer the entire operational destination rather than cycling through
other incidents. Of the HTTP answers, only redirects, 401, 403, 404, 405, 407, 410
and 429 do that; any other one delays only the message concerned. A pause after 429
lasts at least as long as the receiver asks for, up to an hour. It also holds if the
problem ended or was acknowledged meanwhile, if the answer was to a test, and after a
change of other settings; only another receiver ends it early. Until it is over, no test
is sent either, and the page says when that is. After any other refusal you can send a
test without waiting for the next try.
After a backward clock correction, outstanding operational retry deadlines are durably
bounded to one hour, and the explicit test throttle to 30 seconds; prior
observations and event identities are preserved. An interrupted test is not replayed. Confirmed denied archive-work allocations are recorded before returning when
the catalogue can safely commit; the bounded requirement survives restart and
is rechecked against available headroom. A failed catalogue reservation or
unavailable catalogue can prevent recording; external monitoring is necessary.
Known owned-cover faults remain visible even for paused archives. A qualified
local verification, not merely a later feed refresh, can clear them. Ambiguous acknowledgement can result in
repeat delivery with the same event ID. There is no unbounded message queue.
Notification credentials are write-only in management; backups contain private
catalogue data and must be protected. Restoring a backup clears the notification
credential, disables delivery and requires explicit destination review before
re-enablement. Podcast titles are excluded by default; opt in only if the
receiver is authorized to receive them. External liveness, storage and backup
monitoring remain necessary, including when PodCairn cannot access its catalogue.

## Detailed reference and previous section links

<a id="features"></a>
- [Features and capabilities](../README.md#what-it-does)
<a id="license"></a>
- [Development, maintenance and licensing](../README.md#development-maintenance-and-licensing)
<a id="private-visual-verification-for-maintainers"></a>
- [Private visual verification for maintainers](../DEVELOPMENT.md#private-visual-verification)

<a id="running-the-archive-writer"></a>
- [Running the archive writer](guides/installation.md#running-the-archive-writer)
<a id="deployment-configuration"></a>
- [Deployment configuration](guides/installation.md#deployment-configuration)
<a id="docker"></a>
- [Docker](guides/installation.md#docker)
<a id="docker-compose"></a>
- [Docker Compose](guides/installation.md#docker-compose)
<a id="shared-filesystem-consumer-example"></a>
- [Shared filesystem consumer example](guides/installation.md#shared-filesystem-consumer-example)
<a id="native-openid-connect-oidc"></a>
- [Native OpenID Connect (OIDC)](guides/authentication.md#native-openid-connect-oidc)
<a id="example-authentik"></a>
- [Example: Authentik](guides/authentication.md#example-authentik)
<a id="stopped-writer-administrator-recovery"></a>
- [Stopped-writer administrator recovery](guides/authentication.md#stopped-writer-administrator-recovery)
<a id="acquisition-network-policy"></a>
- [Acquisition network policy](guides/authentication.md#acquisition-network-policy)
<a id="feed-compatibility-and-acquisition-limits"></a>
- [Feed compatibility and acquisition limits](guides/ingestion.md#feed-compatibility-and-acquisition-limits)
<a id="data-layout"></a>
- [Data layout](guides/storage.md#data-layout)
<a id="media-qualification"></a>
- [Media qualification](guides/storage.md#media-qualification)
<a id="backup-and-restore"></a>
- [Backup and restore](guides/backup-and-restore.md#backup-and-restore)
<a id="restore-to-a-different-service-identity-or-permission-profile"></a>
- [Restore to a different service identity or permission profile](guides/backup-and-restore.md#restore-to-a-different-service-identity-or-permission-profile)
<a id="optional-scheduled-catalogue-snapshots"></a>
- [Catalogue backups](guides/backup-and-restore.md#catalogue-backups)
<a id="move-to-another-installation"></a>
- [Move to another installation](guides/backup-and-restore.md#move-to-another-installation)
<a id="explicit-catalogue-only-recovery"></a>
- [Explicit catalogue-only recovery](guides/backup-and-restore.md#explicit-catalogue-only-recovery)
<a id="integrity-verification"></a>
- [Integrity verification](guides/recovery.md#integrity-verification)
<a id="controlled-repair"></a>
- [Controlled repair](guides/recovery.md#controlled-repair)
<a id="operational-recovery-and-retry-limits"></a>
- [Operational recovery and retry limits](guides/recovery.md#operational-recovery-and-retry-limits)
<a id="optional-private-archive-rss"></a>
- [Optional private archive RSS](guides/private-rss.md#optional-private-archive-rss)
