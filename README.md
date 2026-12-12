# Tagarr

A small, self-hosted replacement for Lidarr's metadata server (`api.lidarr.audio`). Lidarr points at Tagarr;
Tagarr answers from its local database with metadata from MusicBrainz, enriched by Discogs, Deezer, Spotify and
Last.fm, and with your own edits on top.

> Status: **phase 5** (MusicBrainz passthrough, web UI with login, provider settings, manual edits, manual artists
> and albums, persistent background refresh worker, Discogs/Deezer/Spotify/Last.fm with cross-provider matching). See `docs/lidarr-api-contract.md` for the API Tagarr implements.

## Quick start (test stack)

```sh
cp .env.example .env   # then fill in TAGARR_SECRET_KEY and TAGARR_METADATA_API_KEY (openssl rand -hex 32)
docker compose up -d
```

This starts Tagarr (the released image `ghcr.io/makario1337/tagarr`, for linux/amd64 and linux/arm64) on <http://localhost:8689> and a test Lidarr on <http://localhost:8686> that is already pointed
at Tagarr (a one-shot `lidarr-init` container sets the metadata source and a `/music` root folder). State lives in
`./data`.

Open <http://localhost:8689> and create the admin account (first visit only). Then set a MusicBrainz contact
(your e-mail or a URL) on the **Sources** page; MusicBrainz asks every client to identify itself.

## Pointing your own Lidarr at Tagarr

Lidarr's metadata URL is a database setting that its UI doesn't show. Set it through Lidarr's API:

```sh
LIDARR=http://localhost:8686; KEY=<Lidarr API key from Settings → General>
curl -s -H "X-Api-Key: $KEY" $LIDARR/api/v1/config/metadataprovider \
  | jq '.metadataSource="http://<tagarr-host>:8689/k/<tagarr-api-key>/api/v0.4"' \
  | curl -s -X PUT -H "X-Api-Key: $KEY" -H 'Content-Type: application/json' -d @- $LIDARR/api/v1/config/metadataprovider
```

Set `metadataSource` back to `""` to return to the official server. With the plugins branch of Lidarr and the
Tubifarry plugin, you can instead use Settings → Metadata → *Lidarr Custom* with the same URL. The Tagarr
dashboard shows the exact URLs to use.

### Access to the metadata API

Lidarr's requests don't use the web UI login. Settings → *Lidarr metadata API* picks who may use them:

| Mode | |
|---|---|
| `key` (default) | every request needs the API key |
| `lan` | clients on loopback, private (10/8, 172.16/12, 192.168/16, fc00::/7) and link-local addresses need no key; everyone else needs it (the former default: installs created before key mode became the default keep it until you change it) |
| `open` | anyone who can reach the port |

Lidarr can't send custom headers, so the key goes into the URL path:
`http://<tagarr-host>:8689/k/<api-key>/api/v0.4`. Other clients may send it as an `X-Api-Key` header instead.
Rejected requests get `401` (never `404`, which would make Lidarr delete artists). After generating a new key,
update the URL in Lidarr.

Behind a reverse proxy, set `TAGARR_TRUSTED_PROXIES` so the client address (for `lan` mode and login rate
limiting) and HTTPS (for `Secure` cookies and HSTS) are taken from `X-Forwarded-For` / `X-Forwarded-Proto`. Without
it, every request through the proxy looks like it comes from the proxy's (usually private) address: don't use `lan`
mode behind a proxy unless `TAGARR_TRUSTED_PROXIES` is set.

## Security

- **Secret key.** `TAGARR_SECRET_KEY` (required, at least 32 characters: `openssl rand -hex 32` or
  `docker run --rm ghcr.io/makario1337/tagarr genkey`) encrypts the credentials Tagarr stores: Lidarr's API key,
  provider tokens and secrets, and the metadata API key (AES-256-GCM). The key itself is never stored, so a copy
  of the database alone doesn't reveal them. Credentials from older versions are encrypted on the first start.
  Tagarr refuses to start with a different key than the database was encrypted with. If the key is lost, start
  once with `TAGARR_RESET_SECRETS=true` and the new key: the stored credentials are deleted (everything else
  stays), enter them again and remove the variable.
