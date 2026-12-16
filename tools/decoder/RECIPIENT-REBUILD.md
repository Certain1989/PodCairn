# Rebuilding the standalone decoder with a compatible modified libc

The standalone FFmpeg executable is separate from the Go application. The
source package contains the signed upstream FFmpeg archive, integration patch,
actual configuration, linker map, native Debian package/source identities,
Debian source packages for the linked glibc and GCC runtime inputs, and
applicable notices. It is not a restriction on your right to modify the
software or debug your modifications. No project signing key is needed to
build or run your own executable or image.

Use a native Debian 13 build environment with the compiler and library versions
in `debian/package-closure.json`. To reconstruct the compiler environment on a
native Linux Docker/Buildx host, run the following from the extracted source
package root (choose an unused local image tag). The pinned snapshot resolver
needs Python 3 and curl; acquisition uses the host's normal HTTPS trust bundle.
The build stage uses only the authenticated Debian indices and packages.

```sh
arch=$(dpkg --print-architecture)
work=$(mktemp -d)
python3 -B tools/debian-inputs.py materialize debian/snapshot.json "$arch" \
    "$work/context" --verify-https
cp tools/debian-provision.sh "$work/context/"
base=$(cat "$work/context/native-base")
docker buildx build --platform "linux/$arch" --load --tag podcairn:recipient-builder \
    --build-arg "DEBIAN_BASE=$base" \
    --secret id=snapshot-ca,src=/etc/ssl/certs/ca-certificates.crt \
    -f - "$work/context" <<'DOCKER'
ARG DEBIAN_BASE
FROM ${DEBIAN_BASE} AS trust
FROM ${DEBIAN_BASE}
COPY --from=trust /usr/share/keyrings/debian-archive-keyring.gpg /usr/share/keyrings/podcairn-debian-archive-keyring.gpg
COPY snapshot.sources inrelease.sha256 keyring.sha256 /inputs/
COPY debian-provision.sh /debian-provision.sh
RUN --mount=type=secret,id=snapshot-ca,required=true,mode=0444 bash /debian-provision.sh fetch native /inputs /provision recipient
RUN --network=none bash /debian-provision.sh install native /inputs /provision recipient
DOCKER
rm -rf -- "$work"
```

Compare the resulting installed inventory to the supplied package closure.
Every package from that closure must have the same version and architecture.
The explicit `recipient` selection adds only the build roots for reconstructing
glibc itself (`dpkg-dev`, Bison, GNU awk and Texinfo), with their authenticated
dependencies resolved from the same frozen snapshot. Those roots are not needed
for ordinary FFmpeg compilation and are not requested in the production builder.
On amd64 FFmpeg also needs NASM. Verify the
source archive and the Debian source file digests against the corresponding
source inventory before building. The ordinary FFmpeg source recipe also
verifies the upstream signature and exact signed input hashes.

Extract the glibc `.dsc` with `dpkg-source -x` to apply the Debian
source patches. Keep the system libraries unchanged; build the modified source
in a separate directory. On Debian, glibc's `-nostdinc` build requires an
explicit kernel-header view: use the installed `linux-libc-dev` package's
`linux` and `asm-generic` directories and the native `asm` directory at
`/usr/include/$(gcc -print-multiarch)/asm`. The supplied rebuild script prepares
this temporary view and passes it to `configure --with-headers`, without
mixing installed libc headers into the glibc build. For an ABI-compatible
replacement of the static `libc.a` itself, put the rebuilt archive into a
separate directory and run:

```sh
sh tools/decoder/build.sh ffmpeg-9.1.tar.xz ffmpeg-9.1.tar.xz.asc \
  ffmpeg-devel.asc /absolute/new-output --static-pie /absolute/replacement
```

This selects the replacement `libc.a` using the linker search path while keeping
compatible startup objects, math and GCC runtime archives from the installed
build environment. If modifying those other components or their ABI, rebuild
against a coherent corresponding compiler and library environment instead.
Review `new-output/build/ffmpeg-link.map` to confirm that the intended archive
was used, and inspect the resulting ELF for static linkage and native machine.
The ordinary signed source pins in `build.sh` are for reproducing this supplied
FFmpeg version, not a prohibition on editing FFmpeg or its build recipe.

`tools/decoder/relink-glibc.sh` exercises the recipient rebuild with a harmless
additive marker in the actual glibc startup source. For example, from the
source package root, use a fresh writable output directory:

```sh
mkdir recipient-output
docker run --rm --network none --user "$(id -u):$(id -g)" \
    --mount "type=bind,src=$PWD,dst=/material,readonly" \
    --mount "type=bind,src=$PWD/recipient-output,dst=/output" \
    --workdir /material podcairn:recipient-builder \
    bash tools/decoder/relink-glibc.sh /material /material/debian/sources /output/rebuilt
```

The script verifies the link map and the marker in the rebuilt executable. This is a representative source
rebuild, not a claim that arbitrary incompatible libc modifications will work.
The resulting decoder can be used in a locally built scratch image at
`/podcairn-ffmpeg`; retain the confinement patch and non-root runtime settings
when using it with PodCairn. No release credential or registry is required.
