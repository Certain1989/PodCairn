# Maintenance and release procedure

The development source version and catalogue schema are independent of
publication. Consult the [release index](releases/README.md) and actual
GitHub Releases records; a prepared notes file is not a release. The current
schema-30 baseline deliberately refuses older provisional formats. Future
supported upgrades and restore transitions must be qualified before distribution.

## Routine maintenance

Review the locked Go module graph. `tools/toolchain-pins.json` is the single
source for the Go SDK, `govulncheck`, Trivy, BuildKit, FFmpeg, GCC major,
Debian glibc and runner versions. To upgrade, keep a copy of the old manifest,
edit the manifest, then run `python3 tools/check-toolchain-pins.py --update
OLD-COPY` to rewrite the remaining literal consumers (workflow YAML,
Dockerfiles, review records and documentation) and check them. Review records
bound to a changed version still need a new review. Review the signed Debian snapshot,
per-architecture base manifest and native package locks before changing them.
Keep the checked-in FFmpeg source, patch, notices and scanner pins aligned with
the material actually used by both producer jobs. Review new advisories
weekly and triage material findings promptly.

Validate uses the supported GitHub-hosted Docker Engine on native AMD64 and
ARM64 against the same authenticated Debian 13 build root. Signed package setup
uses a disposable writable container layer. The supervisor samples the layer
and disk reserve every five seconds, with a 3 GiB budget and a 3 GiB reserve.
The device can grow between samples. Compilation and recipient relinking run
in separate networkless, read-only containers with bounded private scratch
space. The producer evidence records the exact package inventory, prepared
image identity, writable-layer samples, output hashes and cleanup.

The full route runs native, runtime, browser, race and filesystem checks on
substantive changes. Archive-scale tests also run on `main` and monthly. Weekly
security-only validation refreshes the last applicable fully qualified `main`
bytes using fresh source, vendor, linked decoder, Go and exact image checks.
It fails closed on missing prior evidence, relevant scope changes or scanner
failure. Protected release still requires fresh exact-main full qualification.
The mandatory `source-security` job runs independently of the media-dependent
`source-check` job. Full qualification requires both.

For native FFmpeg, a source-only advisory record may be explicitly pending
while both exact native producers collect configuration, linker and binary
evidence. The aggregate and release gates require a final record for
each architecture; missing producers, unresolved matches or incomplete evidence
remain failures.
Test-only signed Ubuntu package retrieval has bounded retries and a separate
installation budget for functional and deep validation; test timeouts and
required tools are unchanged. The
immutable multiarch candidate proves the actual distributed static builds, rather
than separately compiled host binaries. Do not
replace a failed scan with an advisory-only report. Go scanner jobs retrieve
and validate the authoritative bulk vulnerability database independently, use
an immutable local snapshot for their scans, and record its SHA-256, retrieval
and scan completion times, and advisory modification timestamp. An unchanged
Go advisory modification timestamp is not stale evidence. Missing, invalid or
unsuccessful scans fail qualification; release evidence expires seven days after
retrieval or scanning. Trivy uses a freshly retrieved schema-2 database from
its documented mirror. The receipt binds the database and metadata hashes before
and after scanning, refresh and download timestamps, and both report hashes;
its seven-day content age policy remains in effect.

### Debian historical vendor observations

The candidate Debian builder assessment retains the complete scanner and vendor
advisory union. Debian's `fixed_version: "0"` is not a version-independent fix.
When an authenticated pinned package version disappears from the current vendor
repository listing, an unchanged prior vendor-not-affected observation can be
reused only with matching exact source files and binary-package identities, a
current complete tracker and scanner report, and the same individual advisory
fingerprint. Changed or newly published records and every scanner contradiction
remain unresolved; repository version drift alone does not invalidate unrelated
observations. The original reports and separate matching receipts are retained.

When refreshing pinned inputs, capture the observations from the freshly retrieved
official tracker directory and verified native/Go closure JSONs for both target
architectures, retaining unchanged exact-source observations from the previous
receipt. For example, with the verified evidence at the indicated paths:

```sh
python3 -B tools/debian-security.py capture-vendor-history tracker/ candidate-history.json \
    amd64-native-closure.json amd64-go-closure.json \
    arm64-native-closure.json arm64-go-closure.json \
    --retain tools/debian-vendor-history.json
```

