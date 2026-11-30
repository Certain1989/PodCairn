# Maintenance and release procedure

## Routine maintenance

Dependabot proposes Go application/probe module, Docker and GitHub Actions
updates. Review dependency graphs and both module locks together when changing
SQLite or its generated libc. Keep Go's exact patch synchronized across the
builder, validation and development tools; review Alpine builder package pins,
CA bundle, BuildKit, scanners and vendored UI assets. Check upstream Podstash
for independently applicable fixes without importing incompatible code or
changing archive scope. Review these items monthly and address urgent reachable
vulnerabilities promptly. Weekly Validate runs already check Go advisories,
native builds, race tests, runtime/builder images and exact binary scans; do not
replace a failed scan with an advisory-only report.

The weekly **Dependency maintenance inventory** workflow measures the embedded
SQLite version using the native probe, compares application/probe module pins,
queries NVD for that exact version and compares fixes in SQLite's own advisory
table. It compares supported Go patches, Oat, BuildKit, Trivy and govulncheck
against tracked pins, the current Go builder tag against its pinned multiarch
digest, and both Alpine architectures' overlay and CA package versions against
the official repository indexes. A possible SQLite CVE, dependency drift or
incomplete query fails the monitor; a CPE match is a triage signal, not proof
of reachable impact, and no matches are not proof of safety. The maintainer
reviews upstream Podstash changes monthly using the reported head, and checks
actual builder SBOM and CA digest whenever the base is updated. The inventory
does not automatically modify dependency pins. Scheduled failures
and recovery update one bot-owned incident per check, without copying logs into
issues. Dependabot proposal volume is capped per ecosystem.

A dependency update is not accepted until the complete candidate passes its
required checks. Do not automatically merge or float dependency versions.
Use synthetic data exclusively in tests and public reports.

## Release preparation

Use Semantic Versioning, starting at 1.0.0: patch releases for compatible
fixes and routine dependency maintenance, minor for compatible features, major
for incompatible public interfaces or storage changes. The authoritative
application version is `pkg/podcairn/VERSION`; update it and add matching
release notes at `docs/releases/vX.Y.Z.md` in a reviewed release PR.
Git tags use `vX.Y.Z`; GHCR image tags use `X.Y.Z` without `v`. The application
reports the embedded version via `--version` and the browser footer. OCI
metadata records both the version and exact source revision. The catalogue
schema version is independent.
Integrate it only after successful validation. Create the explicit version tag
at the approved integrated revision, not at an unrelated or dirty checkout.
The OCI index, archive checksum, successful Validate run and attempt must identify
the same candidate. A successful main push does not itself authorize publication.

Use immutable version tags and digest-pinned deployments. Never republish or
replace an existing release tag. Keep the validated original OCI archive and
scan receipts, runtime and builder CycloneDX SBOMs and their binding records, and preserve the index through any registry transfer. Verify
both platform manifests and the public pull by digest before considering the
release complete. Publish the GitHub release only after reviewing the draft notes
and recorded digest. No mutable `latest` alias is assumed.

The existing interactive `tools/publish-oci.sh` remains available for explicit
owner-controlled recovery and manual release, as described in Development.
Use qualified Skopeo 1.13.3 for the current candidate; a version change requires
requalification. Manual publication requires both scan receipts and both SBOM
bundles from the approved run and independently verifies anonymous registry
access and every OCI blob. Do not run a manual publisher concurrently with an
automated release.
If a transfer partially succeeds or a tag is occupied, stop and verify the
remote index and blobs; do not delete, overwrite or blindly retry the tag.

### Automated publication

Before using the workflow, configure the `release` environment to allow only
`main` deployments and require a trusted maintainer's approval where supported.
Confirm repository write access is limited to trusted maintainers, and that the
GHCR package grants the repository Actions token write access and is public.
Do not create a long-lived package-write token for Actions. The owner creates
the version tag and dispatches **Publish qualified release** on `main`, entering
the exact current revision, successful main Validate run/attempt, OCI index
and archive checksum (shown in the candidate job summary). A distinct read-only job checks the run, jobs, artifacts,
provenance and freshness. The privileged job repeats checks, stages an exact
local transfer, refuses existing tags, publishes with the ephemeral token and
checks the remote image anonymously before creating a draft GitHub release.
The draft retains both platform runtime and builder SBOMs, their exact binding
records, and scan receipts; builder SBOMs describe separately scanned builders.
The release is not automatically made public. If any step after upload fails,
inspect the existing tag and recover manually; do not rerun the dispatch blindly.
