# Test fixtures

## `official/` — real responses from `https://api.lidarr.audio/api/v0.4` (captured 2026-12-10/11)

| File | Request |
|---|---|
| `root.json` | `GET /` |
| `artist_portishead.json` | `GET /artist/8f6bd1e4-fbe1-4f50-aa9b-94c450ec0f11` |
| `album_dummy.json` | `GET /album/48140466-cff6-3222-bd55-63c27e43190d` |
| `search_artist_portishead.json` | `GET /search?type=artist&query=portishead` |
| `search_album_dummy.json` | `GET /search?type=album&query=dummy&artist=portishead&includeTracks=1` |
| `search_all_portishead_trimmed.json` | `GET /search?type=all&query=portishead`, trimmed to 1 artist + 3 albums (structure unchanged) |
| `recent_artist_trimmed.json` | `GET /recent/artist?since=<now-1h>`, `items` trimmed to 10 |
| `artist_404.json`, `album_404.json`, `artist_400.json`, `search_notype.txt`, `fingerprint.json` | error and edge cases |
| `headers.txt` | status lines and caching headers of the above, plus the 308 redirects for old IDs |

## `musicbrainz/` — MusicBrainz ws/2 responses for the same entities (captured 2026-12-11)

Used to check that Tagarr's MusicBrainz adapter, fed these inputs, produces output matching the official
fixtures (IDs, counts, key sets, JSON types, and the invariants in `docs/lidarr-api-contract.md` §4.5).
