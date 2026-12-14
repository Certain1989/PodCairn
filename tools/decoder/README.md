# Standalone audio validation build

The standalone FFmpeg command-line executable performs audio qualification only.
It is not a player, transcoding service or library linked to the Go application.
The MIT-licensed confinement header is incorporated into the upstream CLI as a
small patch so that the restrictions are active before untrusted input is parsed.
Modified upstream FFmpeg files retain their upstream licensing. The ALAC
strict-error patch rejects reserved bits, incomplete channel elements and
unaccounted terminal padding instead of accepting them with a warning. This
allows removal of the duplicate Go ALAC packet scanner. The decoder also
replaces the CAF IMA4 header scan and Vorbis prefix-tree check. Their native
regression tests cover damaged later packets and the actual acquisition,
protected retention, repair and RSS boundaries.
Do not distribute an executable with GPL or nonfree build options enabled.

## Offline native build and synthetic tests

`build.sh` accepts the exact signed FFmpeg release archive, its detached signature,
the pinned upstream release signing key and a new output directory. It verifies
all three hashes and the signature fingerprint before extraction, builds without
network support or autodetected external libraries and checks the actual licence
and protocol/muxer configuration. It requires a native C compiler, make, Linux
headers, patch, xz, GnuPG and NASM on x86_64. The Go application remains CGO-free.
A standalone local build is not a redistribution artifact. The native image
qualification and source-first release gates establish the runtime component
and source evidence for the exact distributed binary. The image must contain the correct executable at `/podcairn-ffmpeg`
under root ownership, not a configurable host command or unverified PATH entry.

The input is a seekable read-only descriptor, not a filename or URL. The child
receives no other application descriptors, environment, output file or shell
arguments from publishers or clients. Its syscall allowlist applies before input
parsing and is synchronized across threads. Additional inherited descriptors are
closed; there is no filesystem path access, networking or process execution after
confinement. The Go parent bounds admission and wall-clock execution; the child
bounds CPU, address space, descriptors, thread creation and core/file output.
Failure to establish confinement fails closed. The null muxer discards decoded
samples, and no decoded or encoded derivative is stored.

Use a separate full FFmpeg installation to generate synthetic controls. For local
qualification, build `sandbox-test.c` with a native C compiler (`cc -static
-pthread -O2 -Wall -Wextra`), and run it as an unprivileged user with a synthetic
readable regular file. Run `python3 tools/decoder/test-decoder.py <built-binary>
pkg/podcairn/testdata/media` to test the generated media matrix and stored audio
fixtures. The Go tests accept `PODCAIRN_TEST_DECODER` only in test builds, so they
can exercise the actual confined binary at a test location without modifying the
host root. There is no equivalent production environment variable.

The generated `notices` and `corresponding-source` directories contain upstream
licence/attribution, the original signed source archive, exact patches and the
build recipe/configuration. Runtime native dependencies and their applicable
notices/source obligations, SBOM, scanner inventory, immutable artifact linkage
and durable source distribution must be qualified with the actual image. A local
compiler result is not sufficient release evidence. Decoder success alone does
not establish container completeness, metadata disclosure safety, archive byte
identity or authorization. Existing structure, metadata and archive guarantees
remain independent checks. In particular, Ogg granule accounting, complete
FLAC frame boundaries and CRCs, MP4 sample extents, chapter clocks, external
references, reserved metadata and unreferenced bytes must not be inferred
from successful audio decoding.

## Local and staged builds

These commands distinguish source compilation, staged component material and
the ordinary admitted application path. None of the local commands is a
substitute for the exact-head, two-architecture CI evidence required for
admission or release.

Build the Go application binary without a container image or decoder:

```bash
GOTOOLCHAIN=local GOWORK=off GOFLAGS=-mod=readonly GOPROXY=off go build -o ./podcairn .
```

To inspect an exact native component package produced by an authorized
qualification run, verify the package and build/read back its local OCI image
without publishing it:

```bash
python3 -B tools/decoder/component.py verify /absolute/path/to/decoder-components/amd64 --arch amd64
bash tools/decoder/build-component-image.sh /absolute/path/to/decoder-components/amd64 amd64 /absolute/path/to/amd64-component.oci.tar
bash tools/decoder/verify-component-image.sh /absolute/path/to/decoder-components/amd64 amd64 /absolute/path/to/amd64-component.oci.tar
```

Use `arm64` and its matching package on a native arm64 host. A valid package
must include its exact source, notices, SBOM, native receipts and complete
qualification policy; `component.py verify` rejects incomplete or unexpected
contents. The component OCI archive remains staged local material and is not
an admitted registry image.

