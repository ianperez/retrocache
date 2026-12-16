# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.26.6-alpine AS builder
WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .
ARG TARGETOS=linux
ARG TARGETARCH
ARG VERSION=0.2.0-dev

RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" \
    -o /out/retrocache ./cmd/retrocache && \
    mkdir -p /out/data /out/media

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=builder /out/retrocache /retrocache
COPY --from=builder --chown=65532:65532 /out/data /data
COPY --from=builder --chown=65532:65532 /out/media /media

ENV RETROCACHE_LISTEN_ADDR=":8080" \
    RETROCACHE_DB_PATH="/data/retrocache.db" \
    RETROCACHE_MEDIA_DIR="/media" \
    RETROCACHE_MITM_CA_DIR="/data/ca"

VOLUME ["/data", "/media"]
EXPOSE 8080 8888 8443

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["/retrocache", "healthcheck"]

ENTRYPOINT ["/retrocache"]
CMD ["serve"]
