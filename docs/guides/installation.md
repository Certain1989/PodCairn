# Installation and configuration

[Operator guide](../operator-guide.md) · [Project overview](../../README.md)

**Version 2.0.0 (schema 40).** For version 1.0.0, use its [tagged guide](https://github.com/Certain1989/PodCairn/blob/v1.0.0/docs/operator-guide.md).

[Before the first start](#before-the-first-start) · [Running the archive writer](#running-the-archive-writer) · [Deployment configuration](#deployment-configuration) · [Docker](#docker) · [Docker Compose](#docker-compose) · [HTTPS management with Docker Compose](#https-management-with-docker-compose) · [Shared filesystem consumer example](#shared-filesystem-consumer-example) · [Updating](#updating)

## Before the first start

> [!IMPORTANT]
> **Both directories must be on a local disk with ext4, XFS, Btrfs or ZFS (2.2 or newer).**
> PodCairn doesn't start on anything else, such as network storage (NFS, SMB/CIFS). Version 2.0.0
> doesn't start on Btrfs and ZFS either; read [what to know about them](#btrfs-and-zfs) first.

Two choices are fixed when the archive is created. Changing one later takes a
full backup and a [restore with remapping](backup-and-restore.md#restore-to-a-different-service-identity-or-permission-profile)
into empty directories.

**Which user owns the files.** The recommended choice is a user ID that nothing
else on the host uses, for example `12345:12345`, set with an explicit `user:`
line. No account with that number has to exist. Without the line the image runs as
`65534:65534` (*nobody*), which other containers may use as well and could then
reach the archive. Your own user, often `1000:1000`, also works and lets you
open the files directly, but so can every program you run.

**Who can read the files.** `MEDIA_PERMISSION_PROFILE` decides this:

| Mode | Meaning |
| --- | --- |
| `private` (default, recommended) | Only PodCairn reads the files. Podcast apps and other programs get episodes through [private RSS](private-rss.md). |
| `shared` | One additional group may read the published podcast folders, for example for a media server on the same host. See the [shared example](#shared-filesystem-consumer-example). |

For the recommended setup, create both directories empty and give them to the
chosen user before the first start:

```bash
mkdir config media
sudo chown 12345:12345 config media
sudo chmod 700 config media
```

The [Compose example](#docker-compose) below uses the same user.

<a id="btrfs-and-zfs"></a>
### Btrfs and ZFS

Both store a checksum for everything they write, and with redundancy on other disks they can mend
damage by themselves. Some things are different from ext4 and XFS:

- **Mending needs a second good copy.** On Btrfs that is the profile `raid1`, `raid1c3`, `raid1c4`
  or `raid10` for data, on ZFS a mirror or RAID-Z. Several copies on one disk (`dup`, `copies=2`)
  help against single bad places, but not when the disk fails. Without a good copy they notice the
  damage, but then refuse to read the file. PodCairn shows it under **Problems** as a file that can't be read, and
  you can [put a good one in its place](recovery.md#files-that-the-disk-refuses-to-read). Run
  `btrfs scrub` or `zpool scrub` regularly, so that damage is found while there is still a good
  copy.
- **A snapshot is no backup.** It is on the same disks and ends with them. To go back to one, stop
  PodCairn and take the config and media directory from the same moment. On ZFS that is a recursive
  snapshot (`zfs snapshot -r`) of a dataset above both. A Btrfs snapshot leaves out every
  subvolume below it: instead of its files there is only an empty folder. So one snapshot holds
  both directories only if they are in the same subvolume. Otherwise stop PodCairn, take a snapshot
  of each subvolume that one of them is in, and start it again. Only a whole subvolume can be
  snapshotted, not an ordinary folder, so note where in it the directory is. Keep the
  snapshots outside both directories, also those of tools such as snapper, which puts them into a
  folder `.snapshots` inside; on ZFS, leave `snapdir` at `hidden`. Snapshots also keep the space of
  files that were deleted since.
- **Both directories share their free space** if they are in one Btrfs or ZFS pool, even as two
  subvolumes or datasets. PodCairn counts what it has set aside for both together. After files
  were deleted, it can take a moment until the space is reported as free.
- **Leave the folders inside the media directory ordinary folders.** The media directory itself
  can be a subvolume or dataset. One inside it, in place of a podcast folder or of a folder in
  `podcairn-private`, is a boundary that files can't cross in one step. PodCairn then holds the
  podcast or doesn't start. Any other one in there, also deeper down, ends a complete backup,
  because its files never belonged to the archive. The log gives the number to
  [find it with](backup-and-restore.md#finding-a-file-by-its-number).

Only for **Btrfs**:

- Don't use the profiles `raid5` and `raid6`. The Btrfs project itself doesn't recommend them for
  production.
- Don't turn off copy-on-write, neither with the mount option `nodatacow` nor with `chattr +C`.
  That also turns off the checksums, as `nodatasum` does. Compression is fine.

Only for **ZFS**:

- The datasets of both directories need `acltype=posix`, which is not the default. Without it ZFS
  doesn't tell who else has access to a file, and PodCairn can't check that. `xattr=sa` is not
  required, but makes this faster. Set both before the first start, here for the dataset
  `tank/podcairn` and those below it:

  ```bash
  sudo zfs set acltype=posix xattr=sa tank/podcairn
  ```

  A dataset with NFSv4 access lists (`acltype=nfsv4`), as TrueNAS creates them for SMB shares,
  can't be used. Create one of its own for PodCairn.
- ZFS 2.2 or newer is needed. PodCairn reads the version from `/sys/module/zfs/version`, which
  containers can read unless that was restricted.
- Leave `checksum` on and `sync` at `standard`. With `sync=disabled`, files that PodCairn has
  already recorded as stored can be lost in a power cut.

## Running the archive writer

Use Linux with `openat2`, `statx` mount IDs, local ext4, XFS, Btrfs or ZFS, and working
file locks. Provision two distinct, non-overlapping bind mounts: `/config`
(private, mode 0700) and `/media` (media files and private transaction stage).
Stop every other program that writes to these directories. Explicitly initialize **empty** mounts once, as the
non-root service UID, with `MANAGEMENT_MODE=headless podcairn init-archive`.
Podstash data and archives of PodCairn 1.0.0 can't be converted or imported; which
beta archives can be updated is described under [older archives](#older-archives). Explicit `init-archive` refuses nonempty roots
without modification. Normal startup without arguments never initializes missing state.
For an explicitly approved first start, `--init-if-empty` provisions only when
both validated roots are empty, then starts the writer with both locks held.
Before creating state, initialization checks management settings, listener
address/port resolution and any required native TLS keypair. Actual socket
availability or external credential files can still change before startup;
a later runtime failure preserves the initialized archive rather than resetting it.
An existing valid archive starts with its saved settings overlaid by explicitly supplied deployment variables, even with the option.
A wrong sentinel, missing catalogue, nonempty unrecognized root, or pending
initialization/restore is an error, not a reason to initialize. The archive ID
binds both roots. Never recreate a lock or sentinel to bypass a hold.

The default `MEDIA_PERMISSION_PROFILE=private` requires both roots at 0700;
leave `MEDIA_READER_GID` unset (an explicitly empty value is not valid).
Published directories are 0700 and published files are 0600. To provide
read-only filesystem access to a dedicated reader group, choose `shared`
when provisioning empty roots, set `MEDIA_READER_GID` to the service's
explicit numeric primary GID, and provision `/media` at 0750. Published
directories/files are then 0750/0640. The config root, private media namespace,
and protected originals remain 0700/0600. Do not rely on supplementary groups,
setgid inheritance or extended ACLs for archive ownership. Use a dedicated
non-root service UID and GID; Compose `user: "UID:GID"` or Docker `--user`
selects that identity. Consumer filesystem mounts must be read-only and must
independently mask `podcairn-private` (e.g. a separate inaccessible mount);
never mount `/config` into consumers. Use authenticated RSS where direct
filesystem sharing is unnecessary.

The selected profile and numeric owner are bound in the catalogue at
initialization, not mutable management settings. Omitted profile/group
settings on restart use that binding; explicit conflicting settings fail.
The writer never recursively chmods/chowns existing archive files. Ordinary
restore requires the bound owner and profile; explicit remapping during restore
into separate empty roots is described in
[restore remapping](backup-and-restore.md#restore-to-a-different-service-identity-or-permission-profile).
Changing owner/profile in place is not supported.

### Deployment configuration

PodCairn supports 32 nonsecret deployment-local preferences. Explicitly saved
values live in private `/config/settings.sqlite` (local settings format 3).
Authentication, listeners, proxy/TLS, directory credentials, root paths and numeric
ownership remain explicit deployment configuration, never browser-editable settings.
Each preference resolves as built-in default, saved local value, then an explicitly
supplied environment override. Environment overrides are never saved. Both the
saved fallback and effective vector must be valid; removing an override reveals the
saved preference or the built-in default if no preference was saved. Invalid or incompatible configuration refuses admission.

Open **Settings** for General, Resources, Storage, Backups, Notifications, Network
and Private RSS. General, Resources and Storage edits are pending until restart, except
**Versions of changed extras** under Storage: that choice applies at once, and surplus
versions are deleted when the next one arrives. Locked environment values cannot be
edited or reset. Backup policy, notifications,
network rules and distribution grants are catalogue policy, not local preferences.
Byte-size preferences are shown in binary units with the exact byte count, for
example `3 GiB (3,221,225,472 bytes)`. The browser accepts the plain base
number or a value with an explicit binary (`KiB`, `MiB`, `GiB`, `TiB`) or
decimal (`kB`, `MB`, `GB`, `TB`) unit, such as `1.5 GiB` or `2 GB`, that
converts exactly to the setting's base unit; nothing is rounded, and ambiguous
units such as `3 G` are refused. Environment variables, the command line and
saved settings keep the exact base value.

Stopped-writer configuration also works without a browser or available identity
provider. List the current archive ID, revision, effective, saved and locked values:

```bash
podcairn configure list
```

To edit preferences, provide a complete JSON request over stdin, replacing the
example identity and revision with the returned values:

```bash
printf '%s\n' '{"archive_id":"EXAMPLE","revision":"EXAMPLE","values":{"POLL_INTERVAL":"2m"}}' | podcairn configure patch
```

`configure reset` takes `archive_id`, `revision` and a `fields` array of preference
names. Both operations reject stale revisions, invalid combinations, unknown fields
and locked values atomically. Use `configure backup-policy-list` and
`configure backup-policy-set` for the stopped schedule. Both use the bound
roots, service identity and compatible preference overrides. Supply all fields
in the set request: `archive_id` and `revision` returned by the list, boolean
`enabled`, integer `weekdays` bitmask 1–127 (Sunday is bit zero), integer
`minute` 0–1439 since local midnight, integer `keep` 0–3650 (zero disables the
schedule) and `zone` (an IANA timezone, not `Local`, at most 128 bytes).
Enabling requires a qualified private backup mount. The complete external bootstrap and
separate secret files must be backed up securely outside the archive. Full backups
contain verified local settings evidence; the destination uses its own defaults by
default, not the source's capacity preferences.

### Basic authentication

Management defaults to Basic Auth and fails closed without configuration.
For a straightforward container deployment, set `AUTH_USER` and `AUTH_PASSWORD`.
The password must be 12–1024 bytes without CR, LF or NUL. The process derives
an Argon2id verifier at startup using a fresh salt; neither the plaintext nor
its verifier is written to archive files, backups or logs. The environment
password is needed on every start and for backup/restore validation of this
configuration. Changing `AUTH_PASSWORD` and recreating the container changes
the password without rewriting the archive configuration. Docker/Portainer
administrators can inspect container environment variables; protect the Compose
file, environment and deployment backups. Do not commit real credentials.

Alternatively use `AUTH_HASH_FILE` for operators who prefer an external
credential verifier. Do not set both credential sources. Create the file through
protected stdin (no password in arguments or source), using the same non-root
UID as the service:

```bash
# In a trusted terminal; no echo, history entry or plaintext file.
read -rs password
printf '%s\n' "$password" | podcairn set-password /run/podcairn-secrets/auth.hash
unset password
```

Use a protected, pre-existing directory outside both archive roots, owned by
the service UID. In a container, bind-mount this separate directory writable
only while creating the verifier, then read-only for normal operation. The
new hash is exclusive and mode 0600. Set `AUTH_HASH_FILE` to the absolute
path of that file inside the service. Back up the verifier separately. A file-mode reset creates a new hash file and selects it on restart
with `AUTH_HASH_FILE`. Supply exactly one credential source on every relevant
invocation; conflicting sources are rejected. No password or derived verifier is
persisted in local preferences.
Basic Auth
requires native TLS or an explicit TLS-terminating trusted proxy. Set the
proxy's exact IP (`TRUSTED_PROXY_IP`) or a unique, trusted private-network
hostname (`TRUSTED_PROXY_HOST`), not both. A hostname is resolved by the
platform resolver (including Docker DNS) without DNS search suffixes. One
background worker refreshes the complete address set every five seconds with a
two-second lookup deadline and at most 16 private IPv4/IPv6 answers. Missing,
failed, mixed-invalid or expired results deny management access; the archive
scheduler continues. No request can select a resolver name or trigger a DNS
lookup. Trust depends on the integrity and freshness of the resolver, network
and name assignment: stale DNS or reused/spoofed addresses can undermine IP-based
trust. A successful local result expires within seven seconds of lookup start,
not a guarantee of DNS revocation within seven seconds. Do not let untrusted
containers join the proxy network or claim its alias. Restrict network access
to the proxy, even when using an explicit wildcard listener. The proxy must
overwrite
`Host`, `X-Forwarded-Proto: https` and the single `X-Forwarded-For` client IP;
never pass client-supplied forwarding/identity headers through. External mode
also requires the proxy to authenticate and set the single `X-PodCairn-User`
header equal to the configured admin name. Wildcard listening does not trust
all peers: only a socket peer matching the configured exact IP or a current
resolved address is accepted. Never publish the backend port or expose it on
untrusted networks in proxy mode. For native TLS leave both proxy settings
unset and configure the key and certificate. Headless mode runs the scheduler
without any management listener.

### Environment reference

| Environment variable | Default / constraint |
|---|---|
| `CONFIG_DIR` | `/config`, private configuration mount |
| `MEDIA_DIR` | `/media`, separate media mount |
| `MEDIA_PERMISSION_PROFILE` | `private` by default at initialization; `shared` for read-only group publication |
| `MEDIA_READER_GID` | Required explicit primary service GID when initializing `shared`; if supplied on restart, must match the binding. Unset for `private`. |
| `MANAGEMENT_MODE` | `basic`; alternatively `oidc`, `external` or `headless` |
| `LISTEN_ADDR` | `127.0.0.1:8080` (`PORT` is retired); private/loopback or explicit `0.0.0.0`/`[::]` bind for proxy mode |
| `PUBLIC_ORIGIN` | Required HTTPS origin for Basic, OIDC or external listener modes, no path/query/fragment; omit in headless mode |
| `AUTH_USER` | Required single administrator name for Basic or external mode |
| `AUTH_PASSWORD` | Runtime Basic Auth password, 12–1024 bytes; alternatively use `AUTH_HASH_FILE` |
| `AUTH_HASH_FILE` | Absolute private hash file, mutually exclusive with `AUTH_PASSWORD` |
| `TRUSTED_PROXY_IP` | Exact trusted proxy IP; mutually exclusive with hostname |
| `TRUSTED_PROXY_HOST` | Unique trusted private-network proxy hostname; mutually exclusive with IP |
| `TLS_CERT_FILE`, `TLS_KEY_FILE` | Required for native TLS |
| `OIDC_ISSUER`, `OIDC_CLIENT_ID`, `OIDC_CLIENT_SECRET_FILE`, `OIDC_ALLOWED_SUBJECT`, `OIDC_GROUP_CLAIM`, `OIDC_REQUIRED_GROUP`, `OIDC_SCOPES`, `OIDC_PROVIDER_NAME`, `OIDC_AUTO_LOGIN` | Deployment-only OIDC inputs; see [native OIDC configuration](authentication.md#native-openid-connect-oidc) for exact requirements and defaults |
| `DIRECTORY_PODCAST_INDEX_KEY_FILE`, `DIRECTORY_PODCAST_INDEX_SECRET_FILE` | Optional external private file references; supply both to enable Podcast Index lookup. See [directory lookup](../operator-guide.md#optional-public-directory-lookup). |
| `REPAIR_BACKUP_DIR` | Optional separate private native backup root for [controlled repair](recovery.md#controlled-repair) |
| `DISK_RESERVE_BYTES` | Local preference; integer bytes, default and minimum 2147483648 (2 GiB), maximum 9223372036854775807 |
| `DISK_RESERVE_PERCENT` | Local preference; default 5, integer 0–99 |
| `POLL_INTERVAL` | Local preference; Go duration, default `60m`, minimum `1m`, maximum representable signed 64-bit nanosecond duration |
| `VERIFY_INTERVAL` | Local preference; Go duration from `1h` to `8760h` (365 days), default `24h`, or literal `off` |
| `VERIFY_BYTES` | Local preference; integer bytes per scheduled pass, default 8589934592 (8 GiB), 67108864–68719476736 (64 MiB–64 GiB) |
| `VERIFY_OBJECTS` | Local preference; objects per scheduled pass, default 512, 1–4096 |
| `VERIFY_DURATION` | Local preference; Go duration per scheduled pass, default `10m`, `1m`–`30m` |
| `VERIFY_RSS_HINTS` | Local preference; `false` (default). When true, requires scheduled verification and enabled, reviewed notifications; RSS observations remain read-only and only request a checked verification turn |
| `LOG_FORMAT` | Local preference; `text` (default) or `json` |
| `DIRECTORY_APPLE` | Local preference; literal `false` (default) or `true` to enable directory lookup |

The ten local preferences above and the 22 resource budgets below form the
complete saved preference set. Explicitly empty preference values are invalid.
Omit an environment override to inherit its saved value or default. Unset
unused bootstrap inputs rather than setting empty strings: explicit empty
`CONFIG_DIR`, `MEDIA_DIR`, `MEDIA_PERMISSION_PROFILE` and `MEDIA_READER_GID`
are refused; ordinary runtime and management loading also refuse explicit
empty `MANAGEMENT_MODE`, `PUBLIC_ORIGIN`, `AUTH_USER` and `LISTEN_ADDR`.
Stopped `configure` has a separate recovery admission path that does not require
HTTP credentials. `PORT`, `DOWNLOAD_WORKERS` and `HTTP_TIMEOUT` are retired;
even an empty value for any of these names is refused.

SQLite uses anonymous scratch indexes; `SQLITE_TMPDIR` defaults to the private
configuration root when unset or empty. Leave this internal scratch location
at its default; it is not a saved preference or an additional archive storage
interface.

### Deployment resource budgets

Resource preferences are validated together and resolved before admission. Omitted
environment values use saved preferences, then defaults. Explicit empty, zero,
signed, malformed or out-of-range values are refused. Restart to apply pending
changes. Full backups preserve source settings evidence without applying the source
budgets to the destination by default.

| Variable | Default | Accepted range (inclusive) |
|---|---:|---:|
| `FEED_MAX_BYTES` | 67108864 (64 MiB) | 1048576–134217728 bytes |
| `FEED_MAX_ITEMS` | 100000 | 1–200000 |
| `FEED_MAX_WORKERS` | 1 | 1–4 |
| `ACQUISITION_MAX_EPISODE_MIB` | 2048 | 1–4096 MiB |
| `ACQUISITION_MAX_ARTWORK_KIB` | 65536 | 64–65536 KiB |
| `ACQUISITION_MAX_COMPANION_MIB` | 256 | 1–256 MiB |
| `ACQUISITION_PASS_MIB` | 4096 | 64–131072 MiB |
| `ACQUISITION_PASS_ATTEMPTS` | 100 | 4–10000 |
| `POLL_PASS_FEEDS` | 25 | 1–1000 |
| `MANAGEMENT_QUEUE_JOBS` | 200 | 1–2000 |
| `OPML_MAX_BYTES` | 2097152 | 65536–16777216 bytes |
| `OPML_MAX_FEEDS` | 200 | 1–2000 |
| `RSS_MAX_REQUESTS` | 32 | 3–128 |
| `RSS_MAX_STREAMS` | 16 | 1–64 |
| `RSS_MAX_LONG_ASSEMBLIES` | 2 | 1–8 |
| `RSS_PROOF_WORKERS` | 2 | 1–8 shared background proofs |
| `RSS_CACHE_ENTRIES` | 131584 | 1024–524288 per completed audio evidence cache |
| `RSS_PARTIAL_CACHE_ENTRIES` | 16 | 4–256 |
| `RSS_REQUESTS_PER_SECOND` | 8 | 1–128 per client |
| `MANAGEMENT_MAX_REQUESTS` | 16 | 1–64 |
| `MANAGEMENT_HASH_WORKERS` | 2 | 1–4 |
| `HTTP_MAX_CONNECTIONS` | 128 | 4–512 |

The feed byte allowance applies to raw, decompressed and normalized XML;
compressed wire data can include at most 64 KiB extra encoding overhead.
The product of feed bytes and workers must not exceed 256 MiB; item count
must not exceed feed bytes divided by 32. XML parsing and catalogue
acceptance require additional memory (several times the source bytes), not
merely the byte allowance itself. Expanded reference evidence is additionally
bounded by the size of the actual normalized document (see [ingestion](ingestion.md#feed-compatibility-and-acquisition-limits)).
Feed workers bound concurrent outstanding
input including parsing/acceptance; the native scheduler still serializes
its own feed refresh turns and media acquisition turns.

The pass budget must cover `POLL_PASS_FEEDS` times (`FEED_MAX_BYTES` + 65537)
plus one maximum-sized incoming episode, cover and companion, and three
additional detection bytes. Attempts must cover the feed count plus three.
A lower pass budget therefore requires reducing the poll slice and/or incoming
object limits. Unused wire reservations are returned; actual consumed bytes
remain charged. Disk reservations include staging and the independent reserve.
The per-object input settings cannot exceed supported format bounds; existing
originals, verification, repair and restore are not requalified against a lower
new-acquisition limit. The verification policy, decoder confinement, image
structure, XML field/depth, request deadlines and authentication rules are not
relaxed by these settings.

Limits that do not fit together are refused, on the settings page as well as at the
start. The message names every setting involved, its value and the value it needs.

RSS requests must exceed streams plus long assemblies; HTTP connections must
cover RSS and management requests together. Hash workers must not exceed
management requests, and partial-cache entries must cover proof workers.
Each password hash uses 64 MiB. One client is an IPv4 address or an IPv6 /64
network. RSS rate admission uses a burst for each client
of at least 32 or the configured RSS request count, whichever is larger. The shared
burst and sustained rate are four times those values, once for the clients that PodCairn
remembers as signed in, for private feeds with their login or address, and once for
all others.
The separate [limits for signing in](authentication.md#limits-for-signing-in) remain fixed. A proxy must
provide correct trusted client addressing; multiple clients sharing an address
share its rate allowance. OPML import is atomic at queue admission and must fit
remaining queue capacity; export is not constrained by import settings.
Completed cache entries are evictable evidence, not archive eligibility.

Choose **Settings → Resources** to preview and save a complete validated profile.
Standard resets resource preferences to their defaults; Constrained reduces incoming
work and concurrency; Performance increases selected concurrency without raising the
standard incoming feed ceiling. Custom permits individual validated adjustments.
Profiles never change disk reserve, scheduling, credentials or archive policy. A
conflicting environment lock prevents applying a profile in part.

| Selected capacity | Constrained | Standard | Performance |
|---|---:|---:|---:|
| Feed bytes / items | 10 MiB / 10,000 | 64 MiB / 100,000 | 64 MiB / 100,000 |
| Feed workers | 1 | 1 | 2 |
| Episode input | 512 MiB | 2 GiB | 2 GiB |
| RSS streams | 4 | 16 | 32 |
| Management hash workers | 1 | 2 | 4 |

These are starting points, not hardware guarantees. Measure actual memory, CPU,
network and storage pressure before increasing concurrency. Go heap limits are soft
targets, not process or container memory limits. Smaller input budgets refuse new
oversized inputs in full, without invalidating previously qualified history; smaller
caches may increase re-verification time. Use [ingestion diagnostics](ingestion.md)
and **Storage** / **Activity** to decide whether to increase limits. There is no fixed lifetime
archive-size or accumulated episode-count ceiling.

Fixed safety ceilings include XML field size, depth and namespace structure,
locator length, per-object format and decode constraints, the independent
minimum disk reserve, authenticated HTTP framing, private connection policy,
and decoder confinement. Internal page sizes, archive verification slices,
notification and directory-provider request bounds, and repair deadlines
remain independent of acquisition capacity. Bulk selection is bounded per
management operation; repeat operations to process larger selections.

## Docker

Images for Linux amd64 and arm64 are published with every release:

```bash
image=ghcr.io/certain1989/podcairn:2.0.0
```

There is deliberately no `latest` tag. An update can change the database, so read the
[release notes](../releases/README.md) first and then choose the new version yourself.

To fix the exact bytes, use the digest instead of the tag; the
[release page](https://github.com/Certain1989/PodCairn/releases) names it. To build the image
yourself, see [Development](../../DEVELOPMENT.md#build-and-run). Use a non-root UID, a
read-only root filesystem, dropped capabilities and no-new-privileges.
For explicitly mounted empty directories owned by the
[chosen user](#before-the-first-start):

```bash
docker run --rm --user 12345:12345 --read-only --cap-drop ALL --security-opt no-new-privileges --pids-limit 512 \
  --mount type=bind,src=/path/to/config,dst=/config \
  --mount type=bind,src=/path/to/media,dst=/media \
  -e MANAGEMENT_MODE=headless "$image" init-archive
docker run --user 12345:12345 --stop-timeout 30 --read-only --cap-drop ALL --security-opt no-new-privileges --pids-limit 512 \
  --mount type=bind,src=/path/to/config,dst=/config \
  --mount type=bind,src=/path/to/media,dst=/media \
  -e MANAGEMENT_MODE=headless "$image"
```

Keep `--pids-limit`, or `pids_limit` with Compose. The audio decoder reads files from
publishers and sets no process limit of its own, so this is the only one.

Keep `--stop-timeout`, or `stop_grace_period` with Compose, too. When it stops, PodCairn
ends open requests and saves what it has just found out. From then on, a step that is
already done waits at most five seconds for its turn at the database. A step whose turn has
come is still finished, which can take longer with a large database or a slow disk. Docker's
usual ten seconds can be too short for that. A container that is killed loses no archived file, but some work is
done again.

### Docker Compose

For an explicitly approved fresh archive, the optional startup argument also
works in Compose. Create both empty directories first, as described in
[Before the first start](#before-the-first-start). The following example is headless, so it
opens no web interface.

```yaml
services:
  podcairn:
    image: ghcr.io/certain1989/podcairn:2.0.0
    user: "12345:12345"
    command: ["--init-if-empty"]
    restart: unless-stopped
    stop_grace_period: 30s
    read_only: true
    cap_drop: [ALL]
    security_opt: [no-new-privileges:true]
    pids_limit: 512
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
```

Run `docker compose up -d` once the intended host filesystems are mounted and
the directories prepared. The option does not bypass filesystem or archive
binding validation; a partially initialized archive is held for investigation.
Docker bind mounts cannot prove that the intended *host* storage is mounted if
two empty directories exist on a fallback host filesystem. Check actual host
mounts before first start and remove `command: ["--init-if-empty"]` after
successful provisioning to retain strict startup on future restarts. Never
point this option at an existing archive from an older format.

#### Shared filesystem consumer example

For an explicitly provisioned **new** shared archive, choose dedicated non-root
numeric identities. For example, give the service UID/GID `12345:23456`, create
its empty config directory at 0700 and media directory at 0750 with that
owner, and add these settings to the PodCairn service above:

```yaml
user: "12345:23456"
environment:
  MANAGEMENT_MODE: headless
  MEDIA_PERMISSION_PROFILE: shared
  MEDIA_READER_GID: "23456"
```

Replace the `user:` line, and merge the other keys into the existing environment
block; do not create duplicate YAML mappings. For a separate unprivileged consumer with a different primary
UID/GID, use the following fragment in its service definition (adapt the
container target to the consumer's actual media path):

```yaml
user: "34567:45678"
group_add: ["23456"]
read_only: true
cap_drop: [ALL]
security_opt: [no-new-privileges:true]
volumes:
  - type: bind
    source: ./media
    target: /media
    read_only: true
    bind:
      create_host_path: false
  - type: bind
    source: ./consumer-private-mask
    target: /media/podcairn-private
    read_only: true
    bind:
      create_host_path: false
```

Before starting the consumer, finish archive initialization and separately
provision the mask as an empty root-owned directory at 0700, outside both
archive roots. Ensure both bind mounts are present in the consumer's actual
mount namespace. Do not mount the mask into PodCairn itself. Check that the
consumer can read eligible files, cannot write media, and cannot traverse the
masked private namespace. Do not run consumers with host root privileges or
mount-management capabilities. No private configuration mount or supplementary
writer authority is needed. The private permission profile is for RSS-only or
owner-only access and does not permit designated group traversal.

#### HTTPS management with Docker Compose

For browser management, supply a complete valid management configuration at
initialization (proxy authentication requires a trusted proxy IP or hostname,
HTTPS origin and administrator identity). With `AUTH_PASSWORD`, Basic Auth
works directly on first start. For hash-file mode, initialize headless then
create the hash in a separate protected directory with the writer stopped and
set `AUTH_HASH_FILE` on every start. Alternatively, provision the external
verifier before initialization. Never prepopulate an empty archive root with
a credential file. Do not expose an unauthenticated HTTP port. Explicit
Compose preference overrides take precedence on later starts; omitted preferences
use saved values or defaults. Omitted bootstrap variables do not inherit anything.
Empty required values are errors. Remove unused proxy/TLS references when changing
transport modes.

For a TLS-terminating reverse proxy using Docker DNS, use the following
Compose example and attach PodCairn and the authenticated proxy to the same
dedicated Docker network. Give the proxy the unique network alias
`trusted-proxy`; configure it
to reach `podcairn:8080` by name, re-resolving on container replacement as
needed. Do not add a `ports` mapping to PodCairn. Preserve the application's
`Referrer-Policy: same-origin` on management HTML: overwriting it with
`no-referrer` can cause browsers to omit the valid form origin. Cross-origin
referrers remain suppressed, and POSTs still require a valid authenticated
session, exact origin and CSRF token. In the Basic Auth example,
PodCairn authenticates the administrator; the proxy terminates HTTPS and must
overwrite forwarding headers as described above. If using external mode
instead, remove `AUTH_PASSWORD` and require real administrator authentication
at the proxy with the configured identity header.

```yaml
services:
  podcairn:
    image: ghcr.io/certain1989/podcairn:2.0.0
    user: "12345:12345"
    command: ["--init-if-empty"]
    restart: unless-stopped
    stop_grace_period: 30s
    read_only: true
    cap_drop: [ALL]
    security_opt: [no-new-privileges:true]
    pids_limit: 512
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
      MANAGEMENT_MODE: basic
      LISTEN_ADDR: 0.0.0.0:8080
      PUBLIC_ORIGIN: https://podcairn.example.invalid
      AUTH_USER: admin
      AUTH_PASSWORD: "${PODCAIRN_PASSWORD:?set PODCAIRN_PASSWORD}"
      TRUSTED_PROXY_HOST: trusted-proxy
    networks: [proxy]

networks:
  proxy:
    external: true
    name: podcairn-proxy
```

Set `PODCAIRN_PASSWORD` in your deployment environment or Portainer stack
variables; never commit its value. The example requires an existing trusted
`podcairn-proxy` network, usable outbound HTTPS for the archive writer, and an
appropriately configured proxy.
Do not use a shared untrusted network or publish the backend port; hostname
trust is not a cryptographic identity check. A DNS outage denies management
rather than falling back to unauthenticated access. For an existing archive, change the explicit deployment variables and restart
the writer. Specify either an exact proxy IP or hostname, not both. See the
[OIDC deployment example](authentication.md) for identity-provider authentication.
For scheduled backups, add a distinct pre-created private `/backup` bind mount
(0700, owned by the service) and enable the schedule in Settings → Backups.

## Updating

An archive of 2.0.0-beta.6 or 2.0.0-beta.7 is upgraded at the first start. Archives of
earlier betas need a [version in between](#older-archives).
Podcasts may stay paused during the update.

1. Pause active podcasts and wait until no download is running, if you don't want to repeat
   an interrupted one.
2. Stop the container and wait until it has ended: `docker compose stop podcairn`.
3. Copy config and media together while the container is stopped, with ownership,
   permissions and links, to a disk that is not part of the archive. Then compare the
   copy; the second command reads every file and must print nothing:

   ```sh
   sudo rsync -aHAX config media /mnt/backup/podcairn-before-update/
   sudo rsync -aHAXnci --delete config media /mnt/backup/podcairn-before-update/
   ```

   Create the target directory first, and use your own paths. Leave out `AX` if the
   target can't store access lists and extended attributes. If there is no space for the
   recordings, copy at least the config directory; it only helps together with the
   media directory as it is now, see below.
4. Select the new image in the Compose file, then run
   `docker compose pull podcairn` and `docker compose up -d podcairn`.
5. Look at `docker compose logs podcairn`. If the update changes the database, the line
   `database upgraded` names the old and the new schema.
6. Resume paused podcasts. Episodes that were held are only downloaded again once
   their podcast is active.

Before it upgrades the database, PodCairn writes a verified copy of the old catalogue to
`config/backups/catalogue-v39-to-v40`. If the start is interrupted or ends with an error,
start the same version again: it continues or repeats the upgrade by itself. This doesn't
help if the log says that the copy can't be written or used. The database is then not
upgraded yet. Check the free space and the owner and permissions of the folder that the log
names. If the folder holds anything else, for example an incomplete copy, move the folder out
of `config/backups`, keep it, and start again. An interrupted start can leave an incomplete
copy with earlier versions, and with this one if the filesystem or the container doesn't
support files without a name. Then an error such as a full disk can leave one, too, if the
filesystem can't rename without the risk of replacing a file.

After the update, PodCairn checks the archived files of podcasts with private RSS once in
the background. Until the podcast's *Private RSS* page says that the feed is ready, an app
may have to wait for it, see [private RSS](private-rss.md#when-a-feed-is-ready).

**Going back without a database change.** 2.0.0-beta.8 to 2.0.0 use the same
database schema, 40. Between them, stop the container, select the old image and start it. The
archive stays as it is now, with everything that was added since the update. A directory
`config/backups/catalogue-v39-to-v40` comes from an earlier update then and doesn't matter.

**Going back to beta 6 or beta 7.** These versions can't open an upgraded database. Whether the
upgrade has begun depends on the directory `config/backups/catalogue-v39-to-v40`, not on
the log:

- **The directory does not exist:** the database was not upgraded.
  Select the old image again and start it. This doesn't apply if you restored an older
  backup with the new version: that upgrades the database without this directory.
- **It exists:** the upgrade has begun and may be complete, even if the log has no
  line `database upgraded`. Do not start the old version. If the new one keeps
  failing, stop it, leave both directories as they are and look for the cause.

With the complete copy from step 3 you can always go back: stop the container, move both
directories aside, copy both back with the same options and start the old image. What was
archived since then is only in the directories you moved aside.

A copy of the config directory only fits together with the media
directory of the same moment. The new version moves recordings and stores new ones,
and an older catalogue does not know about that. So do not restore the config copy on
its own. Never start two versions on the same archive.

### Older archives

A release upgrades archives only from a limited number of earlier database schemas, not
from every one there has ever been. The same applies to restoring a backup:

| Release | Opens directly |
| --- | --- |
| 2.0.0 | Archives of 2.0.0-beta.6 to 2.0.0-beta.11, and its own. |
| Later releases | Every schema that was current in a stable release during the last 12 months, and always at least the previous one. This counts from 2.0.0; archives of 1.0.0 are not included. |

An older archive is refused and nothing in it is changed. The message names the release to
start once in between; its image stays available. For an archive of 2.0.0-beta.3,
2.0.0-beta.4 or 2.0.0-beta.5 that is 2.0.0-beta.6: copy both directories as described above, start
`ghcr.io/certain1989/podcairn:2.0.0-beta.6` once with the archive, wait for
`catalogue upgraded` with the new schema 39 in its log, stop it, then start the current
version. Restore an older backup with that release, too. Archives of 2.0.0-beta.2 and
earlier, also those of 1.0.0, can't be upgraded. How upgrades and restores are
tried out is described under [What is tested](backup-and-restore.md#what-is-tested).

## Removing PodCairn

PodCairn keeps everything in the directories that you mounted; stopping or removing the
container deletes no recordings.

1. `docker compose down` stops and removes the containers. With the same Compose file and
   directories, `docker compose up -d` continues with the archive later.
2. The recordings stay as ordinary files in the podcast folders of the media directory, and
   you can keep or copy them without PodCairn. Originals that were
   [kept back](storage.md#media-qualification) are in `podcairn-private/`, without readable names.
3. Only if you want to delete the archive for good, delete the config and media directories
   yourself, and the directory for scheduled backups if you set one up. This can't be undone,
   and a publisher may no longer offer old episodes.

The config directory and its backups contain private feed addresses and logins, so delete
them, too, before you pass the disk on.
