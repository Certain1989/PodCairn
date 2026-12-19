# Native FFmpeg decoder

The standalone FFmpeg command-line executable performs audio qualification only.
It is not a player, transcoding service or library linked to the Go application.
The MIT-licensed confinement header is incorporated into upstream FFmpeg as a
small patch so restrictions apply before untrusted input is parsed. Modified
upstream files retain their upstream licensing. The ALAC strict-error patch
rejects reserved bits, incomplete channel elements and unaccounted terminal
padding. Do not distribute an executable with GPL or nonfree build options.

## Build and confinement

`build.sh` accepts the exact signed FFmpeg release archive, detached signature,
pinned upstream signing key and a new output directory. It verifies all three
hashes and the signature fingerprint before extraction, builds without network
support or autodetected external libraries, and checks licence and protocol /
muxer configuration. The Go application remains CGO-free.

The input is a seekable read-only descriptor, not a filename or URL. The child
receives no other application descriptors, environment, output file or shell
arguments from publishers or clients. Its syscall allowlist applies before
input parsing and is synchronized across threads. Additional inherited
descriptors are closed; there is no filesystem path access, networking or
process execution after confinement. The Go parent bounds admission and
wall-clock execution; the child bounds CPU, address space, descriptors, thread
creation and core/file output. Failure to establish confinement fails closed.
The null muxer discards decoded samples, and no decoded or encoded derivative
is stored.

Use a separate full FFmpeg installation to generate synthetic controls. The
native CI qualification runs the sandbox canary, independent media matrix,
actual restricted container checks and selected Go acquisition / repair tests
against the exact native executable. Positive and negative fixtures are
synthetic. The Go tests accept `PODCAIRN_TEST_DECODER` only in test builds;
there is no equivalent production environment variable.

Decoder success does not establish container completeness, metadata disclosure
safety, archive byte identity or authorization. Existing structure, metadata
and archive guarantees remain separate checks. In particular, Ogg granule
accounting, complete FLAC frame boundaries and CRCs, MP4 sample extents,
chapter clocks, external references, reserved metadata and unreferenced bytes
must not be inferred from successful audio decoding.

## Same-run native artifact pipeline

The Validate workflow builds FFmpeg and the real application image on standard
GitHub-hosted amd64 and arm64 runners. It uses no emulation. The source-security
job verifies pinned FFmpeg archive, signature and key hashes, scans the exact
runtime sources and advisories, and uploads source-only inputs for the same
revision and workflow attempt. Each native runner downloads those verified
inputs before compilation. BuildKit receives them as a named source context;
the Dockerfile does not fetch another FFmpeg copy.

Each runner builds the decoder once, verifies its static ELF architecture,
exported symbols, build flags, licence configuration, notices and native
linker inputs, then builds the service image with the verified decoder bytes as
a local BuildKit context. It inspects the actual image, confirms the embedded
decoder hash matches the native export, and tests the decoder under the
restricted runtime policy. The native OCI image, source package, receipt,
SBOM and build fingerprint are tied to the exact revision, run, attempt and
architecture. The candidate job verifies both native handoffs and assembles
the two platform images without rebuilding. Only the OCI index is assembled
anew; platform manifests, attestations, configs and layers are retained.

The source-only artifact is uploaded before executable artifacts. Each native
FFmpeg source package is uploaded and read back before its native OCI artifact
is uploaded. Artifact downloads check GitHub's digest. The candidate repeats
the source-retention check before uploading the application candidate. Native OCI,
test-decoder and combined candidate artifacts have seven-day retention; the
common source bundle has 35 days and separate FFmpeg packages ten days. The
service checks actual source expiry before and after each binary upload, with
at least one hour of additional source availability. These
short-lived Actions artifacts qualify one workflow run; they are not separate decoder
registry publications or durable source distribution.

The workflow keeps the existing source-first release requirements. Protected
release preparation verifies the exact successful main run and attempt, both
platform scan receipts, runtime / builder / native SBOMs, native image
receipts, corresponding source packages, pinned source bytes, advisories and
source binding. Corresponding FFmpeg archives, runtime source bundle, advisory
record and binding are versioned release assets. The owner-controlled release
procedure verifies anonymous source retrieval and exact bytes before any
application image publication. It publishes only the application image under
its separately authorized lifecycle; there is no separately published decoder
component or a decoder admission state.

The Go application, native runtime packages and FFmpeg notices retain their
existing licensing obligations. Native musl and GCC runtime components are
qualified from the actual linker map and include applicable notices and source
obligations, including assessment of the GCC runtime-library exception. This
build-only export is not proof of compliant redistribution; the exact image,
source-first checks and release review remain required.

## Local development

Build the Go application without a container image or decoder:

```bash
GOTOOLCHAIN=local GOWORK=off GOFLAGS=-mod=readonly GOPROXY=off go build -o ./podcairn .
```

On a native Linux Docker / Buildx host, the local image task downloads the
pinned signed FFmpeg inputs, runs the same native qualification script, and
loads a new local image tag. It refuses an existing target or the reserved
`podcairn:candidate` tag, uses a disposable loading tag, and tests by immutable
image ID. Cleanup checks the temporary tag still points to that ID. Do not
run competing Docker tag operations against the same target during the build.
Local mode does not require Actions identity and emits no promotable receipt.
It does not replace exact-head hosted CI qualification or release evidence.

The native `decoder-artifacts` Dockerfile target compiles on its target
architecture. It uses the pinned Alpine / Go builder base, checks compiler APK
hashes and Alpine signatures, installs without network access and rejects
unrelated package changes. Compiler and GnuPG are build-only inputs; none is a
runtime dependency. The output contains the static CLI, sandbox canary,
descriptor test, upstream notices and signed source / patch / configuration
bundle, with linker map, ELF inventory, compiler identity and installed package
inventory.

The APK fetcher bounds downloads, checks each locked digest and retries only
recognized transient failures against the same official object. TLS failures,
unknown transport errors and digest mismatches stop immediately. Installation
still verifies the complete package lock and Alpine signatures with networking
disabled. The exact Go / Alpine builder image and BuildKit image are pinned by
OCI digest; module checksums and APK locks remain the source of truth.

## Native image qualification

`tools/decoder/qualify-native.sh OUTPUT SOURCE_INPUT_DIR` runs on a native Linux
Docker / Buildx runner with the pinned Go SDK, verified module cache, Python
and independent FFmpeg / FFprobe. `SOURCE_INPUT_DIR` must contain the pinned
archive, detached signature and key. The script builds and verifies the native
export, builds the service image using its verified bytes, compares the
contained executable with the export, and exercises the canary and
descriptor-only CLI under non-root, read-only, no-network, dropped-capability
container policy. It tests positive and negative synthetic media without
modifying input bytes, then runs the independent format matrix and selected
static Go acquisition / repair tests against that same CLI. Temporary files,
image and dedicated builder are removed on exit. It does not publish artifacts.

The native handoff binds each exact image, decoder and FFmpeg source bundle to
its revision, workflow run, attempt and architecture. The combined candidate
contains both platform images and must retain the correct decoder and notices
in each. Test jobs receive only the verified amd64 test decoder after the same
native producer checks.

See [Maintenance and release procedure](../../docs/maintenance.md) for the
owner-controlled exact-head release process and source-first distribution.
