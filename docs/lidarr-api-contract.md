# Lidarr metadata API contract ("SkyHook")

This document pins down exactly what Lidarr expects from its metadata server, so Tagarr can be a drop-in
replacement for `api.lidarr.audio`. Everything here comes from primary sources, not memory:

| Source | Version inspected |
|---|---|
| Lidarr client: `src/NzbDrone.Core/MetadataSource/**`, `Music/Services/Refresh*Service.cs`, `Music/Repositories/*` | tag `v3.1.6.5079` (latest release, 2026-10-26). Diffed against `develop` @ `3331d8a` (2026-12-09): **no differences** in any file listed here. |
| Official server `Lidarr/LidarrAPI.Metadata` (Python/Quart) | `develop` @ `e458ca6` (2025-06-14). The live server now reports version `0.9.13` and is a newer implementation (its error texts differ from the Python code), so **live responses take precedence** over the Python code. |
| Live server `https://api.lidarr.audio/api/v0.4/` | responses captured 2026-12-10/11, stored in `testdata/official/` |
| Community server `ofernander/nulmd` | `main` @ `81ddcab` (2026-12-07) |
| Plugin `TypNull/Tubifarry` ("Lidarr Custom" metadata source) | `main` @ `962a07d` (2026-11-23) |
| MusicBrainz sample dump `mbdump-sample.tar.xz` | `20261201-000001` |

## 1. How Lidarr builds metadata URLs

`MetadataRequestBuilder.GetRequestBuilder()` (`MetadataSource/IMetadataRequestBuilder.cs`):

```csharp
if (_configService.MetadataSource.IsNotNullOrWhiteSpace())
    return new HttpRequestBuilder(_configService.MetadataSource.TrimEnd("/") + "/{route}").KeepAlive().CreateFactory();
else
    return _defaultRequestFactory.Search;   // "https://api.lidarr.audio/api/v0.4/{route}"
```

Consequences:

* The configured URL is a **base**; Lidarr appends `/<route>`. Any path prefix in the base is kept, e.g. base
  `http://tagarr:8689/api/v0.4` → `http://tagarr:8689/api/v0.4/artist/<id>`.
* **A query string in the base breaks routing** (the route is appended after `?…`), so an API key cannot be passed
  as a query parameter. Lidarr sends **no custom headers** to the metadata server, so a header key is not possible
  either. ⇒ Tagarr accepts the key as a **path segment** of the base URL (`/k/<apikey>/api/v0.4`).
* Lidarr's HTTP client does **not** cache responses (no response cache in `NzbDrone.Common/Http`), and the
  default request timeout is **100 s** (`ManagedHttpDispatcher`: `cts.CancelAfter(TimeSpan.FromSeconds(100))`).
* User-Agent is Lidarr's (`Lidarr/<version> (<os>)`); there is no authentication.

### 1.1 Pointing Lidarr at a custom server (verified)

1. **Stock Lidarr, API setting (no plugin)**: the value is the `MetadataSource` row of Lidarr's `Config` DB table.
   It is **not shown in the Lidarr UI** (no reference in `frontend/`), but is exposed at
   `GET/PUT /api/v1/config/metadataprovider` (`Lidarr.Api.V1/Config/MetadataProviderConfigController.cs`), field
   `metadataSource`. Validation: empty, or `IsValidUrl()` and starts with `http` (`Uri.TryCreate(Absolute)` and
   `IsWellFormedOriginalString`, so dotless hosts like `http://tagarr:8689/api/v0.4` are accepted). Clear the field to
   go back to the official server.
   ```sh
   curl -s -H "X-Api-Key: $LIDARR_KEY" http://lidarr:8686/api/v1/config/metadataprovider \
     | jq '.metadataSource="http://tagarr:8689/api/v0.4"' \
     | curl -s -X PUT -H "X-Api-Key: $LIDARR_KEY" -H 'Content-Type: application/json' -d @- \
         http://lidarr:8686/api/v1/config/metadataprovider
   ```
   It is **not** an environment variable or `config.xml` setting. Only the `Lidarr:*` options (`Auth`, `Server`,
   `Log`, `Postgres`, `App`, `Update`) can be set via env (`Lidarr__Auth__ApiKey`, … through
   `ConfigurationBuilder().AddXmlFile(config.xml).AddEnvironmentVariables()` in `NzbDrone.Host/Bootstrap.cs`).
