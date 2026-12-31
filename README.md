<h1 align="center">
  <img src="docs/screenshots/podcairn-banner.png" width="960" alt="PodCairn — Your podcasts. Your archive. Your choice. Self-hosted podcast archiving and private RSS delivery.">
</h1>
<p align="center">
  <strong>Linux · amd64 / arm64 · Docker · <a href="LICENSE">MIT</a></strong>
</p>
<p align="center">
  <a href="#quick-start">Quick start</a> ·
  <a href="#what-it-does">Features</a> ·
  <a href="#screenshots">Screenshots</a> ·
  <a href="docs/operator-guide.md">Operator guide</a> ·
  <a href="https://github.com/Certain1989/PodCairn/releases">Releases</a>
</p>

> [!WARNING]
> **Beta for testing (2.0.0-beta.11).** This documentation describes the 2.0.0 beta (schema 40; beta 6 and beta 7 shipped schema 39), a pre-release, not the published [v1.0.0](https://github.com/Certain1989/PodCairn/releases/tag/v1.0.0) MP3-focused release. Archives of beta 6 and beta 7 are [upgraded at the first start](docs/guides/installation.md#updating); those of beta 3 to beta 5 need [one start with beta 6](docs/guides/installation.md#older-archives) first; earlier ones are refused. Keep verified backups of both roots; never initialize over existing data or entrust irreplaceable material to this beta.

<a href="docs/screenshots/catalogue.png"><img width="960" src="docs/screenshots/catalogue.png" alt="Dark PodCairn podcast list with the archive status and progress of each podcast"></a>

PodCairn keeps podcasts on **your own storage** exactly as their publishers released them, and gives your podcast app a **clean private feed** of them.

- **On your disk: the untouched originals.** Archived recordings, artwork, chapters and transcripts stay byte for byte as they were published, whatever the publisher changes or withdraws later. Healthy recordings lie in readable folders. A damaged one, or one that can't safely be handed out, is kept too, but in a private place.
- **In your app: a feed that works.** PodCairn writes the feed itself and lists only files that passed its checks. For many recordings that arrived complete but damaged, the app gets a [repaired copy](docs/guides/storage.md#repaired-copies-for-podcast-apps). It leaves out or silences what is broken, encodes nothing again and is put together during delivery, so the original doesn't change. If audio may be missing, the episode notes say how much.

Subscribe to public or premium RSS feeds; PodCairn looks for new episodes, downloads and verifies them by itself. It is an **archive writer, not a player**, and needs no external database server or scheduler.

## Quick start

**[Follow the one-page Quickstart](docs/guides/quickstart.md)**, from an empty directory to the first podcast in your app:

1. Create two directories and copy a short `compose.yaml`.
2. Run `docker compose up -d`. The image is ready to use; nothing has to be compiled.
3. Sign in, paste a feed address, and subscribe to the archived podcast in your podcast app.

You need a Linux server (amd64 or arm64) with Docker Compose and a local ext4 or XFS disk, plus HTTPS, in one of these ways:

| Your situation | Use |
| --- | --- |
| A domain, and ports 80 and 443 can be open | [Quickstart](docs/guides/quickstart.md) |
| Only at home or over a VPN, no open ports | Quickstart with the certificate from [At home or over a VPN](docs/guides/home-network.md) |
| A reverse proxy already runs | Quickstart with the [example without Caddy](docs/guides/installation.md#https-management-with-docker-compose) |
| No web interface, only archiving | [Headless Compose example](docs/guides/installation.md#docker-compose) |

To build PodCairn yourself, see [Development](DEVELOPMENT.md#build-and-run).

## What it does

| Area | Capability |
| --- | --- |
| **Acquire** | Direct RSS, OPML import, optional public feed discovery, scheduled acquisition, date and regex filters with previews, pause/resume. |
| **Preserve** | Qualified original audio bytes, embedded metadata, chapters, chapter artwork, episode/show artwork, notes and transcripts where available and supported. No transcoding or mandatory retagging. |
| **Handle publisher changes** | Stable local episode identities and paths; preview and confirm corroborated publisher mappings or distinct acquisitions, including source rotation. Preserve historical material without mandatory archive duplication. |
| **Repair for apps** | Playable copies of many damaged recordings, without encoding again and without a second file. The original stays unchanged, and can be replaced once the publisher offers a healthy version. |
| **Listen privately** | Opt-in authenticated RSS over HTTPS, enabled globally and per archive; Basic credentials or revocable private access URLs, separate from management access. |
| **Manage** | Search and filter archives, inspect episodes and associated material, local labels, bulk refresh/verify/pause/resume, activity, storage and problem views; acknowledge problems that nobody can solve, and check a podcast for completeness before its subscription ends. Light, Dark and System themes. |
| **Configure** | Built-in defaults, saved local preferences and explicit deployment overrides; configurable acquisition, interface and storage budgets. General, Resources and Storage changes take effect after restart, except how many versions of changed extras are kept. |
| **Monitor** | Optional actionable administrator alerts via webhook, Gotify or ntfy, with a test notification, bounded retries and optional recovery notices. |
| **Recover** | Digest verification, durable operation evidence, explicit repair and confirmed deletion, full stopped-writer backups, on-demand or scheduled database backups and a simple move to another machine. |
| **Deploy** | Native Linux amd64/arm64 containers, non-root, ordinary files and embedded SQLite. Headless, Basic, trusted external identity or native OIDC management; opt-in trusted private HTTPS destinations. |

## Version 1.0.0 or the 2.0.0 beta

New in the beta, compared with [v1.0.0](https://github.com/Certain1989/PodCairn/releases/tag/v1.0.0):

- Many more audio formats than MP3, and transcripts, chapters, show notes and their pictures.
- Private RSS, so that your podcast app plays from the archive.
- Help when a publisher moves a feed or changes episode IDs, OIDC sign-in, notifications and scheduled database backups.

Know before you test it:

- An archive of v1.0.0 can't be converted. Start with new directories and add the feeds again.
- Each beta opens archives of the current and the previous database version only, so [update regularly](docs/guides/installation.md#older-archives).
- It isn't a stable release. Keep separate copies of what you can't download again.

The [release notes](docs/releases/README.md) list the changes of each beta.

## Screenshots

Actual browser captures of synthetic fixtures on the 2.0.0 beta. Pending and incomplete states are intentionally represented. Open any image for the full-size view.

<table>
  <tr>
    <td width="50%"><strong>Manage a subscription</strong><br><a href="docs/screenshots/subscription-detail.png"><img src="docs/screenshots/subscription-detail.png" alt="Dark podcast page with its actions, archive status and episodes"></a><br>Inspect recorded archive status and manage acquisition.</td>
    <td width="50%"><strong>Reconcile publisher changes</strong><br><a href="docs/screenshots/reconciliation.png"><img src="docs/screenshots/reconciliation.png" alt="Dark comparison of a feed with the archive, with counts and explicit confirmation"></a><br>Review proposed mappings before changing acquisition.</td>
  </tr>
  <tr>
    <td width="50%"><strong>Resource budgets</strong><br><a href="docs/screenshots/resource-settings.png"><img src="docs/screenshots/resource-settings.png" alt="Light resource settings with the profile choice and restart status"></a><br>Review capacity settings before restarting.</td>
    <td width="50%"><strong>Administrator notifications</strong><br><a href="docs/screenshots/notifications.png"><img src="docs/screenshots/notifications.png" alt="Dark notification destination settings with Gotify selected and delivery disabled"></a><br>Configure a receiver for actionable problems.</td>
  </tr>
</table>

[**Full screenshot gallery**](docs/guides/screenshots.md) — catalogue, subscription details, pagination, activity, storage, backups, private RSS, trusted networks, directory lookup and resource settings.

## How it compares

PodCairn keeps what a publisher released, unchanged, and leaves listening to your podcast app. If you want a player in the browser, several users or synced progress, [Audiobookshelf](https://github.com/advplyr/audiobookshelf) or [PodFetch](https://github.com/SamTV12345/PodFetch) fit better.

[**Comparison**](docs/guides/comparison.md) with Podstash, Uguisu, Podcast Archiver, Audiobookshelf, PodFetch and Podgrab, including [what is different from Podstash](docs/guides/comparison.md#what-is-different-from-podstash), the project PodCairn is based on.

## How your archive is stored

`config/` and `media/` are two directories on your server. The container sees them as `/config` and `/media`, the names that the guides use.

```text
config/                     # private configuration and SQLite catalogue
  settings.sqlite
  podcairn.sqlite
  writer.lock
media/
  podcairn-private/         # protected originals, companions, operation state
    archive-id
    writer.lock
    staging/
    recovery/
  example-podcast/
    2026-01-05-the-first-episode.mp3
    2026-01-05-the-first-episode-2.mp3
    cover.jpg
```

Episode paths are human-readable, collision-safe and stable. The catalogue records identity, ownership and integrity. PodCairn retains qualified original bytes across many formats using confined FFmpeg decoding for validation only. A file that can't be decoded, or that can't safely be handed out, is still kept, but only in `podcairn-private/` and not in the private feed; [Media qualification](docs/guides/storage.md#media-qualification) says what decides that.

[Storage and supported media profiles](docs/guides/storage.md) · [Integrity and repair](docs/guides/recovery.md)

## Backups, limitations and safe operation

- Keep verified, independent backups of **both** roots and external deployment secrets. Optional scheduled catalogue snapshots (`/backup/catalogue` in the container) and OPML are not full archive backups. Use the supported [backup and restore procedures](docs/guides/backup-and-restore.md); never mix a SQLite database with a journal from a different copy or point in time. [What is tested](docs/guides/backup-and-restore.md#what-is-tested) says how restoring, moving and upgrading are tried out.
- Preserve original media and independent deployment secrets. An unavailable publisher episode cannot be reconstructed if it was never archived; verification records evidence, not a guarantee of complete health.
- Keep upstream locators, configuration, backups and private access URLs secret. Metadata filtering is best effort. Select **Careful names** when you add a sensitive feed.
- Filesystem consumers need a qualified read-only shared mount with the private subtree independently masked. Never expose `/config`, protected originals or staging.
- Notifications supplement, not replace, external liveness, storage and backup monitoring.

## Documentation

| Task | Guide |
| --- | --- |
| Get started on one page | [Quickstart](docs/guides/quickstart.md) |
| Use it at home or over a VPN, without open ports | [At home or over a VPN](docs/guides/home-network.md) |
| Install or configure | [Installation](docs/guides/installation.md) · [Resource budgets](docs/guides/installation.md#deployment-resource-budgets) |
| Update, go back to an earlier version or remove PodCairn | [Updating](docs/guides/installation.md#updating) · [Removing PodCairn](docs/guides/installation.md#removing-podcairn) |
| Authenticate, use OIDC or authorize private HTTPS | [Authentication](docs/guides/authentication.md) |
| Subscribe, understand compatibility or reconcile a changed feed | [Ingestion](docs/guides/ingestion.md) |
| Explore, manage, monitor and configure alerts | [Operator guide](docs/operator-guide.md) |
| Preserve original files and understand storage | [Storage](docs/guides/storage.md) |
| Back up or restore | [Backup and restore](docs/guides/backup-and-restore.md) |
| Verify or repair | [Recovery](docs/guides/recovery.md) |
| Serve archived episodes | [Private RSS](docs/guides/private-rss.md) |
| Compare with similar projects | [Comparison](docs/guides/comparison.md) |

## Help and bug reports

[Open an issue](https://github.com/Certain1989/PodCairn/issues) for a bug, a question or an idea. There is no promised response time. For a bug, name the version, what you did, what you expected and what happened, with the matching lines of the log.

Issues are public. Leave out feed addresses, private RSS addresses, passwords and your own domain, also in logs and screenshots. Report a security problem [privately](SECURITY.md) instead.

## Development, maintenance and licensing

PodCairn is a hobby project developed with substantial LLM-assisted implementation, testing and review. It is offered as-is; automated qualification is not a guarantee of defect-free operation, maintenance or universal client compatibility.

[Architecture and design decisions](docs/guides/architecture.md) · [Development](DEVELOPMENT.md) · [Contributor conventions](AGENTS.md) · [Maintenance](docs/maintenance.md) · [Release notes](docs/releases/README.md)

Application code is [MIT licensed](LICENSE), derived from [Podstash by Lucas Roesler](https://github.com/lucasroesler/podstash), with retained copyright and [third-party notices](THIRD_PARTY_NOTICES.md). The same license covers the documentation, the screenshots and the synthetic test files; the notices name the tools that generated test media. The development image uses a separate LGPL-2.1-or-later FFmpeg CLI for validation only. Compliant distribution requires the exact build inputs, notices and corresponding source; no GPL or nonfree decoder build is admitted. See the [decoder documentation](tools/decoder/README.md).
