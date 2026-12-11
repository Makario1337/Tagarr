// Package merge resolves the effective metadata of an entity from cached provider records plus the user's
// per-field overrides. Resolution order per field: manual override > providers in priority order.
//
// Rules:
//   - scalar fields (name, overview, ...): override, else the first provider (by priority) with a non-empty value;
//   - list fields (genres, aliases, links): override, else the first provider with a non-empty list (no union, so
//     the result is predictable and comes from one source);
//   - images: override (whole list), else per image type the first provider that has that type;
//   - structure and identity come only from the entity's origin provider (the one whose ID it has, usually
//     MusicBrainz): artist name, sort name and discography; album title, type, secondary types, release date,
//     artists, releases and tracks. Other providers (matched to the entity) only add descriptive fields: overview,
//     disambiguation, aliases, genres, images, links, rating. A wrong cross-provider match can therefore never
//     rename, retitle or re-key anything Lidarr has. The user can still hide albums, exclude types, add manual
//     albums or override any field, track lists included.
package merge

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"tagarr/internal/model"
)

// Source labels used in provenance.
const (
	SourceOverride = "override"
	SourceNone     = ""
)

// Record is one provider's data for an entity.
type Record[T any] struct {
	Provider string
	Data     T
}

// Overrides maps a field name to its JSON-encoded value.
type Overrides map[string]json.RawMessage

// Provenance maps a field name to where its effective value came from (provider name, "override" or "").
type Provenance map[string]string

// Artist fields that can be overridden.
const (
	FName           = "name"
	FSortName       = "sortName"
	FDisambiguation = "disambiguation"
	FOverview       = "overview"
	FType           = "type"
	FStatus         = "status"
	FAliases        = "aliases"
	FGenres         = "genres"
	FImages         = "images"
	FLinks          = "links"
	// Discography filters (artist).
	FHiddenAlbums     = "albums.hidden"
	FExcludePrimary   = "albums.excludePrimaryTypes"
	FExcludeSecondary = "albums.excludeSecondaryTypes"
	// Album fields.
	FTitle          = "title"
	FReleaseDate    = "releaseDate"
	FSecondaryTypes = "secondaryTypes"
	FReleases       = "releases" // the whole track list
)

// ArtistFields and AlbumFields list the overridable fields (used by the UI and validation).
var (
	ArtistFields = []string{FName, FSortName, FDisambiguation, FOverview, FType, FStatus, FAliases, FGenres, FImages, FLinks,
		FHiddenAlbums, FExcludePrimary, FExcludeSecondary}
	AlbumFields = []string{FTitle, FDisambiguation, FOverview, FType, FSecondaryTypes, FReleaseDate, FAliases, FGenres,
		FImages, FLinks, FReleases}
)

// Get decodes an override into dst; ok is false if the field isn't overridden.
func (o Overrides) Get(field string, dst any) (bool, error) {
	raw, ok := o[field]
	if !ok {
		return false, nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return false, fmt.Errorf("override %s: %w", field, err)
	}
	return true, nil
}

func (o Overrides) strList(field string) []string {
	var v []string
	_, _ = o.Get(field, &v)
	return v
}

func pickString[T any](field string, ov Overrides, recs []Record[T], get func(*T) string, prov Provenance) string {
	var v string
	if ok, _ := ov.Get(field, &v); ok {
		prov[field] = SourceOverride
		return v
	}
	for i := range recs {
		if s := get(&recs[i].Data); strings.TrimSpace(s) != "" {
			prov[field] = recs[i].Provider
			return s
		}
	}
	prov[field] = SourceNone
	return ""
}

func pickList[T any, E any](field string, ov Overrides, recs []Record[T], get func(*T) []E, prov Provenance) []E {
	var v []E
	if ok, _ := ov.Get(field, &v); ok {
		prov[field] = SourceOverride
		return v
	}
	for i := range recs {
		if l := get(&recs[i].Data); len(l) > 0 {
			prov[field] = recs[i].Provider
			return append([]E(nil), l...)
		}
	}
	prov[field] = SourceNone
	return nil
}

