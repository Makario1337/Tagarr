# Tagarr

A small, self-hosted replacement for Lidarr's metadata server (`api.lidarr.audio`). Lidarr points at Tagarr;
Tagarr answers from its local database with metadata from MusicBrainz (more providers and manual edits come in
later phases).

> Status: **phase 2** (MusicBrainz passthrough, web UI with login, provider settings). See
> `docs/lidarr-api-contract.md` for the API Tagarr implements.

## Quick start (test stack)

```sh
docker compose up -d --build
```

This starts Tagarr on <http://localhost:8689> and a test Lidarr on <http://localhost:8686> that is already pointed
at Tagarr (a one-shot `lidarr-init` container sets the metadata source and a `/music` root folder). State lives in
`./data`.

Open <http://localhost:8689> and create the admin account (first visit only). Then set a MusicBrainz contact
(your e-mail or a URL) on the **Sources** page; MusicBrainz asks every client to identify itself.

## Pointing your own Lidarr at Tagarr

Lidarr's metadata URL is a database setting that its UI doesn't show. Set it through Lidarr's API:

```sh
LIDARR=http://localhost:8686; KEY=<Lidarr API key from Settings → General>
curl -s -H "X-Api-Key: $KEY" $LIDARR/api/v1/config/metadataprovider \
  | jq '.metadataSource="http://<tagarr-host>:8689/api/v0.4"' \
  | curl -s -X PUT -H "X-Api-Key: $KEY" -H 'Content-Type: application/json' -d @- $LIDARR/api/v1/config/metadataprovider
```

Set `metadataSource` back to `""` to return to the official server. With the plugins branch of Lidarr and the
Tubifarry plugin, you can instead use Settings → Metadata → *Lidarr Custom* with the same URL. The Tagarr
dashboard shows the exact URLs to use.

### Access to the metadata API

Lidarr's requests don't use the web UI login. Settings → *Lidarr metadata API* picks who may use them:

| Mode | |
|---|---|
| `lan` (default) | clients on loopback, private (10/8, 172.16/12, 192.168/16, fc00::/7) and link-local addresses need no key; everyone else needs it |
| `key` | every request needs the API key |
| `open` | anyone who can reach the port |

Lidarr can't send custom headers, so the key goes into the URL path:
`http://<tagarr-host>:8689/k/<api-key>/api/v0.4`. Other clients may send it as an `X-Api-Key` header instead.
Rejected requests get `401` (never `404`, which would make Lidarr delete artists). After generating a new key,
update the URL in Lidarr.

Behind a reverse proxy, set `TAGARR_TRUSTED_PROXIES` so the client address (for `lan` mode and login rate
limiting) and HTTPS (for `Secure` cookies) are taken from `X-Forwarded-For` / `X-Forwarded-Proto`.

## Web UI

- **Dashboard**: counts, provider status and the latest Lidarr requests.
- **Sources**: per provider enable, priority (drag the handle or use the arrows), credentials, rate limit and
  cache TTL, plus *Test connection*. Changes apply immediately. Credentials are stored in the SQLite database in
  `/config` and are never shown again in the UI. Discogs, Deezer, Spotify and Last.fm can be configured already;
  their adapters arrive in phase 5. The public musicbrainz.org server is never queried faster than once per
  second, whatever the rate limit says; a mirror can go as fast as you like.
- **Settings**: account (username and password), metadata API access mode and key, log level, clearing the search
  cache.

Forgot the password? Remove the accounts; the next visit shows the first-run setup again:

```sh
docker exec tagarr tagarr reset-auth
```

## Configuration (environment)

Everything else is configured in the UI. Variables marked *first run* only seed the database on the first start;
after that the UI value is used.

| Variable | Default | |
|---|---|---|
| `PUID` / `PGID` | unset | run as this user; `/config` is chowned on start |
| `TZ` | UTC | time zone |
| `TAGARR_PORT` | `8689` | |
| `TAGARR_CONFIG_DIR` | `/config` | all state (SQLite database) |
| `TAGARR_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` (a level chosen in the UI wins) |
| `TAGARR_LOG_FORMAT` | `json` | `json` or `text` |
| `TAGARR_MB_URL` | `https://musicbrainz.org/ws/2` | *first run*: or a self-hosted MusicBrainz mirror |
| `TAGARR_MB_CONTACT` | empty | *first run*: your e-mail or URL for the MusicBrainz User-Agent |
| `TAGARR_MB_RATE_MS` | 1100 (official), 0 (mirror) | *first run*: spacing between MusicBrainz requests |
| `TAGARR_METADATA_AUTH` | unset | `open`, `lan` or `key`; when set it overrides the UI setting (shown read-only) |
| `TAGARR_METADATA_API_KEY` | unset | fixed API key; when set it overrides the UI and can't be regenerated there |
| `TAGARR_TRUSTED_PROXIES` | unset | comma-separated IPs/CIDRs of reverse proxies |
| `TAGARR_INSECURE_COOKIES` | `false` | `true`: never set the `Secure` cookie flag |
| `TAGARR_ONDEMAND_BUDGET_SECONDS` | `60` | how long a first-time artist fetch may take before answering (5–90) |

## Development

```sh
go test ./...
go run ./cmd/tagarr   # with TAGARR_CONFIG_DIR=./data/dev
```

## Known limitations (so far)

- Provider credentials are stored unencrypted in the SQLite database in `/config`: protect and back up that
  directory accordingly.
- Login rate limiting also counts failures per username: someone who can reach the login page can lock the admin
  out for up to 15 minutes. Keep the web UI on your LAN or behind a reverse proxy with its own protection.
- Provider request/failure counters on the dashboard reset when provider settings are saved or Tagarr restarts.
