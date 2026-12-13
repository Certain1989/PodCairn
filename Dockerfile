# Compile on the build platform, targeting the requested runtime platform.
# Global ARG is required for FROM substitution; scratch fails closed on missing decoder.
ARG DECODER_COMPONENT_IMAGE=scratch
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine3.24@sha256:b06f2e2c1335c73a9a528db388690cf5190e2d93d1352bfe962ddd2cfc21b968 AS builder-base
COPY tools/patch-builder.sh tools/builder-apks.lock tools/builder-fingerprint.sh /tmp/
COPY tools/decoder/fetch-apk.sh /tmp/decoder/fetch-apk.sh
RUN sh /tmp/patch-builder.sh fetch
RUN --network=none sh /tmp/patch-builder.sh install && rm /tmp/patch-builder.sh /tmp/builder-apks.lock
RUN --network=none sh /tmp/builder-fingerprint.sh

FROM builder-base AS builder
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

# A missing component input falls back to scratch, so runtime COPY fails closed.
# Normal app builds pass a digest-pinned image; qualification may override this
# name with the verified local named context `decoder-component`.
FROM ${DECODER_COMPONENT_IMAGE} AS decoder-runtime

# The service image is built natively on each target; no host decoder fallback.
FROM runtime-base AS runtime
COPY --from=decoder-runtime /podcairn-ffmpeg /podcairn-ffmpeg
COPY --from=decoder-runtime /notices/ /licenses/ffmpeg/
USER nobody
ENV CONFIG_DIR=/config MEDIA_DIR=/media
EXPOSE 8080
ENTRYPOINT ["/podcairn"]
