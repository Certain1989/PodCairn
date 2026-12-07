<p align="center">
  <img src="pkg/podcairn/static/favicon.svg" width="72" alt="PodCairn logo">
</p>

<h1 align="center">PodCairn</h1>

<p align="center"><strong>Your podcasts. Your archive. Your player.</strong></p>
<p align="center">Self-hosted, autonomous podcast preservation with private RSS delivery.</p>

<p align="center">
  <a href="#quick-start">Quick start</a> ·
  <a href="#screenshots">Screenshots</a> ·
  <a href="docs/operator-guide.md">Operator guide</a> ·
  <a href="https://github.com/Certain1989/PodCairn/releases">Releases</a>
</p>

> [!WARNING]
> **Experimental / beta — not ready for irreplaceable archives.** This documentation and the screenshots describe the unreleased development version. The published v1.0.0 release has a narrower, MP3-focused archive profile and does not provide the newer features described here. The development catalogue is a fresh, incompatible baseline (schema 26). Preserve existing archives and both-root backups; there is no automatic conversion from v1.0.0. Do not initialize over an existing archive or upgrade one using these instructions.

<img width="960" src="docs/screenshots/catalogue.png" alt="Dark PodCairn catalogue with three example subscriptions, their recorded integrity and companion-material status, and refresh, verify and pause controls">

*Development interface, using synthetic archives. Unchecked and incomplete material is deliberately visible in these examples.*

PodCairn is for people who want to keep a long-lived personal collection of podcasts rather than depend on the publisher continuing to host every episode. Give it public or premium RSS subscriptions, and it periodically fetches feeds, retains original qualified media and associated publisher material on your own storage, and can make eligible archived episodes available through authenticated RSS.

It is **an archive writer, not a player**. Continue listening in a podcast client that supports the chosen feed authentication. PodCairn does not track listening progress, synchronize playback state or recommend shows. It needs no external scheduler, database server or hosted catalogue to maintain an existing archive.

## What it does

| Capability | Description |
| --- | --- |
| Autonomous acquisition | Native scheduling, direct RSS and OPML import, date and regular-expression filters with previews, pause/resume and explicit source rotation. Optional public directory lookup finds original RSS feeds for new subscriptions only. |
| Private HTTPS acquisition | Public destinations by default; explicitly reviewed, global address/hostname/port exceptions for trusted private HTTPS feeds and resources. Restored network authority requires separate review. |
| Original-first preservation | Human-readable episode folders and filenames, original qualified audio bytes including embedded tags and pictures, retained chapters, notes, artwork, transcripts and associated resources where available and supported. No mandatory transcoding or retagging. |
| Private distribution | Explicitly enabled archive RSS over HTTPS, using per-archive Basic credentials or private access URLs, with independent resource authentication and revocable/rotatable grants. Management authentication is separate. |
| Archive management | Search across known episodes, including withdrawn history; private labels, bulk actions, episode inspection, verification, activity, storage and problem views. Server-rendered interface with Light, Dark and System themes. |
| Integrity and recovery | SQLite catalogue, stable identities, digest evidence, collision-safe publication and durable operation records. Explicit repair and confirmed deletion; no automatic deletion to reclaim space. Full stopped-writer backups and optional scheduled catalogue-only snapshots. |
| Small deployment footprint | Native Linux amd64/arm64 containers, a non-root service, ordinary files and embedded SQLite. Headless mode or protected web management with Basic, trusted external identity or native OpenID Connect. |

## How your archive is stored

```text
config/
  config.json
  podcairn.sqlite
  writer.lock
media/
  podcairn-private/                 # protected originals, companions, recovery
    archive-id
    writer.lock
    staging/
    recovery/
  example-podcast/
    2026-01-05-the-first-episode.mp3
    2026-01-05-the-first-episode-2.mp3
    cover.jpg
```

The catalogue records ownership, identities, metadata, relative paths and integrity evidence. A filename is not an identity: duplicate names receive a collision suffix, and already assigned paths remain stable. External retained companion originals use privately owned files; inline publisher notes and supported inline chapters can reside in SQLite.

