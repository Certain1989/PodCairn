# Security policy

Report suspected vulnerabilities privately: on the repository's **Security** tab, choose
**Report a vulnerability**. If that button is missing, open a public issue that only asks
for a private contact, without any details of the problem. Do not include
subscription URLs, credentials, real archives, personal information or production
logs in public issues, pull requests or test fixtures. A minimal synthetic
reproduction with the affected revision/image digest is preferred.

Security fixes go into the newest release, including a pre-release of the 2.0.0 line, and
into current main. Older releases and revisions may lack them. Unreleased development functionality is not
an announcement of support or a security certification. There is no promised
response time or support SLA.

PodCairn assumes one exclusive archive writer, a trusted host and administrator,
private configuration, restricted management access and an independently masked
read-only consumer mount. It is not a multi-tenant hosting service. See the
[operator guide](docs/operator-guide.md) for the supported network and storage
boundary. Credential filtering is best effort, not a guarantee that upstream
publisher text contains no secrets. Consumer access URLs are bearer secrets;
protect them like passwords, including in proxy/client logs and exports.
Management Basic/OIDC/external authentication is separate from private RSS
credentials. Use HTTPS and the documented trusted-proxy boundary. Protect
full backups and catalogue snapshots as private credential-bearing material.
