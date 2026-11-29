# podstash

A simple podcast archiver. Subscribe to RSS feeds, download episodes, and store them on disk. Media remains in ordinary files; the private catalogue is an embedded SQLite database.

## Features

- Subscribe to podcasts via RSS feed URL or OPML import
- Automatic periodic feed refresh and episode download
- Bounded MP3 tagging (title, artist, album); unqualified formats/metadata held
- Skip patterns: regex filters to skip rebroadcasts or unwanted episodes
- Server-rendered web UI for managing subscriptions
- OPML export for portability
- Structured logging via `log/slog`

## Running the archive writer

Use Linux with `openat2`, `statx` mount IDs, local ext4 or XFS, and working
file locks. Provision two distinct, non-overlapping bind mounts: `/config`
(private, mode 0700) and `/media` (media files and private transaction stage).
Stop and exclude every other writer, including older binaries which do not
honor the new locks. Explicitly initialize **empty** mounts once, as the
non-root service UID, with `MANAGEMENT_MODE=headless podstash init-archive`.
Normal startup never initializes missing state. A wrong sentinel, missing
catalogue, or pending initialization/restore is an error. The archive ID
binds both roots. Never recreate a lock or sentinel to bypass a hold.

Configuration is persisted in private `/config/config.json`; set environment
settings for explicit `init-archive` and `configure` operations. With the
writer stopped, run `podstash configure` to apply a complete management
configuration. Normal startup reads the saved settings. Paths to external
credential/TLS files must be absolute and are not automatically backed up.

Management defaults to Basic Auth and fails closed without configuration.
Create a password hash through protected stdin (no password in arguments,
environment, or source), using the same non-root UID as the service:

```bash
# In a trusted terminal; no echo, history entry or plaintext file.
read -rs password
printf '%s\n' "$password" | podstash set-password /config/auth.hash
unset password
```

Use a protected, pre-existing directory; the new hash is exclusive and mode
0600. A reset creates a new hash file and selects it at restart. Basic Auth
requires native TLS or an explicit TLS-terminating trusted proxy. Set the
proxy's exact IP and restrict network access to it. The proxy must overwrite
`Host`, `X-Forwarded-Proto: https` and the single `X-Forwarded-For` client IP;
never pass client-supplied forwarding/identity headers through. External mode
also requires the proxy to authenticate and set the single `X-Podstash-User`
header equal to the configured admin name. No wildcard proxy bind or automatic
trust. For native TLS leave `TRUSTED_PROXY_IP` unset and configure the key and
certificate. Headless mode runs the scheduler without any management listener.

| Environment variable | Default / constraint |
|---|---|
| `CONFIG_DIR` | `/config`, private configuration mount |
| `MEDIA_DIR` | `/media`, separate media mount |
| `MANAGEMENT_MODE` | `basic`; alternatively `external` or `headless` |
| `LISTEN_ADDR` | `127.0.0.1:8080` (or `PORT`); exact private/loopback bind for proxy mode |
| `PUBLIC_ORIGIN` | Required HTTPS origin, no path/query/fragment |
| `AUTH_USER` | Required single administrator name |
| `AUTH_HASH_FILE` | Absolute private hash file, required for Basic mode |
| `TRUSTED_PROXY_IP` | Exact trusted proxy IP, unset for native TLS |
| `TLS_CERT_FILE`, `TLS_KEY_FILE` | Required for native TLS |
| `POLL_INTERVAL` | `60m`, minimum `1m` |
| `DOWNLOAD_WORKERS` | `2`, range 1–2 |
| `LOG_FORMAT` | `text` or `json` |

The old `HTTP_TIMEOUT` setting is retired. Feed/cover/media deadlines are
2m/1m/60m, respectively; DNS/connect and TLS 10s, header 15s, body idle 30s.
Only HTTPS on 443 and globally reachable DNS results are allowed. Local and
special-purpose addresses, literal IPs, userinfo and downgrade redirects
are denied. Deploy independent egress filtering. No proxy environment trust.
Feed validators are used only for a durably accepted direct resource scope. Redirects strip conditionals; unknown and rotated scopes require full responses.

Bounds: 200 archive directory entries and queued jobs; 25 feed refreshes and
100 total network acquisition attempts per pass; 4 GiB transfer budget; 2 GiB per episode, 6 GiB
worst-case disk reservation and reserve floor max(2 GiB, 5% capacity). Feed
10 MiB/10,000 items, OPML 2 MiB/200 feeds, cover 5 MiB/4096 per dimension/16M
pixels, XML depth 64/field 64 KiB/locator 8 KiB, index 8 MiB/100,000 entries,
metadata 128 KiB, up to 32 regex filters of 1024 bytes each. Management headers
16 KiB, ordinary form 32 KiB, OPML multipart 2 MiB + 32 KiB; 64 connections,
16 in-flight requests, two Argon2id hash slots (64 MiB, 3 passes, 2 lanes),
finite global/client rate limits and 256 client buckets. Hashes are cached only
for a short bounded interval using process-keyed credential digests. One
expensive management view and one cover decode may run at a time. Directory
collision scans are limited to 32,768 entries and are cancellable; oversized
legacy state is held, never truncated. Index row counts, structure and
trailing data are checked before typed decoding. Metadata temporary writes
and new archive directories share the disk reservation ledger. Management forms use
short-lived authenticated session tokens and origin validation.

