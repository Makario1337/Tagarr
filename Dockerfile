# syntax=docker/dockerfile:1

# ---- build: one static binary (pure-Go SQLite, no cgo). Runs on the build machine's platform and cross-compiles
# for the target (multi-arch images build fast, without emulating the compiler).
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/tagarr ./cmd/tagarr

# ---- runtime: distroless static (CA certificates included; tzdata is embedded in the binary).
# Runs as root only long enough to chown /config, then drops to PUID/PGID.
FROM gcr.io/distroless/static-debian13
LABEL org.opencontainers.image.source="https://github.com/Makario1337/Tagarr" \
      org.opencontainers.image.description="Self-hosted replacement for Lidarr's metadata server"
COPY --from=build /out/tagarr /usr/local/bin/tagarr
ENV TAGARR_CONFIG_DIR=/config \
    TAGARR_PORT=8689
VOLUME /config
EXPOSE 8689
HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 CMD ["/usr/local/bin/tagarr", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/tagarr"]
