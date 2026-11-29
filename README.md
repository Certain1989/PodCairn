# podstash

A simple podcast archiver. Subscribe to RSS feeds, download episodes, and store them on disk. No database -- all state is stored as JSON files alongside the downloaded episodes.

## Features

- Subscribe to podcasts via RSS feed URL or OPML import
- Automatic periodic feed refresh and episode download
- Bounded MP3 tagging (title, artist, album); unqualified formats/metadata held
- Skip patterns: regex filters to skip rebroadcasts or unwanted episodes
- Server-rendered web UI for managing subscriptions
- OPML export for portability
- Structured logging via `log/slog`

## Running the bounded legacy writer

Linux with `openat2`, `statx` mount IDs and working local filesystem locks is
required. Stop and exclude every other writer first, including older binaries
that do not honor the lock. Mount an explicitly provisioned archive root at
`/data`, with an existing `podcasts/` directory. The service refuses a missing
or unmounted root, symlinks, and a second writer. Existing subscriptions must
have their own valid metadata and index; a missing index is not initialized.
With the service stopped, verify the intended mounted root and run
`podstash provision-root` once as the service UID, with the same `DATA_DIR`.
Keep the returned binding in the deployment configuration as `LEGACY_ROOT_ID`.
The stable lock file holds that binding; normal startup refuses a different
or missing binding. Never re-provision a suspect mount to bypass this check.
Back up the complete stopped archive and keep legacy JSON, media and sidecars
private. This legacy format is **not** a safe shared media-server mount.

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
| `DATA_DIR` | `/data`, actual absolute mount root with `podcasts/` |
| `LEGACY_ROOT_ID` | Required 32-character binding returned by explicit provisioning |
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
Feeds are unconditionally fetched to avoid unsafe legacy validator reuse.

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
redownloaded; no archive deletion. A pending publication reserves its filename
in the index before linking, and uncertain metadata replacement leaves a
durable hold marker. Do not remove the marker or reservation to force a retry;
retain the affected archive for investigation. Portable-name aliases are held. New media is restricted to structurally
qualified MP3; complex tags and other formats are held. Structural plausibility
is not audio decode or provenance verification. Counts are recorded, unverified
claims, not archive integrity. Legacy bytes may still contain sensitive data.

## Data layout

```
$DATA_DIR/
  podcasts/
    the-daily/
      .podstash.meta.json     # podcast metadata (feed URL, title, author, skip patterns)
      .podstash.index.json    # episode index (GUIDs, download status)
      cover.jpg               # podcast cover art
      2024-03-15-episode-title.mp3
    hardcore-history/
      .podstash.meta.json
      .podstash.index.json
      cover.jpg
      2024-01-10-episode-name.mp3
```

The legacy JSON format remains unchanged in layout, with additive generation
and hold fields. Keep the entire archive protected; back it up with the writer
stopped. Never expose legacy metadata or media to another service without a
separate privacy/ownership assessment.

## Docker

Build from the selected source checkout. Run as the supplied non-root user,
with read-only root filesystem, dropped capabilities, no-new-privileges, a
bounded writable archive mount, and protected configuration/TLS mounts. For
example, headless operation with an already provisioned synthetic root:

```bash
docker build -t podstash:local .
# Verify the mount and stop all writers before provisioning.
root_id=$(docker run --rm --read-only --cap-drop ALL --security-opt no-new-privileges \
  --mount type=bind,src=/path/to/provisioned-archive,dst=/data \
  podstash:local provision-root)
docker run --read-only --cap-drop ALL --security-opt no-new-privileges \
  --mount type=bind,src=/path/to/provisioned-archive,dst=/data \
  -e MANAGEMENT_MODE=headless -e LEGACY_ROOT_ID="$root_id" podstash:local
```

Headless mode exposes no listener. With the scheduler stopped, the same
mount, binding and UID can be used for local management via `podstash manage`
with bounded JSON on protected stdin. Local filesystem access is the
authorization boundary; a running writer causes refusal. For example:

```bash
printf '%s\n' '{"action":"list"}' | podstash manage
```

Set `MANAGEMENT_MODE=headless`, `DATA_DIR` and `LEGACY_ROOT_ID` as above.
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
