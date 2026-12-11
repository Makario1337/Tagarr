package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"tagarr/internal/ids"
	"tagarr/internal/merge"
	"tagarr/internal/model"
	"tagarr/internal/providers"
	"tagarr/internal/ratelimit"
	"tagarr/internal/store"
)

// ErrConflict: the edit is not possible in the entity's current state (message is shown to the user).
var ErrConflict = errors.New("not possible")

func conflict(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrConflict, fmt.Sprintf(format, a...))
}

// ArtistEdit is everything the artist editor shows.
type ArtistEdit struct {
	Entity      store.Entity
	Merged      model.Artist
	Provenance  merge.Provenance
	Overridden  map[string]bool
	Discography []merge.DiscographyEntry
	Links       map[string]string // provider → provider ID
	OldIDs      []string
	Manual      bool
	HasRecords  bool
	Overrides   merge.Overrides
}

// AlbumEdit is everything the album editor shows.
type AlbumEdit struct {
	Entity     store.Entity
	Merged     model.Album
	Provenance merge.Provenance
	Overridden map[string]bool
	Links      map[string]string
	Manual     bool
	HasRecords bool
	ArtistName string
	Hidden     string // why the album isn't served in the artist's list ("" = served)
}

func (s *Service) entity(ctx context.Context, t, id string) (*store.Entity, error) {
	nid, err := ids.Normalize(id)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadRequest, err)
	}
	e, err := s.Store.GetEntity(ctx, t, nid)
	if err != nil {
		return nil, err
	}
	if e == nil {
		return nil, ErrNotFound
	}
	return e, nil
}