// pickImages: override replaces everything; otherwise, per image type, the first provider that has it.
func pickImages[T any](ov Overrides, recs []Record[T], get func(*T) []model.Image, prov Provenance) []model.Image {
	var v []model.Image
	if ok, _ := ov.Get(FImages, &v); ok {
		prov[FImages] = SourceOverride
		for i := range v {
			if v[i].Source == "" {
				v[i].Source = "manual"
			}
		}
		return v
	}
	var out []model.Image
	have := map[string]bool{}
	var used []string
	for i := range recs {
		added := false
		for _, im := range get(&recs[i].Data) {
			t := strings.ToLower(im.Type)
			if have[t] || im.URL == "" {
				continue
			}
			if im.Source == "" {
				im.Source = recs[i].Provider
			}
			out = append(out, im)
			added = true
		}
		for _, im := range out {
			have[strings.ToLower(im.Type)] = true
		}
		if added {
			used = append(used, recs[i].Provider)
		}
	}
	prov[FImages] = strings.Join(used, ",")
	return out
}

// structural returns the records allowed to define structure: the origin provider's record, or every record if
// there is no origin record (manual entities, or data stored before an origin was known).
func structural[T any](recs []Record[T], origin string) []Record[T] {
	for i := range recs {
		if recs[i].Provider == origin {
			return recs[i : i+1]
		}
	}
	return recs
}

// Artist merges provider records (highest priority first) with overrides. Name, sort name and discography come
// from the origin provider's record (see the package comment); filters (hidden albums, excluded types) are applied
// by ApplyDiscography.
func Artist(id string, recs []Record[model.Artist], ov Overrides, origin string) (model.Artist, Provenance) {
	prov := Provenance{}
	out := model.Artist{ID: id}
	st := structural(recs, origin)
	out.Name = pickString(FName, ov, st, func(a *model.Artist) string { return a.Name }, prov)
	out.SortName = pickString(FSortName, ov, st, func(a *model.Artist) string { return a.SortName }, prov)
	if prov[FSortName] == SourceNone || (prov[FName] == SourceOverride && prov[FSortName] != SourceOverride) {
		// A renamed artist must not keep the upstream sort name.
		out.SortName = out.Name
		prov[FSortName] = prov[FName]
	}
	out.Disambiguation = pickString(FDisambiguation, ov, recs, func(a *model.Artist) string { return a.Disambiguation }, prov)
	out.Overview = pickString(FOverview, ov, recs, func(a *model.Artist) string { return a.Overview }, prov)
	out.Type = pickString(FType, ov, recs, func(a *model.Artist) string { return a.Type }, prov)
	out.Status = pickString(FStatus, ov, recs, func(a *model.Artist) string { return a.Status }, prov)
	out.Aliases = pickList(FAliases, ov, recs, func(a *model.Artist) []string { return a.Aliases }, prov)
	out.Genres = pickList(FGenres, ov, recs, func(a *model.Artist) []string { return a.Genres }, prov)
	out.Links = pickList(FLinks, ov, recs, func(a *model.Artist) []model.Link { return a.Links }, prov)
	out.Images = pickImages(ov, recs, func(a *model.Artist) []model.Image { return a.Images }, prov)
	for i := range recs {
		if recs[i].Data.Rating != nil {
			out.Rating = recs[i].Data.Rating
			prov["rating"] = recs[i].Provider
			break
		}
	}
	prov["albums"] = SourceNone
	for i := range st {
		if st[i].Data.Albums != nil {
			out.Albums = append([]model.AlbumSummary(nil), st[i].Data.Albums...)
			out.AlbumsComplete = st[i].Data.AlbumsComplete
			prov["albums"] = st[i].Provider
			break
		}
	}
	out.ProviderIDs = map[string]string{}
	for i := len(recs) - 1; i >= 0; i-- {
		for k, v := range recs[i].Data.ProviderIDs {
			out.ProviderIDs[k] = v
		}
	}
	return out, prov
}

