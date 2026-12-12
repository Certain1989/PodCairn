# Compile on the build platform, targeting the requested runtime platform.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine3.24@sha256:b06f2e2c1335c73a9a528db388690cf5190e2d93d1352bfe962ddd2cfc21b968 AS builder-base
COPY tools/patch-builder.sh tools/builder-apks.lock tools/builder-fingerprint.sh /tmp/
COPY tools/decoder/fetch-apk.sh /tmp/decoder/fetch-apk.sh
RUN sh /tmp/patch-builder.sh fetch
RUN --network=none sh /tmp/patch-builder.sh install && rm /tmp/patch-builder.sh /tmp/builder-apks.lock
RUN --network=none sh /tmp/builder-fingerprint.sh

# Build the decoder only on its native target. Export its exact build inputs
# and linkage evidence for qualification before integrating runtime artifacts.
FROM builder-base AS decoder-builder
ARG BUILDARCH TARGETARCH
RUN test "$BUILDARCH" = "$TARGETARCH"
WORKDIR /src
COPY LICENSE ./
COPY tools/decoder/apks.lock tools/decoder/lock.awk tools/decoder/provision.sh tools/decoder/fetch-apk.sh tools/decoder/fetch-source.sh tools/decoder/build.sh tools/decoder/ffmpeg.patch tools/decoder/sandbox.h tools/decoder/sandbox-test.c tools/decoder/descriptor-test.c tools/decoder/native-notices.lock tools/decoder/native-inputs.lock tools/decoder/native-inputs.sh ./tools/decoder/
RUN sh tools/decoder/provision.sh fetch /tmp/decoder-apks
RUN --network=none sh tools/decoder/provision.sh install /tmp/decoder-apks
RUN sh tools/decoder/fetch-source.sh /tmp/decoder-source
RUN --network=none sh tools/decoder/build.sh /tmp/decoder-source/ffmpeg-9.1.tar.xz /tmp/decoder-source/ffmpeg-9.1.tar.xz.asc /tmp/decoder-source/ffmpeg-devel.asc /decoder
RUN --network=none sh tools/decoder/native-inputs.sh /decoder/build / "$(apk --print-arch)" /decoder/corresponding-source/native-inputs && cp /tmp/decoder-source/native-notices/* /decoder/notices/ && cp /tmp/decoder-apks/after.txt /decoder/corresponding-source/installed-apks && cp tools/decoder/apks.lock tools/decoder/lock.awk tools/decoder/provision.sh tools/decoder/fetch-source.sh tools/decoder/native-notices.lock tools/decoder/native-inputs.lock tools/decoder/native-inputs.sh /decoder/corresponding-source/tools/decoder/ && cc -static -pthread -O2 -Wall -Wextra -o /decoder/sandbox-test tools/decoder/sandbox-test.c && cc -static -O2 -Wall -Wextra -o /decoder/descriptor-test tools/decoder/descriptor-test.c

# Build-only export: the native candidate producer checks these exact bytes.
FROM scratch AS decoder-artifacts
COPY --from=decoder-builder /decoder/podcairn-ffmpeg /podcairn-ffmpeg
COPY --from=decoder-builder /decoder/notices /notices
COPY --from=decoder-builder /decoder/corresponding-source /corresponding-source
COPY --from=decoder-builder /decoder/sandbox-test /sandbox-test
COPY --from=decoder-builder /decoder/descriptor-test /descriptor-test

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

# The service image is built natively on each target; no host decoder fallback.
FROM runtime-base AS runtime
COPY --from=decoder-builder /decoder/podcairn-ffmpeg /podcairn-ffmpeg
COPY --from=decoder-builder /decoder/notices /licenses/ffmpeg/
USER nobody
ENV CONFIG_DIR=/config MEDIA_DIR=/media
EXPOSE 8080
ENTRYPOINT ["/podcairn"]
