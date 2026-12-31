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
GitHub-hosted amd64 and arm64 runners. It uses no emulation and no Dockerfile
or BuildKit build. The source-security job verifies pinned FFmpeg archive,
signature and key hashes, records the FFmpeg advisory evidence, and uploads
source-only inputs for the same revision and workflow attempt. Each native
runner downloads those verified inputs before compilation.

Each native job provisions the authenticated Debian build root from
`tools/debian-inputs.json`, then `tools/normal-build-workspace.py` compiles the
decoder (`tools/native-compile.sh`) and the Go application with the pinned Go
SDK in offline containers. `tools/runtime-layer.py` and `tools/runtime-oci.py`
assemble the scratch runtime image directly from the verified outputs.
`tools/native-qualify.py` checks the static ELF, linker inputs, notices and
source closure, scans the runtime and exercises the decoder under the
restricted runtime policy. The native OCI image, source package, receipt and
SBOM are tied to the exact revision, run, attempt and architecture. The
qualification job authenticates both producer jobs, and the candidate job
assembles the two platform images without rebuilding. Only the OCI index is
assembled anew; platform manifests, configs and layers are retained.

The source-only artifact is uploaded before executable artifacts. Each native
FFmpeg source package is uploaded and read back before its native OCI artifact
is uploaded. Artifact downloads check GitHub's digest. The candidate repeats
the source-retention check before uploading the application candidate. Actions
keeps the artifacts for this many days:

| Artifact | Pull request | Other runs, such as `main` |
| --- | --- | --- |
| Native OCI images and test decoder | 7 | 7 |
| Combined candidate, scan and SBOM evidence | 7 | 35 |
| Common source bundle, FFmpeg source package per architecture | 10 | 38 |

This is separate from the seven days for which security evidence counts as current, and from the
assets of a published release, which stay. The
service checks actual source expiry before and after each binary upload, with
at least one hour of additional source availability. These
short-lived Actions artifacts qualify one workflow run; they are not separate decoder
registry publications or durable source distribution.

The workflow keeps the existing source-first release requirements. Protected
release preparation verifies the exact successful main run and attempt, both
platform scan receipts, runtime / native SBOMs, native image
receipts, corresponding source packages, pinned source bytes, advisories and
source binding. Corresponding FFmpeg source packages, the FFmpeg advisory
record and the binding are versioned release assets. The owner-controlled release
procedure verifies anonymous source retrieval and exact bytes before any
application image publication. It publishes only the application image under
its separately authorized lifecycle; there is no separately published decoder
component or a decoder admission state.

The Go application, native runtime packages and FFmpeg notices retain their
existing licensing obligations. The linked Debian glibc and GCC runtime
inputs are qualified from the actual linker map, and their Debian notices and
exact source packages ship in each architecture's FFmpeg source package,
including assessment of the GCC runtime-library exception. This
build-only export is not proof of compliant redistribution; the exact image,
source-first checks and release review remain required.

## Local development

Build the Go application without a container image or decoder:

```bash
GOTOOLCHAIN=local GOWORK=off GOFLAGS=-mod=readonly GOPROXY=off go build -o ./podcairn .
```

Run the same offline tool checks as CI with `task check:tools`, and the
toolchain manifest check with `task check:pins`.

`task docker:build` is a local convenience, not the CI route. On a native
Linux Docker / Buildx host it downloads the pinned signed FFmpeg inputs, builds
the `debian-decoder-artifacts` target of `tools/decoder/Dockerfile.native` and
the root `Dockerfile` in the same pinned Debian trixie builder, and loads a new
local image tag. Packages come from the authenticated snapshot.debian.org state
in `tools/debian-inputs.json` and are installed without network access; the
builder and BuildKit images are pinned by digest in `tools/toolchain-pins.json`
and `tools/debian-inputs.json`. It refuses an existing target or the reserved
`podcairn:candidate` tag, uses a disposable loading tag, and tests by immutable
image ID. Do not run competing Docker tag operations against the same target
during the build.

`tools/decoder/qualify-native.sh SOURCE_INPUT_DIR LOCAL_TAG` performs that
local build. `SOURCE_INPUT_DIR` must contain the pinned archive, detached
signature and key. It verifies the native export's package closure and source
proof, compares the executable in the image with the export, and exercises the
canary and descriptor-only CLI under non-root, read-only, no-network,
dropped-capability container policy, followed by the independent format matrix
and selected static Go acquisition / repair tests. Temporary files, image and
dedicated builder are removed on exit. Local mode needs no Actions identity,
emits no promotable receipt and is never a release candidate; exact-head
hosted CI qualification and release evidence come only from the native
producer route above.

See [Maintenance and release procedure](../../docs/maintenance.md) for the
owner-controlled exact-head release process and source-first distribution.
