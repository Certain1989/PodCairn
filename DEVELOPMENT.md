# Development

This guide applies to the selected source revision, not necessarily a published
release. Use a clean checkout and disposable synthetic archives. The development
baseline uses schema 29 and does not convert earlier archives.

## Prerequisites

- **Go 1.27.5** (the pinned development and CI toolchain)
- **[Task](https://taskfile.dev)** — optional task runner; the Go commands below also work directly.
- Native Linux amd64 or arm64 with Docker/Buildx and curl 8.4 or newer for the complete service image and confined decoder. See [decoder build and qualification](tools/decoder/README.md).

## Build and run

For synthetic development, run `task docker:init` once as a non-root host user
from a clean checkout on qualified local storage. The helper creates missing
`./temp/config` and `./temp/media` directories with mode 0700 for the default
private profile and initializes them headlessly using the host user's numeric
UID/GID. Existing directories are not chmodded or chowned; both roots must
already satisfy the application's ownership, permissions and empty-root checks.
If initialization refuses an existing root, preserve its contents and diagnose
the refusal rather than automatically changing its permissions. Start the
initialized synthetic archive using the same revision-tagged local image and explicit headless
bootstrap (run from the same checkout):

```bash
image="podcairn:local-$(git rev-parse HEAD)"
docker run --rm --read-only --cap-drop ALL --security-opt no-new-privileges \
  --user "$(id -u):$(id -g)" \
  --mount "type=bind,src=$(pwd)/temp/config,dst=/config" \
  --mount "type=bind,src=$(pwd)/temp/media,dst=/media" \
  -e MANAGEMENT_MODE=headless "$image"
```

The current `task docker:run` helper does not supply headless mode or a
complete listener configuration, so it is not the follow-up to `docker:init`.
Alternatively, follow the [fresh-archive Docker instructions](README.md#quick-start) for manual
provisioning. Headless operation opens no web listener; use the
[operator guide](docs/operator-guide.md) for protected management.


## Command reference

Uses [Task](https://taskfile.dev) as the build system. Before ordinary Go
tests, obtain the compatible confined native decoder using the pinned,
signature-verified [decoder build and qualification](tools/decoder/README.md)
procedure for the selected checkout and native architecture. For the native
`decoder-artifacts` export, run `python3 tools/decoder/verify-artifacts.py
/path/to/new-output amd64` (use `arm64` on arm64). Verify the export
and use an absolute path to its `podcairn-ffmpeg` executable, readable and
executable by the non-root test identity, owned by that identity with no
group/other write permission. For example:

```bash
export PODCAIRN_TEST_DECODER=/path/to/verified-test/podcairn-ffmpeg
export PODCAIRN_REQUIRE_MEDIA_TOOLS=1
export PODCAIRN_REQUIRE_HEAAC_ENCODER=1
```

`PODCAIRN_TEST_DECODER` is test-only; an arbitrary host FFmpeg executable is
not a substitute. Independent fixture-generation and comparison tools include
FFmpeg/FFprobe, `metaflac`, `iconv`, a native C compiler, Python 3 with libwavpack
available for the paired WavPack check, and `xaacenc` for HE-AAC. Set
`PODCAIRN_REQUIRE_MEDIA_TOOLS=1` to require the independent tools rather than
allow tool-dependent tests to skip; `PODCAIRN_REQUIRE_HEAAC_ENCODER=1` also
requires the independent HE-AAC encoder. Use the native qualification instructions
for the complete format matrix. Run ordinary tests as a non-root user; they
are not the tagged browser, actual mounted-filesystem, native image, or full CI
qualification.

```bash
task check          # Format source, lint and run ordinary Go tests (not full CI)
task test           # Run ordinary Go tests (no cache)
task test:verbose   # Run ordinary Go tests with verbose output
task lint           # go vet + gofmt check
task fmt            # Format code
task build          # Build binary
task docker:build   # Build Docker image
task docker:init    # Provision missing private roots and initialize once
task clean          # Remove the binary; retain archive data
```

Run a single test:
```bash
go test -run TestFunctionName ./pkg/podcairn/
```


## Code standards

- Run `task fmt` before committing — `gofmt -s`
- Run `task lint` to check for issues
- Follow the [contributor conventions](AGENTS.md) for Go style, safe logging, error handling and archive invariants.
- Fix failing checks and add meaningful regression tests for changed behavior.


## Contributing changes

Read [Architecture and design decisions](docs/guides/architecture.md) for the
component map, design trade-offs and archival invariants before changing the code.

### Commit Format

Use [Conventional Commits](https://www.conventionalcommits.org/):

```
feat: add --headless flag to start command
fix: prevent daemon from crashing on stale PID file
refactor: extract session validation into shared helper
```

Explain *why* in the commit message, not just *what*.

### Pull Requests
Ensure that the branch is up-to-date with `main` then open a Pull Request and include a clear description of the purpose of the change. Don't just list what changed, but explain why.

## Build and publication safety

Validation uses Go directly (formatting, vet, regression and race tests, and
static builds for Linux amd64 and arm64). Required CI additionally covers
actual browser tests on synthetic state, real ext4/XFS, independent format
fixtures, confined decoder/native source evidence, and exact image qualification.
The deep archive-scale job runs on integrated main and applicable full dispatches,
not ordinary PRs. Local checks and a compile-only browser check do not replace
these gates. Validate uses a conservative exact-tree documentation-only route
for narrowly allowlisted documentation changes, including structural guide and
screenshot edits; see [the qualification policy](docs/maintenance.md#candidate-qualification)
for the precise path/type boundary. All other changes use the existing application
checks. Documentation acceptance does not qualify an application
revision for release. Old-head evidence does not establish exact new-head
qualification. For a local controlled-memory repeat of the existing accumulated
history stress test with the constrained-host RSS budgets, first set the
verified test decoder and independent media-tool environment as above:

```bash
PODCAIRN_RECONCILIATION_HISTORY_STRESS=1 PODCAIRN_RECONCILIATION_LOW_BUDGET=1 \
  GOMAXPROCS=2 GOMEMLIMIT=384MiB go test -count=1 -v \
  -run '^TestPublisherReconciliationAccumulatedHistory$' ./pkg/podcairn/
```

This selects a smaller delivery cache and concurrency profile; `GOMEMLIMIT`
is a soft Go runtime target, not a hard system memory limit or physical hardware
qualification.
Container smoke tests run locally
on the matching runner architecture with a read-only root filesystem and two
temporary synthetic bind mounts, without network access outside the
container. These builds do not log in to or publish to a package registry.

Automatic registry publishing on main and tags is disabled. Publication
requires a separate, explicitly approved release of the verified candidate;
a successful source check or merge is not a release.

Review dependency and vulnerability updates weekly, review Go, base image,
and upstream changes monthly, and address reachable security issues promptly.

The validation workflow uses a pinned Go vulnerability scanner against
source and both static binaries and a checksum-pinned image scanner
against the builder and local candidate image. Review findings and
the recorded software bills of materials before any release; successful
report generation alone does not mean the image has no vulnerabilities.

## Isolated dependency qualification

The synthetic probes under `tools/dependency-probe` run with the application
module graph on native Linux amd64 and arm64. They exercise the same embedded
SQLite and password-hashing dependencies used by the application, using the
application's locked versions and authenticated checksums.
All database paths and credentials in these tests are disposable fixtures.

## Private visual verification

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

## Candidate image artifacts

Validation creates one non-published OCI image archive for Linux amd64 and
arm64, with minimal BuildKit provenance. The inspection tool checks content
digests, both platform manifests, runtime file inventory, notices and
configuration before the archive is uploaded as a short-lived workflow
artifact. Both native smoke jobs download that same artifact, verify the
archive and index digests, load the corresponding image config/layers, and
run and scan it. A Docker image ID is a config digest, not an index digest.

The OCI archive contains public application source-derived binaries and
notices, not data, configuration from an installation, or credentials.
No registry login or package publication occurs in validation. Do not
publish a candidate merely because an artifact exists.

## Manual publication

For manual recovery, the maintainer reviews the exact
OCI index and archive SHA-256, both native runtime checks, current scan
results and outstanding findings, then separately authorizes the version
and exact integrated commit. Rebuild/revalidate if the archive expired or
the accepted source changed; a new digest needs new acceptance.

On a clean checkout of that exact revision, use stable Skopeo 1.13.3 or later from
a trusted distribution (every executable must pass the full digest-preserving transfer) and run the nonpublishing full-layout copy check:

```sh
bash tools/publish-oci.sh verify /path/to/podcairn.oci.tar ARCHIVE_SHA256 INDEX_DIGEST REVISION
```

Only the owner may then create the approved version tag and use the
interactive `publish` mode with the same arguments plus that tag. First stage
and explicitly publish the matching source-bearing GitHub release using the
source-first procedure in Maintenance. The manual publisher refuses a registry
write unless the exact corresponding-source assets are anonymously retrievable.
The tag must match `pkg/podcairn/VERSION`; the registry tag omits the leading `v`.
Provision a restricted, owner-readable-only registry auth file outside
the checkout (package-write scope only; never in source or logs), and set
`PODCAIRN_RELEASE_AUTHFILE` to its path. Publication checks the live main
and version tag, refuses an existing registry version, preserves all OCI
manifest digests and verifies the complete anonymous registry roundtrip. The operator must
ensure there is only one publisher; a registry existence check is not an
atomic tag reservation. No `latest` tag is written, and no publishing
credential is available to validation jobs.

The OCI build clears the surrounding CI environment before invoking
Buildx. The inspector rejects embedded CI event metadata and validates
the public source URL and exact VCS revision in the provenance.

The publisher stages a private snapshot before validation and transfers only
the verified local OCI layout. It rechecks live refs and tag absence after
confirmation and locks the local checkout; use one authorized publisher
across hosts. For publication, authenticate `gh` as the repository owner and set
`PODCAIRN_RELEASE_RUN_ID` and `PODCAIRN_RELEASE_RUN_ATTEMPT` to the explicitly
approved successful canonical main qualification. The publisher uses the same
release preflight as Actions: it authenticates the run and job origins, downloads
and verifies exact archive and receipt/SBOM artifact ZIPs, requires byte-identical
local and canonical OCI archives, and rechecks the approved run and exact main/tag
before transfer. It does not trust a manually copied receipt directory. Review
source, builder and runtime reports. If evidence is stale, rerun qualification
and obtain explicit approval for the resulting digest. The inspector accepts the exact pinned minimal provenance,
descriptor/config/history and rootfs metadata shape; changes to the pinned
builder or CA bundle require reviewing those expectations as well.

### Builder security updates

The official Go 1.27.5 Alpine 3.24 image remains pinned by its multiarchitecture
digest. The builder-base stage installs only the explicit Alpine 3.24
security updates in `tools/builder-apks.lock`. Each native architecture has
separately pinned APK SHA-256s; Alpine signatures are checked before offline
installation. The script checks the pinned CA package versions and fails if other package
versions or the CA bundle change. The runtime account file comes from a snapshot of the original
pinned base, unaffected by package-managed builder account changes. Both CI smoke runners build and scan the patched builder
stage on their native platform and fail on reported vulnerabilities. Do not
float apk upgrades or suppress findings. Remove the overlay when a reviewed
official pinned digest includes the fixes, requalifying both architectures.
If the upstream repository no longer serves an exact APK, review and
qualify replacement pins rather than relaxing authentication.

The vulnerable original base is used only for authenticated package
acquisition/installation before module acquisition or application build.
The scratch runtime does not contain these libraries.

For the owner-dispatched publication workflow and required repository settings, see [Maintenance](docs/maintenance.md).

For read-only recovery of an interrupted publication, use the previously approved
archive, index, checksum and revision with the existing version tag:

```sh
bash tools/publish-oci.sh verify-published /path/to/podcairn.oci.tar ARCHIVE_SHA256 INDEX_DIGEST REVISION vX.Y.Z
```

This performs an anonymous, full-blob roundtrip and does not create, replace or
delete a registry tag or release. Inspect any existing draft separately. A
matching remote image is recovery evidence, not fresh publication authorization.
