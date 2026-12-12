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
inputs durable or remove upstream mirrors from the normal build path.
The separately checked local archive format and its redistribution gates are
documented in [Native build-input bundles](../BUILD-INPUTS.md).

Example on each native build runner (no emulation or untrusted package fallback):

```
docker buildx build --platform linux/amd64 --target decoder-artifacts \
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
