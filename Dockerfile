# syntax=docker/dockerfile:1

# ---- build: one static binary (pure-Go SQLite, no cgo)
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/tagarr ./cmd/tagarr

# ---- runtime: distroless static (CA certificates included; tzdata is embedded in the binary).
# Runs as root only long enough to chown /config, then drops to PUID/PGID.
FROM gcr.io/distroless/static-debian13
COPY --from=build /out/tagarr /usr/local/bin/tagarr
ENV TAGARR_CONFIG_DIR=/config \
    TAGARR_PORT=8689
VOLUME /config
EXPOSE 8689
HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 CMD ["/usr/local/bin/tagarr", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/tagarr"]
