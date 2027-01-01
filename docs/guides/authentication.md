# Management authentication and network policy

[Operator guide](../operator-guide.md) · [Project overview](../../README.md)

**Version 2.0.0 (schema 40).** For version 1.0.0, use its [tagged guide](https://github.com/Certain1989/PodCairn/blob/v1.0.0/docs/operator-guide.md).

[Native OpenID Connect (OIDC)](#native-openid-connect-oidc) · [Example: Authentik](#example-authentik) · [Limits for signing in](#limits-for-signing-in) · [Stopped-writer administrator recovery](#stopped-writer-administrator-recovery) · [Acquisition network policy](#acquisition-network-policy)

## Native OpenID Connect (OIDC)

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
| `OIDC_REQUIRED_GROUP` | Optional exact member of the signed group claim array; upper and lower case and spaces count, and quotes in a Compose list entry become part of the value |
| `OIDC_GROUP_CLAIM` | Group claim name; default `groups` |
| `OIDC_SCOPES` | Space-separated scopes; default `openid profile`, `openid` required, no `offline_access` |
| `OIDC_PROVIDER_NAME` | Login button label; default `OpenID Connect` |
| `OIDC_AUTO_LOGIN` | `false` (login button) or `true` (automatic redirect from management documents) |

Configure at least one of the subject and group restrictions; if both are
configured, both must match. Every permitted identity has the same existing
administrator authority, including deletion and RSS grant management. Restrict
membership and enforce MFA at the provider. Names, email addresses, unsigned
UserInfo claims and proxy identity headers are not authorization substitutes.

### Example: Authentik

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
  - type: bind
    source: ./secrets
    target: /run/podcairn-secrets
    read_only: true
    bind:
      create_host_path: false
```

Use this fragment with the hardened [HTTPS management Compose example](installation.md#https-management-with-docker-compose), retaining the non-root identity, read-only root filesystem, dropped capabilities, network isolation and explicit initialization boundary. Pre-create the intended host mounts; do not duplicate YAML keys. Remove any `AUTH_PASSWORD` setting when switching to OIDC and explicitly
remove the unused Basic hash-file reference. Provision the secret file
as mode 0600, owned by the service UID, in a protected separate directory;
mount the directory rather than the individual file. Never put the secret
under `/config` or `/media`, into Compose text or into Git. The same deployment
bootstrap and external secret are needed when selecting OIDC on a restored deployment.
Use an ordinary trusted TLS certificate for the provider. Discovery, token and
JWKS requests use a separate bounded HTTPS client with certificate verification,
no redirects or environment proxy. The explicitly configured issuer controls
these endpoints, which may be on private networks; trust the provider and
restrict egress to the intended service. Endpoint URLs with query strings are
not supported. Suppress request query logging for the callback and redact
OIDC credentials/cookies in reverse-proxy and provider diagnostics.

### Sign-in problems

The browser only says that a sign-in was refused. The container log has one
`sign-in failed` line with the `stage`, a `reason` and an `action`, never a
secret, code, token or claim value:

| Stage | Usual cause |
|---|---|
| provider discovery | Provider unreachable, certificate not trusted, or `OIDC_ISSUER` differs from the provider's issuer, often only by the final `/` |
| callback validation | Sign-in expired, was started in another browser, or the provider returned an error |
| token exchange | Wrong client ID or secret, or a different redirect URI registered |
| token parsing | ID token encryption is on, or `openid` is not in the scopes |
| signature verification | No asymmetric signing key selected for the application |
| issuer, audience, nonce | The token is for another issuer, client or sign-in |
| timestamps | The clocks of the two hosts differ by more than a minute |
| group or subject authorization | The account is not in `OIDC_REQUIRED_GROUP`, the name differs in upper and lower case, or the group claim is not in the ID token |
| session creation | Too many active sessions |

A provider certificate from a private CA needs a bundle with that CA mounted
into the container and named by `SSL_CERT_FILE`.

Login transactions expire after five minutes. Local authenticated sessions
expire no later than 30 minutes or the ID token expiry, whichever is earlier,
and are bound to the trusted client IP. If the provider issues ID tokens that
are valid for only a few minutes, PodCairn asks for a new sign-in just as
often; an hour is a sensible token validity for this application. The log shows
the length of each new session. A form sent after the session ended leads to
sign-in and then back to its page; nothing is submitted, so use the button
again. Restart invalidates all transactions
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

## Limits for signing in

With Basic Auth and OpenID Connect, attempts to sign in are limited for each client first and then
for all of them together. One client is an IPv4 address or an IPv6 /64 network. Clients that PodCairn
remembers as signed in share an allowance of their own. PodCairn remembers up to 256 clients, at most
until it restarts. If there are more, it forgets the one that was idle for the longest time, and one that
has signed in only if there is no other. Management pages and private feeds remember their clients separately. With OpenID
Connect, one client can have 16 unfinished sign-ins at a time. If PodCairn says that it is busy, wait a few
seconds and try again. Behind a proxy this needs the right client address, see
[Basic authentication](installation.md#basic-authentication).

## Stopped-writer administrator recovery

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
stop the writer and supply a headless deployment for the one-off command.
Retain both bound roots, numeric service UID/GID, profile and any required
external input mounts; omit listener and authentication inputs, especially
`AUTH_PASSWORD`. After adjusting the Compose service environment accordingly,
use protected local management:

```bash
printf '%s\n' '{"action":"list"}' | docker compose run --rm --no-deps -T \
  -e MANAGEMENT_MODE=headless podcairn manage
```

Headless mode opens no listener (including RSS), and does not create an
anonymous management gateway. Bootstrap configuration is supplied externally on every invocation. Recreate the
service with the intended environment; there is no persisted authentication fallback
or need to save credentials using `configure`. Local preference recovery remains
available through stopped `configure list`, `patch` and `reset`, independently of
HTTP authentication. Remove initialization flags. A second
writer, missing required credential, ambiguous credential source or invalid
listener configuration is refused. Recreating the service invalidates old
management sessions; archive identity, stable episode paths and independent
RSS grants are not reset by administrator or transport changes. The upstream
subscription's credentials are separate. A username and password are changed
under **Feed login** on the podcast page; for a new address use the confirmed
source rotation operation for the same archive, never delete and re-add to
replace its locator. Private upstream locators must enter only through the protected
management channel, not command arguments or logs. Rotating a distribution
grant itself remains an explicit separate authorization change.

## Acquisition network policy

![Restored network rules awaiting review (synthetic browser capture).](../screenshots/network-settings.png)

The old `HTTP_TIMEOUT` setting is retired. Feed/cover/media deadlines are
2m/1m/60m, respectively; DNS/connect and TLS 10s, header 15s, body idle 30s.
By default acquisition allows only HTTPS on port 443 to globally reachable
DNS results. A publisher's plain `http://` feed, media or artwork address on
the default port is requested as `https://` with the same host, path and
query; the declared address stays its identity, nothing is sent in cleartext,
and an address that does not serve HTTPS fails with an outbound-policy
problem.

For a server without working HTTPS, a podcast can opt in to an **unencrypted
HTTP fallback**, at Add or under the podcast's settings (off by default; enabling
it needs an acknowledgement). HTTPS is still tried first. Only when that
connection fails is a declared `http://` address on the default port retried
on port 80 of a public address in cleartext. The fallback never applies to an
address declared as `https://`, to other ports, or to addresses with
credential-named query parameters, and a redirect from the cleartext response
must lead to HTTPS. Others on the network path can read and alter such
requests; downloaded files still pass the ordinary qualification before
delivery. The choice affects only that podcast. Explicit enabled trusted network rules may authorize narrowly
scoped private IPv4, ULA IPv6 or CGNAT destinations and explicit HTTPS ports.
All resolved addresses must be authorized; rules match address, optional exact
hostname and port together. The name of a server on port 443 is always looked up first,
because only the answer shows whether it needs a rule. For another port, nothing is looked up
unless an enabled rule names that port and, if it has one, that hostname. Other special-purpose ranges, literal IP URLs,
userinfo and downgrade redirects remain denied. Ordinary TLS chain and hostname
verification apply. Directory provider traffic is always public-only.
Acquisition uses a fresh HTTP/1 connection for every request and redirect;
a bounded request admitted before a policy change may finish, but later
requests and hops check the current policy. Deploy independent egress
filtering. No proxy environment trust.

Open **Settings → Network** to inspect saved rules and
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
