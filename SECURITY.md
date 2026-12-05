# Security policy

Report suspected vulnerabilities privately through GitHub's private vulnerability
reporting feature (when enabled), rather than a public issue. If unavailable,
contact the maintainer privately before sending sensitive evidence. Do not include
subscription URLs, credentials, real archives, personal information or production
logs in public issues, pull requests or test fixtures. A minimal synthetic
reproduction with the affected revision/image digest is preferred.

Security maintenance targets the current supported release and current main;
older revisions may lack fixes. Unreleased development functionality is not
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
