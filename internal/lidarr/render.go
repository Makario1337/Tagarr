package lidarr

import (
	"sort"
	"strings"

	"tagarr/internal/model"
)

// Lidarr's known type names (docs/lidarr-api-contract.md §3.2).
var (
	PrimaryTypes   = []string{"Album", "EP", "Single", "Broadcast", "Other"}
	SecondaryTypes = []string{"Compilation", "Soundtrack", "Spokenword", "Interview", "Audiobook", "Audio drama",
		"Live", "Remix", "DJ-mix", "Mixtape/Street", "Demo"}
	ReleaseStatuses = []string{"Official", "Promotion", "Bootleg", "Pseudo-Release"}
)

// StubType marks artists Tagarr only knows as a track/featured credit. Lidarr treats type "Unknown" as placeholder
// data and never lets it overwrite a real artist's metadata (ArtistMetadataRepository.IsPlaceholderData).
const StubType = "Unknown"

func strs(s []string) []string {
	out := make([]string, 0, len(s))
	for _, x := range s {
		if x != "" {
			out = append(out, x)
		}
	}
	return out
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func rating(r *model.Rating) *RatingResource {
	if r == nil {
		return nil
	}
	return &RatingResource{Count: r.Count, Value: r.Value}
}

// CoverType renders a model image type the way the live server does ("poster" → "Poster").
func CoverType(t string) string {
	t = strings.ToLower(strings.TrimSpace(t))
	switch t {
	case "clearlogo":
		t = "logo"
	case "":
		return "Unknown"
	}
	return strings.ToUpper(t[:1]) + t[1:]
}

func images(in []model.Image) []ImageResource {
	out := make([]ImageResource, 0, len(in))
	for _, im := range in {
		if strings.TrimSpace(im.URL) == "" {
			continue
		}
		out = append(out, ImageResource{CoverType: CoverType(im.Type), URL: im.URL, RemoteURL: im.URL})
	}
	return out
}

func links(in []model.Link) []LinkResource {
	out := make([]LinkResource, 0, len(in))
	for _, l := range in {
		if l.URL == "" {
			continue
		}
		t := l.Type
		if t == "" {
			t = "website"
		}
		out = append(out, LinkResource{Target: l.URL, Type: t})
	}
	return out
}

func status(s string) string {
	if strings.EqualFold(s, "ended") {
		return "ended"
	}
	return "active"
}

// Artist renders an artist. albums == nil omits the Albums key (as in album.artists[]).
func Artist(a *model.Artist, oldIDs []string, albums []model.AlbumSummary, withAlbums bool) ArtistResource {
	r := ArtistResource{
		ID:             a.ID,
		ArtistName:     a.Name,
		SortName:       a.SortName,
		ArtistAliases:  strs(a.Aliases),
		Disambiguation: a.Disambiguation,
		Overview:       nullable(a.Overview),
		Links:          links(a.Links),
		Images:         images(a.Images),
		Rating:         rating(a.Rating),
		Status:         status(a.Status),
		Genres:         strs(a.Genres),
		Type:           nullable(a.Type),
		OldIDs:         strs(oldIDs),
	}
	if r.SortName == "" {
		r.SortName = a.Name
	}
	if withAlbums {
		list := make([]AlbumSummaryResource, 0, len(albums))
		for _, al := range albums {
			list = append(list, AlbumSummary(al, nil))
		}
		r.Albums = &list
	}
	return r
}

// StubArtist renders an artist known only from a credit.
func StubArtist(ref model.ArtistRef) ArtistResource {
	t := StubType
	sortName := ref.SortName
	if sortName == "" {
		sortName = ref.Name
	}
	name := ref.Name
	if name == "" || strings.HasPrefix(strings.ToLower(name), "unknown artist") {
		name = "Artist " + ref.ID[:8]
	}
	return ArtistResource{
		ID: ref.ID, ArtistName: name, SortName: sortName, ArtistAliases: []string{}, Links: []LinkResource{},
		Images: []ImageResource{}, Status: "active", Genres: []string{}, Type: &t, OldIDs: []string{},
	}
}

func AlbumSummary(al model.AlbumSummary, oldIDs []string) AlbumSummaryResource {
	return AlbumSummaryResource{
		ID:              al.ID,
		OldIDs:          strs(oldIDs),
		Title:           al.Title,
		Type:            primaryType(al.Type),
		SecondaryTypes:  sortedStrs(al.SecondaryTypes),
		ReleaseStatuses: sortedStrs(al.ReleaseStatuses),
		ReleaseDate:     nullable(al.ReleaseDate),
		Rating:          rating(al.Rating),
	}
}

func primaryType(t string) string {
	for _, p := range PrimaryTypes {
		if strings.EqualFold(p, t) {
			return p
		}
	}
	return "Other"
}

func sortedStrs(s []string) []string {
	out := strs(s)
	sort.Strings(out)
	return out
}

// AlbumOldIDs carries old IDs for an album and its children, so Lidarr can match instead of re-creating them.
type AlbumOldIDs struct {
	Album      []string
	Releases   map[string][]string
	Tracks     map[string][]string
	Recordings map[string][]string
}

// Album renders an album. artists maps artist ID → full artist resource (without Albums) where Tagarr has one;
// everything else referenced by the album or its tracks becomes a stub. The result satisfies Lidarr's
// invariants: artistid and every track ArtistId resolve to an entry of artists, IDs unique, no null arrays.
func Album(a *model.Album, old AlbumOldIDs, artists map[string]ArtistResource) AlbumResource {
	r := AlbumResource{
		ID:             a.ID,
		OldIDs:         strs(old.Album),
		Disambiguation: a.Disambiguation,
		Title:          a.Title,
		Aliases:        strs(a.Aliases),
		Type:           primaryType(a.Type),
		SecondaryTypes: sortedStrs(a.SecondaryTypes),
		ReleaseDate:    nullable(a.ReleaseDate),
		ArtistID:       a.ArtistID,
		Rating:         rating(a.Rating),
		Links:          links(a.Links),
		Genres:         strs(a.Genres),
		Images:         images(a.Images),
		Releases:       []ReleaseResource{},
		Overview:       nullable(a.Overview),
		Artists:        []ArtistResource{},
	}

	refs := map[string]model.ArtistRef{}
	for _, ref := range a.Artists {
		refs[ref.ID] = ref
	}
	included := map[string]bool{}
	include := func(id string) bool {
		if id == "" {
			return false
		}
		if included[id] {
			return true
		}
		if full, ok := artists[id]; ok {
			full.Albums = nil
			r.Artists = append(r.Artists, full)
		} else if ref, ok := refs[id]; ok {
			r.Artists = append(r.Artists, StubArtist(ref))
		} else {
			return false
		}
		included[id] = true
		return true
	}
	if !include(a.ArtistID) {
		// Should not happen (the album artist is always referenced); keep the album renderable anyway.
		r.Artists = append(r.Artists, StubArtist(model.ArtistRef{ID: a.ArtistID, Name: "Artist " + safePrefix(a.ArtistID)}))
		included[a.ArtistID] = true
	}

	statuses := []string{}
	for _, rel := range a.Releases {
		rr := ReleaseResource{
			ID:             rel.ID,
			OldIDs:         strs(append(append([]string{}, rel.OldIDs...), old.Releases[rel.ID]...)),
			Title:          rel.Title,
			Status:         rel.Status,
			Disambiguation: rel.Disambiguation,
			Country:        strs(rel.Country),
			Label:          strs(rel.Label),
			Media:          make([]MediumResource, 0, len(rel.Media)),
			ReleaseDate:    nullable(rel.ReleaseDate),
			Tracks:         make([]TrackResource, 0, len(rel.Tracks)),
		}
		if rr.Title == "" {
			rr.Title = a.Title
		}
		if rr.Status == "" {
			rr.Status = "Official"
		}
		mediaSeen := map[int]bool{}
		for _, m := range rel.Media {
			mediaSeen[m.Position] = true
			rr.Media = append(rr.Media, MediumResource{Position: m.Position, Name: m.Name, Format: m.Format})
		}
		for _, t := range rel.Tracks {
			artistID := t.ArtistID
			if !include(artistID) {
				artistID = a.ArtistID
			}
			medium := t.MediumNumber
			if medium <= 0 {
				medium = 1
			}
			if len(rel.Media) > 0 && !mediaSeen[medium] {
				mediaSeen[medium] = true
				rr.Media = append(rr.Media, MediumResource{Position: medium, Format: "Digital Media"})
			}
			rr.Tracks = append(rr.Tracks, TrackResource{
				ID:              t.ID,
				OldIDs:          strs(append(append([]string{}, t.OldIDs...), old.Tracks[t.ID]...)),
				ArtistID:        artistID,
				RecordingID:     t.RecordingID,
				OldRecordingIDs: strs(append(append([]string{}, t.OldRecordingID...), old.Recordings[t.RecordingID]...)),
				TrackName:       t.Title,
				TrackNumber:     t.Number,
				TrackPosition:   t.Position,
				DurationMs:      t.DurationMs,
				MediumNumber:    medium,
			})
		}
		rr.TrackCount = len(rr.Tracks)
		r.Releases = append(r.Releases, rr)
		statuses = appendUnique(statuses, rr.Status)
	}
	sort.Strings(statuses)
	r.ReleaseStatuses = statuses
	return r
}

func safePrefix(s string) string {
	if len(s) >= 8 {
		return s[:8]
	}
	return s
}

func appendUnique(list []string, v string) []string {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}

// HasPlayableRelease reports whether Lidarr will keep this album (≥ 1 release with ≥ 1 track).
func HasPlayableRelease(a *AlbumResource) bool {
	for _, r := range a.Releases {
		if len(r.Tracks) > 0 {
			return true
		}
	}
	return false
}
