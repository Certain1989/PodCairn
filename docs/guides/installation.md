# Installation and configuration

[Operator guide](../operator-guide.md) · [Project overview](../../README.md)

**Development baseline (schema 25).** For published v1.0.0, use its [tagged guide](https://github.com/Certain1989/PodCairn/blob/v1.0.0/docs/operator-guide.md).

[Running the archive writer](#running-the-archive-writer) · [Deployment configuration](#deployment-configuration) · [Docker](#docker) · [Docker Compose](#docker-compose) · [Shared filesystem consumer example](#shared-filesystem-consumer-example)

## Running the archive writer

Use Linux with `openat2`, `statx` mount IDs, local ext4 or XFS, and working
file locks. Provision two distinct, non-overlapping bind mounts: `/config`
(private, mode 0700) and `/media` (media files and private transaction stage).
Stop and exclude every other writer, including older binaries which do not
honor the new locks. Explicitly initialize **empty** mounts once, as the
non-root service UID, with `MANAGEMENT_MODE=headless podcairn init-archive`.
This is the initial supported archive format. There is no conversion or
import of earlier Podstash data or any other incompatible archive format. Explicit `init-archive` refuses nonempty roots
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
published directories are 0700 and published files are 0600. To provide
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

Configuration is persisted in private `/config/config.json`; set environment
settings for explicit `init-archive` and `configure` operations. On normal
startup, explicitly supplied deployment variables override saved settings;
omitted variables use the explicitly saved values. Runtime overrides are never
written back, including by local management. Removing an override restores the
saved value. Invalid values or conflicting settings refuse startup without
changing the saved configuration or archive binding. With the writer stopped,
`podcairn configure` explicitly replaces the saved configuration after
validation. Back up the deployment environment separately; archive backups
contain the saved configuration, not the current runtime overrides.
Saved credential/TLS references must remain available and valid until the
saved configuration is explicitly updated. Paths to external
credential/TLS files must be absolute and are not automatically backed up.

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
printf '%s\n' "$password" | podcairn set-password /config/auth.hash
unset password
```

Use a protected, pre-existing directory; the new hash is exclusive and mode
0600. A file-mode reset creates a new hash file and selects it on restart
with `AUTH_HASH_FILE`, or via stopped `configure`. Explicitly selecting one
credential source clears the other reference for that invocation only; two explicitly
configured sources are rejected. No password or derived verifier is persisted
in the archive configuration.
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
| `MEDIA_READER_GID` | Required explicit primary service GID when initializing `shared`; not used in `private` |
| `MANAGEMENT_MODE` | `basic`; alternatively `oidc`, `external` or `headless` |
| `LISTEN_ADDR` | `127.0.0.1:8080` (or `PORT`); private/loopback or explicit `0.0.0.0`/`[::]` bind for proxy mode |
| `PUBLIC_ORIGIN` | Required HTTPS origin, no path/query/fragment |
| `AUTH_USER` | Required single administrator name for Basic or external mode |
| `AUTH_PASSWORD` | Runtime Basic Auth password, 12–1024 bytes; alternatively use `AUTH_HASH_FILE` |
| `AUTH_HASH_FILE` | Absolute private hash file, mutually exclusive with `AUTH_PASSWORD` |
| `TRUSTED_PROXY_IP` | Exact trusted proxy IP; mutually exclusive with hostname |
| `TRUSTED_PROXY_HOST` | Unique trusted private-network proxy hostname; mutually exclusive with IP |
| `TLS_CERT_FILE`, `TLS_KEY_FILE` | Required for native TLS |
| `DISK_RESERVE_BYTES` | Deployment-only; default and minimum 2147483648 (2 GiB) |
| `DISK_RESERVE_PERCENT` | Deployment-only; default 5, integer 0–99 |
| `POLL_INTERVAL` | `60m`, minimum `1m` |
| `VERIFY_INTERVAL` | `off`; optional interval of at least `24h` |
| `LOG_FORMAT` | `text` or `json` |

## Docker

Build from the selected source checkout on the matching native Linux
amd64 or arm64 target; the decoder build is native, not a cross-compiled or
emulated build. Use the supplied non-root UID,
read-only root filesystem, dropped capabilities and no-new-privileges.
For explicitly mounted empty directories owned by the service UID:

```bash
docker build -t podcairn:local .
docker run --rm --read-only --cap-drop ALL --security-opt no-new-privileges \
  --mount type=bind,src=/path/to/config,dst=/config \
  --mount type=bind,src=/path/to/media,dst=/media \
  -e MANAGEMENT_MODE=headless podcairn:local init-archive
docker run --read-only --cap-drop ALL --security-opt no-new-privileges \
  --mount type=bind,src=/path/to/config,dst=/config \
  --mount type=bind,src=/path/to/media,dst=/media podcairn:local
```

### Docker Compose

For an explicitly approved fresh archive, the optional startup argument also
works in Compose. Create both empty directories yourself, owned by the service
UID/GID (65534 by default), with mode 0700 for config and media in the default private profile. The following headless
example uses an image built locally from the selected source. For a published
image substitute its verified immutable registry digest.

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

Merge these keys into the existing environment block; do not create duplicate
YAML mappings. For a separate unprivileged consumer with a different primary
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

For browser management, supply a complete valid management configuration at
initialization (proxy authentication requires a trusted proxy IP or hostname,
HTTPS origin and administrator identity). With `AUTH_PASSWORD`, Basic Auth
works directly on first start. For hash-file mode, initialize headless then
create the hash and run `configure` with the writer stopped, or provision the
hash through a separate external reference. Do not prepopulate the empty config
root for initialization. Do not expose an unauthenticated HTTP port. Explicit
Compose environment variables take precedence on later starts; omitted variables
retain saved values. Empty required values are errors. Clear optional proxy/TLS
references explicitly when switching transport modes.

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
      MANAGEMENT_MODE: basic
      LISTEN_ADDR: 0.0.0.0:8080
      PUBLIC_ORIGIN: https://podcairn.example.invalid
      AUTH_USER: admin
      AUTH_PASSWORD: "${PODCAIRN_PASSWORD:?set PODCAIRN_PASSWORD}"
      TRUSTED_PROXY_HOST: trusted-proxy
      POLL_INTERVAL: 60m
      LOG_FORMAT: json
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
the writer. An explicitly selected proxy hostname replaces an omitted saved
static proxy IP, and vice versa; specifying both is an error.
