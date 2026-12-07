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
> **Experimental development version.** The interface and features below describe the unreleased schema-28 baseline, not the published [v1.0.0](https://github.com/Certain1989/PodCairn/releases/tag/v1.0.0) MP3-focused release. There is no supported in-place conversion from earlier archives. Keep verified backups of both roots; never initialize over existing data or entrust irreplaceable material to this development build.

<a href="docs/screenshots/catalogue.png"><img width="960" src="docs/screenshots/catalogue.png" alt="Dark PodCairn catalogue showing subscriptions, integrity and associated-material observations, and acquisition controls"></a>

PodCairn keeps your podcasts on **your own storage**, even when a publisher changes or withdraws an episode. Subscribe to public or premium RSS feeds, let the native scheduler acquire and verify available material, and listen through your existing podcast client.

It is an **archive writer, not a player**. Use your preferred compatible podcast client. PodCairn requires no external database server or scheduler.

<table>
  <tr>
    <td width="50%"><strong>Preserve</strong><br>Original audio, artwork, chapters, transcripts and notes where available and supported.</td>
    <td width="50%"><strong>Automate</strong><br>Scheduled acquisition and verification, with controlled publisher identity reconciliation.</td>
  </tr>
  <tr>
    <td width="50%"><strong>Listen your way</strong><br>Opt-in authenticated RSS for your preferred compatible podcast client.</td>
    <td width="50%"><strong>Protect</strong><br>Integrity evidence, controlled recovery, backups and administrator notifications.</td>
  </tr>
</table>

## What it does

| | Capability |
| --- | --- |
| **Acquire** | Direct RSS, OPML import, optional public feed discovery, scheduled acquisition, date and regex filters with previews, pause/resume. |
| **Preserve** | Qualified original audio bytes, embedded metadata, chapters, chapter artwork, episode/show artwork, notes and transcripts where available and supported. No transcoding or mandatory retagging. |
| **Handle publisher changes** | Stable local episode identities and paths; preview and confirm corroborated publisher mappings or distinct acquisitions, including source rotation. Preserve historical material without mandatory archive duplication. |
| **Listen privately** | Opt-in authenticated RSS over HTTPS, per-archive Basic credentials or revocable private access URLs; separate management and resource authorization. |
| **Manage** | Search and filter archives, inspect episodes and associated material, local labels, bulk refresh/verify/pause/resume, activity, storage and problem views. Light, Dark and System themes. |
| **Monitor** | Optional actionable administrator alerts via webhook, Gotify or ntfy, with a test notification, bounded retries and optional recovery notices. |
| **Recover** | Digest verification, durable operation evidence, explicit repair and confirmed deletion, full stopped-writer backups and scheduled catalogue-only snapshots. |
| **Deploy** | Native Linux amd64/arm64 containers, non-root, ordinary files and embedded SQLite. Headless, Basic, trusted external identity or native OIDC management; opt-in trusted private HTTPS destinations. |

## Screenshots

Actual browser captures of synthetic fixtures; pending, incomplete and damaged states are intentionally represented. Open any image for the full-size view.

<table>
  <tr>
    <td width="50%"><strong>Explore your archive</strong><br><a href="docs/screenshots/explorer.png"><img src="docs/screenshots/explorer.png" alt="Light archive explorer with search, filters and recorded episode results"></a><br>Search known history and inspect retained material.</td>
    <td width="50%"><strong>Reconcile publisher changes</strong><br><a href="docs/screenshots/reconciliation.png"><img src="docs/screenshots/reconciliation.png" alt="Light publisher identity reconciliation preview with mapping counts and explicit confirmation"></a><br>Review proposed mappings before changing acquisition.</td>
  </tr>
  <tr>
    <td width="50%"><strong>Private RSS</strong><br><a href="docs/screenshots/private-rss.png"><img src="docs/screenshots/private-rss.png" alt="Dark private RSS settings with independent archive access and Basic Auth feed address"></a><br>Choose which archives your podcast client can access.</td>
    <td width="50%"><strong>Administrator notifications</strong><br><a href="docs/screenshots/notifications.png"><img src="docs/screenshots/notifications.png" alt="Dark notification destination settings with Gotify selected and delivery disabled"></a><br>Configure a receiver for actionable problems.</td>
  </tr>
</table>

[**Full screenshot gallery**](docs/guides/screenshots.md) — episode details, pagination, acquisition filters, problems, activity, storage, backup scheduling, trusted networks and notification testing.

## Quick start

### Choose the correct version

| Version | Start here |
| --- | --- |
| Published v1.0.0 | [Release and immutable image digest](https://github.com/Certain1989/PodCairn/releases/tag/v1.0.0) · [Tagged instructions](https://github.com/Certain1989/PodCairn/blob/v1.0.0/docs/operator-guide.md) |
| Unreleased development source | Fresh disposable archive only; [installation and Compose examples](docs/guides/installation.md#docker-compose) |

### Run a fresh headless archive with Docker Compose

Use Linux amd64 or arm64, a kernel supporting `openat2` and `statx` mount IDs, local ext4 or XFS, and working filesystem locks. Build on the native target architecture from your selected development checkout:

```sh
docker build -t podcairn:local .
```

In a separate new deployment directory, prepare two distinct, empty bind-mount roots with the default non-root UID/GID 65534:

```sh
test ! -e config && test ! -L config && \
test ! -e media && test ! -L media && \
sudo install -d -o 65534 -g 65534 -m 0700 config media
```

Copy the [headless Compose example](docs/guides/installation.md#docker-compose), check the actual host mounts, then run `docker compose up -d`. Remove the initialization command after successful provisioning for strict subsequent startup. Use one exclusive writer per archive.

### Enable browser management and private RSS

Follow the [HTTPS management Compose example](docs/guides/installation.md#docker-compose) for a trusted reverse proxy, or the [authentication guide](docs/guides/authentication.md) for native TLS and OIDC. Do not publish an unauthenticated backend port. Headless mode opens no listener.

Open your authenticated HTTPS origin, add feeds, and enable [private RSS](docs/guides/private-rss.md) for selected archives if desired. Check your actual client's feed and resource authentication before relying on delivery.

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

- Keep verified, independent backups of **both** roots. Optional scheduled catalogue snapshots to `/backup` and OPML are not full archive backups.
- Preserve original media and independent deployment secrets. An unavailable publisher episode cannot be reconstructed if it was never archived; verification records evidence, not a guarantee of complete health.
- Keep upstream locators, configuration, backups and private access URLs secret. Metadata filtering is best effort. Use conservative redaction for sensitive feeds.
- Filesystem consumers need a qualified read-only shared mount with the private subtree independently masked. Never expose `/config`, protected originals or staging.
- Notifications supplement, not replace, external liveness, storage and backup monitoring.

## Documentation

| Task | Guide |
| --- | --- |
| Install or configure | [Installation](docs/guides/installation.md) |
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