Review and commit the generated `tools/debian-vendor-history.json` with the
corresponding pin changes; keep the original tracker and closure evidence for
review. The command produces a factual observation receipt, not a clean scan or
qualification result. Never fill gaps from severity, package names, no-DSA flags
or stale tracker snapshots. Source-only kernel advisories require independent
implementation-to-installed-header evidence; the actual runner kernel is a
separate security boundary.

During Debian input qualification, the PR source-security job collects bounded
public kernel CNA records independently of native registry availability. These
source-only records are not installed package evidence or an admission result.
Use the actual native UAPI inventory and complete scanner/vendor union to
reconcile individual implementation paths before any reviewed disposition.
The diagnostic does not change any mandatory security or native check.

The builder locale review for CVE-2026-146838 is separate from the linked
executable's review. It applies only to the affected generated CP1255/CP1258
locale metadata, not to the installed conversion modules in general. It requires
the same exact locale filesystem, glibc source/package material, provisioned
package set, selected base/SDK manifests, reviewed recipes and advisory
fingerprint. Changes to provisioning inputs may change maintainer-script
behavior; refresh the evidence instead of reusing the disposition.

### Dependency inventory and incident handling

The weekly **Dependency maintenance inventory** workflow measures the embedded
SQLite version using the native probe, reports the shared application/probe module pins,
queries NVD for that exact version and compares fixes in SQLite's own advisory
table. It compares supported Go patches, Oat, BuildKit, Trivy, govulncheck,
Skopeo and FFmpeg releases against tracked pins. Debian builder packages are
qualified from the pinned snapshot and its advisory gate, not from this
inventory. Routine version drift is reported for review; a possible SQLite CVE or
incomplete query fails the monitor; a CPE match is a triage signal, not proof
of reachable impact, and no matches are not proof of safety. The maintainer
reviews upstream Podstash changes monthly using the reported head, and checks
the shipped CA bundle digest whenever the Debian snapshot or base is updated. The inventory
does not automatically modify dependency pins. Scheduled failures and recovery are reported separately for full
qualification, weekly security qualification, advisory triage and incomplete
monitoring. With repository issues enabled, each updates one bot-owned issue;
otherwise the result goes to the job summary and a retained incident artifact.
Unknown advisory results never close a prior finding; newer completed
evidence must concern the same check. No logs are copied into reports. Dependabot proposal volume is capped per ecosystem.

### Candidate qualification

A dependency update is not accepted until the complete candidate passes its
required checks. Do not automatically merge or float dependency versions.
Use synthetic data exclusively in tests and public reports.

Validate classifies the complete exact-base-to-head Git tree diff on PRs and
main pushes. The lightweight route is a bounded documentation exception:

| Change | Qualification |
|---|---|
| Existing regular root README, AGENTS, DEVELOPMENT, operator or maintenance guide content | Documentation |
| Add, edit, delete or rename a regular lowercase slug `.md` in `docs/guides/` | Documentation |
| Add, edit, delete or rename a regular lowercase slug `.png` in `docs/screenshots/` | Documentation |
| Entry-point deletion, unknown paths, symlinks, executable files, mode/type changes, mixed deltas or uncertain history | Full |
| Release notes, bundled licence/notice inputs, runtime/build/test files or qualification tools | Full |

The guide and screenshot namespaces are flat and excluded from production build
inputs. Licence, notice, copyright, attribution and copying filenames are reserved;
do not move required legal material into these namespaces. A future functional
consumer of these paths requires revisiting this classification. Renames are
checked as deletion and addition, including both endpoints. Lightweight acceptance
requires exact classification, diff hygiene, offline local documentation link and
anchor checks, and the stable aggregate check. The checker supports ordinary
inline links, reference definitions (including quote and list containers),
ATX headings and HTML links/anchors. Use top-level fenced blocks for multiline
code examples and single-line code spans for inline examples; the checker is
not a complete Markdown renderer. External URLs are not fetched.
Admit only individual verified synthetic screenshots without credentials, private
paths or other sensitive material.

> [!IMPORTANT]
> Documentation acceptance is not application qualification and cannot authorize publication. Scheduled and exact-main manual validation remain unchanged; obtain fresh full/deep exact-main validation before release even after a documentation edit.

## Release preparation

