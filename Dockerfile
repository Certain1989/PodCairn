# Compile on the build platform, targeting the requested runtime platform.
FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine@sha256:0a5f7fe796599ff487605987432e7619ae45beeb2fba4c2ce0b907879932aebf AS builder-base
COPY tools/patch-builder.sh tools/builder-apks.lock tools/builder-fingerprint.sh /tmp/
RUN sh /tmp/patch-builder.sh fetch
RUN --network=none sh /tmp/patch-builder.sh install && rm /tmp/patch-builder.sh /tmp/builder-apks.lock
RUN --network=none sh /tmp/builder-fingerprint.sh

FROM builder-base AS builder
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
ENV GOTOOLCHAIN=local GOWORK=off GOFLAGS=-mod=readonly GOPROXY=https://proxy.golang.org GOSUMDB=sum.golang.org GOVCS=*:off
RUN test "$(go env GOVERSION)" = go1.27.4 && go mod download && go mod verify
COPY main.go ./
COPY pkg/podcairn/*.go pkg/podcairn/VERSION ./pkg/podcairn/
COPY pkg/podcairn/catalogue_v*.sql ./pkg/podcairn/
COPY pkg/podcairn/static/ ./pkg/podcairn/static/
COPY pkg/podcairn/templates/ ./pkg/podcairn/templates/
RUN --network=none CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} GOPROXY=off go build -trimpath -buildvcs=false -o /podcairn .

FROM scratch
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=builder /tmp/podcairn-runtime-passwd /etc/passwd
COPY --from=builder /podcairn /podcairn
COPY LICENSE THIRD_PARTY_NOTICES.md /licenses/
USER nobody
ENV CONFIG_DIR=/config MEDIA_DIR=/media
EXPOSE 8080
ENTRYPOINT ["/podcairn"]
