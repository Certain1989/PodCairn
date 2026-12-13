# Native build-input bundles

This document describes the local format and verification helper. It does not
admit a package for redistribution or make normal builds consume a bundle.
Until an exact package is approved and published, Docker builds still retrieve
the pinned APK and FFmpeg source inputs from their upstream HTTPS endpoints.

## Layout and creation

The format is version 1, an uncompressed canonical USTAR archive with a
canonical `manifest.json` followed by a sorted `inputs/` tree. It contains only
locked APK bytes for both architectures, the pinned FFmpeg archive/signature/key,
the six locked notices, and the checked native runtime source archive. It
contains no scripts or executable payload. The manifest binds the source
revision, exact builder base and toolchain/BuildKit identities, lock and recipe
digests, platform map, and each file's path, size and SHA-256. Entries are
bounded; links, special files, extra paths, duplicate names, noncanonical
tar data, wrong digests and unknown formats are rejected.

Prepare a new private staging directory outside the checkout with the exact
source material:

```text
staging/
  apks/x86_64/<locked-package>.apk
  apks/aarch64/<locked-package>.apk
  ffmpeg/ffmpeg-9.1.tar.xz
  ffmpeg/ffmpeg-9.1.tar.xz.asc
  ffmpeg/ffmpeg-devel.asc
  ffmpeg/native-notices/<locked-notice>
  native/native-runtime-source.tar
```

The controlled acquisition helper can populate the locked inputs from the
approved HTTPS sources and a previously verified native runtime source bundle:

```sh
python3 -B tools/build-input-bundle.py acquire staging \
  --native-source /private/staging/native-runtime-source.tar
```

It uses the same fixed Alpine mirror list, only advances mirrors after an APK
404, retries bounded recognized transient failures, streams to private scratch,
and checks each lock digest before publishing a file into the staging tree. It
has object, aggregate byte and total-time limits and removes the whole staging
tree on failure. This command only prepares local inputs; package signature
verification remains mandatory in the offline Alpine installer.

Populate APK paths only from the package/version/architecture rows in
`tools/builder-apks.lock` and `tools/decoder/apks.lock`; the current controlled
container fetches one native architecture at a time. Populate FFmpeg and
notices from `tools/decoder/fetch-source.sh`, and produce the native runtime
source archive with `tools/decoder/native-source.py`. Existing checksum,
signature, native-source and notice checks remain authoritative. Do not repair a
missing file by changing a lock or selecting a newer version.

For licensing review, `tools/build-input-license-inventory.py <staging>` checks
each APK against both lock files and its SHA-256, then reads the embedded
`.PKGINFO` fields for package, version, architecture, license, source origin,
upstream URL and repository commit when present. The repository commit provides
an exact source-tree lookup for the origin's packaging recipe. APK signature
verification remains a separate offline
installer check. The JSON output groups split packages by source origin and
keeps the per-architecture package rows and reports every observed license,
URL and commit variant for an origin (a missing commit remains explicitly
unknown). If package identity differs from its lock row, it writes the complete
inventory with every mismatched architecture/package/field listed, then exits
nonzero so later qualification fails closed. This is review evidence, not a
redistribution approval: each exact origin still needs its corresponding source
recipe, patches, applicable notices and any required source offer checked
before the binary input package can be admitted.

APK metadata may label a package `noarch` while its locked file is selected in
both target architecture sets. The inventory accepts that metadata only when
the same package name and version are locked for both targets; all other APK
architecture mismatches remain failures. A value-safe summary can be written
for job logs and summaries without emitting upstream URL values.

If the independently verified native runtime source artifact is unavailable,
`tools/build-input-bundle.py acquire-apks <staging>` retrieves only the exact
locked APK union for this inventory. It cannot create a build-input bundle or
continue native offline qualification; those still require the verified source
archive and every other exact input.

On a clean checkout after the tooling has been committed, use its exact HEAD
revision:

```sh
revision=$(git rev-parse HEAD)
python3 -B tools/build-input-bundle.py create staging podcairn-build-inputs.tar "$revision"
python3 -B tools/build-input-bundle.py verify podcairn-build-inputs.tar --revision "$revision" --extract verified-inputs
```

Creation refuses missing or extra inputs and writes the archive without
replacing an existing path. Verification checks the archive against the current
checkout's locks and recipe bytes, then independently validates the native
source archive. Extraction refuses an existing destination and writes regular
files with private permissions. The extracted files are data: the helper does
not execute bundle contents or install packages. The native consumer must still
run `apk verify` and install with networking disabled; FFmpeg must still pass
the pinned GPG fingerprint/signature check and be compiled freshly for the
native target.