Use Semantic Versioning, starting at 1.0.0: patch releases for compatible
fixes and routine dependency maintenance, minor for compatible features, major
for incompatible public interfaces or storage changes. Resolve the release
version against the actual compatibility boundary before tagging; a prepared
VERSION value does not settle that decision. The authoritative
application version is `pkg/podcairn/VERSION`; update it and add matching
release notes at `docs/releases/vX.Y.Z.md` in a reviewed release PR.
Git tags use `vX.Y.Z`; GHCR image tags use `X.Y.Z` without `v`. The application
reports the embedded version via `--version` and the browser footer. OCI
metadata records both the version and exact source revision. The catalogue
schema version is independent.
Integrate it only after successful validation. Create the explicit version tag
at the approved integrated revision, not at an unrelated or dirty checkout.
The OCI index, archive checksum, successful Validate run and attempt must identify
the same candidate. A release requires a coherent completed attempt, including
archive-scale stress. Every required successful job must actually execute within
that attempt. Failed-job retries are diagnostic only; use **Re-run all jobs**
for canonical recovery, never a mixture of inherited jobs or artifacts.
Dispatch Validate on exact main for a new nonpublishing qualification instead
of making a dummy source commit; the dispatch requires the exact current revision. A successful main push does not itself authorize publication.

### Immutable distribution and source obligations

Use immutable version tags and digest-pinned deployments. Never republish or
replace an existing release tag. Keep the validated original OCI archive and
scan receipts, runtime and native CycloneDX SBOMs, native evidence and their binding records, and preserve the index through any registry transfer. Verify
both platform manifests and the public pull by digest before considering the
release complete. Review and publish the source-bearing GitHub release before any registry transfer.
Keep its corresponding-source assets available for as long as its image is distributed. No mutable `latest` alias is assumed.

### Read-only recovery

The local `tools/publish-oci.sh` supports only `verify` and `verify-published`.
Use a stable distribution Skopeo package at least 1.13.3. CI verifies the
installed runner distribution package or resolves and installs the exact signed
Ubuntu package candidate if absent, recording its version and executable hash.
Each invocation must pass full local digest-preserving transfer, regardless of
version. If a transfer partially succeeds or a tag is occupied, stop and verify
the remote index and blobs with read-only `verify-published` as described in
Development. Do not delete, overwrite or blindly retry the tag. Registry writes
are available only through the protected workflow below.

### Automated publication

Before using the workflow, configure the `release` environment to allow only
`main` deployments and require a trusted maintainer's approval where supported.
Confirm repository write access is limited to trusted maintainers, and that the
GHCR package grants the repository Actions token write access and is public.
Do not create a long-lived package-write token for Actions. The owner creates
the version tag and dispatches **Publish qualified release** on `main`, choosing
`stage-source` and entering the exact current revision, successful main Validate
run/attempt, OCI index and archive checksum (shown in the candidate summary).
The read-only job verifies the run, jobs, artifacts, provenance, source bundles
and freshness. The source-stage job repeats those checks and creates only a
draft GitHub release with the exact source assets, native source binding,
SBOMs and scan receipts. It has no package-write permission. Review the draft
and explicitly publish it without changing the source assets. Then separately
authorize and dispatch `publish` with the same exact candidate inputs. The
registry job has no release-write permission. It verifies every source asset's
actual anonymous download and checksum before any registry transfer. The
workflow does not publish a GitHub release automatically.
The draft notes identify the approved image digest and explain that registry
publication is separately authorized. Preserve the release and its source assets
while distributing the image. Never substitute short-lived workflow artifacts
for durable release source access.

An independent read-only CI job authenticates both native producer jobs,
artifact identities and corresponding source. Assembly consumes their exact
fixed-file layers and writes a scratch OCI archive. The native SBOM binds the
linked Debian libc and GCC inputs to the decoder and corresponding source. The
runtime SBOM covers the exact distributed image. Both evidence sets are bound
to the same attempt and verified again during release preparation.

PR candidate binaries are retained for seven days. Full canonical `main`
candidates and security evidence are retained for 35 days to support weekly
monitoring between reconstructions. The exact source packages outlive their
binary recipients by at least one hour, verified after each binary upload.
Registry publication still requires durable anonymous access to the exact source
assets and a fresh release preflight.
If registry publication partially succeeds, inspect the existing tag and recover
manually; do not rerun the dispatch blindly.
