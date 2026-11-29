# Builder runs on the host platform; Go cross-compiles for the target.
# No QEMU needed anywhere — the runtime image is scratch (no package manager).
FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine@sha256:0a5f7fe796599ff487605987432e7619ae45beeb2fba4c2ce0b907879932aebf AS builder
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
ENV GOTOOLCHAIN=local GOWORK=off GOFLAGS=-mod=readonly
RUN go mod download && go mod verify
COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -o /podstash .

FROM scratch
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=builder /etc/passwd /etc/passwd
COPY --from=builder /podstash /podstash
COPY LICENSE THIRD_PARTY_NOTICES.md /licenses/
USER nobody
ENV DATA_DIR=/data
ENV POLL_INTERVAL=60m
EXPOSE 8080
ENTRYPOINT ["/podstash"]