2. **Plugins branch + Tubifarry**: Lidarr's `plugins` branch (docker `lscr.io/linuxserver/lidarr:nightly`) supports
   plugins. Tubifarry's "Lidarr Custom" metadata source (`CustomLidarrMetadataProxy`) is a copy of `SkyHookProxy`
   with a configurable URL (Settings → Metadata → *Lidarr Custom*). It uses the **same routes and resource classes**,
   so everything in this document applies. It refuses URLs containing `musicbrainz.org` or `lidarr.audio`.
3. There is **no environment variable** to change the metadata URL in stock Lidarr.

Tagarr's compose stack uses option 1 from a one-shot init container.

## 2. Routes Lidarr calls

All routes are relative to the base URL. `{id}` is a UUID string. JSON is deserialized with Newtonsoft.Json
(`NzbDrone.Common/Serializer/Newtonsoft.Json/Json.cs`), which is **case-insensitive on property names** and ignores
unknown properties. The live server uses *mixed* casing (lowercase top level, PascalCase nested); Tagarr reproduces
it exactly anyway.

| # | Method & route | Lidarr caller | Used for |
|---|---|---|---|
| R1 | `GET artist/{id}` | `SkyHookProxy.GetArtistInfo` | add artist, refresh artist, `lidarr:`/`mbid:` search |
| R2 | `GET album/{id}` | `SkyHookProxy.GetAlbumInfo` | add/refresh album, `lidarr:` album search |
| R3 | `GET search?type=artist&query=<q>` | `SearchForNewArtist` | artist lookup (`/api/v1/artist/lookup`, import lists) |
| R4 | `GET search?type=album&query=<q>&artist=<a>&includeTracks=1` | `SearchForNewAlbum` | album lookup |
| R5 | `GET search?type=all&query=<q>` | `SearchForNewEntity` | **the "Add New" search box** in the UI |
| R6 | `POST search/fingerprint` (body: JSON array of recording IDs) | `SearchForNewAlbumByRecordingIds` | import matching via AcoustID |
| R7 | `GET recent/artist?since=<unix seconds>` | `GetChangedArtists` | scheduled refresh: which artists to refresh |
| R8 | `GET recent/album?since=<unix seconds>` | `GetChangedAlbums` (cached 30 min in Lidarr) | album refresh decisions |

Notes on parameters:

* `query` is lower-cased and trimmed by Lidarr. `artist` is `""` when unknown. No `limit` is sent (the official
  server defaults to 10).
* Searches starting with `lidarr:`, `lidarrid:` or `mbid:` are **handled client-side**: Lidarr parses the GUID and
  calls R1 (`SearchForNewArtist`) or R2 (`SearchForNewAlbum`) directly. So any served UUID, including Tagarr's
  generated v5 IDs, can be added via `lidarr:<uuid>`.
* `since` is Unix seconds (UTC). R7 is only called if the previous refresh ran within 14 days.
* R1/R2 requests set `AllowAutoRedirect = true`; search and recent requests do not override the default.
* Not called by Lidarr: `artist/{id}/refresh`, `album/{id}/refresh`, `chart/*`, `series/*`, `spotify/*`, `invalidate`
  (official server only). `GET /` returns server info (not used by Lidarr).

## 3. Response shapes

Types: `string`, `string?` (nullable), `int`, `decimal`, `date?` = `"YYYY-MM-DD"` string or `null`. "Lidarr field"
is the property on the C# resource class it deserializes into.

### 3.1 Artist object (R1 body; also items of R3, `artist` of R5 items, `artists[]` of album objects)