// ArtistEditor loads an artist for editing.
func (s *Service) ArtistEditor(ctx context.Context, id string) (*ArtistEdit, error) {
	e, err := s.entity(ctx, store.Artist, id)
	if err != nil {
		return nil, err
	}
	merged, prov, err := s.MergedArtist(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	ed := &ArtistEdit{Entity: *e, Merged: merged, Provenance: prov, Manual: e.Origin == ids.SourceManual}
	if ed.Overridden, err = s.Store.OverrideFields(ctx, store.Artist, e.ID); err != nil {
		return nil, err
	}
	if ed.Overrides, err = s.Overrides(ctx, store.Artist, e.ID); err != nil {
		return nil, err
	}
	recs, err := s.Store.SourceRecords(ctx, store.Artist, e.ID)
	if err != nil {
		return nil, err
	}
	ed.HasRecords = len(recs) > 0
	if ed.Links, err = s.Store.Links(ctx, store.Artist, e.ID); err != nil {
		return nil, err
	}
	if ed.OldIDs, err = s.Store.OldIDs(ctx, store.Artist, e.ID); err != nil {
		return nil, err
	}
	extra, err := s.manualSummaries(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	base, err := s.withoutMerged(ctx, merged.Albums)
	if err != nil {
		return nil, err
	}
	albumIDs := []string{}
	for _, al := range base {
		albumIDs = append(albumIDs, al.ID)
	}
	for _, al := range extra {
		albumIDs = append(albumIDs, al.ID)
	}
	albumOv, err := s.OverridesMany(ctx, store.Album, albumIDs)
	if err != nil {
		return nil, err
	}
	ed.Discography = merge.Discography(base, extra, ed.Overrides, albumOv)
	return ed, nil
}

// manualSummaries returns the album-list entries of an artist's manual albums.
func (s *Service) manualSummaries(ctx context.Context, artistID string) ([]model.AlbumSummary, error) {
	manualIDs, err := s.Store.ManualAlbumsOfArtist(ctx, artistID)
	if err != nil {
		return nil, err
	}
	var out []model.AlbumSummary
	for _, mid := range manualIDs {
		al, _, err := s.MergedAlbum(ctx, mid)
		if err != nil {
			return nil, err
		}
		if al.Title != "" {
			out = append(out, merge.Summary(&al))
		}
	}
	return out, nil
}

// AlbumEditor loads an album for editing; upstream albums Tagarr only knows from a discography are fetched
// first.
func (s *Service) AlbumEditor(ctx context.Context, id string) (*AlbumEdit, error) {
	e, err := s.entity(ctx, store.Album, id)
	if err != nil {
		return nil, err
	}
	recs, err := s.Store.SourceRecords(ctx, store.Album, e.ID)
	if err != nil {
		return nil, err
	}
	if len(recs) == 0 && e.Origin != ids.SourceManual {
		if _, err := s.entityJSON(ctx, store.Album, e.ID, false); err != nil {
			return nil, fmt.Errorf("fetching the album: %w", err)
		}
		if recs, err = s.Store.SourceRecords(ctx, store.Album, e.ID); err != nil {
			return nil, err
		}
	}
	merged, prov, err := s.MergedAlbum(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	ed := &AlbumEdit{Entity: *e, Merged: merged, Provenance: prov, Manual: e.Origin == ids.SourceManual, HasRecords: len(recs) > 0}
	if ed.Overridden, err = s.Store.OverrideFields(ctx, store.Album, e.ID); err != nil {
		return nil, err
	}
	if ed.Links, err = s.Store.Links(ctx, store.Album, e.ID); err != nil {
		return nil, err
	}
	if merged.ArtistID != "" {
		if a, _, err := s.MergedArtist(ctx, merged.ArtistID); err == nil {
			ed.ArtistName = a.Name
		}
		if ae, err := s.ArtistEditor(ctx, merged.ArtistID); err == nil {
			for _, d := range ae.Discography {
				if d.ID == e.ID {
					ed.Hidden = d.Excluded
				}
			}
		}
	}
	return ed, nil
}

// afterEdit re-renders what Lidarr is served: the entity, and for albums also the parent artist (its album
// list embeds title, type and date).
func (s *Service) afterEdit(ctx context.Context, t, id string) error {
	switch t {
	case store.Artist:
		_, err := s.render(ctx, store.Artist, id)
		return err
	case store.Album:
		e, err := s.Store.GetEntity(ctx, store.Album, id)
		if err != nil {
			return err
		}
		if _, err := s.render(ctx, store.Album, id); err != nil && !errors.Is(err, ErrUnavailable) {
			return err
		}
		if e != nil && e.ArtistID != "" {
			if _, err := s.render(ctx, store.Artist, e.ArtistID); err != nil && !errors.Is(err, ErrUnavailable) {
				return err
			}
		}
	}
	return nil
}

// SetOverride validates and stores a field override, then re-renders.
func (s *Service) SetOverride(ctx context.Context, t, id, field string, value json.RawMessage) error {
	e, err := s.entity(ctx, t, id)
	if err != nil {
		return err
	}
	norm, err := NormalizeOverride(t, field, value)
	if err != nil {
		return err
	}
	if err := s.Store.SetOverride(ctx, t, e.ID, field, norm); err != nil {
		return err
	}
	s.Log.Info("override set", "type", t, "id", e.ID, "field", field)
	return s.afterEdit(ctx, t, e.ID)
}

// SetOverrideValue is SetOverride for Go values.
func (s *Service) SetOverrideValue(ctx context.Context, t, id, field string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.SetOverride(ctx, t, id, field, raw)
}

// ResetOverride removes an override ("reset to upstream").
func (s *Service) ResetOverride(ctx context.Context, t, id, field string) error {
	e, err := s.entity(ctx, t, id)
	if err != nil {
		return err
	}
	if !fieldAllowed(t, field) {
		return invalid("%s has no field %q", t, field)
	}
	if (field == merge.FName || field == merge.FTitle || field == merge.FReleases) && e.Origin == ids.SourceManual {
		recs, err := s.Store.SourceRecords(ctx, t, e.ID)
		if err != nil {
			return err
		}
		if len(recs) == 0 {
			return conflict("a manual %s has no upstream %s to fall back to", t, field)
		}
	}
	if err := s.Store.DeleteOverride(ctx, t, e.ID, field); err != nil {
		return err
	}
	s.Log.Info("override reset", "type", t, "id", e.ID, "field", field)
	return s.afterEdit(ctx, t, e.ID)
}

// ---------------------------------------------------------------- manual entities

// ManualArtist holds the fields of a new manual artist.
type ManualArtist struct {
	Name, SortName, Disambiguation, Type, Overview string
}

// CreateManualArtist creates an artist that exists only in Tagarr (UUIDv5 from a random seed).
func (s *Service) CreateManualArtist(ctx context.Context, in ManualArtist) (string, error) {
	fields := map[string]string{merge.FName: in.Name, merge.FSortName: in.SortName, merge.FDisambiguation: in.Disambiguation,
		merge.FType: in.Type, merge.FOverview: in.Overview}
	norm := map[string]json.RawMessage{}
	for f, v := range fields {
		if f != merge.FName && strings.TrimSpace(v) == "" {
			continue
		}
		raw, _ := json.Marshal(v)
		n, err := NormalizeOverride(store.Artist, f, raw)
		if err != nil {
			return "", err
		}
		norm[f] = n
	}
	seed := ids.NewSeed()
	id := ids.Generate(ids.SourceManual, ids.Artist, seed)
	err := s.Store.WithTx(ctx, func(st *store.Store) error {
		if err := st.CreateManualEntity(ctx, store.Artist, id, seed, ""); err != nil {
			return err
		}
		for f, v := range norm {
			if err := st.SetOverride(ctx, store.Artist, id, f, v); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	s.Log.Info("manual artist created", "id", id, "name", in.Name)
	_, err = s.render(ctx, store.Artist, id)
	return id, err
}

// TrackInput is one row of a track list editor.
type TrackInput struct {
	ID           string // existing track ID, "" for a new track
	Title        string
	DurationMs   int
	MediumNumber int
	Number       string
}

// ParseTrackLines reads "Title" or "Title | 3:45" lines (empty lines are skipped).
func ParseTrackLines(text string) ([]TrackInput, error) {
	var out []TrackInput
	for i, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		title, dur, _ := strings.Cut(line, "|")
		in := TrackInput{Title: strings.TrimSpace(title), MediumNumber: 1}
		if strings.TrimSpace(dur) != "" {
			ms, err := ParseDuration(dur)
			if err != nil {
				return nil, invalid("line %d: %v", i+1, err)
			}
			in.DurationMs = ms
		}
		out = append(out, in)
	}
	return out, nil
}

// ParseDuration reads m:ss or h:mm:ss (or "" = unknown) into milliseconds.
func ParseDuration(s string) (int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	parts := strings.Split(s, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, fmt.Errorf("duration %q: use m:ss", s)
	}
	total := 0
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || (i > 0 && n > 59) {
			return 0, fmt.Errorf("duration %q: use m:ss", s)
		}
		total = total*60 + n
	}
	return total * 1000, nil
}

// FormatDuration renders milliseconds as m:ss ("" when unknown).
func FormatDuration(ms int) string {
	if ms <= 0 {
		return ""
	}
	sec := (ms + 500) / 1000
	if sec >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", sec/3600, sec/60%60, sec%60)
	}
	return fmt.Sprintf("%d:%02d", sec/60, sec%60)
}

// buildTracks turns editor rows into tracks, keeping the IDs of existing tracks (matched by ID, so reordering
// keeps Lidarr's track-file mapping) and minting UUIDv5s for new ones.
func buildTracks(rows []TrackInput, existing []model.Track, artistID string) []model.Track {
	byID := map[string]model.Track{}
	for _, t := range existing {
		byID[t.ID] = t
	}
	out := make([]model.Track, 0, len(rows))
	for _, r := range rows {
		t, ok := byID[r.ID]
		if !ok || r.ID == "" {
			t = model.Track{
				ID:          ids.Generate(ids.SourceManual, ids.Track, ids.NewSeed()),
				RecordingID: ids.Generate(ids.SourceManual, ids.Recording, ids.NewSeed()),
				ArtistID:    artistID,
			}
		}
		delete(byID, r.ID) // a track ID can only be used once
		t.Title = strings.TrimSpace(r.Title)
		t.DurationMs = r.DurationMs
		t.MediumNumber = r.MediumNumber
		if t.MediumNumber < 1 {
			t.MediumNumber = 1
		}
		t.Number = strings.TrimSpace(r.Number)
		if t.ArtistID == "" {
			t.ArtistID = artistID
		}
		out = append(out, t)
	}
	return out
}

// ManualAlbum holds the fields of a new manual album.
type ManualAlbum struct {
	Title, Type, ReleaseDate string
	SecondaryTypes           []string
	Tracks                   []TrackInput
}

// CreateManualAlbum adds an album that exists only in Tagarr to an artist (manual or upstream). It gets one
// release; Lidarr ignores albums without tracks, so at least one track is required.
func (s *Service) CreateManualAlbum(ctx context.Context, artistID string, in ManualAlbum) (string, error) {
	artist, err := s.entity(ctx, store.Artist, artistID)
	if err != nil {
		return "", err
	}
	if len(in.Tracks) == 0 {
		return "", invalid("add at least one track: Lidarr ignores albums without tracks")
	}
	if in.Type == "" {
		in.Type = "Album"
	}
	seed := ids.NewSeed()
	id := ids.Generate(ids.SourceManual, ids.Album, seed)
	date, err := NormalizeDate(in.ReleaseDate)
	if err != nil {
		return "", err
	}
	rel := model.Release{
		ID:          ids.Generate(ids.SourceManual, ids.Release, seed+"/1"),
		Title:       in.Title,
		Status:      "Official",
		ReleaseDate: date,
		Media:       []model.Medium{{Position: 1, Format: "Digital Media"}},
		Tracks:      buildTracks(in.Tracks, nil, artist.ID),
	}
	values := map[string]any{merge.FTitle: in.Title, merge.FType: in.Type, merge.FReleaseDate: date,
		merge.FSecondaryTypes: in.SecondaryTypes, merge.FReleases: []model.Release{rel}}
	if in.SecondaryTypes == nil {
		values[merge.FSecondaryTypes] = []string{}
	}
	norm := map[string]json.RawMessage{}
	for f, v := range values {
		raw, _ := json.Marshal(v)
		n, err := NormalizeOverride(store.Album, f, raw)
		if err != nil {
			return "", err
		}
		norm[f] = n
	}
	err = s.Store.WithTx(ctx, func(st *store.Store) error {
		if err := st.CreateManualEntity(ctx, store.Album, id, seed, artist.ID); err != nil {
			return err
		}
		for f, v := range norm {
			if err := st.SetOverride(ctx, store.Album, id, f, v); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	s.Log.Info("manual album created", "id", id, "artist", artist.ID, "title", in.Title, "tracks", len(in.Tracks))
	return id, s.afterEdit(ctx, store.Album, id)
}

// SetReleaseTracks replaces the track list of one release (stored as a "releases" override: from then on the
// album's track list no longer follows upstream changes, until it is reset). With allReleases, title and length
// changes of existing tracks are also applied to the same recordings on the album's other releases: Lidarr shows
// the tracks of whichever release it has selected, and a fixed song title is rarely meant for one pressing only.
func (s *Service) SetReleaseTracks(ctx context.Context, albumID, releaseID string, rows []TrackInput, allReleases bool) error {
	e, err := s.entity(ctx, store.Album, albumID)
	if err != nil {
		return err
	}
	merged, _, err := s.MergedAlbum(ctx, e.ID)
	if err != nil {
		return err
	}
	rels := make([]model.Release, len(merged.Releases))
	for i, r := range merged.Releases {
		r.Tracks = append([]model.Track(nil), r.Tracks...)
		rels[i] = r
	}
	idx := -1
	for i, r := range rels {
		if strings.EqualFold(r.ID, releaseID) {
			idx = i
		}
	}
	if idx < 0 {
		return invalid("album %s has no release %s", e.ID, releaseID)
	}
	artistID := merged.ArtistID
	if artistID == "" {
		artistID = e.ArtistID
	}
	before := map[string]model.Track{}
	for _, t := range rels[idx].Tracks {
		before[t.ID] = t
	}
	rels[idx].Tracks = buildTracks(rows, rels[idx].Tracks, artistID)
	if allReleases {
		type change struct {
			title    string
			duration int
		}
		changed := map[string]change{} // recording ID → new values
		for _, t := range rels[idx].Tracks {
			if old, ok := before[t.ID]; ok && (old.Title != t.Title || old.DurationMs != t.DurationMs) {
				changed[t.RecordingID] = change{t.Title, t.DurationMs}
			}
		}
		for i := range rels {
			if i == idx {
				continue
			}
			for j := range rels[i].Tracks {
				if c, ok := changed[rels[i].Tracks[j].RecordingID]; ok {
					rels[i].Tracks[j].Title, rels[i].Tracks[j].DurationMs = c.title, c.duration
				}
			}
		}
	}
	return s.SetOverrideValue(ctx, store.Album, e.ID, merge.FReleases, rels)
}

// SetAlbumHidden hides an album from (or shows it in) its artist's discography. Lidarr removes hidden albums on
// its next refresh.
func (s *Service) SetAlbumHidden(ctx context.Context, artistID, albumID string, hidden bool) error {
	a, err := s.entity(ctx, store.Artist, artistID)
	if err != nil {
		return err
	}
	albumID, err = ids.Normalize(albumID)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrBadRequest, err)
	}
	ov, err := s.Overrides(ctx, store.Artist, a.ID)
	if err != nil {
		return err
	}
	var list []string
	_, _ = ov.Get(merge.FHiddenAlbums, &list)
	out := []string{}
	for _, x := range list {
		if !strings.EqualFold(x, albumID) {
			out = append(out, x)
		}
	}
	if hidden {
		out = append(out, albumID)
	}
	if len(out) == 0 {
		return s.ResetOverride(ctx, store.Artist, a.ID, merge.FHiddenAlbums)
	}
	return s.SetOverrideValue(ctx, store.Artist, a.ID, merge.FHiddenAlbums, out)
}

// SetTypeFilters sets which primary and secondary album types an artist's discography excludes.
func (s *Service) SetTypeFilters(ctx context.Context, artistID string, primary, secondary []string) error {
	a, err := s.entity(ctx, store.Artist, artistID)
	if err != nil {
		return err
	}
	for field, list := range map[string][]string{merge.FExcludePrimary: primary, merge.FExcludeSecondary: secondary} {
		if len(list) == 0 {
			if err := s.Store.DeleteOverride(ctx, store.Artist, a.ID, field); err != nil {
				return err
			}
			continue
		}
		raw, _ := json.Marshal(list)
		norm, err := NormalizeOverride(store.Artist, field, raw)
		if err != nil {
			return err
		}
		if err := s.Store.SetOverride(ctx, store.Artist, a.ID, field, norm); err != nil {
			return err
		}
	}
	return s.afterEdit(ctx, store.Artist, a.ID)
}

// LidarrDeleter deletes entries in Lidarr (lidarrapi.Client).
type LidarrDeleter interface {
	FindArtist(ctx context.Context, foreignIDs ...string) (int, error)
	FindAlbum(ctx context.Context, foreignIDs ...string) (int, error)
	DeleteArtist(ctx context.Context, id int, deleteFiles bool) error
	DeleteAlbum(ctx context.Context, id int, deleteFiles bool) error
}

// Deleted reports what Delete did.
type Deleted struct {
	InLidarr bool // it was deleted in Lidarr too
	Hidden   bool // an upstream album: hidden (it stays in the provider's album list) rather than deleted
}

// Delete deletes an artist or album: first in Lidarr (when lid is connected and Lidarr has it, with its files if
// deleteFiles), then in Tagarr. An artist goes with all its albums, cached data and edits. An album from a provider
// is hidden on its artist instead, so Lidarr doesn't get it back on the next refresh; a manual album is deleted.
// Without a Lidarr connection, entries Lidarr has fetched can't be deleted (Lidarr would keep refreshing them).
func (s *Service) Delete(ctx context.Context, t, id string, lid LidarrDeleter, deleteFiles bool) (Deleted, error) {
	var res Deleted
	e, err := s.entity(ctx, t, id)
	if err != nil {
		return res, err
	}
	if t == store.Album && e.Origin != ids.SourceManual && e.ArtistID == "" {
		return res, conflict("this album has no artist to hide it on")
	}
	if lid == nil {
		if e.InLibrary {
			return res, conflict("Lidarr has this %s: connect Lidarr in Settings so Tagarr can delete it there, or delete it in Lidarr first", t)
		}
		if t == store.Artist {
			albums, err := s.Store.AlbumsOfArtist(ctx, e.ID)
			if err != nil {
				return res, err
			}
			for _, aid := range albums {
				if ae, _ := s.Store.GetEntity(ctx, store.Album, aid); ae != nil && ae.InLibrary {
					return res, conflict("Lidarr has albums of this artist: connect Lidarr in Settings so Tagarr can delete it there, or delete the artist in Lidarr first")
				}
			}
		}
	} else {
		foreign, err := s.Store.OldIDs(ctx, t, e.ID)
		if err != nil {
			return res, err
		}
		foreign = append([]string{e.ID}, foreign...)
		var lidID int
		if t == store.Artist {
			lidID, err = lid.FindArtist(ctx, foreign...)
		} else {
			lidID, err = lid.FindAlbum(ctx, foreign...)
		}
		if err != nil {
			return res, fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
		if lidID > 0 {
			if t == store.Artist {
				err = lid.DeleteArtist(ctx, lidID, deleteFiles)
			} else {
				err = lid.DeleteAlbum(ctx, lidID, deleteFiles)
			}
			if err != nil {
				return res, fmt.Errorf("%w: deleting in Lidarr: %v", ErrUnavailable, err)
			}
			res.InLidarr = true
			s.Log.Info("deleted in Lidarr", "type", t, "id", e.ID, "lidarr_id", lidID, "files", deleteFiles)
		}
	}

	if t == store.Album && e.Origin != ids.SourceManual {
		if err := s.SetAlbumHidden(ctx, e.ArtistID, e.ID, true); err != nil {
			return res, err
		}
		res.Hidden = true
		return res, s.Store.DropQueuedJobsFor(ctx, t, e.ID)
	}
	victims := []string{e.ID}
	if t == store.Artist {
		albums, err := s.Store.AlbumsOfArtist(ctx, e.ID)
		if err != nil {
			return res, err
		}
		for _, aid := range albums {
			if err := s.deleteOne(ctx, store.Album, aid); err != nil {
				return res, err
			}
		}
	}
	for _, v := range victims {
		if err := s.deleteOne(ctx, t, v); err != nil {
			return res, err
		}
	}
	s.Log.Info("deleted", "type", t, "id", e.ID, "origin", e.Origin)
	if t == store.Album && e.ArtistID != "" {
		if _, err := s.render(ctx, store.Artist, e.ArtistID); err != nil && !errors.Is(err, ErrUnavailable) {
			return res, err
		}
	}
	return res, nil
}

func (s *Service) deleteOne(ctx context.Context, t, id string) error {
	if err := s.Store.DropQueuedJobsFor(ctx, t, id); err != nil {
		return err
	}
	if err := s.Store.DeleteOverrides(ctx, t, id); err != nil {
		return err
	}
	return s.Store.DeleteEntity(ctx, t, id)
}

// ---------------------------------------------------------------- upstream

// ImportArtist fetches an artist from MusicBrainz into Tagarr (as Lidarr would on first request) and returns
// its served ID (which differs if MusicBrainz merged it).
func (s *Service) ImportArtist(ctx context.Context, mbid string) (string, error) {
	return s.ImportProviderArtist(ctx, ids.SourceMusicBrainz, mbid)
}

// ImportProviderArtist fetches an artist from a provider by its ID there (an MBID for MusicBrainz) and returns its
// served ID. An artist of another provider is registered first (entity + link), as a Lidarr search does; one that is
// already linked to an entity (e.g. matched to a MusicBrainz artist) opens that entity.
func (s *Service) ImportProviderArtist(ctx context.Context, provider, pid string) (string, error) {
	pid = strings.TrimSpace(pid)
	if provider == "" {
		provider = ids.SourceMusicBrainz
	}
	var id string
	if provider == ids.SourceMusicBrainz {
		var err error
		if id, err = ids.Normalize(pid); err != nil {
			return "", fmt.Errorf("%w: %v", ErrBadRequest, err)
		}
	} else {
		if p, enabled := s.Registry.Get(provider); p == nil || !enabled {
			return "", conflict("%s is not enabled", providerLabel(provider))
		}
		if pid == "" {
			return "", fmt.Errorf("%w: no %s ID", ErrBadRequest, providerLabel(provider))
		}
		linked, err := s.Store.LinkedEntity(ctx, store.Artist, provider, pid)
		if err != nil {
			return "", err
		}
		if linked != "" {
			id = linked
		} else {
			if id, err = ids.ForSource(provider, ids.Artist, pid); err != nil {
				return "", fmt.Errorf("%w: %v", ErrBadRequest, err)
			}
			if err := s.Store.EnsureEntity(ctx, store.Artist, id, provider, ""); err != nil {
				return "", err
			}
			if err := s.Store.Link(ctx, store.Artist, id, provider, pid); err != nil {
				return "", err
			}
		}
	}
	_, err := s.entityJSON(ctx, store.Artist, id, false)
	var re *RedirectError
	if errors.As(err, &re) {
		return re.NewID, nil
	}
	return id, err
}

// ProviderHit is a provider search result for the import list.
type ProviderHit struct {
	Provider       string
	ProviderID     string // the artist's ID on Provider
	ID             string // served ID
	Name           string
	Disambiguation string
	Type           string
	Known          bool // already in Tagarr
}

// SearchProviderArtists searches the enabled providers (cached like Lidarr's searches).
func (s *Service) SearchProviderArtists(ctx context.Context, q string) ([]ProviderHit, error) {
	q = strings.TrimSpace(q)
	if q == "" {
		return nil, nil
	}
	var out []ProviderHit
	var errs []error
	for _, p := range s.searchOrder() {
		hits, err := s.cachedArtistSearch(ctx, p, strings.ToLower(q))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", p.Name(), err))
			continue
		}
		for _, h := range hits {
			id, pid := h.Artist.ID, h.Artist.ID
			if p.Name() != ids.SourceMusicBrainz {
				pid = h.Artist.ProviderIDs[p.Name()]
				if linked, _ := s.Store.LinkedEntity(ctx, store.Artist, p.Name(), pid); linked != "" {
					id = linked // matched to (or already imported as) this entity
				}
			}
			known, _ := s.Store.GetEntity(ctx, store.Artist, id)
			r, _ := s.Store.GetRendered(ctx, store.Artist, id)
			out = append(out, ProviderHit{Provider: p.Name(), ProviderID: pid, ID: id, Name: h.Artist.Name,
				Disambiguation: h.Artist.Disambiguation, Type: h.Artist.Type, Known: known != nil && r != nil})
		}
	}
	if len(out) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return out, nil
}

// LinkArtist links a manual artist to a MusicBrainz artist: the MusicBrainz data is fetched, the manual
// artist's overrides and manual albums move to the MBID, and the manual ID becomes an alias. Lidarr follows on
// its next refresh: artist/<manual-id> answers 308 to the MBID, whose oldids lists the manual ID, so Lidarr
// re-keys the artist in place (no duplicate, files stay).
func (s *Service) LinkArtist(ctx context.Context, manualID, mbid string) (string, error) {
	e, err := s.entity(ctx, store.Artist, manualID)
	if err != nil {
		return "", err
	}
	if e.Origin != ids.SourceManual {
		return "", conflict("only manual artists can be linked")
	}
	target, err := ids.Normalize(mbid)
	if err != nil {
		return "", invalid("MusicBrainz ID: %v", err)
	}
	if err := ids.ValidateMBID(target); err != nil {
		return "", invalid("%v", err)
	}
	if alias, err := s.Store.ResolveAlias(ctx, store.Artist, target); err != nil {
		return "", err
	} else if alias != "" {
		target = alias
	}
	if target == e.ID {
		return "", conflict("an artist can't be linked to itself")
	}
	if te, err := s.Store.GetEntity(ctx, store.Artist, target); err != nil {
		return "", err
	} else if te != nil && te.Origin == ids.SourceManual {
		return "", conflict("%s is a manual artist", target)
	}
	p, enabled := s.Registry.Get(ids.SourceMusicBrainz)
	if p == nil || !enabled {
		return "", conflict("MusicBrainz is disabled")
	}
	recs, err := s.Store.SourceRecords(ctx, store.Artist, target)
	if err != nil {
		return "", err
	}
	newID := target
	if !hasProvider(recs, ids.SourceMusicBrainz) {
		opt := providers.FetchOptions{SoftDeadline: time.Now().Add(s.Config().OnDemandBudget)}
		a, err := p.GetArtist(ratelimit.Foreground(ctx), target, opt)
		if err != nil {
			return "", s.upstreamErr(ctx, store.Artist, target, ids.SourceMusicBrainz, err)
		}
		if err := s.IngestArtist(ctx, ids.SourceMusicBrainz, target, a); err != nil {
			return "", err
		}
		newID = a.ID
		if newID != target {
			if err := s.Store.AddAlias(ctx, store.Artist, target, newID, "merged upstream"); err != nil {
				return "", err
			}
		}
		next := time.Now().Add(s.Config().RefreshInterval)
		if !a.AlbumsComplete && a.Albums != nil {
			next = time.Now()
			if s.Queue != nil {
				_ = s.Queue.EnqueueRefresh(context.WithoutCancel(ctx), store.Artist, newID, ids.SourceMusicBrainz, 10)
			}
		}
		_ = s.Store.MarkRefreshed(ctx, store.Artist, newID, next)
	}
	if err := s.moveEntity(ctx, store.Artist, e.ID, newID, "linked to MusicBrainz", true); err != nil {
		return "", err
	}
	s.Log.Info("manual artist linked", "manual", e.ID, "mbid", newID)
	return newID, nil
}

func hasProvider(recs []store.SourceRecord, name string) bool {
	for _, r := range recs {
		if r.Provider == name {
			return true
		}
	}
	return false
}

// RefreshNow queues a background refresh of an entity from all its providers.
func (s *Service) RefreshNow(ctx context.Context, t, id string) error {
	e, err := s.entity(ctx, t, id)
	if err != nil {
		return err
	}
	if e.Origin == ids.SourceManual {
		links, err := s.Store.Links(ctx, t, e.ID)
		if err != nil {
			return err
		}
		if len(links) == 0 {
			return s.afterEdit(ctx, t, e.ID) // nothing upstream: just re-render
		}
	}
	if s.Queue == nil {
		return s.Refresh(ctx, t, e.ID, "")
	}
	bg := context.WithoutCancel(ctx)
	if err := s.Queue.EnqueueRefresh(bg, t, e.ID, "", 5); err != nil {
		return err
	}
	if t != store.Artist {
		return nil
	}
	// An artist's refresh brings its album list; each album's covers, releases and tracks need their own fetch.
	albums, err := s.Store.AlbumsOfArtist(ctx, e.ID)
	if err != nil {
		return err
	}
	for _, aid := range albums {
		a, err := s.Store.GetEntity(ctx, store.Album, aid)
		if err != nil {
			return err
		}
		if a == nil || a.Origin == ids.SourceManual {
			continue
		}
		if err := s.Queue.EnqueueRefresh(bg, store.Album, aid, "", 5); err != nil {
			return err
		}
	}
	return nil
}