// DiscographyEntry is one album of an artist's discography with the reason it is left out (if any).
type DiscographyEntry struct {
	model.AlbumSummary
	Manual   bool
	Excluded string // "" (served), "hidden", "type <T>" or "secondary type <T>"
}

// Discography lists every album of an artist (provider discography, then extra manual albums, deduplicated)
// with album overrides applied and the reason it is excluded, if any. albumOverrides maps album ID → overrides.
func Discography(base []model.AlbumSummary, extra []model.AlbumSummary, artistOv Overrides, albumOverrides map[string]Overrides) []DiscographyEntry {
	hidden := map[string]bool{}
	for _, id := range artistOv.strList(FHiddenAlbums) {
		hidden[strings.ToLower(id)] = true
	}
	exPrim := map[string]bool{}
	for _, t := range artistOv.strList(FExcludePrimary) {
		exPrim[strings.ToLower(t)] = true
	}
	exSec := map[string]bool{}
	for _, t := range artistOv.strList(FExcludeSecondary) {
		exSec[strings.ToLower(t)] = true
	}
	out := []DiscographyEntry{}
	seen := map[string]bool{}
	for li, list := range [][]model.AlbumSummary{base, extra} {
		for _, al := range list {
			if seen[al.ID] {
				continue
			}
			seen[al.ID] = true
			e := DiscographyEntry{AlbumSummary: applySummaryOverrides(al, albumOverrides[al.ID]), Manual: li == 1}
			switch {
			case hidden[strings.ToLower(e.ID)]:
				e.Excluded = "hidden"
			case exPrim[strings.ToLower(e.Type)]:
				e.Excluded = "type " + e.Type
			case len(e.SecondaryTypes) == 0 && exSec["studio"]:
				// "Studio" in the exclusion list means "albums without secondary types".
				e.Excluded = "secondary type Studio"
			default:
				for _, st := range e.SecondaryTypes {
					if exSec[strings.ToLower(st)] {
						e.Excluded = "secondary type " + st
						break
					}
				}
			}
			out = append(out, e)
		}
	}
	return out
}

// ApplyDiscography finalizes an artist's album list as served: manual albums appended, album overrides applied,
// hidden albums and excluded types removed. Never nil.
func ApplyDiscography(base []model.AlbumSummary, extra []model.AlbumSummary, artistOv Overrides, albumOverrides map[string]Overrides) []model.AlbumSummary {
	out := []model.AlbumSummary{}
	for _, e := range Discography(base, extra, artistOv, albumOverrides) {
		if e.Excluded == "" {
			out = append(out, e.AlbumSummary)
		}
	}
	return out
}

func applySummaryOverrides(al model.AlbumSummary, ov Overrides) model.AlbumSummary {
	if ov == nil {
		return al
	}
	var s string
	if ok, _ := ov.Get(FTitle, &s); ok {
		al.Title = s
	}
	if ok, _ := ov.Get(FType, &s); ok {
		al.Type = s
	}
	if ok, _ := ov.Get(FReleaseDate, &s); ok {
		al.ReleaseDate = s
	}
	var l []string
	if ok, _ := ov.Get(FSecondaryTypes, &l); ok {
		al.SecondaryTypes = l
	}
	var rels []model.Release
	if ok, _ := ov.Get(FReleases, &rels); ok {
		al.ReleaseStatuses = ReleaseStatuses(rels)
	}
	return al
}