| JSON key (live) | Type | Lidarr field | Notes / Lidarr use |
|---|---|---|---|
| `id` | string | `Id` | ForeignArtistId. Must equal the requested ID, unless the entity moved (see §5). |
| `oldids` | string[] | `OldIds` | previous IDs (MB merges). **Never null.** |
| `artistname` | string | `ArtistName` | **Must not start with "Unknown Artist"** for real artists (see §4.6). |
| `sortname` | string | (ignored) | live server sends it, Lidarr computes its own sort name |
| `artistaliases` | string[] | `ArtistAliases` | MB aliases with type null or "Artist name" |
| `disambiguation` | string | `Disambiguation` | `""` if none |
| `overview` | string? | `Overview` | live often `null` |
| `type` | string? | `Type` | MB artist type (`Group`, `Person`, …) or `null`. **`"Unknown"` marks placeholder data** (§4.6). |
| `status` | string | `Status` | `"ended"` → Ended, anything else (incl. `null`) → Continuing. Live: `"active"`/`"ended"`. |
| `genres` | string[] | `Genres` | Title Case (`INITCAP`), ordered by vote count desc |
| `links` | `{target:string, type:string}[]` | `Links` (`Url`←target, `Name`←type) | `type` = second-level domain label (`discogs`, `last`, `spotify`, `bbc`…, see §3.6) |
| `images` | `{CoverType:string, Url:string, remoteUrl?:string}[]` | `Images` (`RemoteUrl`←Url) | see §3.5 |
| `rating` | `{Count:int, Value:decimal}` or `null` | `Rating` | `Value` is on a 0–10 scale (MB 0–5 × 2), one decimal |
| `Albums` | AlbumSummary[] | `Albums` | **R1 only** (search results carry it too, Lidarr ignores it there). Absent in `album.artists[]`. |

### 3.2 AlbumSummary (items of `Albums` in R1)

| JSON key | Type | Notes |
|---|---|---|
| `Id` | string | release-group ID |
| `OldIds` | string[] | never null |
| `Title` | string | |
| `Type` | string | primary type, one of **`Album`, `EP`, `Single`, `Broadcast`, `Other`** (MB null → `Other`) |
| `SecondaryTypes` | string[] | **never null.** Lidarr names: `Compilation`, `Soundtrack`, `Spokenword`, `Interview`, `Audiobook`, `Audio drama`, `Live`, `Remix`, `DJ-mix`, `Mixtape/Street`, `Demo` (sorted asc). `[]` means "Studio". |
| `ReleaseStatuses` | string[] | **never null; empty ⇒ album silently dropped.** Distinct statuses of the group's releases: `Official`, `Promotion`, `Bootleg`, `Pseudo-Release`. |
| `ReleaseDate` | date? | first release date, `null` if unknown (live) |
| `Rating` | rating? | live always `null` here |

Lidarr filters this list with the artist's metadata profile **client-side**
(`SkyHookProxy.FilterAlbums`): keep iff `Type ∈ allowedPrimary` AND (`SecondaryTypes` empty and "Studio" allowed, OR
any secondary type allowed) AND any `ReleaseStatuses` allowed. The official server only lists release groups whose
artist credit has this artist at **position 0** (collaborations like "Manu Chao / Portishead" are not listed).

### 3.3 Album object (R2 body; items of R4; `album` of R5 items; items of R6)

| JSON key | Type | Lidarr field | Notes |
|---|---|---|---|
| `id` | string | `Id` | ForeignAlbumId (release group) |
| `oldids` | string[] | `OldIds` | never null |
| `title` | string | `Title` | |
| `disambiguation` | string | `Disambiguation` | |
| `overview` | string? | `Overview` | |
| `aliases` | string[] | (ignored) | release-group aliases ∪ differing release titles |
| `type` | string | `Type` | as AlbumSummary |
| `secondarytypes` | string[] | `SecondaryTypes` | **never null** (`resource.SecondaryTypes.Select(...)`) |
| `releasestatuses` | string[] | `ReleaseStatuses` | never null |
| `releasedate` | date? | `ReleaseDate` | padded: `1994` → `1994-01-01` |
| `artistid` | string | `ArtistId` | **must be the `id` of an entry in `artists`** (`artistDict[resource.ArtistId]`) |
| `artists` | Artist[] (without `Albums`) | `Artists` | **must contain every `ArtistId` used by tracks; IDs unique** (`ToDictionary`) |
| `rating` | rating? | `Rating` | |
| `links` | link[] | `Links` | |
| `genres` | string[] | `Genres` | |
| `images` | image[] | `Images` | `Cover`, `Disc`, … |
| `Releases` | Release[] | `Releases` | **releases with 0 tracks are dropped; an album with no releases is dropped from search results and removed on refresh** |