Build and load the normal application image only from an owner-admitted pin:

```bash
revision=$(git rev-parse HEAD)
tools/decoder/build-application.sh amd64 --load "" "" "podcairn:local-$revision"
```

Run on the matching native architecture. The helper resolves the immutable
platform pin, pulls that exact component image, verifies its package manifest,
recipe and qualification-policy identities, and freshly builds the application.
It loads the new image at the requested local tag, then verifies its source
revision, platform, version, component identity and decoder bytes. An existing
local tag is replaced by this fresh build. An empty `components.lock.json`
cannot build an application image; there is no host-decoder fallback.

## Native build-only export

The `decoder-artifacts` Dockerfile target builds on the native target
architecture (amd64 or arm64). It uses the same pinned Alpine/Go builder base,
checks all compiler APK SHA-256 values and native Alpine signatures, installs
without network access and rejects unrelated package changes. Fetching the
pinned source precedes the offline signature-verified compilation. The compiler
and GnuPG are build-only inputs; none is a runtime dependency. The output
contains the static CLI, the sandbox canary, upstream notices and the signed
source/patch/configuration bundle, with the actual linker map, ELF inventory,
compiler identity and installed package inventory. This target is deliberately
not a deployable service or release image.

Both builder and decoder APK acquisition use `tools/decoder/fetch-apk.sh`.
It prints the architecture, exact package filename/version, endpoint and
outcome; retries one recognized transient network failure, then can try the
configured official HTTPS mirrors for the same object. Each response is written
to a private temporary file, bounded to 128 MiB, and checked against the lock
before it is linked into the input directory. TLS or unknown transport errors,
and any digest mismatch, stop immediately. The caller still verifies the
complete lock and Alpine package signatures before its network-disabled
installation. Each package set also has 2 GiB and 30 minute aggregate limits.
This improves retrieval diagnostics and resilience; it does not yet make the
inputs available offline or remove upstream mirrors from the normal build path.

The source-availability job verifies Alpine source recipes at their pinned
commit and SHA-256, then verifies every archive and patch against that recipe's
SHA-512 manifest. Musl 1.2.6 is fetched first from its upstream release site and
then from Alpine's v3.24 distfiles mirror; either copy must match the same
recipe-pinned SHA-512 before it can enter the source bundle. The retry path
uses the same bounded downloader and fails closed if both sources are missing
or neither supplies the pinned bytes. The exact Go/Alpine builder image and
BuildKit image are separately pinned by OCI digest, while module checksums and
the builder and decoder APK locks remain the sources of truth for their inputs.
Expiring CI artifacts are qualification evidence; recovery uses these
authenticated source and registry paths without relying on a developer
workstation cache.

Example on each native build runner (no emulation or untrusted package fallback):

```
docker buildx build --file tools/decoder/Dockerfile.component --platform linux/amd64 --target decoder-artifacts \
  --output type=local,dest=/path/to/new-output .
```

Use `linux/arm64` on an arm64 runner. Native qualification builds the complete
service image on each target architecture. The candidate merger verifies both
producer receipts and retains the exact platform manifests, blobs and attestations;
only the top-level index is assembled anew. Do not rebuild or substitute decoder
bytes after native qualification. Native musl and GCC runtime components need
actual linker-map evidence, applicable notices and source obligations, including
assessment of the GCC runtime-library exception. This build-only export is not
proof of compliant redistribution. The separate full native image qualification, scanner inventory and source-first
release procedure below are mandatory for any decoder-bearing release.

## Native container qualification

`bash tools/decoder/qualify-native.sh /path/to/new-output` runs on a native Linux Docker/Buildx
runner with the pinned Go SDK, verified module cache, Python and independent
FFmpeg/FFprobe. The existing native qualification job provisions those tools.
It builds and verifies the native export, loads the exact native `runtime`
OCI image, compares the contained CLI bytes with
the native export, and exercises the canary and descriptor-only CLI under
normal non-root, read-only, no-network, dropped-capability container policy.
Only synthetic media and test executables are bind-mounted. Neither helper
is installed in the service image. It then runs the independent host format
matrix and selected static Go acquisition/repair tests against that same CLI.
The script removes its temporary files, image and dedicated builder; shared
container engine storage may retain layers. It does not publish artifacts.
The native export verifier checks pinned source bytes, exact upstream notices,
recipe, executable architecture/static form, build flags and locked package
inventory. It does not certify vulnerability coverage or native redistribution.