- **Web UI login.** Passwords are hashed with argon2id; sessions are random tokens (only their hash is stored),
  with CSRF protection, `HttpOnly`/`SameSite` cookies, and `Secure` + HSTS over HTTPS. Failed logins are limited
  per address (10) and per username (5) within 15 minutes. A browser that has logged in before gets a signed
  *trusted-browser* cookie: its failures count against that browser only, so others failing as your username
  can't lock you out of it. Changing the password logs out other sessions and revokes the other browsers' trust.
- **Lidarr connection.** Changing Lidarr's address in Settings needs the API key again, so the stored key is never
  sent to a new address.
- **Files.** The database in `/config` is readable by Tagarr's user only (`0600`).
- **First-run setup** is open to whoever reaches Tagarr first: create the admin account before exposing it.

## Web UI

- **Dashboard**: counts, pending jobs, provider status and the latest Lidarr requests.
- **Artists**: everything Tagarr knows, with thumbnails; each artist and album page shows when it was last
  refreshed, when the next refresh is due and any queued or running job for it. Images are external URLs the
  browser loads directly: Tagarr never downloads or stores image files.
- The **Jobs** count in the sidebar and the dashboard's jobs tile update every few seconds (not in background tabs).
- **Jobs**: the background worker (see *Background refreshes*): running, queued, failed and recently finished jobs
  (updated live), *Pause*/*Resume*, *Refresh all*, *Retry all* failed jobs, and the refresh settings.
- **Sources**: per provider enable, priority (drag the handle or use the arrows), credentials, rate limit and
  cache TTL, plus *Test connection*. Changes apply immediately. Credentials are stored in the SQLite database in
  `/config` and are never shown again in the UI (see *Other providers*). The public musicbrainz.org server is never queried faster than once per
  second, whatever the rate limit says; a mirror can go as fast as you like.
- **Settings**: account (username and password), metadata API access mode and key, log level, clearing the search
  cache.

## Editing metadata

**Artists** lists every artist Tagarr knows. Import one from MusicBrainz (search, or paste an ID/URL), or create a
manual artist. Lidarr picks every change up on its next refresh of the artist (manual *Refresh* in Lidarr, or its
scheduled refresh, which asks Tagarr what changed).

- **Field overrides**: every field shows where its value comes from (provider name, *edited*, or *empty*). An edit
  wins over all providers and survives refreshes; *Reset to upstream* removes it. Edited name without an edited sort
  name: the sort name follows the new name.
- **Images** are URLs with a type (poster, banner, fanart, logo, cover, disc). The editor previews them straight
  from their URL in your browser; Tagarr never downloads, stores or proxies image files.
- **Albums**: hide single albums, or exclude primary types (Album, EP, Single...) and secondary types (Live,
  Compilation..., *Studio* = no secondary type) per artist. Lidarr removes hidden and excluded albums on its next
  refresh. Lidarr's own metadata profile still filters on top.
- **Album fields and track lists**: edit an album's title, type, date and so on, and edit the tracks of a release
  (rename, reorder, add, remove). An edited track list is stored for the whole album and no longer follows upstream
  changes until you reset it. Lidarr shows the tracks of the release *it* selected for the album, so title and
  length changes are by default applied to the same recording on all of the album's releases.
- **Manual albums** can be added to any artist (manual or from MusicBrainz): title, type, date and a track list
  (`Title | 3:45` per line). Lidarr ignores albums without tracks, and its metadata profile must allow the type and
  the status *Official*.
- **Manual artists** exist only in Tagarr, with a stable generated ID (UUIDv5). Lidarr finds them through its normal
  *Add New* search.

### Linking a manual artist to MusicBrainz

When an artist you created by hand appears on MusicBrainz, open it and use *Link to MusicBrainz*. Tagarr then:

1. fetches the MusicBrainz artist; its data fills every field you haven't edited (your edits are kept, and can be
   reset to the MusicBrainz values one by one). Your edits also replace edits the MusicBrainz artist already had on
   the same fields, so after linking a duplicate you usually want to reset its name;
2. moves your edits and manual albums to the MusicBrainz ID;
3. keeps the manual ID as an alias: `artist/<manual-id>` answers `308` to the MBID, and the MBID's `oldids`
   lists the manual ID.

**On the Lidarr side** nothing needs to be done. On its next refresh of that artist, Lidarr follows the redirect and
sees its own ID in `oldids`:

- if Lidarr doesn't have the MusicBrainz artist yet, it re-keys the existing artist to the MBID in place: no second
  artist, no re-adding, files and history stay;
- if Lidarr already has the MusicBrainz artist too, it merges the manual one into it (Lidarr logs "Artist … was
  replaced with …"); the manual albums end up under the MusicBrainz artist. Right after such a merge Lidarr logs one
  `RescanFolders: Expected query to return 1 rows but returned 0` error: a rescan it had queued for the artist it
  just removed. It is harmless and doesn't repeat.

Manual albums keep their IDs. Both cases were verified with Lidarr 3.1.

### Deleting

Connect Lidarr under **Settings → Lidarr** (its URL as Tagarr reaches it, e.g. `http://lidarr:8686`, and its API key
from Lidarr's *Settings → General → Security*). Then *Delete* on an artist or album page deletes it in Lidarr first,
through Lidarr's API, and only then in Tagarr; if Lidarr can't be reached, nothing is deleted. The confirm form has
an *also delete its files in Lidarr* checkbox, off by default. Lidarr adds no import-list exclusion.

- An **artist** is deleted with all its albums, the fetched data and your edits. If Lidarr asks for it again later,
  it is fetched anew.
- A **manual album** is deleted.
- An album from **MusicBrainz or another provider** is still in that provider's album list, so it is hidden on its
  artist instead (the same as *Hide*): Lidarr doesn't get it back on its next refresh. *Show* brings it back.

Without a Lidarr connection, entries Lidarr has fetched can't be deleted (Lidarr would keep refreshing an ID that no
longer answers): delete them in Lidarr first.

Forgot the password? Remove the accounts; the next visit shows the first-run setup again:

```sh
docker exec tagarr tagarr reset-auth
```

## Background refreshes

Lidarr is always answered from Tagarr's database; a background worker keeps that data fresh.

- **What gets refreshed**: every artist and album Lidarr has added (non-manual). Each one is refreshed every
  *refresh interval* (default **24 h**, 1 h – 90 days, Jobs page). A provider is skipped while its stored data is
  younger than that provider's *cache TTL* (Sources page): the effective cadence is the longer of the two. Your
  overrides are never touched by a refresh.
- **Albums Lidarr doesn't have**: for artists Tagarr has fetched (in Lidarr, or opened in Tagarr), their other
  albums (e.g. singles Lidarr's metadata profile filters out) are fetched in the background, so Tagarr shows their
  covers and tracks, and fetched again every **14 days** (0 – 365, 0 = off; Jobs page). They come after all other
  work, at most 50 queued at a time; an album that fails isn't tried again before the period is over.
- **Refresh now** on an artist page refreshes the artist *and* all its albums (one job per album and provider, see
  Jobs); on an album page, just the album.
- **Jobs**: one job per entity and provider, kept in SQLite (`/config/tagarr.db`). Asking for the same work again
  doesn't duplicate it; it only raises the priority. Order: first-time fetches that Lidarr is waiting on to complete,
  then *Refresh now* from the UI, then *Refresh all*, then scheduled refreshes.
- **Rate limits and isolation**: each provider runs one job at a time, through the same rate limiter as Lidarr's
  requests, and Lidarr's requests always go first. *Concurrency* (default **2**, max 8) is how many providers work
  at once. A provider that is down only delays its own jobs.
- **Failures**: a failed attempt is retried after 1, 4, 16 and 64 minutes (backoff capped at 6 h), five attempts in
  all; then the job shows under *Failed* and the stored data stays as it was. Entities deleted upstream (or in
  Tagarr) fail at once without retries; Lidarr keeps being served the stored data, never a 404.
- **Outages**: when a provider can't be reached at all (DNS lookup failed, connection refused, timed out), that's
  not the job's fault: the job goes back to the queue without using an attempt, and all of that provider's jobs
  wait 1, 2, 4, 8, then 15 minutes between tries until it answers again. The Jobs page explains the outage at
  once; after two minutes the sidebar shows *offline* and the dashboard's jobs tile names the provider. Other
  providers keep working, and Lidarr is still answered from the database.
- **Restarts**: on a clean stop, running jobs go back to the queue without counting an attempt; after a crash they
  are re-queued at startup. Queued work and the pause state survive restarts.
- **Pause**: nothing new starts (running jobs finish). Lidarr is still answered; an artist fetched for the first
  time while paused may stay incomplete until you resume.
- Finished jobs are kept for 7 days (at most 2000), failed ones for 30 days.

## Other providers

MusicBrainz is enabled by default and is where artists normally come from. The others are off until you enable
them under **Sources**:

| Provider | Credentials | Adds |
|---|---|---|
| Deezer | none | images (artist picture, album covers), genres, links; searchable |
| Discogs | personal access token (discogs.com → Settings → Developers) | profile text, images, genres/styles, links; searchable |
| Spotify | client ID and secret of an app (developer.spotify.com dashboard) | images, genres, popularity; searchable |
| Last.fm | API key (last.fm/api/account/create) | biography and tags for artists (no albums, no search) |

A provider that needs credentials can't be enabled without them. Spotify restricts some endpoints for new apps:
when it refuses one (HTTP 403), Tagarr logs it once and goes on without that data.

**Structure comes from one provider.** Every artist and album belongs to the provider it was found on (its
*origin*, almost always MusicBrainz). Only the origin decides the name, title, type, release date, the artist's
album list and the tracks, and with them every ID Lidarr is served. Other providers are *matched* to the entity and
only add overview, disambiguation, aliases, genres, images, links and ratings; for those fields the first provider
in the Sources order with a value wins, and your edits win over all of them. Enabling, disabling or reordering
providers therefore never changes IDs, album lists or track lists in Lidarr.

**Matching**, strongest evidence first:

1. your choice (a link you set or removed on the artist or album page),
2. a link in MusicBrainz: the artist's or release group's / release's URL relationships to Discogs, Deezer or
   Spotify (Last.fm is looked up by MBID),
3. a fuzzy match: artists by name, with namesakes told apart by shared album titles; albums by title (edition
   qualifiers like "Deluxe" or "Remastered" ignored), year, track count and type. Unsure or tied matches are
   left unmatched.

New artists are matched in the background right after Lidarr first fetches them; library artists without a match
on a provider are tried again every 30 days. An artist's albums are matched every time the provider's artist data
is fetched; a newly matched album Lidarr has is then refreshed from that provider. Provider albums that match no
album (other editions, releases MusicBrainz doesn't have) are listed on the artist page but never added as albums.
Each artist and album page has a **Providers** card: what is linked and how (*linked in MusicBrainz*, *matched
93%*, *same name*, *set by you*), a field to link an ID or pasted URL by hand, *Unlink* (remembered: that ID is not
matched again) and, for artists, *Search again*.

**Duplicate albums.** MusicBrainz sometimes lists one album twice (entries added from different stores and never
merged). Albums of an artist with the same title (case, accents and punctuation aside), the same full release date,
type and secondary types, and no disambiguation on either are served as one. The survivor keeps its MusicBrainz ID:
the one Lidarr already has, else the one MusicBrainz links to stores. The other ID redirects to it and is listed in
its `oldids`, so Lidarr merges the two. Merging them on MusicBrainz itself is still the proper fix.

**The same artist from two providers.** If you added an artist to Lidarr from Deezer (or Spotify, Discogs) and the
MusicBrainz artist is matched to it later, the two are merged into the MusicBrainz one: the Deezer artist and its
matched albums redirect to the MusicBrainz artist and albums and are listed in their `oldids`. On its next refresh
Lidarr replaces its Deezer copy with the MusicBrainz one ("was replaced … because the original was a duplicate"),
then merges the albums when it refreshes that artist. Albums only Deezer has drop out of the artist.

Searches show each artist or album once: a hit from a lower provider that is already linked, or has the same name
(and artist) as a higher hit, is dropped. A provider's own hit that is later matched to a MusicBrainz artist
becomes an alias of it, so Lidarr is redirected if it had added it.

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
| `TAGARR_SECRET_KEY` | **required** | encrypts stored credentials, at least 32 characters (see *Security*) |
| `TAGARR_RESET_SECRETS` | `false` | `true`: delete credentials encrypted with another key instead of refusing to start |
| `TAGARR_METADATA_AUTH` | unset | `open`, `lan` or `key`; when set it overrides the UI setting (shown read-only) |
| `TAGARR_METADATA_API_KEY` | unset | fixed API key; when set it overrides the UI and can't be regenerated there |
| `TAGARR_TRUSTED_PROXIES` | unset | comma-separated IPs/CIDRs of reverse proxies |
| `TAGARR_INSECURE_COOKIES` | `false` | `true`: never set the `Secure` cookie flag |
| `TAGARR_ONDEMAND_BUDGET_SECONDS` | `60` | how long a first-time artist fetch may take before answering (5–90) |

## Backing up `/config`

All state is the SQLite database `/config/tagarr.db`: the admin account, provider settings and credentials, your
edits and manual artists, provider links and match decisions, the job queue and the metadata cache. Back it up
with the container stopped (`docker compose stop tagarr`, copy the whole `/config` directory including any
`tagarr.db-wal`/`-shm` files, start again). Restoring is copying it back. Losing the database is not fatal for
MusicBrainz artists (they are fetched again), but manual artists, edits and match decisions are gone, and manual
artists Lidarr has would then answer 503 until restored.

Keep `TAGARR_SECRET_KEY` with the backup, but stored separately (e.g. in a password manager): without it the
credentials in the backup can't be read (see *Security*).

## Development

```sh
go test ./...
go run ./cmd/tagarr   # with TAGARR_CONFIG_DIR=./data/dev
docker build -t tagarr:dev .   # a local image (set image: tagarr:dev in docker-compose.yml to run it)
```

### Releases

Images are built only for releases, never for pushes to `main`. Publishing a GitHub release tagged `vX.Y.Z` runs
`.github/workflows/release.yml`: tests, then a multi-arch image (linux/amd64, linux/arm64) pushed to
`ghcr.io/makario1337/tagarr` as `X.Y.Z`, `X.Y`, `X` and `latest` (a pre-release gets only `X.Y.Z`).

```sh
gh release create v1.0.1 --generate-notes
```

## Known limitations (so far)

- Album IDs that MusicBrainz merged are not reported as `oldids` for albums (MusicBrainz' API doesn't expose them);
  Lidarr re-matches such albums by itself.
- Without a Lidarr connection, an artist or manual album that Lidarr has fetched can't be deleted in Tagarr (see
  *Deleting*).
- Login rate limiting also counts failures per username: someone who can reach the login page can lock the admin
  out of browsers that never logged in before for up to 15 minutes (trusted browsers keep working). Keep the web
  UI on your LAN or behind a reverse proxy with its own protection where possible.
- Provider request/failure counters on the dashboard reset when provider settings are saved or Tagarr restarts.
- Matching is per provider and needs the origin's album list: artists that come from Deezer, Spotify or Discogs (a
  search hit Lidarr added) are not matched to MusicBrainz automatically; manual artists aren't matched at all
  (link a manual artist to MusicBrainz instead).
- A provider album is linked to one album only; other editions of it are reported, not merged.
- Deezer, Spotify and Discogs adapters were tested against recorded responses; only Deezer (which needs no
  credentials) has been checked against the live service.
- The worker runs inside the single Tagarr process; running several Tagarr instances on one database is not
  supported.
