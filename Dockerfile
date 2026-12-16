# Compile on the build platform, targeting the requested runtime platform.
# Global ARG is required for FROM substitution; scratch fails closed on missing decoder.
ARG DECODER_IMAGE=scratch
ARG DEBIAN_BASE=scratch
ARG DEBIAN_GO_BASE=scratch
# Temporary selector while the Debian admission review is outstanding.
ARG APPLICATION_BUILDER=builder-base
# Native Debian snapshot builder. The caller supplies the architecture-specific
# image digest and rendered frozen inputs; an absent input fails closed.
# Only the pinned official SDK is needed from the Go image. Keep the actual
# build environment on the same slim Debian base as the native C compiler.
# Pure-Go builds use the authenticated Go module proxy, never VCS tooling.
FROM ${DEBIAN_GO_BASE} AS debian-sdk
FROM ${DEBIAN_BASE} AS debian-builder
COPY --from=debian-sdk /usr/local/go/ /usr/local/go/
ENV GOPATH=/go PATH=/go/bin:/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
RUN cp /usr/share/keyrings/debian-archive-keyring.gpg /usr/share/keyrings/podcairn-debian-archive-keyring.gpg
COPY --from=debian-inputs /snapshot.sources /inrelease.sha256 /keyring.sha256 /inputs/
COPY tools/debian-provision.sh /debian-provision.sh
RUN --mount=type=secret,id=snapshot-ca,required=true,mode=0444 bash /debian-provision.sh fetch go /inputs /provision
RUN --network=none bash /debian-provision.sh install go /inputs /provision
RUN --network=none test "$(go env GOVERSION)" = go1.27.5 && \
    test "$(id -u nobody):$(id -g nobody)" = 65534:65534 && \
    getent passwd nobody > /tmp/podcairn-runtime-passwd && \
    chmod 0644 /tmp/podcairn-runtime-passwd

FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine3.24@sha256:b06f2e2c1335c73a9a528db388690cf5190e2d93d1352bfe962ddd2cfc21b968 AS builder-base
COPY tools/patch-builder.sh tools/builder-apks.lock tools/builder-fingerprint.sh /tmp/
COPY tools/decoder/fetch-apk.sh /tmp/decoder/fetch-apk.sh
RUN sh /tmp/patch-builder.sh fetch
RUN --network=none sh /tmp/patch-builder.sh install && rm /tmp/patch-builder.sh /tmp/builder-apks.lock
RUN --network=none sh /tmp/builder-fingerprint.sh

FROM ${APPLICATION_BUILDER} AS builder
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
ENV GOTOOLCHAIN=local GOWORK=off GOFLAGS=-mod=readonly GOPROXY=https://proxy.golang.org GOSUMDB=sum.golang.org GOVCS=*:off
RUN test "$(go env GOVERSION)" = go1.27.5 && go mod download && go mod verify
COPY main.go ./
COPY pkg/podcairn/*.go pkg/podcairn/VERSION ./pkg/podcairn/
COPY pkg/podcairn/catalogue_v*.sql ./pkg/podcairn/
COPY pkg/podcairn/static/ ./pkg/podcairn/static/
COPY pkg/podcairn/templates/ ./pkg/podcairn/templates/
RUN --network=none CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} GOPROXY=off go build -trimpath -buildvcs=false -o /podcairn .

FROM scratch AS runtime-base
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=builder /tmp/podcairn-runtime-passwd /etc/passwd
COPY --from=builder /podcairn /podcairn
COPY LICENSE THIRD_PARTY_NOTICES.md /licenses/

# A missing native decoder context falls back to scratch, so runtime COPY fails closed.
FROM ${DECODER_IMAGE} AS decoder-runtime

# The service image is built natively on each target; no host decoder fallback.
FROM runtime-base AS runtime
COPY --chmod=0555 --from=decoder-runtime /podcairn-ffmpeg /podcairn-ffmpeg
COPY --from=decoder-runtime /notices/ /licenses/ffmpeg/
USER nobody
ENV CONFIG_DIR=/config MEDIA_DIR=/media
EXPOSE 8080
ENTRYPOINT ["/podcairn"]