## Native offline input mode

The exact native qualification script accepts a previously verified local
bundle through `PODCAIRN_BUILD_INPUT_BUNDLE`:

```sh
PODCAIRN_BUILD_INPUT_BUNDLE=/private/staging/podcairn-build-inputs.tar \
  bash tools/decoder/qualify-native.sh /tmp/native-qualified
```

Before starting BuildKit, it verifies the complete bundle against the clean
current source revision and extracts it into a private temporary directory. It
then generates a temporary Dockerfile from the tracked recipe, supplies it
with BuildKit's `--file` option, and passes the verified directory as a named
context. The tracked root Dockerfile remains unchanged so source-revision,
recipe-digest, clean-tree and BuildKit provenance checks remain active
throughout qualification. Builder APK, decoder APK and
FFmpeg/source-notice acquisition steps are explicitly `--network=none` in this
mode. Their scripts copy only the exact lock-listed files and fail without
falling back if the bundle path or inventory is incomplete. Existing SHA-256,
Alpine signature, offline installation, FFmpeg signature, source notice,
native linkage and fresh native compile checks remain active.

This mode tests local bundle consumption; it does not make ordinary CI consume
a registry object. It still needs normal access to the pinned base image,
BuildKit image, Go modules and independent test tools. The public bundle path
remains disabled until an exact digest and complete redistribution/source
admission are approved. The durability implementation PR temporarily exercises
acquisition and offline consumption in its own native validation jobs; the
bundle exists only under the runner temporary directory and is not uploaded or
published. Do not pass an unreviewed archive or a mutable OCI tag.

## Redistribution and hosted consumption

The archive tool is local preparation and recovery support. Before a binary
input image is built or pushed to GHCR, inventory each exact APK license and
notice, obtain and authenticate the exact corresponding source plus recipes and
patches, and establish each distribution obligation, including compiler and
runtime exception boundaries. Make corresponding source anonymously
retrievable before the binary. Runtime source already used by the service-image
release does not by itself establish source availability for every compiler
package. If any row is incomplete, do not publish the package.

An eventual input image must be immutable and referenced by digest, readable
anonymously by ordinary CI, retained while referenced, and independently
recoverable from verified exported bundle bytes. It must not be executed by the
build. CI must verify the image digest, full canonical manifest and every input
digest before fresh native installation/compilation; ordinary PR workflows
must have no write permission. No such hosted input digest is currently
admitted, so this checkout deliberately retains upstream acquisition in its
existing native build path. Synthetic tests cover archive edge cases; separate
native runner qualifications have also created and verified real bundles of
323,614,720 bytes (139 files) and run both architecture-specific offline image
builds through OCI export. The current strict provenance check still rejects
the Buildx named-context session-key field in run 49047472529. Source and race
checks passed on that head, and both native jobs completed offline service-image
construction before strict provenance admission rejected the key. Source review
of Buildx identifies the exact generated shape as `verified-inputs:` plus a
16-digit lowercase hex node identifier; the offline-only validator now checks
that exact form and retains the general provenance gate unchanged. Run
49048963530 then exposed a filename assumption in the new license inventory
before native compilation (`package-version.apk` is the locked staging name);
the path and regression fixture have been corrected locally. Run 49050085275
(head `6271f46d9c3494c00bd244f9d28cee1ca44ede39`) then acquired 323,470,919
bytes across 139 objects on both native runners, but stopped at the APK
metadata identity check before `qualify-native.sh` ran. Its 1,036-byte OCI
artifact was therefore only the amd64 synthetic test output; it is not evidence
that either runner built a real payload image. The diagnostic now emits the
complete inventory and lists every mismatched architecture/package/field before
failing closed. None of these results admit redistribution or establish
corresponding-source availability. Run 49051286153 then failed its independent
native-source availability step while retrieving the pinned musl source archive;
the safe diagnostic classified it only as a network failure. The qualification
jobs consequently had no verified source archive and stopped before full bundle
acquisition. The license artifact was also gated on source-security success, so
no package metadata report was retained. The workflow now acquires just the
exact locked APKs for licensing evidence when that prerequisite is absent,
uploads the report even after source-security failure, and still fails before
offline qualification without the verified source archive. Source retrieval
diagnostics now include a safe exception class and numeric OS error code,
without server text or URL; a single retry applies only to recognized transient
socket error codes. Run 49052159245 then acquired the complete 129-object APK
union (208,311,923 bytes) on both runners and uploaded the report. Its only
identity mismatch was APK architecture metadata for build-base, busybox-binsh,
fortify-headers and ncurses-terminfo-base on each target; the report records
the actual metadata values for legal review. Source-security again failed on
the pinned musl archive with an OSError-class network failure, so native offline
qualification did not run. The next candidate allows only the constrained
cross-target `noarch` case, prints a URL-free package/source summary, and
diagnoses recognized transient OS errors without weakening source, signature
or lock checks.