Media qualification is format-aware. Supported profiles include MP3, other MPEG audio, audio-only MP4, FLAC, Ogg, WAV, raw AAC and several additional formats. The [format table](docs/guides/storage.md#media-qualification) specifies the actual variants and limits. PodCairn checks structure, completeness, metadata disclosure and full audio decoding using a confined standalone FFmpeg executable. It never stores a decoded replacement.

**Preservation and exposure are different.** Some original files can be retained privately even when they cannot qualify for consumer access; for example, supported AC-3-family media are protected-only. Unknown or unqualified material may remain held or unavailable. Generated RSS uses qualified local resources and publisher semantics, not an unrestricted replay of upstream XML. When a complete response cannot be established, the service refuses it rather than silently presenting a truncated history.

## Screenshots

These are actual browser captures of the development interface at source revision [f5b36f2](https://github.com/Certain1989/PodCairn/tree/f5b36f2c1a5fe7d09ad9c1bdaaca2b9d071ee4d9), whose application code is unchanged in this documentation update. All visible archive data and artwork are synthetic test fixtures. They show a mixture of normal and deliberately incomplete archive states, not a production collection or the published v1.0.0 interface.

### Browse large archive histories

An archive's episode table displays up to 100 entries per page with navigation in both directions. The example contains pending synthetic episodes; the total is a catalogue observation, not an archive-completeness claim.

<img width="960" src="docs/screenshots/episode-pagination.png" alt="Light episode table with newer, latest and older navigation and 100 of 205 synthetic episodes">

### Understand archive storage

Recorded archive ownership and live filesystem capacity are separate observations. Retained sizes do not prove that the corresponding files are currently intact.

<img width="960" src="docs/screenshots/archive-storage.png" alt="Light archive storage view with recorded archive totals and filesystem capacity section">

### Deliver private RSS

Global distribution is disabled until explicitly enabled. Each podcast and client grant has its own controls; ordinary archive-feed OPML does not include credentials.

<img width="960" src="docs/screenshots/private-rss.png" alt="Dark private RSS settings showing global distribution enabled, archive access disabled, and Basic Auth feed address">

### Observe acquisition

Monitor scheduler and transfer observations alongside queued and completed management work. Feed refresh completion is not media acquisition completion.

<img width="960" src="docs/screenshots/activity.png" alt="Dark acquisition activity page with scheduler observations and management job results">

### Schedule catalogue snapshots

Choose the days, local time, timezone and retention for private catalogue copies, or request a snapshot manually.

<img width="960" src="docs/screenshots/catalogue-backups.png" alt="Light catalogue backups page showing disabled scheduling, recorded backup status, manual confirmation and schedule controls">

### Review trusted network settings

Private HTTPS access is opt-in. Restored rules must be reviewed before they can authorize private acquisition. See [network policy](docs/guides/authentication.md#acquisition-network-policy).

<img width="960" src="docs/screenshots/network-settings.png" alt="Light network settings page showing restored rules awaiting review and explicit confirmation controls">

## Quick start

### Choose the correct version

- **Published:** [v1.0.0 release](https://github.com/Certain1989/PodCairn/releases/tag/v1.0.0). Use its own [README](https://github.com/Certain1989/PodCairn/blob/v1.0.0/README.md) and [operator guide](https://github.com/Certain1989/PodCairn/blob/v1.0.0/docs/operator-guide.md), not the development instructions below. Its release record identifies the immutable OCI image digest.
- **Development:** build the selected source checkout locally on its native target architecture. The steps below are for disposable fresh archives with the new catalogue. A source version, successful CI run or prepared release note is not a published image.

### Run a fresh headless archive with Docker Compose

Requires Linux amd64 or arm64, a kernel with `openat2` and `statx` mount IDs, local ext4 or XFS, and working filesystem locks. Build on a matching native architecture. Use a dedicated non-root service identity, two distinct bind mounts on the intended mounted storage, and one exclusive archive writer.

From the selected development checkout:

```sh
docker build -t podcairn:local .
```

In a separate, new deployment directory, provision two **new, empty** directories for the default service UID/GID 65534. The command refuses to proceed if either name already exists:

```sh
test ! -e config && test ! -L config && \
test ! -e media && test ! -L media && \
sudo install -d -o 65534 -g 65534 -m 0700 config media
```

Create `compose.yaml`:

```yaml
services:
  podcairn:
    image: podcairn:local
    command: ["--init-if-empty"]
    restart: unless-stopped
    read_only: true
    cap_drop: [ALL]
    security_opt: [no-new-privileges:true]
    volumes:
      - type: bind
        source: ./config
        target: /config
        bind:
          create_host_path: false
      - type: bind
        source: ./media
        target: /media
        bind:
          create_host_path: false
    environment:
      MANAGEMENT_MODE: headless
      POLL_INTERVAL: 60m
      LOG_FORMAT: json
```

Check the underlying host mounts, then run `docker compose up -d`. After successful initialization, remove the `command: ["--init-if-empty"]` line for strict startup on future restarts. Never use initialization as a recovery or conversion tool. Normal startup refuses missing or incompatible archive state.

For a different service UID/GID, provision the roots accordingly and specify the numeric `user:` in Compose. The optional shared media profile has separate, bound permission requirements; see [running the archive writer](docs/guides/installation.md#running-the-archive-writer) before enabling it. For stopped-writer headless subscription management, use the protected stdin commands in the operator guide; never run two writers against the same archive.

### Enable browser management and private RSS

For interactive use, configure authenticated HTTPS management at initial provisioning, or deliberately reconfigure a stopped initialized archive. Follow the [complete Compose examples](docs/guides/installation.md#docker-compose) for a trusted TLS-terminating reverse proxy or the native TLS configuration. A Basic management password, trusted external identity or [native OpenID Connect](docs/guides/authentication.md#native-openid-connect-oidc) authorizes administration; none is a consumer RSS credential.

Do not publish an unauthenticated backend port. Protect forwarding headers, upstream credentials, management settings and archive access URLs. Headless mode has no HTTP listener, including RSS. Once management is configured, open the HTTPS origin, add feeds, and enable [private archive RSS](docs/guides/private-rss.md#optional-private-archive-rss) only for the desired subscriptions. Test the actual podcast client's feed and resource authentication before relying on it.

## Backups, limitations and safe operation

- Keep independent, verified complete backups of both roots. Catalogue-only snapshots and OPML are not full archive backups. The optional separate private `/backup` mount supports native catalogue snapshot scheduling; retain external keys, secrets and deployment configuration separately.
- A publisher may withdraw an episode before it is archived. PodCairn cannot recover material that it never obtained or that no longer exists in a verified backup. Verification is non-destructive; exact repair needs corroborated original bytes.
- Metadata filtering is best effort, not a guarantee against secrets deliberately or inadvertently placed in arbitrary publisher text or media. Use conservative redaction for sensitive feeds. Treat config, backup files, upstream OPML and private access URLs as secrets.
- For direct file consumers, use a qualified read-only shared mount with the private subtree independently masked. Never expose `/config`, protected originals or staging. Authenticated RSS does not require filesystem sharing.
- The development schema is a fresh baseline, not a conversion from earlier releases. Do not attempt an in-place migration from a refused archive. Future releases must qualify supported forward upgrades and restore paths separately.

See [backup and restore](docs/guides/backup-and-restore.md#backup-and-restore), [operational monitoring](docs/operator-guide.md#operational-monitoring), [media qualification](docs/guides/storage.md#media-qualification) and [integrity verification](docs/guides/recovery.md#integrity-verification) for details.

## Development, maintenance and licensing

PodCairn is a hobby project, developed with substantial LLM-assisted implementation, testing and review. It is offered as-is under the applicable licences; neither automated qualification nor review certifies absence of defects. No support response time, maintenance schedule or universal client compatibility is promised. Share only synthetic reproductions in public reports; see [security reporting](SECURITY.md).

- [Development](DEVELOPMENT.md) — building, tests and native qualification; [contributor conventions](AGENTS.md).
- [Maintenance and release procedure](docs/maintenance.md) — dependency monitoring, evidence and source-first publication.
- [Release notes](docs/releases/README.md) — published and unreleased changes.
- [Standalone audio validation](tools/decoder/README.md) — confined decoder and corresponding-source obligations.

Application code is [MIT licensed](LICENSE), derived from [Podstash by Lucas Roesler](https://github.com/lucasroesler/podstash), with retained copyright and [third-party notices](THIRD_PARTY_NOTICES.md). The development image includes a separately invoked LGPL-2.1-or-later FFmpeg CLI for validation only. Its exact build inputs, notices and corresponding source must accompany compliant distribution; no GPL or nonfree decoder build is admitted. See the [decoder documentation](tools/decoder/README.md) for the applicable terms and release source assets.
