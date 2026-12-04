# PodCairn - Do not use yet, still in Beta

**Autonomous podcast archiving.**

PodCairn keeps public and premium podcast subscriptions on your own storage.
It refreshes feeds and downloads episodes automatically, retaining ordinary
media files and a private embedded SQLite catalogue. It is an archive writer,
not a podcast player or listening-progress synchronizer. No external scheduler,
database server or additional service is required for headless operation.

- RSS and OPML subscriptions, periodic downloads and date/regex filters.
- Readable podcast folders, dated episode filenames, original publisher metadata and artwork.
- Verification against recorded digests, explicit repair and deletion, and
  coherent offline backup and restore.
- Optional authenticated browser management; headless local management.

## Quick start (Docker Compose)

Linux amd64 or arm64, a kernel supporting `openat2` and `statx` mount IDs,
and local ext4 or XFS with working locks are required. The application runs as
UID/GID 65534 by default. A dedicated non-root numeric UID/GID can be selected
with Compose `user:`; provision both roots for that identity. Use two distinct directories on the intended mounted storage,
with no other writer. Do not point a fresh deployment at an old podcast archive.

The registry location for versioned releases is
[`ghcr.io/certain1989/podcairn`](https://github.com/Certain1989/PodCairn/pkgs/container/podcairn).
Choose a **published** version and its index digest from the release notes.
The example deliberately has no default tag: if no release exists yet, build
from a selected source checkout (`docker build -t podcairn:local .`) and set
`PODCAIRN_IMAGE=podcairn:local` instead. Never assume a `latest` tag exists.

On the host, for a new archive only:

```sh
sudo install -d -o 65534 -g 65534 -m 0700 config
sudo install -d -o 65534 -g 65534 -m 0700 media
```

Create `compose.yaml` in the parent directory:

```yaml
services:
  podcairn:
    image: "${PODCAIRN_IMAGE:?set a published image digest or local build}"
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

Set `PODCAIRN_IMAGE` to the actual release image reference (including its
`@sha256:…` index digest) or the local build. Check host mounts, then run
`docker compose up -d`. After first initialization, remove the
`--init-if-empty` command for strict startup. Normal startup refuses missing or
incompatible state; it never creates a replacement archive silently.

### Browser management

For interactive installations, use Basic Auth behind an existing HTTPS reverse
proxy, or [native OpenID Connect](docs/operator-guide.md#native-openid-connect-oidc)
with a trusted identity provider. Replace the headless `environment` block with the following and attach
the service to a dedicated network shared only with the trusted proxy:

```yaml
environment:
  MANAGEMENT_MODE: basic
  LISTEN_ADDR: 0.0.0.0:8080
  PUBLIC_ORIGIN: https://podcairn.example.invalid
  AUTH_USER: admin
  AUTH_PASSWORD: "${PODCAIRN_PASSWORD:?set a private password}"
  TRUSTED_PROXY_HOST: trusted-proxy
  POLL_INTERVAL: 60m
  LOG_FORMAT: json
networks: [proxy]
```

Declare the existing network at the Compose top level:

```yaml
networks:
  proxy:
    external: true
    name: podcairn-proxy
```

Replace the example origin, provide a private password (12–1024 bytes), and
give the proxy the unique alias `trusted-proxy`. The network must allow outbound
HTTPS. Configure the proxy to reach `podcairn:8080`, terminate TLS, and overwrite
`Host`, `X-Forwarded-Proto` (https) and `X-Forwarded-For` (one client IP).
Do not publish the backend port or admit untrusted containers to that network.
Preserve `Referrer-Policy: same-origin`. Docker administrators can read environment
secrets; never commit them. Native TLS, external identity and hash-file
configuration are covered in the [operator guide](docs/operator-guide.md).

Open the configured HTTPS origin, choose Add, and paste an RSS URL or import
OPML. Premium URLs can include path/query credentials. The optional conservative
metadata setting is intended for feeds whose titles might contain unusual
credentials; normal feeds do not need it. Optional [public directory lookup](docs/operator-guide.md#optional-public-directory-lookup)
can find an original RSS feed for explicit subscription confirmation. It is
disabled by default and never required to maintain existing archives.

For headless management, stop the writer and use the same configuration and
media mounts with `podcairn manage` over protected stdin. See the operator guide
for commands. Do not run a second writer against the archive.

To identify the installed version without opening the archive, run
`docker compose run --rm --no-deps podcairn --version`. The browser footer
also shows the application version. Released images use immutable numeric
version tags (for example, `1.0.0` when published), with the source revision
in OCI metadata.

## Your archive

```text
media/
  .podcairn-private/                # private; exclude from consumers
  example-podcast/
    2026-01-05-the-first-episode.mp3
    2026-01-05-the-first-episode-2.mp3
    cover.jpg
```

Only collisions get numeric suffixes; the stable episode ID stays in the
catalogue. New acquisitions preserve qualified publisher originals byte-for-byte,
including MP3, audio-only MP4, FLAC, Ogg Vorbis/Opus, PCM WAV and ADTS AAC.
Structurally qualified media with unsafe or unqualified metadata are retained
once in a private owned directory instead of being silently rewritten or exposed.
Unrecognized or malformed media are held. Publisher-declared chapter files,
transcripts, artwork and notes are retained separately with their own digest and
retry state. Default metadata filtering protects recognized credentials and URLs
on a best-effort basis; it is not a detector of arbitrary unmarked secrets.
Protect both the catalogue and any credential-bearing OPML.
Mount consumer media read-only, independently masking `.podcairn-private`.

Pause and unsubscribe retain media. Explicit permanent deletion removes verified
owned files, artwork and the empty folder; unknown files are preserved.
Verification does not alter media. Repair requires explicit confirmation, and
upstream availability is never guaranteed. Keep complete stopped backups of
both roots; an OPML export or database-only backup is not an archive backup.
Optional native catalogue snapshots use a separate private `/backup` mount;
configure their schedule and retention in authenticated Storage management.

For configuration, resource limits, upgrade/backup/restore procedures, privacy
trade-offs and recovery, see the [operator guide](docs/operator-guide.md).
For building, testing and maintaining the application, see
[Development](DEVELOPMENT.md) and [Maintenance](docs/maintenance.md).
For vulnerability reporting, see [Security](SECURITY.md).

## Licence

MIT. Derived from [Podstash by Lucas Roesler](https://github.com/lucasroesler/podstash).
See [LICENSE](LICENSE) and [third-party notices](THIRD_PARTY_NOTICES.md).