The native handoff binds each exact image, decoder and FFmpeg source bundle to
its revision, workflow run, attempt and architecture. Test jobs receive the
same qualified amd64 decoder, and release inspection requires the correct
static native decoder and upstream notices in both platform images.

The native producer admits temporary binary artifacts only after verifying the
shared native runtime source bundle, fresh advisory evidence, per-platform
FFmpeg source package and native SBOM against the exact image and decoder.
Matching source-only artifacts are named `native-source-REVISION-ATTEMPT` and
`native-ffmpeg-source-ARCH-REVISION-ATTEMPT` in that same workflow run.
Source artifacts request ten-day retention and actual expiry must outlive the
seven-day binary artifacts. The combined candidate repeats the retention check.
These are CI test artifacts, not durable release distribution.

Native advisory matching preserves reviewed upstream fixes and vendor fixes.
For individually reviewed FFmpeg advisories, the source-only scan records a
pending disposition; it does not mark the advisory resolved. Each native
producer must verify the exact generated filter configuration and final linker
map for its own architecture, together with the pinned source, patch, recipe
and decoder digest. A matched affected object, new advisory, stale or incomplete
evidence, or missing architecture producer fails qualification. Component
consumption and reconstruction repeat the evidence checks. This rule records
only source units reviewed for this exact build and does not change advisory
handling for other dependencies.

For decoder-bearing released images, the matching `ffmpeg-amd64-source.tar.gz`,
`ffmpeg-arm64-source.tar.gz`, `native-runtime-source.tar`, source/advisory
receipts and `native-source-binding.json` are versioned assets at
https://github.com/Certain1989/PodCairn/releases. The exact build scripts and
Dockerfile are also available at the source revision named in the binding.
The owner-controlled source-first release procedure verifies anonymous access
and exact asset bytes before any registry publication. See
[Maintenance and release procedure](../../docs/maintenance.md). Retain the
corresponding source while distributing the image. The GCC runtime inputs are
built using the ordinary eligible GCC compilation process; their applicable
licence texts and Runtime Library Exception are included. The musl notices are
included separately. The Go application remains independently MIT licensed.

## Decoder component identity and refresh

The native qualification workflow also emits one `decoder-components` CI
artifact for the exact run. Each platform directory has a canonical
`component.json`, the static executable, FFmpeg notices, the exact FFmpeg
source package, the native runtime corresponding-source archive, the SBOM,
and the native image/evidence receipts. The manifest binds the executable
bytes and mode, architecture, source archive and source package, build recipe,
APK and link-input locks, notices, SBOM, builder fingerprint, native OCI
index, and qualification attempt. `tools/decoder/component.py verify`
recomputes the complete file inventory, checks static ELF architecture, and
validates both source archives against the locked recipes. Missing, extra,
changed, unsafe, writable, or unknown material is rejected.

`tools/decoder/build-component-image.sh` verifies a platform package and emits
an OCI image archive with that package rooted at `/`; it has no registry write
path. The app builder consumes the same root layout using a digest-only named
BuildKit base input.

This CI artifact is short lived qualification evidence. It is not the
immutable GHCR component, an anonymous corresponding-source offer, or a
release input. The application `Dockerfile` has no decoder compiler stage. Its
`runtime` target requires a `DECODER_COMPONENT_IMAGE` input and copies only the
qualified executable and notices. `tools/decoder/build-application.sh`
resolves the per-architecture immutable image digest, verifies the embedded
component manifest digest and platform, then builds the service image from
that exact digest. Missing input defaults to `scratch`, so image assembly fails
when the decoder files are absent. `components.lock.json` deliberately has no admitted
repository or platform digests yet, so the routine app builder fails closed
until the owner approves source-first component publication and records both
pins. Native qualification builds the decoder with the separate component
Dockerfile, then assembles its verified local output as a named runtime context.
Validate routes ordinary app-only changes through the admitted component
consumer. Component recipe changes and monthly reconstruction select native
component qualification. Component evidence reuse remains separate from the
current application attempt; the app OCI, race shards, source tests, filesystem
tests, smoke tests and scan records all bind to one exact run and attempt.

## Candidate qualification before digest admission

Native component construction and candidate qualification happen before any
immutable GHCR digest can be admitted. The native AMD64 and ARM64 qualification
jobs build the component from the exact source revision, check the decoder
format and confinement requirements, and bind each result to its native image,
source, notices, SBOM, builder fingerprint and workflow attempt. The candidate
job creates and verifies each canonical component package, builds a local OCI
image from it, reads the stored image back through the container daemon, and
checks its single filesystem layer against the package manifest and exact
decoder bytes. Image-save readback verifies the selected native platform,
configuration digest, layer blob digest and uncompressed layer digest. It does
not create a container: daemon-generated mount placeholders and initialization
files are not component material and must not enter the package. The same
readback is used for admitted component images. The
OCI images and packages remain short-lived qualification artifacts; the
workflow has no registry write step.

