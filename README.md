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
> **Beta for testing (2.0.0-beta.8).** This documentation describes the 2.0.0 beta (schema 40; beta 6 and beta 7 shipped schema 39), a pre-release, not the published [v1.0.0](https://github.com/Certain1989/PodCairn/releases/tag/v1.0.0) MP3-focused release. Archives of beta 6 and beta 7 are [upgraded at the first start](docs/guides/installation.md#updating); those of beta 3 to beta 5 need [one start with beta 6](docs/guides/installation.md#older-archives) first; earlier ones are refused. Keep verified backups of both roots; never initialize over existing data or entrust irreplaceable material to this beta.

<a href="docs/screenshots/catalogue.png"><img width="960" src="docs/screenshots/catalogue.png" alt="Dark PodCairn podcast list with the archive status and progress of each podcast"></a>

PodCairn keeps successfully archived podcasts on **your own storage**, independent of later publisher changes or withdrawals. Subscribe to public or premium RSS feeds, let the native scheduler acquire and verify available material, and use your existing compatible podcast client.

It is an **archive writer, not a player**. Use your preferred compatible podcast client. PodCairn requires no external database server or scheduler.

## What it does

| | Capability |
| --- | --- |
| **Acquire** | Direct RSS, OPML import, optional public feed discovery, scheduled acquisition, date and regex filters with previews, pause/resume. |
| **Preserve** | Qualified original audio bytes, embedded metadata, chapters, chapter artwork, episode/show artwork, notes and transcripts where available and supported. No transcoding or mandatory retagging. |
| **Handle publisher changes** | Stable local episode identities and paths; preview and confirm corroborated publisher mappings or distinct acquisitions, including source rotation. Preserve historical material without mandatory archive duplication. |
| **Listen privately** | Opt-in authenticated RSS over HTTPS, enabled globally and per archive; Basic credentials or revocable private access URLs, separate from management access. |
| **Manage** | Search and filter archives, inspect episodes and associated material, local labels, bulk refresh/verify/pause/resume, activity, storage and problem views; acknowledge problems that nobody can solve, and check a podcast for completeness before its subscription ends. Light, Dark and System themes. |
| **Configure** | Built-in defaults, saved local preferences and explicit deployment overrides; configurable acquisition, interface and storage budgets. General, Resources and Storage changes take effect after restart. |
| **Monitor** | Optional actionable administrator alerts via webhook, Gotify or ntfy, with a test notification, bounded retries and optional recovery notices. |
| **Recover** | Digest verification, durable operation evidence, explicit repair and confirmed deletion, full stopped-writer backups, on-demand or scheduled database backups and a simple move to another machine. |
| **Deploy** | Native Linux amd64/arm64 containers, non-root, ordinary files and embedded SQLite. Headless, Basic, trusted external identity or native OIDC management; opt-in trusted private HTTPS destinations. |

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

## Quick start

**New here? The one-page [Quickstart](docs/guides/quickstart.md) leads from an empty directory to the first podcast in your app.** The sections below cover the other ways to run PodCairn.

### Choose the correct version

| Version | Start here |
| --- | --- |
| Published v1.0.0 | [Release and immutable image digest](https://github.com/Certain1989/PodCairn/releases/tag/v1.0.0) · [Tagged instructions](https://github.com/Certain1989/PodCairn/blob/v1.0.0/docs/operator-guide.md) |
| 2.0.0 beta (pre-release) | Fresh archives, and [upgrades](docs/guides/installation.md#updating) from 2.0.0-beta.5 on; [installation and Compose examples](docs/guides/installation.md#docker-compose) · [Beta notes and release status](docs/releases/README.md) |

### Run a fresh headless archive with Docker Compose

Use Linux amd64 or arm64, a kernel supporting `openat2` and `statx` mount IDs, local ext4 or XFS, and working filesystem locks. Build on the native target architecture from your selected development checkout. The checked local builder fetches the pinned signed FFmpeg inputs, builds the native decoder and application image in one qualification run, and refuses to overwrite an existing image tag. See [decoder build instructions](tools/decoder/README.md#local-development):

```sh
task docker:build
```

This builds `podcairn:local-<full-source-revision>` on the matching native architecture. `task docker:init` and `task docker:run` keep development archive data under `${XDG_STATE_HOME:-$HOME/.local/state}/podcairn-dev`, outside the build context.

In a separate new deployment directory, prepare two distinct, empty bind-mount roots for the user the Compose example runs as. The user and the sharing mode are fixed at the first start; see [Before the first start](docs/guides/installation.md#before-the-first-start):

```sh
test ! -e config && test ! -L config && \
test ! -e media && test ! -L media && \
sudo install -d -o 12345 -g 12345 -m 0700 config media
```

Copy the [headless Compose example](docs/guides/installation.md#docker-compose), check the actual host mounts, then run `docker compose up -d`. Remove the initialization command after successful provisioning for strict subsequent startup. Use one exclusive writer per archive.

### Enable browser management and private RSS

Follow the [HTTPS management Compose example](docs/guides/installation.md#https-management-with-docker-compose) for a trusted reverse proxy, or the [authentication guide](docs/guides/authentication.md) for native TLS and OIDC. Do not publish an unauthenticated backend port. Headless mode opens no listener.

Open your authenticated HTTPS origin, add feeds, and enable [private RSS](docs/guides/private-rss.md) for selected archives if desired. Check your actual client's feed and resource authentication before relying on delivery.

Use [Settings](docs/guides/installation.md#deployment-configuration) to adjust polling, verification, resource budgets and storage reserves. Saved local preferences take effect on the next normal restart; explicitly supplied environment variables override and lock their corresponding preferences. Backup schedules, notification destinations, network trust and RSS grants are separate catalogue policies.

## How your archive is stored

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

Episode paths are human-readable, collision-safe and stable. The catalogue records identity, ownership and integrity. PodCairn retains qualified original bytes across many formats using confined FFmpeg decoding for validation only. Some originals are private-only and not eligible for consumer delivery.

[Storage and supported media profiles](docs/guides/storage.md) · [Integrity and repair](docs/guides/recovery.md)

## Backups, limitations and safe operation

- Keep verified, independent backups of **both** roots and external deployment secrets. Optional scheduled catalogue snapshots to `/backup/catalogue` and OPML are not full archive backups. Use the supported [backup and restore procedures](docs/guides/backup-and-restore.md); never mix a SQLite database with a journal from a different copy or point in time.
- Preserve original media and independent deployment secrets. An unavailable publisher episode cannot be reconstructed if it was never archived; verification records evidence, not a guarantee of complete health.
- Keep upstream locators, configuration, backups and private access URLs secret. Metadata filtering is best effort. Select **Careful names** when you add a sensitive feed.
- Filesystem consumers need a qualified read-only shared mount with the private subtree independently masked. Never expose `/config`, protected originals or staging.
- Notifications supplement, not replace, external liveness, storage and backup monitoring.

## Documentation

| Task | Guide |
| --- | --- |
| Get started on one page | [Quickstart](docs/guides/quickstart.md) |
| Install or configure | [Installation](docs/guides/installation.md) · [Resource budgets](docs/guides/installation.md#deployment-resource-budgets) |
| Authenticate, use OIDC or authorize private HTTPS | [Authentication](docs/guides/authentication.md) |
| Subscribe, understand compatibility or reconcile a changed feed | [Ingestion](docs/guides/ingestion.md) |
| Explore, manage, monitor and configure alerts | [Operator guide](docs/operator-guide.md) |
| Preserve original files and understand storage | [Storage](docs/guides/storage.md) |
| Back up or restore | [Backup and restore](docs/guides/backup-and-restore.md) |
| Verify or repair | [Recovery](docs/guides/recovery.md) |
| Serve archived episodes | [Private RSS](docs/guides/private-rss.md) |

## Development, maintenance and licensing

PodCairn is a hobby project developed with substantial LLM-assisted implementation, testing and review. It is offered as-is; automated qualification is not a guarantee of defect-free operation, maintenance or universal client compatibility. Use synthetic reproductions for public reports; see [security reporting](SECURITY.md).

[Architecture and design decisions](docs/guides/architecture.md) · [Development](DEVELOPMENT.md) · [Contributor conventions](AGENTS.md) · [Maintenance](docs/maintenance.md) · [Release notes](docs/releases/README.md)

Application code is [MIT licensed](LICENSE), derived from [Podstash by Lucas Roesler](https://github.com/lucasroesler/podstash), with retained copyright and [third-party notices](THIRD_PARTY_NOTICES.md). The development image uses a separate LGPL-2.1-or-later FFmpeg CLI for validation only. Compliant distribution requires the exact build inputs, notices and corresponding source; no GPL or nonfree decoder build is admitted. See the [decoder documentation](tools/decoder/README.md).