`tools/build-inputs.Dockerfile` is the inert image payload recipe: from `scratch`
it only expands the already verified `podcairn-build-inputs.tar`. It has no
entrypoint, command or build step. Build it only from a dedicated context that
contains that exact archive, after verifying the file and reviewing the final
image inventory. This recipe does not push, select a mutable tag, establish
source availability or authorize redistribution.

In the owner-only native qualification path, the same BuildKit builder creates
one local OCI payload image per native architecture with provenance disabled;
the payload inspector checks its reported index digest, platform, empty runtime
configuration, single `ADD` history, exact manifest and every rootfs file
against the previously verified bundle tree. Synthetic OCI fixtures cover
valid and rejected payloads. A successful future run will exercise this path
with the real bundle; the image is never loaded or run, and the temporary OCI
archive is removed with the qualification workspace. This does not qualify
public registry retrieval, anonymous access, retention or recovery.

Run 49053106115 (head `65cd448ca29d9365c960d41344a59b2e4079c658`) passed
source-security and both 129-row APK identity inventories with zero identity
mismatches. Each inventory covered 41 source origins; `noarch` metadata was
accepted only for package/version identities locked for both target
architectures. The exact `main/<origin>/APKBUILD` recipes were retrievable from
the Alpine aports commits recorded in `.PKGINFO`; their declared license fields
and source archive declarations were checked. The complete URL-bearing JSON
inventory remains an attached review artifact. GPL/LGPL-covered packages
include, among others, GCC, binutils, BusyBox, GnuPG, GnuTLS and the GNU
compression/crypto libraries. No corresponding-source archive set, complete
patch/notices review, durable anonymous source offer, or compiler runtime
exception analysis has been admitted. Therefore these APK bytes remain
ineligible for public redistribution.

Both native jobs completed the offline service-image builds and reached the
real OCI payload inspection, which rejected the checkout as dirty because the
qualifier had temporarily replaced the tracked root Dockerfile with its
generated offline variant. The failure was reproduced locally through the
bundle identity check. The qualifier now leaves the tracked file untouched and
passes the generated Dockerfile from its private temporary work directory;
the strict clean-tree check stays enabled. Run the relevant local bundle and
OCI inspector suites before the next comprehensive qualification. Run 401
does not qualify the payload OCI images because inspection stopped at the
clean-tree check.

Run 402 on head `1522be2e4b3748ee8a52d4d4d16af135e006690e` passed classify,
source-security and race compile. Both native jobs then completed the offline
service-image builds with the checkout clean, but strict service OCI provenance
inspection rejected `externalParameters.configSource.path`: BuildKit records
the exact filename passed to `--file`, which is the generated temporary
`Dockerfile.offline`. The failure occurred before the build-input payload OCI
inspection, so this run does not qualify either payload image. The inspector
now receives that exact generated filename and checks it in both the outer and
root provenance config sources; synthetic tests require a matching path and
reject a different one. All other provenance fields remain exact. This keeps
the clean checkout and full BuildKit provenance checks enabled.

Run 403 at head `68c879d56d5db584c835fe1e02d03747bb6cb68b` passed classify,
source-security and race-compile, but both native jobs failed the same strict
service OCI check at `externalParameters.configSource.path`. Their logs show
that exact input acquisition, 129-row APK identity checks, native FFmpeg and
application compilation, service OCI export and image inspection all completed
before provenance admission rejected the path. The aggregate `check` failed
because both required qualification jobs failed; other relevant checks passed.
BuildKit's SLSA definition records the Dockerfile frontend `filename` option,
not the runner's absolute filesystem path. The inspector now requires the
canonical generated filename `Dockerfile.offline` in outer and root provenance,
while still requiring the caller to identify the generated temporary file and
rejecting any different recorded filename. The exact values are withheld from
diagnostic errors to avoid logging runner paths. No payload OCI archive was
built or inspected in run 403 because service provenance admission stopped the
qualifier first. This correction is locally reproduced with the synthetic
provenance fixture; `python3 -B tools/test-inspect-oci.py` passes 26 tests and
`git diff --check` passes. It will enter the next comprehensive qualification
only after other separable work is complete.
