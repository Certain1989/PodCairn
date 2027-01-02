# Development

This guide applies to the selected source revision, not necessarily a published
release. Use a clean checkout and disposable synthetic archives. The catalogue
uses schema 40; PodCairn upgrades archives of the previous schema 39, not earlier ones.

## Prerequisites

- **Go 1.27.5** (the pinned development and CI toolchain)
- **[Task](https://taskfile.dev)** — optional task runner; the Go commands below also work directly.
- Native Linux amd64 or arm64 with Docker/Buildx and curl 8.4 or newer for the complete service image and confined decoder. See [decoder build and qualification](tools/decoder/README.md).

## Build and run

The local builder fetches the pinned signed FFmpeg inputs and builds and qualifies the native
decoder and the application image together, on the matching native architecture. It refuses to
overwrite an existing image tag. See the [decoder build instructions](tools/decoder/README.md#local-development).
Only development needs this; published images contain the decoder.

For synthetic development, run `task docker:init` once as a non-root host user
from a clean checkout on qualified local storage. It first runs `task
docker:build` to build the revision-tagged local image on the Debian builder
(this refuses to replace an existing image; remove it with `docker image rm` to build the same
revision again),
then creates the `config` and `media` directories under
`${XDG_STATE_HOME:-$HOME/.local/state}/podcairn-dev` with mode 0700 for the
default private profile, and runs `init-archive` headlessly, without network
access, using the host user's numeric UID/GID. Existing directories are set to
mode 0700 but never chowned; both roots must already satisfy the application's
ownership, permissions and empty-root checks. If initialization refuses an
existing root, preserve its contents and diagnose the refusal rather than
automatically changing its ownership. Start the initialized synthetic archive
using the same revision-tagged local image and explicit headless bootstrap (run
from the same checkout):

```bash
image="podcairn:local-$(git rev-parse HEAD)"
archive="${XDG_STATE_HOME:-$HOME/.local/state}/podcairn-dev"
docker run --rm --read-only --cap-drop ALL --security-opt no-new-privileges --pids-limit 512 \
  --user "$(id -u):$(id -g)" \
  --mount "type=bind,src=$archive/config,dst=/config" \
  --mount "type=bind,src=$archive/media,dst=/media" \
  -e MANAGEMENT_MODE=headless "$image"
```

The current `task docker:run` helper does not supply headless mode or a
complete listener configuration, so it is not the follow-up to `docker:init`.
To try the local image with Compose instead, use an example from the
[installation guide](docs/guides/installation.md#docker-compose) in a separate new directory and
put `podcairn:local-<full-source-revision>` in its `image:` line. Headless operation opens no web listener; use the
[operator guide](docs/operator-guide.md) for protected management.


## Command reference

Uses [Task](https://taskfile.dev) as the build system. Before ordinary Go
tests, obtain the compatible confined native decoder using the pinned,
signature-verified [decoder build and qualification](tools/decoder/README.md)
procedure for the selected checkout and native architecture. For the native
`debian-decoder-artifacts` export, run `python3 tools/debian-inventory.py
/path/to/export/evidence amd64 native /path/to/closure.json` and then
`python3 tools/debian-proof.py /path/to/export /path/to/closure.json amd64`
(use `arm64` on arm64). Verify the export and use an absolute path to its `podcairn-ffmpeg` executable, readable and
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
requires the independent HE-AAC encoder. On an Ubuntu host with `sudo`,
`bash tools/install-test-media.sh DIR` installs the packaged tools, builds the
pinned `xaacenc` test encoder in the existing directory `DIR` and prints the
directory to add to `PATH`. Use the native qualification instructions for the
complete format matrix. Run ordinary tests as a non-root user; they are not the
tagged browser, actual mounted-filesystem, native image, or full CI
qualification.

Go tests fall into two phases. The application tests listed in
`tools/decoder-tests.txt` need the qualified decoder and fail without
`PODCAIRN_TEST_DECODER`; every other test must pass without one. CI runs the
decoder-independent phase first with no decoder in the environment, so an
unlisted test that needs the decoder fails there, and a listed name that no
longer exists fails the inventory check. Add a new decoder-dependent test to
the list in the same change. To run only the decoder-independent phase as CI
does:

```bash
unset PODCAIRN_TEST_DECODER
go test -count=1 -skip "$(python3 -B tools/race-shard.py --selector decoder)" ./...
```

A test that waits for something must also pass on a slow machine. Wait for the
event, not for a fixed time, and put the limit of the wait through `patience`:
it leaves ordinary builds alone and allows more time under the race detector. Before
pushing a new or changed test with such a limit, run it as a non-root user with
the race detector on a deliberately overloaded machine, about two copies per
CPU core:

```bash
go test -race -c -o /tmp/podcairn-race.test ./pkg/podcairn
cd pkg/podcairn
seq $((2 * $(nproc))) | xargs -P 0 -I{} /tmp/podcairn-race.test \
  -test.run '^TestNewOrChanged$' -test.count=1 -test.timeout=8m
```

```bash
task check          # Format, lint, check toolchain pins and run ordinary Go tests (not full CI)
task test           # Run ordinary Go tests (no cache)
task test:verbose   # Run ordinary Go tests with verbose output
task lint           # go vet + gofmt check
task fmt            # Format code
task check:pins     # Check toolchain, scanner and runner literals against tools/toolchain-pins.json
task check:tools    # Run the offline delivery tool test suites that CI runs
task build          # Build binary
task docker:build   # Build and qualify a local convenience image on the Debian builder (not the CI producer route)
task docker:init    # Build, provision the private roots and initialize once (headless)
task clean          # Remove the binary; retain archive data
```

Run a single test:
```bash
go test -run TestFunctionName ./pkg/podcairn/
```


## Code standards

- Run `task fmt` before committing — `gofmt -s`
- Run `task lint` to check for issues
- Keep `go.mod` and `go.sum` tidy; CI fails when `go mod tidy -diff` reports a change.
- Follow the [contributor conventions](AGENTS.md) for Go style, safe logging, error handling and archive invariants.
- Fix failing checks and add meaningful regression tests for changed behavior.


## Contributing changes

Read [Architecture and design decisions](docs/guides/architecture.md) for the
component map, design trade-offs and archival invariants before changing the code.

### Commit Format

Start with one short sentence in the imperative that says what the commit does:

```
Preview filters while the catalogue is written
Keep validation steady on slow runners and networks
```

Explain *why* in the commit message, not just *what*.

### Pull Requests
Ensure that the branch is up-to-date with `main` then open a Pull Request and include a clear description of the purpose of the change. Don't just list what changed, but explain why.

## Build and publication safety

Validation uses Go directly (module tidiness, formatting, vet, regression and
race tests, and static builds for Linux amd64 and arm64). Decoder-independent
tests and most race shards start immediately; the decoder-dependent tests and
remaining race shards, and in a parallel job the real browser forms, run after
native qualification against the exact qualified decoder. Required CI additionally covers
actual browser tests on synthetic state, real ext4, XFS, Btrfs and ZFS, independent format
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
source and both static binaries, and a checksum-pinned image scanner
against the exact distributed executable and the loaded candidate image. Review findings and
the recorded software bills of materials before any release; successful
report generation alone does not mean the image has no vulnerabilities.

## Isolated dependency qualification

The synthetic probes under `tools/dependency-probe` run with the application
module graph on native Linux amd64 and arm64. They exercise the same embedded
SQLite and password-hashing dependencies used by the application, using the
application's locked versions and authenticated checksums.
All database paths and credentials in these tests are disposable fixtures.

## Buttons and forms

`TestRealBrowserEveryButton` presses every button of every template in Chromium and
checks that its request was sent and accepted, or its value copied. A new button makes it fail until
`tools/browser-buttons.mjs` presses it. The browser tests also fail on a script error and on
anything that the content security policy blocks.
`TestFormFieldsLeaveScriptProperties` runs with the ordinary Go tests: it refuses a field
named like a form property that `static/management.js` reads.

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

Validation assembles one scratch OCI image archive for Linux AMD64 and ARM64
from independently authenticated same-attempt native outputs. The inspection
tool checks the manifests, digests, exact runtime files, notices and
configuration before upload. Skopeo verifies all-platform transfer. Each native
smoke job verifies the same archive and index, loads its platform's image and
runs and scans those bytes. The Docker image ID identifies the configuration.
Use the OCI index digest when identifying the complete multi-platform archive.

The OCI archive contains public application source-derived binaries and
notices, not data, configuration from an installation, or credentials.
No registry login or package publication occurs in validation. Do not
publish a candidate merely because an artifact exists.

## Release verification and recovery

For release acceptance, the maintainer reviews the exact OCI index and archive
SHA-256, both native runtime checks, current scan results and outstanding
findings, then separately authorizes the version and exact integrated commit.
Revalidate if the archive expired or the accepted source changed; a new digest
needs new acceptance.

On a clean checkout of that exact revision, use stable Skopeo 1.13.3 or later from
a trusted distribution (every executable must pass the full digest-preserving
transfer) and run the nonpublishing full-layout copy check:

```sh
bash tools/publish-oci.sh verify /path/to/podcairn.oci.tar ARCHIVE_SHA256 INDEX_DIGEST REVISION
```

The local helper has no registry-writing mode. Only the protected owner-dispatched
workflow described in [Maintenance](docs/maintenance.md) stages corresponding
source and publishes the approved image. It independently verifies anonymous
source downloads, the exact approved canonical main run and attempt, archive,
receipts and SBOMs, live main/tag, and tag absence before digest-preserving
transfer. No `latest` tag is written. Do not retry an occupied tag or partial
publication blindly; use read-only recovery below.

CI writes the candidate OCI layout directly from the verified native outputs;
it does not invoke Buildx. The inspector binds both platform images to the
same assembly revision and native producer evidence, and checks the exact
layer files, the application, decoder and CA bundle bytes, and every licence
and notice. Changes to the pinned builder or CA bundle require reviewing
those expectations as well.

### Builder security updates

The Go and native builders install their packages from one authenticated
snapshot.debian.org archive state pinned in `tools/debian-inputs.json`, on the
official Debian trixie and Go trixie images pinned by multiarchitecture digest.
Acquisition and installation are separate steps, and installation runs
without network access. Update the snapshot and base pins together, then
requalify both architectures. Do not float package upgrades or suppress
findings. Debian advisories for sources linked into the decoder need an
individually reviewed record (see [Maintenance](docs/maintenance.md#debian-advisories-for-the-native-decoder));
advisories for the build-only container tooling are held against the role
review in `tools/build-runtime-review.json`.

For the owner-dispatched publication workflow and required repository settings, see [Maintenance](docs/maintenance.md).

For read-only recovery of an interrupted publication, use the previously approved
archive, index, checksum and revision with the existing version tag:

```sh
bash tools/publish-oci.sh verify-published /path/to/podcairn.oci.tar ARCHIVE_SHA256 INDEX_DIGEST REVISION vX.Y.Z
```

This performs an anonymous, full-blob roundtrip and does not create, replace or
delete a registry tag or release. Inspect any existing draft separately. A
matching remote image is recovery evidence, not fresh publication authorization.
