# PodCairn operator guide

[Quick start](../README.md) · [Release notes](releases/README.md)

**Development documentation.** This guide describes the unreleased canonical
schema-24 baseline, not the published v1.0.0 release. For v1.0.0 use the
[guide at its release tag](https://github.com/Certain1989/PodCairn/blob/v1.0.0/docs/operator-guide.md).
The current development version is experimental; earlier archive formats are
not admitted. Do not initialize over existing data or attempt an implicit
conversion. Preserve both roots and their backups.

**Autonomous podcast archiving.**

[Source repository](https://github.com/Certain1989/PodCairn).

Derived from [Podstash by Lucas Roesler](https://github.com/lucasroesler/podstash), distributed under the original MIT licence.

An autonomous original-first podcast archive. Subscribe to RSS feeds, acquire
original qualified episodes and associated material, and distribute eligible
history through optional authenticated RSS. Media remains in ordinary files;
the private catalogue is embedded SQLite. There is no playback, listening-state
synchronization or external scheduler.

## Features

- Subscribe to podcasts via RSS feed URL or OPML import
- Automatic periodic feed refresh and episode download
- Original-first inspected media, protected retention and independent publisher companion acquisition
- Skip patterns: regex filters to skip rebroadcasts or unwanted episodes
- Server-rendered web UI for managing subscriptions
- OPML export for portability
- Private archive RSS, independent scoped consumer credentials and optional native management OIDC
- Archive explorer, local labels, bulk actions, integrity inspection, activity and storage
- Complete stopped backups and optional scheduled catalogue-only snapshots
- Structured logging via `log/slog`

## Management appearance and feedback

Open **Tools & preferences** in the management header and use **Theme** to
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
view, including its query filters. A draft section is kept intact with an
explicit stale-view notice; reload after saving or discarding it. Without
JavaScript, use ordinary form submissions and the returned job details.
Recorded problem counts are not a live filesystem scan or a certificate of
unobserved files. The Storage page links to authenticated operational status
and the catalogue-backup policy.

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
into separate empty roots is described below. Changing owner/profile in place
is not supported.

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

### Optional public directory lookup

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

Use Add → Find a public podcast feed, choose a provider (or all enabled), and
enter a **public show or publisher name**. For Apple, choose the two-letter
storefront country (default US). Submitted search terms and the server's IP
address go to the selected external services. Do not paste private subscription
URLs, tokens or other secrets into a search. Podcast Index's current published
terms state that API logs are retained for 90 days. PodCairn does not send the
local catalogue, existing subscription information or grant credentials to a
directory; it keeps no query history, directory mirror or remote artwork.

Results identify their provider and whether an original public RSS locator was
returned. Text is escaped and known private locator/credential components are
filtered. A matching existing source URL is marked already subscribed; similar
names are not merged. Provider results are untrusted hints, not feed authority.
Select **Preview original RSS** to fetch and validate only the chosen feed
using the normal checked HTTPS/RSS path, then explicitly **Confirm subscription**
to queue the usual subscription job. It validates again at acquisition. Short-lived
session-bound selection tokens expire after five minutes. No result or preview
alone subscribes, acquires or changes archive state. Use direct RSS for private
feeds or feeds not returned as usable public HTTPS locators.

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

### Native OpenID Connect (OIDC)

Select `MANAGEMENT_MODE=oidc` to authenticate the single administrative
interface with a standards-compliant OpenID Connect provider. PodCairn uses
HTTPS discovery, Authorization Code with PKCE S256, state and nonce, and
verified signed ID tokens. No proxy authentication service, user database,
registration, access-token login, or refresh tokens are required. The existing
HTTPS origin and trusted-proxy rules still apply. RSS Basic Auth and private
RSS URL grants are independent: do not put OIDC authentication in front of
`/archive/` or supply management cookies to RSS clients.

| Deployment variable | Meaning |
|---|---|
| `OIDC_ISSUER` | Exact HTTPS issuer, including any trailing slash |
| `OIDC_CLIENT_ID` | Confidential client ID |
| `OIDC_CLIENT_SECRET_FILE` | Absolute private secret file outside both archive roots |
| `OIDC_ALLOWED_SUBJECT` | Optional exact stable `sub` claim |
| `OIDC_REQUIRED_GROUP` | Optional exact member of the signed group claim array |
| `OIDC_GROUP_CLAIM` | Group claim name; default `groups` |
| `OIDC_SCOPES` | Space-separated scopes; default `openid profile`, `openid` required, no `offline_access` |
| `OIDC_PROVIDER_NAME` | Login button label; default `OpenID Connect` |
| `OIDC_AUTO_LOGIN` | `false` (login button) or `true` (automatic redirect from management documents) |

Configure at least one of the subject and group restrictions; if both are
configured, both must match. Every permitted identity has the same existing
administrator authority, including deletion and RSS grant management. Restrict
membership and enforce MFA at the provider. Names, email addresses, unsigned
UserInfo claims and proxy identity headers are not authorization substitutes.

#### Example: Authentik

Create a confidential OAuth2/OpenID provider and associated application in
Authentik. Register the exact redirect URI
`https://podcairn.example.invalid/auth/oidc/callback`; select an asymmetric
signing key (for example RSA), enable `openid` and `profile`, and enable
**Include claims in ID token** so the profile mapping supplies the `groups`
array. Restrict access to the intended administrator group using an Authentik
application policy. Use the actual issuer from discovery (the default
per-provider issuer ends in `/`). See the provider documentation at
https://docs.goauthentik.io/add-secure-apps/providers/oauth2/.

```yaml
environment:
  MANAGEMENT_MODE: oidc
  PUBLIC_ORIGIN: https://podcairn.example.invalid
  LISTEN_ADDR: 0.0.0.0:8080
  TRUSTED_PROXY_HOST: trusted-proxy
  AUTH_HASH_FILE: ""
  OIDC_ISSUER: https://identity.example.invalid/application/o/podcairn/
  OIDC_CLIENT_ID: podcairn
  OIDC_CLIENT_SECRET_FILE: /run/podcairn-secrets/oidc-client-secret
  OIDC_GROUP_CLAIM: groups
  OIDC_REQUIRED_GROUP: podcairn-admins
  OIDC_PROVIDER_NAME: Authentik
  OIDC_AUTO_LOGIN: "false"
volumes:
  - ./config:/config
  - ./media:/media
  - ./secrets:/run/podcairn-secrets:ro
```

Remove any `AUTH_PASSWORD` setting when switching to OIDC and explicitly
clear any saved Basic hash-file reference as shown. Provision the secret file
as mode 0600, owned by the service UID, in a protected separate directory;
mount the directory rather than the individual file. Never put the secret
under `/config` or `/media`, into Compose text or into Git. The same deployment
settings and external secret are needed when restoring the OIDC configuration.
Use an ordinary trusted TLS certificate for the provider. Discovery, token and
JWKS requests use a separate bounded HTTPS client with certificate verification,
no redirects or environment proxy. The explicitly configured issuer controls
these endpoints, which may be on private networks; trust the provider and
restrict egress to the intended service. Endpoint URLs with query strings are
not supported. Suppress request query logging for the callback and redact
OIDC credentials/cookies in reverse-proxy and provider diagnostics.

Login transactions expire after five minutes. Local authenticated sessions
expire no later than 30 minutes or the ID token expiry, whichever is earlier,
and are bound to the trusted client IP. Restart invalidates all transactions
and sessions. Signing out revokes the local session; it does not sign out of
the identity provider. Group or subject permission changes take effect on
next login (existing sessions can remain valid until expiry); recreate the
container for immediate local session invalidation. Provider discovery is
performed on login, not startup. A provider outage prevents new logins but
not autonomous acquisition or authorized RSS retrieval. Existing local
sessions remain usable until expiry. If access must be recovered, stop and
restart with explicit Basic mode, a valid `AUTH_USER` and one supported
password source, or use headless mode for offline maintenance. Do not edit the
catalogue or disable TLS validation to regain access.

### Stopped-writer administrator recovery

Local control of the protected deployment and both bound archive roots is
already administrator authority. There is no unauthenticated recovery HTTP
route, extra user account, emergency token or database reset. Stop the writer,
check the intended host mounts and use the existing service UID/GID and the
same archive roots. Do not initialize, recreate, recursively change ownership
of, or edit the archive database. Keep independent protected backups of the
runtime environment, external password verifier, OIDC secret, TLS certificate
and private key; a catalogue backup cannot recover omitted external credentials.

For the Compose service named `podcairn`, the stopped-writer procedure is:

```bash
docker compose stop podcairn
```

Choose one recovery configuration. For a runtime Basic password, set a new
protected deployment password and `MANAGEMENT_MODE=basic`, `AUTH_USER` and
`AUTH_PASSWORD`; remove any conflicting hash-file override. For a file-backed
password, remove `AUTH_PASSWORD` from the service environment entirely (not
an empty value), and provision a separate protected directory temporarily
mounted writable at `/run/podcairn-secrets` for the same non-root service UID.
Create a new, unused verifier path; do not overwrite the old one:

```bash
read -rs password
printf '%s\n' "$password" | docker compose run --rm --no-deps -T podcairn set-password /run/podcairn-secrets/recovery.hash
unset password
```

Set `AUTH_HASH_FILE=/run/podcairn-secrets/recovery.hash`, restore the secret
directory's read-only service mount, and retain the prior verifier safely if
available. Both Basic modes require a valid HTTPS origin and either native
TLS or an explicitly trusted TLS-terminating proxy. For native TLS, renew or
replace the matching certificate and key outside the archive and set both
`TLS_CERT_FILE` and `TLS_KEY_FILE`. Startup refuses missing, malformed,
mismatched, expired or not-yet-valid leaf keypairs. The client must still
verify hostname, certificate chain and trust; a running listener does not
renew its own certificate. If TLS terminates at the proxy, correct its
certificate there. To switch transport, explicitly clear both native TLS file
references in proxy mode, or clear both proxy settings in native mode.
Never disable certificate verification or trust arbitrary forwarded headers.

When the provider or proxy is unavailable, an explicit Basic deployment
configuration can recover management without contacting OIDC. Alternatively
select `MANAGEMENT_MODE=headless`, remove any runtime `AUTH_PASSWORD`, and use
protected local management with the writer stopped:

```bash
printf '%s\n' '{"action":"list"}' | docker compose run --rm --no-deps -T podcairn manage
```

Headless mode opens no listener (including RSS), and does not create an
anonymous management gateway. Temporary environment overlays are sufficient
for a recovery start. To replace the saved fallback intentionally, supply the
**complete** valid deployment configuration (not merely the changed fields),
then run the explicit protected command while the writer remains stopped:

```bash
docker compose run --rm --no-deps -T podcairn configure
docker compose up -d --force-recreate podcairn
```

For a temporary override, omit the `configure` command and only recreate the
service with the intended environment. Remove initialization flags. A second
writer, missing required credential, ambiguous credential source or invalid
listener configuration is refused. Recreating the service invalidates old
management sessions; archive identity, stable episode paths and independent
RSS grants are not reset by administrator or transport changes. The upstream
subscription's credentials are separate: use the confirmed source rotation
operation for the same archive, never delete and re-add to replace its
locator. Private upstream locators must enter only through the protected
management channel, not command arguments or logs. Rotating a distribution
grant itself remains an explicit separate authorization change.

The old `HTTP_TIMEOUT` setting is retired. Feed/cover/media deadlines are
2m/1m/60m, respectively; DNS/connect and TLS 10s, header 15s, body idle 30s.
By default acquisition allows only HTTPS on port 443 to globally reachable
DNS results. Explicit enabled trusted network rules may authorize narrowly
scoped private IPv4, ULA IPv6 or CGNAT destinations and explicit HTTPS ports.
All resolved addresses must be authorized; rules match address, optional exact
hostname and port together. Other special-purpose ranges, literal IP URLs,
userinfo and downgrade redirects remain denied. Ordinary TLS chain and hostname
verification apply. Directory provider traffic is always public-only.
Acquisition uses a fresh HTTP/1 connection for every request and redirect;
a bounded request admitted before a policy change may finish, but later
requests and hops check the current policy. Deploy independent egress
filtering. No proxy environment trust.

Open **Tools & preferences → Network settings** to inspect saved rules and
add, edit, disable or remove an exception. Choose an exact address and hostname
where possible; the name is optional, the HTTPS port list defaults to 443, and
new rules start disabled unless explicitly enabled. The catalogue permits up to
64 rules, each with at most 16 ports. Resolution accepts at most 64 addresses
per answer set. All subscriptions share the rules, including sources added
through OPML; importing a subscription does not create network exceptions.
A wider range or a rule with no hostname requires an additional
acknowledgement because any publisher may induce requests to authorized
services, including other virtual hosts on a shared proxy. Saving requires
confirmation and checks the current saved revision; a concurrent change
requires reloading the page. No probe or other network request is performed
by editing settings. DNS overrides, a valid wildcard certificate and VPN
routing work through the deployment resolver and OS routes, but are not
independent authorization. A policy-denied request is distinct from other
network or upstream failures; check the rule and normal resolver/routing/TLS
configuration. The native scheduled or manual retry path recovers once the
destination is allowed and reachable, subject to recorded retry deadlines;
changing settings does not bypass backoff. Feed, audio (including an alternate
source or upstream repair), artwork and associated resource requests all use
the checked acquisition policy. No archive recreation is needed.

Ordinary restarts preserve the saved rules in SQLite. Physical and portable
logical backups, including permission-remapped recovery, and catalogue-only
snapshots preserve these rules. Restored rules are not effective for private
acquisition until explicitly reviewed on the newly opened archive; the review
hold cannot be cleared by an ordinary edit. This includes catalogue-only
restoration because a copied catalogue cannot prove that its network
environment or current operator authorization still matches. Review each enabled rule, disable or remove obsolete exceptions, and
confirm the restored policy (including broader-trust acknowledgement where
applicable). Public acquisition and qualified local RSS/media remain
independent of this review. Network settings are private management data.

Feed validators are used only for a durably accepted direct resource scope. Redirects strip conditionals; unknown and rotated scopes require full responses.

Bounds: 200 queued jobs (not a lifetime subscription limit); 25 feed refreshes and
100 total network acquisition attempts per pass; 4 GiB transfer budget; 2 GiB per episode, 6 GiB
worst-case disk reservation and a default reserve floor max(2 GiB, 5% capacity). Feed
10 MiB/10,000 items, OPML import 2 MiB/200 feeds, cover 5 MiB/4096 per dimension/16M
pixels, XML depth 64/field 64 KiB/locator 8 KiB/1,048,576 tokens,
metadata 128 KiB, up to 32 regex filters of 1024 bytes each. Management headers
16 KiB, ordinary form 32 KiB, OPML multipart 2 MiB + 32 KiB; 64 connections,
16 in-flight requests, two Argon2id hash slots (64 MiB, 3 passes, 2 lanes),
finite global/client rate limits and 256 client buckets. Hashes are cached only
for a short bounded interval using process-keyed credential digests. One
expensive management view and one cover decode may run at a time. Directory
collision scans use bounded pages and are cancellable; incomplete namespace
evidence is held, never truncated. Metadata temporary writes
and new archive directories share the disk reservation ledger. Management forms use
short-lived authenticated session tokens and origin validation.

Feed ingestion accepts unqualified RSS 2.0 and compatible RSS 0.91/0.92 or
missing-version documents with one direct channel. Unknown namespace elements
are private publisher metadata, not extra episodes or acquisition authority.
The item limit counts direct unqualified channel items. Expanded attribute
names must be unique; undeclared or reserved-prefix rebinding is refused.

The feed body may use one identity or gzip content coding (ASCII
case-insensitive). The bounded decoded XML is UTF-8, UTF-16LE/BE with a BOM
or explicit endian declaration, or declared ISO-8859-1/Windows-1252. An
explicit compatible HTTP charset may identify an encoding without an XML
encoding declaration only for an XML media type. A generic UTF-16 label
requires a BOM. BOM, declaration and HTTP charset must agree; unsupported
charsets, malformed surrogates, undefined Windows-1252 bytes and invalid XML
characters are refused. Both parser passes share the same bounded UTF-8
stream, with no silent replacement or guessed legacy charset. XML 1.1 is
accepted only in the XML 1.0-compatible subset. Processing instructions
are inert; no stylesheet, DTD, external entity or arbitrary named HTML
entity is fetched or expanded. The raw transfer and decoded document are
each bounded at 10 MiB. A malformed refresh preserves the prior accepted
snapshot and archive.

Relative RSS acquisition references are resolved under the final response URI
and the inherited XML-namespace `xml:base` declarations. This applies to
standard and alternate enclosures, show and episode artwork, chapter and
transcript documents, and inline chapter images. The base itself is never
fetched. Absolute locator spelling, including signed path and query escapes,
is preserved. Lexical declarations and base context remain private evidence;
only the resolved acquisition locator reaches the checked transport. An
unresolved or policy-ineligible relative acquisition reference rejects the
snapshot rather than falling back to another origin. Equivalent enclosure
URLs can share a resource only after this resolution; distinct candidates
remain ambiguous. Repeated items of the same identity may share advisory
consensus only when all non-advisory fields and acquisition provenance agree.
The accepted snapshot preserves every raw item. Repair and requalification
use that same bounded consensus, not a first/last item choice. Differences
in other metadata or alternative-source evidence remain identity conflicts.
Relative publisher-note hyperlinks can be projected only under their retained
publisher reference scope and the existing safe-link qualification.
The original note body is unchanged; scope is bound to the retained note
identity, including when identical bytes occur under different bases.
Invalid or ambiguous bases and unqualified links provide no relative-link
authority. HTML base elements, embeds and images are not fetched or used to
change scope. No note link is emitted relative to the archive URL.

Publication dates accept full-input RFC-style dates with explicit supported
zones (including numeric colon offsets, English full month and weekday names,
and Sept), and ISO-style instants with explicit numeric offsets or Z. Up to
nine fractional digits are preserved; surplus precision, invalid calendar
values, inconsistent weekdays and unknown zones remain undated. Future dates
are not suppressed. The existing space-separated legacy timestamp without a
zone retains its UTC convention; other missing zones are not inferred. Dublin
Core dates are private provenance, never publication, filter or identity
witnesses. The raw publication declaration is retained separately from its
parsed instant; the first accepted identity date is immutable.

The two supported historical extension namespace aliases are
`http://www.itunes.com/DTDs/Podcast-1.0.dtd` and
`https://github.com/Podcastindex-org/podcast-namespace/blob/main/docs/1.0.md`.
Their exact expanded names, not prefixes, determine the supported roles;
raw namespace declarations are preserved privately and qualified RSS uses
the canonical namespaces. Conflicting singleton title, author, artwork,
notes and other metadata observations provide no new authoritative value.
Independent repeatable roles (such as categories and contributors) remain
separate. Previously qualified historical material is retained, not erased
or replaced by contradictory current declarations. Explicitly scoped safe
metadata hyperlinks can be resolved for projection without acquiring them.

Item-scoped Media RSS content with an explicit audio medium or audio MIME
can supply an enclosure when no standard enclosure was declared. Direct
content and direct content within a media group are recognized; a unique
exact checked resolved locator must agree with other audio declarations.
The publisher's default-edition flag never selects a resource. Duplicate
advisory sizes are reconciled without inventing a positive witness; a
contradictory candidate set rejects the refresh and preserves prior history.
The normal media transport, completeness, decoding and disclosure checks
still apply. Direct, unambiguous untimed Media RSS thumbnails have separate
show or episode artwork roles. Original image bytes are retained through the
same qualified companion pipeline as other artwork, and only qualified local
references are emitted as `media:thumbnail`. Distinct RSS and iTunes roles
remain independent; identical originals may share a retained asset within the
same scope. The management cover prefers iTunes, then RSS, then Media RSS.
Explicit absence or contradiction suppresses that role, not the original bytes.
Withdrawn episodes retain their last associated roles. Group/content and timed
thumbnails remain private evidence rather than unrelated cover art. A safe,
plain direct Media RSS description may be projected as its own element, never
as a replacement for canonical notes. No general media or video crawler is used.

Disk reserve is deployment-only: set `DISK_RESERVE_BYTES` to a decimal byte
count of at least 2147483648 (2 GiB), and `DISK_RESERVE_PERCENT` to an integer
from 0 to 99. Omitted values default independently to 2 GiB and 5. Empty,
invalid or out-of-range values refuse startup. The effective reserve is the
larger value on each actual device; a zero percentage cannot remove the
absolute floor. These settings apply to service and stopped-writer commands,
are not saved by `configure`, and are not written into the archive or restored
from backups. Supply the intended environment when invoking either. Existing
transaction, staging and recovery headroom reservations remain additional.
Unknown capacity or insufficient headroom defers admission; existing work
can retry when capacity returns. PodCairn never deletes or evicts archive
material to satisfy the reserve.

Native feed and media passes walk the subscription registry in bounded keyset
pages; each class has one pass, and companion discovery yields between pages.
One bounded acquisition worker processes a podcast turn while the coordinator
can poll or execute queued work for other archives. Same-archive work waits
for the worker; publication retains exclusive per-archive locking. A conflicting
pause or settings request returns busy without changing durable settings; retry
after the current operation finishes. Shutdown cancels and joins the worker
before closing the archive roots. Durable retry records are looked up on demand. Active scheduling
and status state still grows with the number of active subscriptions. Manual
refresh/import/add queue bounded jobs and return status IDs. Pause and settings
changes invalidate stale work.
Source rotation explicitly retains the archive; a different subscription
creates a new archive and pauses the old one. Rotation holds uncorroborated
old locators, uses generic display/tag labels to avoid old credential leakage,
and never rebinds archived files. A sticky index privacy flag suppresses
new descriptive labels if known artwork or other locator history cannot be
reconstructed, including when a refresh saves observations but fails to save
metadata. Existing paths and bytes remain unchanged.
Uncertain names and interrupted publications are held rather than adopted or
redownloaded; no archive deletion. A pending publication commits its stable claim and exact prepared inode and digest before linking. A durable cleanup intent survives interruption. Do not remove the marker or reservation to force a retry;
retain the affected archive for investigation. Portable-name aliases are held. New media is restricted to the structurally qualified profiles below.
Ordinary publication additionally requires successful confined audio decoding.
Neither structural inspection nor decoding establishes provenance. Every acquired episode has a
final digest baseline; known metadata risks remain held rather than silently
exposed.

## Data layout

```
/config/                      # private, never shared
  config.json
  podcairn.sqlite
  writer.lock
/media/
  podcairn-private/          # never scan or expose
    archive-id
    writer.lock
    staging/
    recovery/
    owned-<podcast-id>/      # protected originals and retained companion assets
  example-podcast/
    2026-01-01-episode-title.mp3
    2026-01-01-episode-title-2.mp3
    cover.jpg
```

The embedded catalogue is the sole authority for subscription metadata,
identities, assigned relative paths, claims, digests and durable operation
intents. No per-podcast metadata or episode index files are maintained. The
media filesystem contains original publication bytes, retained external
companion bytes, qualified cover artwork and private operation files. The
archive ID sentinel binds the media root to its catalogue; neither the
sentinel nor the lock files are disposable caches. Saved deployment settings
are independent of catalogue metadata. Poll progress, reusable disclosure
indexes and management sessions are transient, not alternate archive stores.

New episodes use the UTC publication date (or `undated`), a sanitized title,
and the qualified extension. A numeric suffix starting at `-2` is added only
when the name or stem is already occupied, including by an unrelated file.
The full episode ID and exact assigned filename remain in the private
catalogue; a reserved or archived filename never changes automatically.

Public and premium subscriptions use descriptive podcast and episode titles by
default, even when ordinary title slugs or episode numbers also appear in RSS
or signed media URLs. URLs themselves stay private. Metadata redaction checks
query credentials, userinfo, recognizable opaque path tokens and explicit
credential path markers, including historical values; non-URL GUIDs are
protected except ordinary numeric identifiers. This is a best-effort filter,
not a guarantee against arbitrary unmarked path secrets or publisher text
that reproduces them. Ordinary numeric non-credential query values do not
suppress titles. Select **Conservative metadata redaction** on RSS Add for
sensitive feeds requiring all URL path components to be treated as private;
this can produce generic names. Unknown or unqualifiable protected contexts
also fall back. Existing paths are not renamed. The choice persists when
the subscription URL changes. Observed effective media redirect locators are
retained as private protection history before following them, not as new
acquisition authority. Before either acquisition or upstream repair makes its
media request, a durable intent temporarily blocks distribution (503 for valid
read credentials) and descriptive classification.
Successful retention of all observed redirect context clears that marker.
A proven pre-request interruption or retained-context interruption is recovered
without a lasting restriction. If an interruption genuinely loses protection
context, recovery uses generic labels and permits only media whose independence
from that missing context can be established. Incomplete historical evidence
is not restored by obtaining a new URL. Files that cannot be safely qualified
remain undistributed; existing archive paths and bytes are not changed.
Unknown-history flags remain recorded. Incomplete metadata history
selects generic output, not a subscription-wide work ban. Missing historical
index or locator identity cannot be guessed from a replacement URL. A current
accepted singleton that independently corroborates a known episode's original
identity can authorize its current enclosure, without clearing the historical
flag. Owned archived bytes can be verified and exactly repaired independently
of locator history; private RSS still requires safe generic file qualification.
If historical index identities are genuinely missing, new unallocated items
remain visibly unresolved until that evidence is restored; known episodes
continue.
Complete native locator history is retained without a fixed aggregate count or
byte ceiling. Large disclosure contexts use a bounded-memory, anonymous private
disk-backed index. Durable incomplete-history restrictions remain in force;
a failed qualification cannot authorize disclosure. Rebuilding the reusable
index takes time and scratch space. The native management overview and OPML
labels compare just the requested title and author against the complete
retained evidence without building a reusable index. Overview pages contain
up to 64 subscriptions and may yield earlier, after a complete archive, to
preserve the existing response budget. Follow the continuation link to see
remaining archives. Individual archive details, complete exports and RSS
still require sufficient time and resources for complete qualification.

Use a read-only media consumer mount with the private subtree independently
masked. Existing owned filenames are not renamed or retagged.
Keep complete stopped backups of both mounts.

### Media qualification

Native acquisitions preserve the qualified original byte-for-byte. MP3 tags
are not synthesized or canonicalized. The initial supported archive format
does not include historical normalized MP3 baselines. Exact repair restores verified original bytes, not a
reconstruction of an older tagging algorithm.

| Format | Inspected variants |
| --- | --- |
| MPEG audio | MPEG Layer I/II/III with bounded ID3v2.2/2.3/2.4, chapters and TOCs |
| Audio-only MP4 | AAC/ALAC/Opus/FLAC and supported MPEG-1/2 Layer III sample entries, self-contained fragmented audio, bounded chapter structures, indexed publisher metadata; up to two independently validated nonfragmented audio tracks without chapter structures, with complete nonoverlapping sample maps; self-contained fixed-frame 16-bit ISO PCM and audio-only version-zero mono/stereo QuickTime PCM; 3GP/3G2 AAC and single-channel AMR/AMR-WB samples in ordinary and self-contained fragmented files |
| FLAC | Native FLAC, Vorbis comments, pictures and bounded CUESHEET |
| Ogg | Vorbis/Opus/FLAC, Speex narrowband/wideband/ultrawideband and mono/stereo framing, supported multichannel mappings and sequential same-codec chains |
| WAV | RIFF, RF64/BW64 PCM, IEEE float, MPEG Layer III, G.711, GSM WAV49, 64 kbit/s G.722 and IMA/MS ADPCM; Wave64 PCM and float |
| Raw AAC | ADTS frames, including bounded ID3 prefix and metadata; single-program/single-layer LOAS/LATM AAC with supported version-0 configuration |
| Raw AMR / AMR-WB | Single-channel file storage frames, including ordinary speech modes |
| AC-3 / E-AC-3 | Protected retention only: raw AC-3 and independent-substream E-AC-3 with complete frame extents and CRCs; ordinary self-contained AC-3 in MP4 and Matroska with consistent codec configuration and sample/frame structure |
| AIFF / AIFC | Bounded PCM, float and companded audio representations |
| CAF | Bounded constant-packet PCM, float, companded audio and IMA4 ADPCM with complete packet extents; ALAC with consistent magic cookie and complete variable-packet accounting; mono/stereo Opus with fixed packet duration and checked packet table |
| AU | Fixed-width PCM, float and G.711 |
| TTA | Unencrypted TTA1, seek-table and frame CRCs |
| Audio-only ASF / WMA | Single-stream WMA1/WMA2, fixed-size packets, bounded ordinary metadata, complete media-object extents; no encrypted streams, video or unqualified ASF extensions |
| WavPack | Self-contained lossless and playable hybrid block streams, encoded-block checksums where present, bounded APEv2 tags; explicit correction companions retained privately, never guessed |
| Audio-only Matroska / WebM | Single-track Opus/Vorbis; Matroska also AAC, FLAC, MPEG Layers I–III, mono/stereo ALAC, TTA with consistent sample clock and frame CRCs, ordinary 16-bit mono/stereo single-block lossless WavPack and bounded PCM/float tracks; unlaced, Xiph, fixed and EBML-laced blocks, inspected text tags |

Ordinary inspected embedded JPEG/PNG artwork and publisher notes remain in
original media, including independently tested ID3v2.3/v2.4 chapter-local
pictures and comments. Bounded opaque metadata, including other picture representations
and long notes, can be retained without being qualified for delivery. Where audio
structure is qualified but decoding is unsuccessful or indeterminate, or
metadata cannot be safely exposed, the original is retained once under `podcairn-private/owned-<id>`;
its catalogue identity, digest, verification, exact repair and approved deletion
remain available. Management displays the initial qualification reason, without
source values. AC-3-family auxiliary and skip data are not yet qualified for
consumer disclosure; even decodable originals remain protected rather than
being discarded or transcoded. Protected files are not advertised by private RSS and must
not be visible to read-only media consumers. Local reconciliation requalifies
protected originals against the current metadata context, including paused and
retired subscriptions without network requests. Eligible originals are published
under the reserved name by a journaled no-replace rename, preserving bytes and
digest. Unknown credential history, conflicting destinations and uncertain
identity remain held. Copied in-flight promotion journals require reconciliation;
copying files does not establish physical identity. No automatic rewrite of
originals is performed. Metadata or container variants not yet structurally understood
can still be held; an unrecognized representation is reported separately from
failed structural qualification, not diagnosed as corruption. Diagnostics distinguish unrecognized representations, unqualified structure,
codec configuration, publisher metadata, embedded artwork, disclosure, and
inspection limits where the failure is established at that boundary. Some
malformed or unsupported structures still share the general qualification hold;
none of those diagnostics include source metadata values. Structural inspection and actual decoding establish different properties.
The separately invoked, confined FFmpeg CLI checks the completed local audio
bytes before ordinary acquisition, upstream repair or protected-original
promotion. It discards decoded samples and never creates a derivative.
The independent container and metadata inspectors still prove completeness,
chapter relationships, and disclosure qualification; a successful decoder exit
alone does not authorize distribution. Decoder failure or unavailability never
qualifies an ordinary publication. A normal nonzero decoder exit cannot reliably
distinguish malformed audio, unsupported features and resource failures. Such
an exit is recorded as indeterminate in the sanitized service log and uses the
general media qualification hold, not a codec-specific diagnosis. Observed
decoder deadlines or CPU-limit signals retain the inspection-limit reason;
other signals indicate interrupted execution without asserting a cause.
Decoder unavailability has its own log outcome. None of these outcomes
authorize ordinary delivery, and local requalification can retry the preserved
original. Video, encryption and external media
references remain outside the supported archive profile. FFprobe and the full
independent FFmpeg test installation are not runtime dependencies.

Publisher-declared WavPack correction material (`audio/x-wavpack-correction`)
is a private companion, not playable alternate audio. An explicit supporting
source must identify a unique typed WavPack base in the same item. Ambiguous
associations remain incomplete; no guessed `.wvc` URL is requested. Qualified
correction originals are retained independently, before the base arrives if
necessary. A matching ordered block envelope is tied to the exact acquired
base digest and source locator. This establishes structural association, not
runtime proof of lossless decoding; the synthetic tests independently decode
hybrid pairs using Python and libwavpack. Previously archived bases lacking
this acquisition evidence remain unconfirmed rather than being guessed paired.
Corrections use the same immutable version, integrity, exact backup repair,
restore and confirmed deletion lifecycle as other companions, including
file-backed original retention. They are never exposed as RSS audio or
consumer asset URLs. Recover original pairs through authorized private
backup/restore, not from consumer projections.

Publisher-declared artwork, chapter JSON, inline Podlove Simple Chapters, chapter images, transcripts and notes
are retained with immutable digest evidence. Inline publisher notes and supported
inline Podlove Simple Chapters use the private SQLite catalogue (up to 10 MiB
per inline asset). Downloaded external originals, including small ones, use the
same file-backed retention lifecycle in `podcairn-private/owned-<podcast>/`, with
opaque owned object names and identity, length and digest claims in SQLite.
Supported transcript encodings include UTF-8, BOM-qualified or explicitly
charset-declared UTF-16, ISO-8859-1 and Windows-1252. Retained external objects
include supported transcripts, chapter JSON and bounded raster originals.
Acquisition is streamed with a 256 MiB transfer bound and a ten-minute request
deadline; small chapter documents use bounded parsing, larger ones are parsed
one bounded member at a time (10 MiB per member, 10,000 entries). The 10 MiB
small-document parsing threshold is not a storage-selection threshold. The
raster dimension/pixel and JPEG derivative limits remain applicable. Large qualified plain-text transcripts with these encodings can be delivered as a complete UTF-8 projection, with byte ranges and a representation-specific digest. The projection is staged privately in bounded memory/anonymous temporary storage, with no persistent second copy. The same disclosure policy checks the decoded stream, including sensitive values crossing a processing window. Large JSON transcripts in supported encodings and chapter documents are projected record by record into the same bounded staging mechanism. All qualified segment times, speakers, text and chapter titles/notes/descriptions are retained in the consumer representation, with local chapter-image links, qualified chapter locations and supported descriptive extensions; unknown fields remain in the exact private original. Explicit, unambiguous publisher caption relationships are emitted for the qualified current transcript version, not inferred from its MIME type. A malformed timeline or late unsafe member cannot produce a partial successful response. Qualified SRT and WebVTT subtitles retain complete cue lines in UTF-8, including their line endings, ordered timestamps, supported cue settings and balanced inert markup, including supported WebVTT voice/language/class annotations, internal cue timestamps and region definitions/references (64 KiB maximum line); malformed, active or unsupported syntax remains private. Plain transcript proof checks complete text tokens, decoded percent escapes and ordinary qualified links in bounded overlapping windows. Qualified HTML/XHTML transcripts receive a bounded visible-text projection, excluding active/hidden elements and all attributes (1 MiB maximum token, 1 million tokens, depth 64). The original markup, formatting and metadata remain in the exact private original. Unsupported or unsafe presentation syntax is not served. The transcript encoding evidence is the publisher declaration, a Unicode BOM, or an explicit compatible HTTP Content-Type charset. Only supported, normalized representation types are recorded; unrelated header parameters are discarded. The feed declaration and original bytes remain unchanged. A changed interpretation of identical bytes is a distinct immutable version; a conflicting charset or changed encoding on a 304 requires a fresh complete response, not reinterpretation of the stored original. Other unlabelled legacy encodings are not guessed. Other large formats remain unqualified rather than
silently dropping content. There are at most 256 explicit chapter/transcript
declarations per episode. These per-input limits do not impose a lifetime
companion identity quota. Duplicate chapter/transcript declarations are counted once. RSS selects current companion representations in bounded catalogue pages, not a fixed lifetime reference quota. Ineligible rows and obsolete single-valued notes, chapters and artwork do not inflate the selected presentation. Older qualified candidates remain available as fallback. Response assembly has its own time and storage budgets (see private RSS delivery below); exhaustion fails the whole feed rather than truncating it. Pending
companion work retries separately
from audio, including selected episodes not yet published, with backoff and shared upstream throttling; previous declarations remain eligible after withdrawal
within the same accepted source generation. Retained external declarations are rechecked at most daily while still declared, or earlier on a changed publisher observation, with conditional validators scoped to the unchanged source and direct locator. Corrected content is retained as a new immutable version; exact duplicate bytes within the same episode and representation share storage. Failed refreshes preserve the last original, and private RSS selects the current qualified version with historical fallback. Withdrawn originals are not periodically re-fetched. Distinct declarations omitted by the per-episode limit are tracked by bounded private fingerprints (up to 4,096 per observation, with no accumulated witness-count ceiling). A subsequent corroborated observation of the exact declaration in the same source scope resolves its witness; withdrawal or unrelated observations do not. Unknown legacy or per-observation exhausted evidence stays incomplete, and resolution does not relax confidentiality restrictions. Retained companion originals also prevent empty-only subscription removal. Incomplete material is visible in
integrity status.
Recognizable external chapter JSON is retained with explicitly declared chapter
images even if its timeline cannot be qualified for delivery. Mixed XML markup
in publisher notes is retained rather than dropping nested text.
The original remains private; eligible RSS grants receive qualified local asset
links, complete qualified description, summary and encoded-content notes in
their respective RSS fields (including inert formatting and qualified ordinary
hyperlinks), qualified JSON transcripts, bounded HTML-to-text transcripts,
bounded UTF-8 derivatives of supported encoded transcripts and subtitles, and
bounded JPEG derivatives of JPEG, PNG or GIF artwork (first image for GIF;
complete original retained after frame/container validation). Structurally
inspected still WebP originals, including large file-backed images, are retained
privately; no WebP derivative or raw serving is provided. Recognized RSS, iTunes
and Podcasting 2.0 metadata and qualified Podlove inline chapters can be
presented; unknown extensions remain private. Optional unavailable material is
omitted, without inventing fields or adding operational diagnostics to the feed.
Unqualified markup and unsafe chapter metadata remain private rather than being emitted as active
content. Description links are not crawled. A unique audio alternate enclosure can
be selected when no ordinary enclosure is declared or when a primary is missing
or structurally unqualified before publication. Authentication failures,
throttling and explicit retry deadlines do not trigger fallback. Ambiguous
alternatives remain unresolved rather than selecting a different edition
arbitrarily; successful alternatives have private repair provenance.
Large plain-text transcripts can be streamed through qualified authenticated
asset links, including byte ranges, after a bounded content and digest check.
Large qualified JPEG/PNG/GIF artwork can receive a bounded metadata-free JPEG
derivative; the complete original is preserved.
Large non-UTF-8 transcripts, structured transcripts and chapter JSON remain private when consumer
transformation cannot be qualified; their original bytes and explicitly declared
chapter-image associations remain owned. No raw image or unsafe text is served.
File-backed acquisition journals record scratch identity before receiving bytes,
prepare the exact digest before no-replace publication, and reconcile only
provably owned files on restart. Unknown occupants remain untouched. Both
archive mounts are required for complete backup and restore; backup and restore
check file-backed claims against the media manifest. Copied in-flight companion
journals remain held. Whole-archive deletion explicitly confirms the number of
file-backed companions as well as episodes, with the original identity/digest
checks. Empty-only removal never discards protected material.

An HTTP declaration or filename alone never qualifies media. Complete identity-encoded
responses with recognized aliases or generic MIME are inspected; contradictory
media type or partial responses are refused. To retry a held never-published
episode, open its Requalify page and confirm the single episode. The operation
checks the local namespace and requires a fresh unconditionally accepted feed
snapshot. A rotated GUID locator requires independently matching original title
and publication time, no contradictory length, and consistent same-generation
retained locator records; private history is preserved. Unconfirmed rotation,
unknown history or names, publication evidence,
repair/deletion/staging holds, paused/retired archives and unavailable identities
remain held. No archived bytes are replaced. Headless equivalents are
`requalify-plan` and `requalify` with `archive`, `episode` and `confirm: true`
for the latter. A requeue is not a promise of acquisition success.

## Backup and restore

Application-owned storage names are visible, including the reserved private
media directory, staging and recovery paths, and incomplete backup markers.
Visibility does not grant access: keep private permissions and explicitly mask
`podcairn-private` from consumers. Do not copy a live SQLite archive with shell
globs; use the supported complete both-root backup procedure. Unknown hidden
files are not removed automatically. Earlier provisional dot-prefixed archive
roots and incomplete restore markers are refused, not migrated or deleted.

With the writer stopped, use `podcairn backup /backup` into an empty private
external directory. It contains both trees, a content/alias manifest, and
`catalogue.jsonl` (portable encoding version 1, separate source schema version
and exact schema fingerprint, typed row records and end count; integers
lossless, BLOBs base64). The first supported bundle manifest is version 3,
kind `v3`, and the first supported source schema is v24. These three identities
are independent. The separately versioned saved deployment configuration is
version 2; the former ineffective `DOWNLOAD_WORKERS` environment variable
is refused. Acquisition scheduling is native.
Earlier provisional bundles and unknown/newer versions are
not supported. Restore reconstructs the verified source schema using embedded
DDL before any supported forward transition; no backup-supplied SQL runs.
Future releases must retain each admitted source schema and its complete table
inventory, verify a private pre-transition database copy, and validate the
exact destination schema and preserved records before committing. This development
baseline registers no predecessor migration or hypothetical future schema.
Keep this entire bundle private.
`podcairn restore /backup` targets distinct empty config/media mounts and
preflights the manifest, logical export, full SQLite integrity and reference
files before copying. Inventory and manifest records are traversed incrementally;
there is no fixed aggregate entry count, manifest byte limit or archive byte
ceiling. Individual records, path depth, safe ownership, checked arithmetic and
actual disk-space admission remain bounded. Restore verifies copied contents and
alias topology, then checks the restored catalogue and settings before clearing the restore hold.
`podcairn restore-logical /backup` performs the same checks on a coherent native
backup and rebuilds the initial schema from its bounded JSONL export on empty
clone mounts instead of copying the database file. It is not a salvage command
for a damaged or incomplete bundle. In-flight intent identities remain held
on either restore path; no automatic intent rebinding. References inside config are
mapped to the verified copied private files; external files must be securely
provisioned separately with the exact backed-up content. Both operations
reserve disk space on the destination devices before writing, including
space for the final catalogue transaction and its journal. An unexpected failed
operation preserves partial state, not an overwrite retry. An uncertain
catalogue transaction or acquisition whose intent cannot be resolved stops
the service; restart only to reopen and reconcile with the archive's writer
locks held. Unknown staging files remain untouched
and are reported as degraded health without exposing their names.

### Restore to a different service identity or permission profile

Use `podcairn restore --remap /backup` or `podcairn restore-logical --remap /backup`
only for a deliberate new destination. Stop the destination writer and prepare
separate empty config and media mounts for the new non-root service UID/GID.
Explicitly select `MEDIA_PERMISSION_PROFILE=private` (both roots 0700) or
`shared` (config 0700, media 0750); for shared specify `MEDIA_READER_GID`
equal to the new service primary GID. Run the restore as that service, never
as root. The command does not change ownership of existing files or mounts.

Keep the original complete backup unchanged. Provision a separate private
transport copy, owned by the new service UID/GID, preserving every relative
path, byte, timestamp, file mode and in-tree hardlink relationship. The bundle
root and its `config` and `media` directories must remain 0700. Do not edit the
manifest or database, follow symlinks, or use a copy containing mixed original
owners, ACLs or out-of-tree aliases. The trusted administrator may assign the
new UID/GID to this disposable transport copy, not to the existing archive.
External secrets still need separately provisioned exact content.

The manifest and catalogue must agree on original ownership and profile; the
transport copy must match their inventory after only the numeric owner mapping.
New destination objects use the selected identity. If the binding changes,
private files, protected originals, staging, recovery and in-flight hardlinks
remain private; only exact qualified, owned published media and artwork are
made readable by the shared reader group. Unknown or damaged bytes are retained
privately. A symlink outside the private media namespace is refused when
remapping to a shared profile rather than exposing its target text. Inspect
recorded unresolved evidence before any further operation. Copied intent
identities remain held and copied RSS grants require individual review, as in
ordinary restore. Keep consumers disconnected until restore has completed and
its private masks and read-only mounts are independently established.

## Optional scheduled catalogue snapshots

The native worker is disabled by default; the service does not require a backup
volume. To enable it, provision a separate private, service-owned directory on
qualified ext4/XFS storage and mount it at `/backup` (0700, correct non-root
UID/GID, no extended ACLs). A suitably provisioned Docker named volume or bind
mount is supported. Never share this mount with a consumer or expose it via RSS.
For example, add to the writer's existing run arguments:

```bash
--mount type=bind,src=/path/to/private-backup,dst=/backup
```

In management, open **Storage → Catalogue backup policy and status**. Select
days, a local clock time, an explicit IANA timezone and the number of copies to
retain. The offered default is daily at 03:00 UTC, seven copies, initially
disabled. Zero disables the schedule and never deletes copies. Manual **Backup
now** is explicitly confirmed and works without enabling automatic snapshots;
when disabled it never rotates copies. Missed runs coalesce into one attempt;
nonexistent civil times are skipped, repeated times run once at their first
occurrence. Settings cannot be changed during an admitted attempt. Cancellation
stops copying and future pruning; a publication or individual deletion already
admitted at a durable boundary may finish. Restart never invents success for an
interrupted attempt.

Each copy uses SQLite's online backup API, yielding between bounded page
batches, with a separate read connection, elapsed-time and free-space admission.
It is not a copy of a live database file. The worker checks the dedicated
mount, distinct root identity and private task ownership; it never falls back
into `/config`, `/media` or the container root. Failed or unconfigured backup
storage is not a readiness failure. The archive's ordinary scheduler does not
wait for snapshot work. A completed directory under `/backup/catalogue` contains
`podcairn.sqlite` (the catalogue database) and `snapshot.json` with the exact
schema and byte digest. Only verified owned copies can rotate after a newer
verified durable publication; foreign, partially published and partially
pruned entries remain held for operator investigation. A recorded success is
not a guarantee that a copy has remained readable. Keep independent backups,
protect the backup mount at rest, and do not manually edit this namespace.

A snapshot contains private catalogue metadata, upstream credential evidence
and consumer verifiers. It does **not** contain archived media, file-backed
companions, deployment settings, external credentials or keys. Retain the
complete stopped both-root backup, or independent consistent config/media
copies, separately. A database-only snapshot is not a complete archive backup.
If all catalogue copies are lost, ordinary archived files remain usable, but
PodCairn cannot safely reconstruct complete identity, metadata, history and
ownership from those files; do not initialize over them.

### Explicit catalogue-only recovery

Stop the writer, keep consumers disconnected, preserve all original evidence,
and work only on separately retained copies of the config and media roots with
their matching archive identity, stable lock files, original permission profile
and non-root numeric owner. Preserve deployment settings and external secrets.
Use an independently retained completed snapshot directory (its original
`snapshot-…` name and both files intact), available privately to the same
service identity. The destination config must not contain a catalogue, SQLite
journal/WAL/SHM or pending restore marker. **Never remove a live catalogue** to
make this command succeed. If any existing or interrupted state is present,
retain it and use separate recovery copies. Run the same image and configured
mounts/identity in a stopped-writer invocation:

```bash
podcairn restore-catalogue /backup/catalogue/snapshot-EXAMPLE
```

The executable verifies the snapshot, both root bindings and locks, current
configuration, then the complete expected archived audio, sidecar artwork and
file-backed companion inventory including digests, permissions and topology.
An older snapshot may be used only when independently retained media matches
that inventory exactly and no unfinished physical intent or unaccounted-for
path exists. Newer unmatched media, missing or modified files, foreign names,
and in-flight physical state cause conservative refusal rather than adoption,
deletion or automatic reacquisition. Refusal before copy does not alter media
or create a destination catalogue; an interruption after copy begins leaves a
pending marker and refuses startup or another overwrite. Preserve all partial
state and return to separate qualified recovery copies. The command does not
remap identities; use full archive restore for explicitly remapped deployment.

A successful restore pauses subscriptions, disables distribution and restores
consumer grants for explicit individual review, requires review of any copied
trusted network rules, disables the backup schedule and resets stale backup
attempt evidence. Network policy review and consumer-grant review are separate.
Review upstream credentials and subscription state, check retained media, and
re-enable only the intended
operations and qualified consumer access. A stale snapshot cannot establish
metadata or credentials changed since it was captured. Never assume unavailable
upstream history can be downloaded again.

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
coordinator state and last progress, scheduled verification configuration,
per-device capacity and reservation observations, recorded incomplete work
and faults, and catalogue backup configuration. `recorded: null` means the
catalogue evidence could not be read, not an empty or healthy archive. The
recorded flags are indexed existence observations; they do not prove absence
of unobserved damage. Verification freshness uses the existing seven-day
window. Missing measurements are unknown, not zero. Root roles sharing one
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

Headless mode exposes no listener. With the scheduler stopped, the same
mounts, saved binding and UID can be used for local management via `podcairn manage`
with bounded JSON on protected stdin. Local filesystem access is the
authorization boundary; a running writer causes refusal. For example:

```bash
printf '%s\n' '{"action":"list"}' | podcairn manage
```

Use a saved headless management configuration and the same two mounts.
Actions are `list`, `show`, `add`, `refresh`, `verify`, `pause`, `resume`, `date`,
`filter-add`, `filter-remove`, `rotate`, `new` and `export`. Use `archive`
(the opaque ID from list), `locator`, `date` (YYYY-MM-DD or empty), `pattern`
or opaque `rule` ID (from `show` → `rule_ids`) as applicable. `rotate`, `new`, and `export` require
`confirm: true`. Supply private locators from protected stdin, not shell
history or arguments. `podcairn manage import` reads OPML from stdin;
confirmed export writes credential-bearing OPML to stdout and must be
redirected to a private destination. A failed new subscription may leave the
old one paused; inspect its state before resuming it. Private archive RSS
is optional and remains disabled until deliberately enabled. `show` returns up to 500 episode entries and, when more
exist, a `next` cursor; pass it as `after` in a subsequent `show` for the same
archive. The browser detail page offers the same bounded continuation.
For trusted network recovery in headless mode, first use the explicit private
settings listing (protect its output):

```bash
printf '%s\n' '{"action":"network-list"}' | podcairn manage
```

The result includes `revision`, `review_required` and `rules`. With the writer
stopped and the existing saved headless configuration, submit a bounded JSON
object on protected stdin. Use `network-add`, `network-edit`, `network-remove`
or `network-review`, the current `network_revision` from the listing, and
`confirm: true`. `network-add` and `network-edit` take `network_rule` with
`name`, `cidr`, `hostname`, `ports`, `enabled`; editing additionally requires
its opaque `id` from the listing. Removal takes `network_rule` containing only
that `id`. Review has no rule object. An enabled wider CIDR or hostname-less
rule (including any such enabled rule in a restored policy) also requires
`acknowledge_broad_trust: true`. A stale revision must be refreshed and the
new state reviewed before retrying. Network settings actions do not scan or
modify media or contact publishers; a pending SQLite journal must be resolved
by normal writer recovery first. These actions share the browser policy,
validation, and confirmation requirements. Never edit SQLite manually.

For a published version use an immutable verified image digest, not a moving tag.

## Integrity verification

Verification observes native, catalogue-owned archive paths without changing
media, ownership or the original acquisition digest. A verified observation
means the bytes matched the recorded SHA-256 and size at the time of a stable
read; it does not establish upstream correctness or decodability. Missing,
damaged, unreadable, unstable/ambiguous, held and unchecked/stale observations
are distinct from ownership. Cards show recorded size, not a live disk scan.
Fresh means checked within the past seven days. Verification never repairs or
registers a new baseline. Offline verification does not run inventory or
interrupted publication recovery, and refuses to open a catalogue with a
remaining SQLite journal. Use normal writer startup for reconciliation.

The built-in optional scheduled pass is disabled by default; set `VERIFY_INTERVAL`
to at least `24h` when initializing/configuring the stopped archive. It runs after
acquisition, uses a durable catalogue cursor and interval, and is limited to
1 GiB, 64 combined audio and companion observations and 10 minutes (or the remaining poll window).
A supported file larger than 1 GiB receives an isolated pass of up to 2 GiB,
with the same time and stable-read limits; a partially used pass defers it to
the next pass instead of skipping it indefinitely. A manual podcast pass uses
oldest observations first with the same limits and isolated-file allowance.
A manual single episode check can read up to 2 GiB in 10 minutes. Cancelled or incomplete reads
never create a verified observation. Use the authenticated Verify buttons and
job status/cancel links, or the offline `verify` management action with an
opaque archive ID and optional episode ID from `show`. A partial pass is not
an archive-wide health certificate. A completed pass can report degraded health;
its result distinguishes coverage from observed audio and companion outcomes.
At a 24-hour interval, seven-day freshness permits at most 448 scheduled
observations in seven days, often fewer because of byte and time limits or
acquisition activity. For an idle archive with similarly sized objects that fit
within the ordinary byte budget, the theoretical ceiling is the smaller of
64 objects and 1 GiB divided by each object's size, rounded down, per pass.
For example, 20 MiB audio files permit at most 51 per day (357 per week);
100 MiB files permit at most 10 per day (70 per week). A thousand 100 MiB files
would require at least 100 passes, or roughly 100 days at the minimum interval,
even without companions, failed reads or acquisition contention. Companions
consume the same budgets; large isolated-file passes and deferred or missed
turns reduce coverage further. These are capacity bounds, not freshness or
completion promises. Longer configured intervals reduce coverage proportionally.
Larger archives cannot rely on scheduled verification alone to keep every object
fresh; use manual passes as needed and expect truthful stale status. Media and
source locators are not exposed.

The catalogue schema is checked against the exact embedded schema at open and
restore. Provision only a fresh archive for this schema; earlier incompatible
provisional schemas are refused rather than automatically converted.

Manual and scheduled verification also check retained companion originals, including those belonging to episodes whose audio has not been acquired. They share the existing byte and observation budgets. Missing, unreadable or mismatched file-backed material and BLOB mismatches degrade completeness status and exclude the asset from private RSS, without replacing its recorded digest. Exact restoration followed by successful verification clears the mismatch. Oldest-first manual verification and alternating scheduled priority prevent either kind of material from permanently monopolizing a pass.

### Exploring the catalogue and current problems

Open **Explorer** from the management navigation, or from an archive page for
that subscription alone. Search spans safely presentable titles, publishers,
authors and descriptions, including withdrawn history and retained retired
subscriptions. Protected text is excluded from search and sorting. Combine date,
acquisition, integrity, companion, hold, subscription and recorded RSS
eligibility filters. Dates are inclusive; undated entries are excluded only
when a date filter is set. Sort by date, title, recorded audio size or integrity.
The complete matching count is computed in bounded catalogue pages; 50 results
are displayed at a time. Opening an episode and returning retains the filters.
A concurrent catalogue write can invalidate a read: return to the first page
and retry. Each page is a new observation, not a frozen search across requests.

**Current problems** summarizes current recorded evidence across subscriptions,
including refresh retry, recovery, missing/damaged audio, companion issues and
stale or unchecked verification. Counts have different units and may overlap;
never add them as a total number of affected episodes. Pausing or retiring an
archive is not itself a fault. Last successful refresh and failure observations
are process-local; persisted retry evidence remains after restart. Use the
linked archive/episode views and existing verification or repair actions.
Resolved observations cease appearing once their underlying evidence clears.
Neither this dashboard nor the explorer scans or hashes the filesystem.

Open an **episode** to inspect its local identity, recorded audio and digest
provenance, acquisition and verification states, publisher description and
associated assets. Current declarations, retained versions and historical
versions are distinguished, with further asset pages when necessary. Only
qualified safe note text is displayed; original bytes remain unchanged and
private links and active markup are not rendered. A zero material count means
no matching catalogue record, not proof that the upstream or embedded material
was absent. Recorded RSS eligibility is not a guarantee of live distribution;
consumer access continues to require the existing resource proofs.

### Acquisition activity and storage

**Activity** combines scheduler observations, bounded recent outcomes and
management jobs with paged catalogue pending, held and retry counts. It does
not start acquisition. The live section refreshes every five seconds while
visible for up to 30 minutes, without replacing focused controls; reload to
continue or refresh catalogue counts. No JavaScript is needed for manual
reload. Times and recent outcomes describe the current process; persisted
retry evidence may survive restart. A scheduled tick is not an ETA for a
particular archive. A feed refresh can succeed while audio or companion
acquisition remains incomplete. Response bytes and average receipt rates are
observations, not publication evidence. Declared HTTP lengths and percentages
are advisory; absent or inconsistent lengths remain indeterminate. Repair
job details remain bound to their management session.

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

### Controlled repair

Repair is never scheduled. The authenticated management UI offers per-episode
repair through a read-only plan, a private candidate preview, and an explicit
confirmation. All mutations use CSRF-protected POSTs and the existing bounded
job coordinator. Reports and approval are bound to the same browser session;
refresh job status to see the result. A session change or service restart may
require waiting for an unapproved preview to expire. Approved durable work
reconciles on restart. Paths that cannot be displayed under the current privacy
context cannot be confirmed in the browser.

Alternatively stop the writer, use headless management mode, and submit
protected JSON through `podcairn manage` using the opaque archive and episode
IDs from `show`:

- `repair-plan`: read-only examination, no recovery or catalogue writes.
- `repair-preview`: prepare and verify a private candidate; returns transaction,
  digest, size, mode, expiry and a private one-use confirmation token.
- `repair-confirm`: submit the same IDs, `transaction`, `confirmation_token`,
  the **returned** mode and `confirm: true` before expiry. Review the preview
  before confirming.
- `repair-cancel`: submit the same IDs and `transaction` to discard a proven
  unapproved candidate, or hold uncertain evidence for reconciliation.

Select `repair_source: "backup"` (default) for an operator-provisioned private
native backup root at `REPAIR_BACKUP_DIR`, separate from both archive roots.
The backup must belong to this archive and the entry must match the recorded
final digest and size. The backup itself is not changed. Select `repair_source:
"upstream"` to consider the current accepted, corroborated enclosure for this
episode. A plan does not promise that upstream media remains available. Preview
uses the same checked transport, limits and qualified media preparation as normal
acquisition; arbitrary source URLs and paths are not accepted.

Use `repair_mode: "missing-exact"` (default) for a missing owned path, or
explicitly `repair_mode: "damaged-exact"` for a damaged owned path. The latter
requires a same-mount ext4/XFS filesystem and atomic Linux exchange; no
unlink-first fallback is provided. Exact repair retains original acquisition
provenance. An upstream preview whose final bytes differ returns
`missing-replacement` or `damaged-replacement` instead. These modes require
separate explicit approval; they establish a new verified baseline while
retaining the previous and candidate digests and provenance in repair history.
Qualified originals are retained byte for byte. The same decoded audio does not
establish that an upstream candidate is byte-identical to the archived original;
any different final bytes require separate replacement approval. PodCairn does
not synthesize new tags or retag existing media in place. The superseded damaged
inode stays private until final bytes and durable repair history are proved.

Keep the same service UID and physical mount identities from preview through
confirmation and recovery (including the container mount namespace). A
copied archive or changed identity is not authorization to publish or remove
files. Approval expires after 15 minutes if not started; durable approved
operations reconcile on restart rather than using the token again. At most two
active repair intents and 4 GiB of candidate reservations are permitted;
upstream preparation also reserves raw scratch capacity. Held private files
retain their recorded identities and occupy real disk space, but do not
reserve additional transfer slots indefinitely. A ready held preview may
resume when a slot is free; expired previews are eligible for safe cancellation. Ordinary failed or
cancelled previews release their reservation only after positively identified
private scratch is verified, cancellation is durably recorded and cleanup is
synced. Unknown or changed evidence retains its hold and recorded ownership.
The scheduler rechecks native journals in bounded passes; a restored exact
identity permits progress without a new approval for already-authorized work.
If the subscription changes before publication, a proven unpublished private
candidate is cancelled; a fresh repair requires a fresh approval. Stop
the writer and preserve a complete protected backup for verified reconciliation
on a separate clone; do not remove held files or edit catalogue rows to force
retries. A plan or preview is not a repair,
and a failed job or command does not imply that publication never started.

Retained companions have an additional stopped-writer headless exact repair
path. Use `companion-list` with the archive ID and optional `after` cursor to
find opaque companion IDs, storage kind, verification status and unresolved
repair transactions. Use `companion-repair-plan`, then
`companion-repair-preview` with `companion` set to the selected ID and the
configured private `REPAIR_BACKUP_DIR`. Select `repair_mode: "damaged-exact"`
for a damaged catalogue BLOB or file, or `"missing-exact"` for a missing
file-backed original in its existing owned directory. Neither replacement
with different bytes nor arbitrary paths/URLs are permitted.

For catalogue BLOBs the backup database must match its unique manifest entry,
archive binding and retained original digest. The candidate size comes from
the verified backup because inline BLOB claims have no separate original
length column. Preview bytes are private and bounded by the BLOB limit;
restoration, verification, repair history and token consumption commit in one
SQLite transaction. Copied restores invalidate pending BLOB approval tokens.
For file-backed originals the manifest entry must match both recorded digest
and length. The existing private staging directory holds the verified preview;
missing originals use no-replace rename, and damaged originals use qualified
atomic ext4/XFS exchange. The old inode is retained until exact publication,
directory sync and immutable history commit have been proved. A copied file
repair journal remains held, not automatically authorized on a new mount.

To reconcile a copied companion acquisition or file-repair journal, stop the
writer and supply the **original in-flight backup used for the restore**, not a
new backup of the held clone, in the private `REPAIR_BACKUP_DIR`. First issue
`companion-clone-plan` with `archive`, `repair_mode: "acquisition"` (one journal
per podcast; `transaction` may be omitted for discovery) or `repair_mode:
"repair"` with the original `companion` and `transaction` from `companion-list`.
The plan verifies the complete backup inventory and its original catalogue,
recorded inode ownership, exact affected bytes, absence and single-link
names. It returns an opaque transaction identifier and a confirmation token.
Use `companion-clone-confirm` with the same fields, the returned `subject` as
`transaction`, `confirmation_token` and `confirm: true`. Recheck the plan if
anything changes. The new ownership mapping and manifest evidence commit
before the native recovery operation. An unpublished copied repair preview
is cancelled, never reauthorized by its old token; already-approved exact
repairs may finish under fresh confirmation, including qualified exchange.
An original unidentified scratch file, changed backup/clone bytes, unexpected
occupant or unproven topology stays held. A verified prepublication repair
backup preserves its recorded damaged or missing target without changing the
original baseline. Other damaged-file backups still fail qualification. The
full backup verification uses the existing bounded offline command deadline;
use a verified quiescent backup when reconciliation cannot establish proof.


`companion-repair-confirm` requires the same archive, companion, mode,
transaction, confirmation token and `confirm: true` before expiry;
`companion-repair-cancel` discards an unapproved preview using its transaction.
The local UID, prior observed bytes, source and catalogue generations,
original digest and candidate are rechecked. File repairs additionally bind
both directory and file identities. Both paths share the two repair reservation
slots with episode repairs. Unidentified scratch remains held; approved work
reconciles at restart, and unresolved file repair journals block destructive
archive removal. Confirmed history survives backup and restore. No browser
companion-repair operation or automatic repair is currently provided.

### Operational recovery and retry limits

Ordinary refresh, verification and startup recheck previously held folder and
file namespaces. A temporary obstruction is not an enduring archive decision.
Known episode conflicts can clear only when a fresh current feed independently
corroborates the original identity; original ordinals, claims and hashes remain
unchanged. Unallocated ambiguous identities retain bounded independent evidence
(200,000 observations or 64 MiB per subscription, whichever comes first).
At raw-history exhaustion, a compact tier retains full-width identity digests
and separate title, date, and locator evidence. Its growth is governed by
checked disk reservation and actual catalogue storage, not a second fixed
identity-count ceiling. Missing fields are not contradictions; incomplete GUID
evidence can recover with a sufficiently corroborated singleton in the same source and
locator scope. Conflicting known fields remain held. Proven resolutions release
capacity before new reservations are counted. No truncated fingerprint buckets
are used. If actual resource admission fails, a snapshot requiring another
reservation is rejected atomically: no new identities, ordinals, locators,
metadata or validators are accepted. A bounded current proof permits only
existing exact locators independently corroborated by the rejected response;
contradictory, changed or absent items do not gain that authority. Full refresh
is required until a complete snapshot can be accepted again. Stable root inventory releases absent unowned unknown names in
bounded batches, but retains owned, ambiguous and physically present names.
Empty-only subscription removal does not delete the directory; its name remains
reserved while present. Unrelated private scratch does not prohibit otherwise
qualified operations. Startup preserves native journals and their recorded physical topology,
namespace and authority, including interrupted acquisition, approved repair
and deletion. Copied journals remain held until their original authority can
be positively verified. Unknown private scratch is reserved without granting
ownership and does not block unrelated qualified operations. A restored acquisition that never created any file may be
abandoned after anchored absence checks; actual copied physical authority is
not rebound by digest alone.
No past observation alone authorizes a duplicate or replacement archive file.

Feed, media and cover failures use per-subscription exponential backoff from
one minute to one hour, with bounded Retry-After handling for HTTP 429 and 503.
These statuses also defer other upstream operations for the affected subscription,
including manual refresh, explicit requalification and upstream repair previews.
At most four current retry records per subscription survive restart; successful
work clears elapsed corresponding records without shortening newer upstream
holds. The native scheduler reads these rows by subscription instead of
loading the entire retry registry into memory. Ordinary scheduler refresh can
requalify one eligible never-published held episode per subscription every 15 minutes.
User pause, filtering, retirement and explicit archive actions remain separate
from operational recovery. Restore copies with changed physical identities,
unknown files and genuinely contradictory evidence still need investigation.

## OPML

Import subscriptions from another podcast app:
1. Export OPML from your current app
2. Open podcairn, go to "Add", upload the OPML file

Export subscriptions deliberately through the authenticated CSRF-protected POST form.
Full OPML includes private feed URLs/credentials; protect the download. It is not
a catalogue backup. Native exports assemble a complete consistent snapshot,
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

Open **Preview proposed acquisition filters** on the podcast detail page. Select a date
change and/or add, remove or replace a skip pattern. The preview evaluates the
combined rules against known catalogue observations without fetching the feed,
queuing downloads or changing settings. It counts exclusions and shows paged
examples, including separately retained and not-retained episodes. Protected
metadata is not exposed or tested through the preview; if it could change the
result, the count is marked undetermined. Newly published or changed upstream
items may produce different results on subsequent refreshes.

Apply explicitly to save the proposed settings. Proposals expire after ten
minutes, are private to the current session, and must be repeated if settings
change before application. Existing archive files are not removed by filters.
If the catalogue changes during evaluation, retry rather than relying on a
partial result.

## License

MIT

### Subscription lifecycle and acquisition

Pause is reversible. Unsubscribe stops acquisition, retains all media and
metadata, and moves the subscription to **Unsubscribed archives**. Resubscribe
explicitly restores it. **Export sensitive OPML** under **Tools & preferences**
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
removed. Native approved deletion journals are rechecked automatically when
their original namespace and remaining exact evidence can be established.
A changed or copied identity does not authorize removal.
After all owned files are removed, PodCairn removes the verified empty
podcast directory (never recursively), synchronizes the media root, and
releases its name reservation. A new subscription can reuse that name.
Restored deletion journals are held, never automatically replayed on a clone.
Artwork without recorded digest evidence blocks deletion.

Fresh archives use the canonical catalogue version 24. This baseline does not
admit catalogues from previous schema versions or unknown future schemas.
Startup refuses unsupported schemas rather than converting or resetting them.
Do not use a different writer to change a refused catalogue. Retain the
original archive and its backups. A future supported upgrade must verify an
exact pre-upgrade database backup, preserve archive identities and retained
state, and validate its destination schema and integrity in a transaction
under both exclusive archive locks before scheduling or serving requests.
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
catalogue with an older copy after new writes.

Adding or refreshing a feed schedules acquisition promptly. The native
coordinator drains eligible backlogs in fair bounded passes, continues pending
work at one-minute intervals, and backs off failed podcasts without overlapping
acquisition turns or same-archive writes. Feed polling still uses `POLL_INTERVAL`. The RSS enclosure size is advisory
when an independently framed HTTP response is complete; discrepancies are
logged, and incomplete transport, caps, identity conflicts and media validation
still cause refusal. Artwork uses bounded safe local reencoding and no-clobber
publication from private staging. An interrupted or occupied artwork path is
held, not adopted or overwritten.

## Optional private archive RSS

This feature is disabled globally and for every podcast on initialization and
copied restore. Open **Private RSS** in management to enable distribution
globally, then enable individual podcasts and create per-archive credentials.
Choose HTTP Basic Auth (the default) or a private RSS access URL. Both can
be used for the same archive, with separate grants per client.

For Basic Auth, use the displayed HTTPS feed address and supply the generated
username and password separately. For a client that cannot send Basic Auth
on every request, choose Private RSS access URL and paste the complete HTTPS
URL into the client. No username/password prompt, cookie or custom header is
needed. The opaque capability is part of the archive path
(`/archive/<archive-id>/url/<grant-id>.<secret>/feed.xml`); all locally served
resources from that feed carry the same scoped capability. A dedicated path
segment avoids query-parameter merging and ambiguous authentication; it is
not protection against URL logging. Anyone possessing
such an address can read the corresponding archive, not other archives or
management. Prefer Basic Auth when the client supports it to avoid credentials
in request URLs. Do not copy private URLs into messages, shared client exports,
logs or other untrusted services. Clients may retain or sync URLs and history;
PodCairn cannot control their handling of the secret.

Store the password or private URL securely: the secret is shown once, stored
only as a verifier, and excluded from ordinary exports. Copy the displayed
value using the copy control or select it manually. Optionally name each
credential for its client (up to 40 characters; no passwords or URLs). The
credential ID distinguishes duplicate names. Up to eight independently
managed grants per archive are supported; there is no aggregate archive-count
limit imposed by credential issuance. Rotation preserves the type and client
name but issues a new identifier and secret. Update the client's subscription
and refresh its feed to obtain new resource addresses. Previously cached
private URL resource addresses cease to authorize new requests after rotation.
GUIDs, archive identities and retained files are unchanged. Revoke a grant
or rotate it on the archive's management page, then confirm the selected
archive, credential and action. Confirmation expires after ten minutes or
when the selected credential or activation changes; Cancel makes no changes.
Global and individual disable deny new admissions while retaining grants for
deliberate later re-enablement. Already admitted transfers may finish within
their bounded transfer time; previously downloaded bytes cannot be recalled.

Canonical schema 24 retains verifier-only grants and private labels in both
full backup restore modes. On copied restore, global and per-archive distribution are disabled
and every restored grant requires explicit individual review. Re-enabling
distribution alone does not reactivate restored credentials. A backup may
predate a later revocation or rotation: revoke or rotate any grant whose
current trust is uncertain; explicitly reactivate only a known trusted grant.
No backup can establish changes that happened after it was taken. Earlier
provisional schemas and bundles are not admitted by this baseline. A future
supported in-place forward transition must preserve the current archive's
identities, grants and distribution state; that is distinct from copied restore.
The archive OPML export contains only credential-free local feed addresses;
it is distinct from sensitive upstream-subscription OPML.

Only the configured HTTPS host and existing trusted TLS/proxy boundary are
accepted. A reverse proxy must allow the archive path to reach PodCairn's own
authentication, forwarding Authorization for Basic Auth and passing private
URL paths unchanged. Do not normalize, redirect or rewrite token-bearing
paths. Disable access/error logging for these paths or redact the entire
request target, including query strings and any original URI or referer
headers. Review tracing, metrics and proxy diagnostics as well; do not log
Authorization headers. Do not cache archive responses in shared proxies.
The application uses private/no-store and no-referrer responses, refuses
noncanonical or ambiguous archive credentials, and does not expose a static
media directory. External-management mode must independently authenticate
management paths and overwrite identity/TLS/client headers as documented.
There is no unauthenticated distribution mode or insecure fallback.

Local GUIDs and credential-free enclosure identities remain stable across
credential rotation; private URL resource addresses necessarily change. Feeds
include eligible archived history. Explicitly observed standard RSS and iTunes
show-cover roles are delivered separately when their current retained originals
qualify. Identical originals can share one asset identity. Absent or unqualified
roles are omitted, including when role evidence is unavailable. The management
JPEG sidecar is not an RSS resource. Physical namespace scans use bounded pages
without a fixed lifetime directory-entry limit. The upstream input-window
limits do not limit the accumulated history. XML is assembled in bounded
episode batches and companion-reference pages, with no separate lifetime companion-reference
ceiling. A complete response is staged before sending HTTP success: up to
1 MiB in memory, then an anonymous, mode-0600 file in the existing protected
media directory, subject to incremental shared disk reservations and checked
size arithmetic. There is no fixed aggregate response-size ceiling on this
staging path. Individual companion projections remain bounded. No named spool
files containing staged response bytes or persistent duplicate archives are created.
If O_TMPFILE is unavailable, the writer can create an exclusive empty inode in
its anchored private directory, check its identity, and unlink it before writing
any response bytes. An interruption before unlink can leave an empty unknown
entry; do not adopt or automatically remove it. Only when anonymous and
unlink-on-open staging are unsupported does the bounded 64 MiB memory fallback
remain. Insufficient time, storage or incomplete inventory evidence fails the
entire feed rather than silently truncating it. Missing, unowned, held,
prepared, aliased, mismatched or unverified entries are omitted. Both feed
and media admission check the owned file's size, inode, permissions and digest.
An uncertain operational error opening or inspecting a file or cover fails
the feed with 503 rather than silently omitting history.
Bounded in-memory least-recently-used caches retain completed digest and
metadata qualification evidence for four maximum-sized feed working sets.
Evidence is keyed to the exact file identity, stat metadata and, for metadata
qualification, the current disclosure context. This avoids rehashing or
reinspecting unchanged files on refresh and range requests.
Ordinary cold feed assembly has an eight-second budget. A feed with more
than 512 eligible episodes, 8,192 retained transcript rows or 4,096 private
locator records, or a large physical directory, can use one separate
large-assembly slot, following ordinary authorization and admission. An authorized
short assembly that exhausts its budget or requires an incomplete proof can
also request this slot on a later retry, even below the count thresholds.
Counts and hints are advisory: if the long slot is occupied, the request may
still complete under its original ordinary budget. The long slot uses
client/service cancellation rather than a fixed whole-feed deadline;
per-object limits remain. A bounded in-memory hint is not authorization. It holds the podcast lock during assembly;
authenticated management mutations for that podcast can request cancellation.
Other work for that podcast may temporarily be busy. Large staged transfers
share the existing stream slots and release the podcast lock before sending
bytes; grant eligibility is checked again at admission. An incomplete feed
returns 503 rather than partial history. Successfully verified entries and up to 16
incomplete hash prefixes remain in memory for subsequent requests, so even
a single slow file can make progress across deadlines while its identity and
stat metadata remain unchanged. Concurrent requests for the same incomplete
file may receive 503; cache eviction or a restart requires fresh verification.
Interleaved cold feeds share these bounded caches and may delay progress;
client retry behavior is not guaranteed. Repeated failures on large feeds
can indicate insufficient free disk, unavailable anonymous-file staging,
verification or assembly cost, or incomplete namespace evidence. Check storage
and integrity status without modifying archived originals. Local archive
access and previously known eligible authenticated media URLs remain available
when their own admission checks pass; no complete RSS result is claimed if
assembly exhausts its budget. Admission limits return HTTP 429
with `Retry-After: 1`; callers should respect the hint rather than retry in a
tight loop.
External archive writers are
unsupported. Read-only streaming supports GET, HEAD and one byte range,
with two concurrent stream slots and a 10-second write-idle deadline. Individual
media/asset requests retain their 15-minute total and 25-second verification
caps; admitted complete feed transfers are idle-bounded rather than capped by
an aggregate feed duration. A response admitted before
revocation or deletion may finish within those bounds. No playback state,
tracking or client sync is implemented. Paused and unsubscribed archives can
remain available if explicitly enabled. Actual client interoperability must
be verified on the target client before deployment.


### Bulk actions and local labels

Use **Bulk actions** to select explicit subscriptions across pages, including
when filtering by a local label. Changing pages or filters does not select or
remove subscriptions implicitly. Preview refresh, verify, pause or resume,
then confirm the eligible targets. The scheduler retains its existing admission
and deduplication rules; each target reports its own outcome, including stale
or ineligible subscriptions and queue refusals. Refresh admission is not a
successful download. Verification examines current retained evidence; pause and
resume explicitly set the requested state rather than toggle it. No bulk deletion,
repair approval or other destructive operation is offered. A batch is limited to
200 targets (the existing queue bound). Selections and results are private to the
management session, bounded to 16 sessions and expire ten minutes after the last selection or action change, or on process
restart. Re-select refused targets after reviewing outcomes.

Use **Local labels** to create, rename or remove private groups, and the archive's
label page to change its assignments. Names are trimmed, valid UTF-8, at most
64 Unicode code points and 256 bytes; control and format characters are rejected.
Uniqueness uses Unicode lowercase, not locale-dependent or canonical Unicode
normalization. A maximum of 128 labels and 32 assignments per subscription is
supported. Concurrent assignment edits must be reviewed and retried. Removing a
label removes its assignments only. Labels filter subscriptions, the explorer,
problem overview and bulk selection, including an unlabelled filter. They are
included in private physical and logical backups and removed from assignments
when an archive is deleted. They never alter publisher metadata, acquisition
policy, archive paths or consumer RSS/OPML. Do not put credentials in labels.

### Private visual verification for maintainers

The existing browser-tagged tests use synthetic local archives and actual
Chromium, including ordinary and script-enhanced forms. To save captioned
browser captures for private review, create a new service-owned local directory
with mode 0700 and set `PODCAIRN_PRIVATE_SCREENSHOTS` to its absolute path for
an authorized local run of the browser tests. Each test family creates a new
subdirectory with PNG files and a `captions.json` manifest; an existing family
directory is refused. Use `BROWSER_BIN` to identify the authorized Chromium
binary. Do not enable captures in public CI or use a production archive, real
subscription locators, real credentials or shared storage. Captures are not
uploaded by the test harness and are not a substitute for the browser checks.
Public documentation screenshots must be separately selected synthetic captures,
checked for exact source provenance, image integrity, visible sensitive content
and embedded metadata. Never publish credential-bearing screens, raw capture
archives, logs or real archive data.
