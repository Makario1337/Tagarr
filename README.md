# Tagarr

A small, self-hosted replacement for Lidarr's metadata server (`api.lidarr.audio`). Lidarr points at Tagarr;
Tagarr answers from its local database with metadata from MusicBrainz (more providers and manual edits come in
later phases).

> Status: **phase 1** (MusicBrainz passthrough). See `docs/lidarr-api-contract.md` for the API Tagarr implements.

## Quick start (test stack)

```sh
docker compose up -d --build
```

This starts Tagarr on <http://localhost:8689> and a test Lidarr on <http://localhost:8686> that is already pointed
at Tagarr (a one-shot `lidarr-init` container sets the metadata source and a `/music` root folder). State lives in
`./data`.

## Pointing your own Lidarr at Tagarr

Lidarr's metadata URL is a database setting that its UI doesn't show. Set it through Lidarr's API:

```sh
LIDARR=http://localhost:8686; KEY=<Lidarr API key from Settings → General>
curl -s -H "X-Api-Key: $KEY" $LIDARR/api/v1/config/metadataprovider \
  | jq '.metadataSource="http://<tagarr-host>:8689/api/v0.4"' \
  | curl -s -X PUT -H "X-Api-Key: $KEY" -H 'Content-Type: application/json' -d @- $LIDARR/api/v1/config/metadataprovider
```

Set `metadataSource` back to `""` to return to the official server. With the plugins branch of Lidarr and the
Tubifarry plugin, you can instead use Settings → Metadata → *Lidarr Custom* with the same URL.

## Configuration (environment)

| Variable | Default | |
|---|---|---|
| `PUID` / `PGID` | unset | run as this user; `/config` is chowned on start |
| `TZ` | UTC | time zone |
| `TAGARR_PORT` | `8689` | |
| `TAGARR_CONFIG_DIR` | `/config` | all state (SQLite database) |
| `TAGARR_MB_URL` | `https://musicbrainz.org/ws/2` | or a self-hosted MusicBrainz mirror |
| `TAGARR_MB_CONTACT` | empty | your e-mail or URL for the MusicBrainz User-Agent (please set it) |
| `TAGARR_MB_RATE_MS` | 1100 (official), 0 (mirror) | spacing between MusicBrainz requests |
| `TAGARR_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |

## Development

```sh
go test ./...
go run ./cmd/tagarr   # with TAGARR_CONFIG_DIR=./data/dev
```