The Validate router selects one of three dispositions from the canonical lock,
event and the recipe and qualification-policy identities bound into both
admitted platform pins. An empty lock selects `pre-admission-component`; pins
whose identities differ from the current source, or a monthly reconstruction,
select `component-refresh`; matching admitted pins select `application`. An
owner dispatch on exact main with complete current pins qualifies the
application by default; `component_refresh: true` requests fresh native
reconstruction instead. The empty lock always requires pre-admission
qualification. A malformed or partially populated lock fails closed. Native
component routes build on hosted AMD64/ARM64 runners and are reported as
component/candidate qualification only. The application route pulls only each
immutable lock digest, verifies the image rootfs and component manifest,
assembles one native app OCI per architecture, and merges those same-attempt
archives after exact inspection. It skips FFmpeg compilation. Source, race,
filesystem, deep, candidate-image, scanner and smoke gates still apply. The test
decoder is installed only after its component manifest and executable bytes
match the admitted per-platform lock.

Release preflight checks the latest applicable monthly scheduled reconstruction
and each later owner requested `component_refresh: true` dispatch for the same
recipe and qualification policy identity. Failed, pending or incomplete
applicable attempts block preflight. The embedded advisory receipt also keeps
its independent 31 day freshness limit; a successful reconstruction does not
extend that receipt's age.

The owner-controlled admission sequence is:

1. Complete both native builds and candidate app-image qualification on the
   exact source revision. Verify both component OCI readbacks and the complete
   final OCI candidate, including the actual decoder bytes and notices.
2. Independently review licensing, source correspondence, security evidence,
   retention and recovery. Select the durable anonymous source destination.
3. Publish and retain the exact corresponding-source assets first. Fetch them
   anonymously and compare their hashes and manifests with the qualified
   candidate before publishing any component image.
4. Publish each exact per-platform OCI image to the separately approved
   protected registry destination. Record the registry's immutable platform
   manifest digest, component-manifest SHA-256, source revision and native
   qualification attempt; mutable tags are navigation only. Retrieve each
   image anonymously by digest and verify the image configuration, platform,
   package manifest and executable against the qualified material.
5. Retain the source archives, manifests, receipts and retrieval instructions
   in the approved recovery location. Record retention duration, a tested
   reconstruction path and the procedure for failed or expired retrieval.
   After independent evidence review, the owner may admit the two immutable
   image digests and their component-manifest hashes in `components.lock.json`.
   App-only qualification then consumes those exact pins and proves it did not
   compile FFmpeg. Any source, image, recipe or security mismatch blocks
   admission.

The registry destination and component payload admission are owner decisions.
Until they are made, the production pin lock stays empty and the workflow
reports only pre-admission component/candidate checks, not admitted-component
application qualification. Synthetic routing and app-image merge fixtures
exercise the admitted path without inventing production digests. Protected
release preparation requires the admitted application job family and validates
the exact component packages and source artifacts again. The admitted package's
successful native producer is the initial reconstruction evidence. A later
successful monthly or owner requested native reconstruction may renew that
evidence when its recipe, policy, source bytes, decoder bytes and current
advisory findings still match the admitted component. The matching run must be
within 31 days; the original package receipt remains unchanged. If no later
matching run exists, the package's own reconstruction and advisory evidence
must still be current. Current advisory and scanner freshness checks remain
separate and mandatory.

A protected component refresh must first complete fresh native
builds, the decoder format and confinement matrix, SBOM and security review,
exact source verification, and source-first durable anonymous source access.
Only then can an owner-approved protected publication bind immutable
per-platform component digests. Routine application builds must consume those
exact admitted digests; application-only changes must not compile FFmpeg.
No tag, floating URL, host decoder, or failed component lookup is an
admission path.

Rebuild and qualify the component when its source, patches, recipe, toolchain,
or native locks change, when a relevant security finding requires it, and at
least monthly as a reconstruction check. The existing weekly security and
monthly deep qualification cadence remains in force. A failed reconstruction
is a reported failure and blocks release until corrected qualification is
available; it must not be hidden by reusing an older component as current.
Keep the exact verified source and recovery materials under the documented
retention and backup policy. Do not publish a compiler or APK bundle. Public
component and source publication remains owner controlled.