Release (`Releases[]`):

| JSON key | Type | Notes |
|---|---|---|
| `Id` | string | release ID |
| `OldIds` | string[] | never null |
| `Title` | string | |
| `Status` | string | `Official`, … |
| `Disambiguation` | string | |
| `Country` | string[] | area names (`"United Kingdom"`) |
| `Label` | string[] | label names, sorted |
| `Media` | `{Position:int, Name:string, Format:string}[]` | never null. Formats `DVD`, `DVD-Video`, `Blu-ray`, `HD-DVD`, `VCD`, `SVCD`, `UMD`, `VHS` are treated as non-audio and their tracks dropped. Empty → Lidarr synthesizes media from tracks. |
| `ReleaseDate` | date? | live pads unknown dates to `"0001-01-01"` |
| `TrackCount` | int | informational; Lidarr recounts |
| `Tracks` | Track[] | never null |

Track (`Releases[].Tracks[]`):

| JSON key | Type | Lidarr field | Notes |
|---|---|---|---|
| `Id` | string | `ForeignTrackId` | MB track ID |
| `OldIds` | string[] | `OldForeignTrackIds` | never null |
| `RecordingId` | string | `ForeignRecordingId` | |
| `OldRecordingIds` | string[] | `OldForeignRecordingIds` | never null |
| `ArtistId` | string | → `artistDict[ArtistId]` | **must exist in `artists`** (KeyNotFoundException otherwise) |
| `TrackName` | string | `Title` | the track title (not the recording title). `"[data track]"` is skipped. |
| `TrackNumber` | string | `TrackNumber` | e.g. `"A1"`, `"1"` |
| `TrackPosition` | int | `AbsoluteTrackNumber` | live: position within the medium |
| `DurationMs` | int | `Duration` | `0` if unknown (C# `int`, **must not be null**) |
| `MediumNumber` | int | `MediumNumber` | |

### 3.4 Search responses

* R3 `type=artist`: `Artist[]` (each may carry `Albums`; Lidarr ignores them). Lidarr maps each via
  `MapSearchResult(ArtistResource)` → existing library artist if `id` is known, else metadata only.
* R4 `type=album`: `Album[]` **with `Releases` and `Tracks`** (results without releases are discarded by Lidarr). The
  live server returns releases with tracks even without `includeTracks`.
* R5 `type=all`: `{score:int, artist:Artist|null, album:Album|null}[]`. Live returns artists first then albums, all
  `score: 0`. Album entries need releases.
* R6: `Album[]` (same as R4); live answers `[]` for unknown recordings.
* Missing `type` → **400** with a plain-text body (`Failed to deserialize query string: missing field \`type\``).
  Lidarr only ever sends one of the three types.

### 3.5 Images

* Live: `{"CoverType": "Poster", "Url": "https://images.lidarr.audio/cache/<remote>", "remoteUrl": "<remote>"}`.
  Lidarr reads only `CoverType` and `Url` (→ `MediaCover.RemoteUrl`) and downloads the file itself, following
  redirects (`AllowAutoRedirect = true`).
* `CoverType` (case-insensitive) → `poster`, `banner`, `fanart`, `cover`, `disc`, `logo`/`clearlogo`; anything else →
  `Unknown`. **`CoverType` must not be null** (`coverType.ToLower()`).
* Live artist types: `Poster`, `Banner`, `Fanart`, `Logo`; album: `Cover`, `Disc`.
* Tagarr returns the **upstream/user URL as-is** in `Url` (and `remoteUrl`); it never proxies or stores image files.

### 3.6 Links

`{"target": "<url>", "type": "<label>"}` where label = second-to-last DNS label of the host, or third-to-last if that
is `co` (`www.bbc.co.uk` → `bbc`, `www.last.fm` → `last`, `open.spotify.com` → `spotify`, `d-nb.info` → `d-nb`).

### 3.7 Recent changes (R7, R8)

```json
{"since": "2026-12-10T23:01:02+00:00", "count": 107, "limited": false, "items": ["<id>", "..."]}
```

Lidarr's use (`RefreshArtistService.Execute`, scheduled refresh): if `limited` is `true`, the result is ignored and
every artist is refreshed according to Lidarr's own time-based rules. If the list is **non-empty, Lidarr refreshes
only the listed library artists** (plus manual triggers). If empty, it falls back to time-based rules.
These calls use `SuppressHttpError`, and Lidarr does `new HashSet<string>(resource.Items)`: a 404/empty body makes
`Items` null and **throws, aborting the scheduled refresh**. These routes must always return the object above.

### 3.8 Server info (`GET /`)

```json
{"version":"0.9.13","branch":"main-dirty","commit":"dc70…","replication_date":"2026-12-10T21:01:04.866480+00:00"}
```

## 4. Behavior Lidarr relies on

### 4.1 Status codes (R1/R2)

| Live server | Lidarr reaction |
|---|---|
| 200 | normal |
| **308** `Location: ./<newid>` (old/merged ID) | followed (auto-redirect); body `id` = new ID, `oldids` contains the requested one |
| 404 `{"error":"Resource not found"}` (artist), `{"error":"Couldn't find album <id>"}` (album) | `ArtistNotFoundException` / `AlbumNotFoundException`. On refresh the artist is **marked Deleted, and deleted if it has no files**; an album is **removed**. |
| 400 `{"error":"Invalid UUID: …"}` | `BadRequestException` |
| 503 | `SkyHookException("…temporarily unavailable (503)")`. Nothing is changed. |
| other | `HttpException` |

⇒ Tagarr returns **404 only when it knows the entity does not exist** (upstream said so). If upstream is unreachable
or the provider is disabled, it serves stored data, or **503** if nothing is stored.

### 4.2 Errors in search

Any HTTP error or malformed body in R3–R6 becomes a `SkyHookException` shown in the UI ("Search for 'x' failed…").

### 4.3 Caching headers (live)

* R1/R2: `cache-control: public,max-age=2592000` (30 d), `last-modified`. R3–R5: `public,max-age=259200` (3 d).
  R7 has none; errors have none.
* The Python code sends `s-maxage` (Cloudflare) with `max-age=0`.
* **Tagarr deliberately differs**: it sends `Cache-Control: no-cache` on every metadata response, because user edits
  must be visible on the very next refresh. Lidarr itself does not cache.

### 4.4 ID changes (merges and Tagarr's "link to MBID")

When Lidarr refreshes artist `X`, it calls `artist/X`. If the returned `id` is `Y ≠ X`:

1. `ArtistMetadataRepository.UpsertMany` stores metadata for `Y`.
2. `RefreshEntityServiceBase.IsMerge` is true, so `GetEntityByForeignId(Y)` runs. `ArtistRepository.FindById` matches
   `ForeignArtistId` or **`OldForeignArtistIds`**.
   * No library artist `Y` → **`MoveEntity`**: the artist keeps its files and settings, ID becomes `Y`.
   * Library already has `Y` → **`MergeEntity`**: albums and history move to `Y`, artist `X` is deleted.
3. Children (albums/releases/tracks) are matched by `ForeignXId` **or** their `OldForeignXIds`; unmatched local
   children are deleted (or kept if they have files) and new ones are added.

So **Lidarr migrates IDs automatically** as long as the server answers the old ID with the new entity and lists the
old ID in `oldids`. The official server does this via `308 → ./<newid>`. Tagarr does the same for artists and albums,
and also lists old release/track/recording IDs in the corresponding `OldIds` fields so children are matched instead
of being re-created.

### 4.5 Client-side invariants (violations crash or silently drop data)

1. No `null` arrays anywhere (`.Select`, `.Any`, `.Concat` are called on them). In Go: initialize every slice and
   never use `omitempty` on them.
2. Album `artistid` ∈ `artists[].id`; every track `ArtistId` ∈ `artists[].id`; `artists[].id` unique.
3. `CoverType` non-null; secondary type entries non-null.
4. `ReleaseStatuses` non-empty for any album that should appear.
5. Releases need ≥ 1 audio track; albums need ≥ 1 such release.
6. Dates are full `YYYY-MM-DD` or `null`.
7. `DurationMs`, `TrackPosition`, `MediumNumber`, `Position`, `TrackCount` are ints (not null).

### 4.6 Placeholder artists

`ArtistMetadataRepository.IsPlaceholderData`: name null or starting with `"Unknown Artist"`, disambiguation
`"Artist not found in database"`, or `type == "Unknown"`. **An upsert of placeholder data over existing
non-placeholder data is skipped.** Tagarr uses `type: "Unknown"` for *stub* artists that appear only as track or
featured artists (where it has no full record), so they can never overwrite a real library artist's metadata. Full
artists never use `"Unknown"`.

## 5. IDs: MBID version check (MusicBrainz sample dump 2026-12-01)

The brief assumed MBIDs are random UUIDv4. **That is false.** Version-nibble counts over every `gid` in the sample
dump:

| Table | v3 | v4 | v5 |
|---|---|---|---|
| artist | 0 | 261,769 | **0** |
| release_group | 8,854 | 13,664 | **0** |
| release | 2,126 | 26,221 | **0** |
| recording | 0 | 2,970,954 | **0** |
| track | 166,439 | 408,739 | **0** |
| artist_gid_redirect (old IDs) | 0 | 41,089 | **0** |
| release_group_gid_redirect | 4,307 | 6,159 | **0** |
| release_gid_redirect | 412 | 3,583 | **0** |
| recording_gid_redirect | 0 | 1,799,806 | **0** |

The 6,639 distinct UUIDs in the live-server fixtures show the same pattern (1,056 v3, 5,583 v4, 0 v5). The v3 IDs are
legacy (MD5-name-based) IDs from MusicBrainz's 2011 NGS schema migration.

**The property Tagarr needs still holds: no MBID is UUIDv5**, so Tagarr's UUIDv5 IDs cannot collide with any MBID.
Tagarr therefore:

* accepts any RFC 4122 UUID on its routes (v3 and v4 are both real MBIDs);
* **rejects any upstream MusicBrainz ID that is v5** (import check; the entity is skipped and the error logged);
* **rejects any generated ID that is not v5** (generation check); at startup it scans the database for violations
  and refuses to start if any are found;
* derives generated IDs as `uuidv5(TagarrNamespace, "<source>:<entity-type>:<source-id>")`. The entity type is part
  of the name because Discogs and Deezer reuse integer IDs across artists, albums and tracks.

## 6. What Tagarr serves (summary)

| Route | Tagarr behavior |
|---|---|
| `GET {base}/artist/{id}` | from local DB; first request for an unknown ID fetches on demand. Aliased ID → `308 ./<newid>`. Unknown and upstream says 404 → 404. Upstream down and nothing stored → 503. |
| `GET {base}/album/{id}` | same |
| `GET {base}/search?type=artist\|album\|all` | local matches (including manual entities) + provider searches (short-TTL cache). Album results are full albums with releases. Missing/unknown `type` → 400. |
| `POST {base}/search/fingerprint` | local recording index, then a bounded MusicBrainz lookup; `[]` if nothing found |
| `GET {base}/recent/artist`, `recent/album` | IDs whose **served JSON changed** since `since` (hash-tracked, so manual edits count); `limited: true` if the window predates tracking |
| `GET {base}/` | `{"version": …, "branch": "tagarr", …}` |

`{base}` is `/api/v0.4` (no key, when allowed) or `/k/<apikey>/api/v0.4`.

Fixtures for contract tests live in `testdata/official/` (live responses) and `testdata/musicbrainz/` (ws/2 inputs
for the same entities). See `testdata/README.md`.