// ReleaseStatuses returns the distinct statuses of releases that have tracks ("Official" if unset).
func ReleaseStatuses(rels []model.Release) []string {
	var out []string
	seen := map[string]bool{}
	for _, r := range rels {
		if len(r.Tracks) == 0 {
			continue
		}
		s := r.Status
		if s == "" {
			s = "Official"
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// Album merges provider records (highest priority first) with overrides. Title, type, secondary types, release
// date, artists and releases come from the origin provider's record (see the package comment).
func Album(id string, recs []Record[model.Album], ov Overrides, origin string) (model.Album, Provenance) {
	prov := Provenance{}
	out := model.Album{ID: id}
	all := recs
	recs = structural(all, origin)
	out.Title = pickString(FTitle, ov, recs, func(a *model.Album) string { return a.Title }, prov)
	out.Disambiguation = pickString(FDisambiguation, ov, all, func(a *model.Album) string { return a.Disambiguation }, prov)
	out.Overview = pickString(FOverview, ov, all, func(a *model.Album) string { return a.Overview }, prov)
	out.Type = pickString(FType, ov, recs, func(a *model.Album) string { return a.Type }, prov)
	out.ReleaseDate = pickString(FReleaseDate, ov, recs, func(a *model.Album) string { return a.ReleaseDate }, prov)
	// Secondary types come from the same record as the primary type: an empty list is a real value ("Studio")
	// and must not fall through to a lower-priority provider's ["Live"].
	if ok, _ := ov.Get(FSecondaryTypes, &out.SecondaryTypes); ok {
		prov[FSecondaryTypes] = SourceOverride
	} else {
		prov[FSecondaryTypes] = SourceNone
		for i := range recs {
			if strings.TrimSpace(recs[i].Data.Type) != "" {
				out.SecondaryTypes = append([]string(nil), recs[i].Data.SecondaryTypes...)
				prov[FSecondaryTypes] = recs[i].Provider
				break
			}
		}
	}
	out.Aliases = pickList(FAliases, ov, all, func(a *model.Album) []string { return a.Aliases }, prov)
	out.Genres = pickList(FGenres, ov, all, func(a *model.Album) []string { return a.Genres }, prov)
	out.Links = pickList(FLinks, ov, all, func(a *model.Album) []model.Link { return a.Links }, prov)
	out.Images = pickImages(ov, all, func(a *model.Album) []model.Image { return a.Images }, prov)
	for i := range all {
		if all[i].Data.Rating != nil {
			out.Rating = all[i].Data.Rating
			break
		}
	}
	// Artist, artist refs and releases come from one source.
	var rels []model.Release
	if ok, _ := ov.Get(FReleases, &rels); ok {
		prov[FReleases] = SourceOverride
		out.Releases = rels
	} else {
		prov[FReleases] = SourceNone
		for i := range recs {
			if len(recs[i].Data.Releases) > 0 {
				out.Releases = recs[i].Data.Releases
				prov[FReleases] = recs[i].Provider
				break
			}
		}
	}
	for i := range recs {
		if recs[i].Data.ArtistID != "" {
			out.ArtistID = recs[i].Data.ArtistID
			break
		}
	}
	seen := map[string]bool{}
	for i := range recs {
		for _, ref := range recs[i].Data.Artists {
			if !seen[ref.ID] {
				seen[ref.ID] = true
				out.Artists = append(out.Artists, ref)
			}
		}
	}
	out.ProviderIDs = map[string]string{}
	for i := len(all) - 1; i >= 0; i-- {
		for k, v := range all[i].Data.ProviderIDs {
			out.ProviderIDs[k] = v
		}
	}
	return out, prov
}

// Summary builds an album-list entry from a merged album (used for manual albums).
func Summary(a *model.Album) model.AlbumSummary {
	st := ReleaseStatuses(a.Releases)
	return model.AlbumSummary{
		ID: a.ID, Title: a.Title, Type: a.Type, SecondaryTypes: a.SecondaryTypes,
		ReleaseStatuses: st, ReleaseDate: a.ReleaseDate, Rating: a.Rating,
	}
}