The scheduler does not overlap passes; manual refresh/import/add queue bounded
jobs and return status IDs. Pause and settings changes invalidate stale work.
Source rotation explicitly retains the archive; a different subscription
creates a new archive and pauses the old one. Rotation holds uncorroborated
old locators, uses generic display/tag labels to avoid old credential leakage,
and never rebinds archived files. A sticky index privacy flag suppresses
new descriptive labels if known artwork or other locator history cannot be
reconstructed, including when a refresh saves observations but fails to save
metadata. Existing paths and bytes remain unchanged.
Uncertain names and interrupted publications are held rather than adopted or
redownloaded; no archive deletion. A pending publication commits its stable claim and exact prepared inode and digest before linking. A durable cleanup intent survives interruption. Do not remove the marker or reservation to force a retry;
retain the affected archive for investigation. Portable-name aliases are held. New media is restricted to structurally
qualified MP3; complex tags and other formats are held. Structural plausibility
is not audio decode or provenance verification. Historical claims without a qualified baseline are explicitly unverified. Legacy bytes may still contain sensitive data.

## Data layout

```
/config/                      # private, never shared
  config.json
  podstash.sqlite
  writer.lock
/media/
  .podstash-private/          # never scan or expose
    archive-id
    writer.lock
    staging/
    recovery/
  example-podcast/
    2026-01-01-episode-<stable-id>.mp3
```

Use a read-only media consumer mount with the private subtree independently
masked. Do not expose migrated media until its legacy metadata and path
hazards have been separately reviewed. Legacy filenames are not renamed or
retagged. MP3 is the qualified new-media format; other formats and complex
unqualified tags remain held. Keep complete stopped backups of both mounts.

## Backup, restore and legacy clone migration

With the writer stopped, use `podstash backup /backup` into an empty private
external directory. It contains both trees, a content/alias manifest, and
`catalogue.jsonl` (versioned schema-bound JSON header, typed row records and
end count; integers lossless, BLOBs base64). Keep this entire bundle private.
`podstash restore /backup` targets distinct empty config/media mounts and
verifies the copied catalogue, logical export and physical inventory before
clearing the restore hold. In-flight intent identities remain held after
copying; no automatic rebinding. External reference files must be provisioned
separately. A failed operation preserves partial state, not an overwrite retry.

Legacy conversion is explicitly clone-only. With all writers stopped and
media scanning suspended, mount the bound legacy root at `/data` and supply
its existing `LEGACY_ROOT_ID`. Use `backup-legacy /backup`, then
`restore-legacy /backup /clone` and `restore-legacy /backup /proof` into
separate empty private directories. Mount the clone at `/data`, its
`podcasts/` child at `/media`, and a distinct empty private `/config`.
`plan-clone /backup /proof` writes a private inventory/fingerprint outside the
archive and returns its SHA-256. Inspect the plan, preserved legacy files,
and restore proof before explicitly invoking
`apply-clone /backup /proof <plan-sha256>` with headless configuration.
Changes to any fingerprinted input are refused. Recognized metadata is only
removed from the clone after backup verification; unknown files and media
remain untouched. Imported subscriptions start paused. Ambiguous rows are
held and raw rows retained. The legacy-exposure marker is not a certificate
that media is safe to share. Incomplete migration is held; do not remove
markers or use the old writer on a writable v2 tree. Retain the original
and verified backups, and recover on a separate clone.

## Docker

Build from the selected source checkout. Use the supplied non-root UID,
read-only root filesystem, dropped capabilities and no-new-privileges.
For explicitly mounted empty directories owned by the service UID:

```bash
docker build -t podstash:local .
docker run --rm --read-only --cap-drop ALL --security-opt no-new-privileges \
  --mount type=bind,src=/path/to/config,dst=/config \
  --mount type=bind,src=/path/to/media,dst=/media \
  -e MANAGEMENT_MODE=headless podstash:local init-archive
docker run --read-only --cap-drop ALL --security-opt no-new-privileges \
  --mount type=bind,src=/path/to/config,dst=/config \
  --mount type=bind,src=/path/to/media,dst=/media podstash:local
```

Headless mode exposes no listener. With the scheduler stopped, the same
mounts, saved binding and UID can be used for local management via `podstash manage`
with bounded JSON on protected stdin. Local filesystem access is the
authorization boundary; a running writer causes refusal. For example:

```bash
printf '%s\n' '{"action":"list"}' | podstash manage
```

Use a saved headless management configuration and the same two mounts.
Actions are `list`, `show`, `add`, `refresh`, `pause`, `resume`, `date`,
`filter-add`, `filter-remove`, `rotate`, `new` and `export`. Use `archive`
(the opaque ID from list), `locator`, `date` (YYYY-MM-DD or empty), `pattern`
or zero-based `index` as applicable. `rotate`, `new`, and `export` require
`confirm: true`. Supply private locators from protected stdin, not shell
history or arguments. `podstash manage import` reads OPML from stdin;
confirmed export writes credential-bearing OPML to stdout and must be
redirected to a private destination. A failed new subscription may leave the
old one paused; inspect its state before resuming it. Native RSS and media
serving are disabled.
For a published version use an immutable verified image digest, not a moving tag.

## OPML

Import subscriptions from another podcast app:
1. Export OPML from your current app
2. Open podstash, go to "Add", upload the OPML file

Export subscriptions deliberately through the authenticated CSRF-protected POST form. Full OPML includes private feed URLs/credentials; protect the download. It is not a catalogue backup.

## Filtering episodes

Both filters are managed per-podcast via the podcast detail page in the web UI.

### Download after (date filter)

Only download episodes published after a given date. Older episodes are recorded in the index but not downloaded. Useful when subscribing to a large back-catalog podcast and you only want recent episodes.

### Skip patterns (regex filter)

Regex filters matched against episode title and description. Matching episodes are recorded but not downloaded. Useful for filtering rebroadcasts, "best of" compilations, or ad-only episodes.

Example patterns:
- `(?i)best\s+of` -- skip "Best Of" episodes (case-insensitive)
- `(?i)rebroadcast` -- skip rebroadcasts
- `(?i)ad\s*break` -- skip ad break episodes

## License

MIT
