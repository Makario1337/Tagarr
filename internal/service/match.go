package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"tagarr/internal/httpx"
	"tagarr/internal/ids"
	"tagarr/internal/match"
	"tagarr/internal/model"
	"tagarr/internal/providers"
	"tagarr/internal/store"
)

// Matching links an entity (which comes from its origin provider, usually MusicBrainz) to the same artist or album
// on the other enabled providers. Those only add descriptive data (see merge); the origin keeps the IDs, names and
// tracks Lidarr is served.
//
// Evidence, strongest first: the user's choice; a link in MusicBrainz (url-rels); then a fuzzy match (artists by
// name and shared albums, albums by title, year, track count and type). Artists are matched by a background "match"
// job; an artist's albums are matched every time the matched provider's artist data is ingested.

// ErrLinkConflict: the provider ID belongs to another entity that can't give it up.
var ErrLinkConflict = errors.New("provider ID is linked to another entity")

// MatchRetry is how long an artist without a match on a provider is left alone before it's tried again.
const MatchRetry = 30 * 24 * time.Hour

// PriorityMatch is the job priority of automatic matching (below scheduled refreshes of data Lidarr already has).
const PriorityMatch = 0

func methodRank(m string) int {
	switch m {
	case match.MethodManual:
		return 3
	case match.MethodMusicBrainz:
		return 2
	}
	return 1
}

// matchable reports whether an entity can be matched to provider: it comes from another (non-manual) provider, and
// the provider isn't MusicBrainz (whose IDs are served IDs: an entity from elsewhere moves to an MBID only by being
// linked explicitly, never by matching).
func matchable(ent *store.Entity, provider string) bool {
	return ent != nil && ent.Origin != "" && ent.Origin != ids.SourceManual && ent.Origin != provider &&
		provider != ids.SourceMusicBrainz
}

// DueMatches lists the enabled providers an artist should be matched to now: not its origin, not linked yet, and
// not tried in the last MatchRetry (unless force).
func (s *Service) DueMatches(ctx context.Context, artistID string, force bool) ([]string, error) {
	ent, err := s.Store.GetEntity(ctx, store.Artist, artistID)
	if err != nil || ent == nil {
		return nil, err
	}
	links, err := s.Store.Links(ctx, store.Artist, artistID)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, p := range s.Registry.Enabled() {
		name := p.Name()
		if !matchable(ent, name) {
			continue
		}
		if _, ok := links[name]; ok {
			continue
		}
		if !force {
			at, _, err := s.Store.MatchAttempt(ctx, store.Artist, artistID, name)
			if err != nil {
				return nil, err
			}
			if at > 0 && s.Store.Now().Sub(time.Unix(at, 0)) < MatchRetry {
				continue
			}
		}
		out = append(out, name)
	}
	return out, nil
}

// queueMatches queues match jobs for an artist's due providers.
func (s *Service) queueMatches(ctx context.Context, artistID string, priority int) {
	if s.Queue == nil {
		return
	}
	provs, err := s.DueMatches(ctx, artistID, false)
	if err != nil {
		s.Log.Warn("listing providers to match failed", "artist", artistID, "err", err)
		return
	}
	for _, p := range provs {
		if err := s.Queue.EnqueueMatch(ctx, store.Artist, artistID, p, priority); err != nil {
			s.Log.Warn("queueing a match failed", "artist", artistID, "provider", p, "err", err)
		}
	}
}

// linkTo links provider ID pid to entity id. It refuses (ErrLinkConflict) when pid is held by a stronger match. An
// entity the provider created is merged into id: a stub nobody added is absorbed, one in Lidarr's library is moved
// (see mergeLibraryEntity); either way it becomes an alias of id. An existing link of id to this provider is
// replaced unless it is stronger. Reports whether anything changed.
func (s *Service) linkTo(ctx context.Context, t, id, provider, pid, method string, score float64) (bool, error) {
	holder, hl, err := s.Store.LinkOf(ctx, t, provider, pid)
	if err != nil {
		return false, err
	}
	if holder == id && hl.Method == method && hl.Score == score {
		return false, nil
	}
	var rerender string
	if holder != "" && holder != id {
		he, err := s.Store.GetEntity(ctx, t, holder)
		if err != nil {
			return false, err
		}
		switch {
		case he == nil:
			// A dangling link: take it.
		case he.Origin == provider:
			if he.InLibrary {
				if err := s.mergeLibraryEntity(ctx, t, holder, id, provider); err != nil {
					return false, err
				}
			} else if err := s.absorbStub(ctx, t, holder, id, provider); err != nil {
				return false, err
			}
		default:
			// Matched to another entity: the stronger evidence keeps it.
			if methodRank(method) < methodRank(hl.Method) || (methodRank(method) == methodRank(hl.Method) && method != match.MethodManual && score < hl.Score) {
				return false, fmt.Errorf("%w: %s %s %s is matched to %s %s (%s)", ErrLinkConflict, provider, t, pid, t, holder, hl.Method)
			}
			if err := s.Store.DeleteSourceRecord(ctx, t, holder, provider); err != nil {
				return false, err
			}
			rerender = holder
		}
	}
	// The entity's current link to this provider.
	links, err := s.Store.LinkDetails(ctx, t, id)
	if err != nil {
		return false, err
	}
	for _, l := range links {
		if l.Provider != provider || l.ProviderID == pid {
			continue
		}
		if methodRank(l.Method) > methodRank(method) {
			return false, nil // keep the stronger link
		}
		if err := s.Store.DeleteSourceRecord(ctx, t, id, provider); err != nil {
			return false, err
		}
	}
	if err := s.Store.SetMatchLink(ctx, t, id, provider, pid, method, score); err != nil {
		return false, err
	}
	if rerender != "" {
		if _, err := s.render(ctx, t, rerender); err != nil && !errors.Is(err, ErrUnavailable) {
			s.Log.Warn("re-rendering after moving a link failed", "type", t, "id", rerender, "err", err)
		}
	}
	return true, nil
}

// absorbStub removes an entity a provider created that turned out to be the same as target (e.g. a Deezer artist
// from a search that is a MusicBrainz artist): requests for it are redirected to target from now on.
func (s *Service) absorbStub(ctx context.Context, t, stubID, targetID, provider string) error {
	if !ids.IsGenerated(stubID) {
		return fmt.Errorf("%w: %s %s is not a provider stub", ErrLinkConflict, t, stubID)
	}
	s.Log.Info("merging a provider entity into its match", "type", t, "id", stubID, "into", targetID, "provider", provider)
	if t == store.Artist {
		albums, err := s.Store.AlbumsOfArtist(ctx, stubID)
		if err != nil {
			return err
		}
		for _, aid := range albums {
			e, err := s.Store.GetEntity(ctx, store.Album, aid)
			if err != nil {
				return err
			}
			if e != nil && e.Origin == provider && !e.InLibrary {
				if err := s.Store.DeleteEntity(ctx, store.Album, aid); err != nil {
					return err
				}
			}
		}
	}
	if err := s.Store.DeleteEntity(ctx, t, stubID); err != nil {
		return err
	}
	return s.Store.AddAlias(ctx, t, stubID, targetID, "matched")
}

// mergeLibraryEntity merges an entity a provider created that Lidarr has in its library (e.g. an artist added from
// Deezer) into target, its match: the entity becomes an alias of target, so Lidarr is redirected and, seeing the old
// ID in target's oldids, merges its two copies on the next refresh. An artist's albums go along; those its matching
// links to target's albums are merged the same way, those the provider created that nobody added are dropped.
func (s *Service) mergeLibraryEntity(ctx context.Context, t, oldID, targetID, provider string) error {
	if !ids.IsGenerated(oldID) {
		return fmt.Errorf("%w: %s %s is not a provider entity", ErrLinkConflict, t, oldID)
	}
	s.Log.Info("merging a library entity into its match", "type", t, "id", oldID, "into", targetID, "provider", provider)
	if t == store.Artist {
		albums, err := s.Store.AlbumsOfArtist(ctx, oldID)
		if err != nil {
			return err
		}
		for _, aid := range albums {
			e, err := s.Store.GetEntity(ctx, store.Album, aid)
			if err != nil {
				return err
			}
			if e != nil && e.Origin == provider && !e.InLibrary {
				if err := s.Store.DeleteEntity(ctx, store.Album, aid); err != nil {
					return err
				}
			}
		}
	}
	if err := s.moveEntity(ctx, t, oldID, targetID, "matched", false); err != nil && !errors.Is(err, ErrUnavailable) {
		return err
	}
	return nil
}

// MatchJob runs one background match job: find artist id on provider, link it and fetch its data (which matches
// the albums). The note says what happened when nothing was linked.
func (s *Service) MatchJob(ctx context.Context, t, id, provider string) (note string, err error) {
	if t != store.Artist {
		return "albums are matched with their artist", nil
	}
	if newID, err := s.Store.ResolveAlias(ctx, t, id); err != nil {
		return "", err
	} else if newID != "" {
		id = newID
	}
	ent, err := s.Store.GetEntity(ctx, t, id)
	if err != nil {
		return "", err
	}
	if ent == nil {
		return "", fmt.Errorf("%w: artist %s was deleted", ErrGoneUpstream, id)
	}
	if !matchable(ent, provider) {
		return "skipped: the artist comes from " + ent.Origin, nil
	}
	p, enabled := s.Registry.Get(provider)
	if p == nil || !enabled {
		return "skipped: " + provider + " is disabled", nil
	}
	links, err := s.Store.Links(ctx, t, id)
	if err != nil {
		return "", err
	}
	if _, ok := links[provider]; ok {
		return "already linked", nil
	}
	pid, method, score, why, err := s.findArtist(ctx, p, ent)
	if err != nil {
		if errors.Is(err, httpx.ErrNotFound) {
			err = nil
			why = "no match"
		} else {
			return "", err
		}
	}
	if pid == "" {
		_ = s.Store.SetMatchAttempt(ctx, t, id, provider, why)
		return why, nil
	}
	if _, err := s.linkTo(ctx, t, id, provider, pid, method, score); err != nil {
		if errors.Is(err, ErrLinkConflict) {
			_ = s.Store.SetMatchAttempt(ctx, t, id, provider, err.Error())
			return err.Error(), nil
		}
		return "", err
	}
	_ = s.Store.SetMatchAttempt(ctx, t, id, provider, "linked ("+method+")")
	s.Log.Info("artist matched", "artist", id, "provider", provider, "pid", pid, "method", method, "score", score)
	return fmt.Sprintf("linked %s %s (%s)", provider, pid, method), s.Refresh(ctx, t, id, provider)
}

// findArtist looks for the origin artist on a provider. why explains a miss.
func (s *Service) findArtist(ctx context.Context, p providers.Provider, ent *store.Entity) (pid, method string, score float64, why string, err error) {
	provider := p.Name()
	decisions, err := s.Store.Decisions(ctx, store.Artist, ent.ID, provider)
	if err != nil {
		return "", "", 0, "", err
	}
	rejected := map[string]bool{}
	for _, d := range decisions {
		if d.Decision == store.DecisionLink {
			return d.ProviderID, match.MethodManual, 1, "", nil
		}
		rejected[d.ProviderID] = true
	}
	origin, err := s.originArtist(ctx, ent)
	if err != nil {
		return "", "", 0, "", err
	}
	if origin == nil {
		return "", "", 0, "no data from " + ent.Origin + " yet", nil
	}
	// MusicBrainz links to the artist's page on the provider.
	if ent.Origin == ids.SourceMusicBrainz {
		if provider == ids.SourceLastFM && !rejected[ent.ID] {
			// Last.fm looks artists up by MBID, but doesn't know every one: check, else fall back to the name.
			if _, err := p.GetArtist(ctx, ent.ID, providers.FetchOptions{}); err == nil {
				return ent.ID, match.MethodMusicBrainz, 1, "", nil
			} else if !errors.Is(err, httpx.ErrNotFound) {
				return "", "", 0, "", err
			}
		}
		if v := origin.ProviderIDs[provider]; v != "" && !rejected[v] {
			return v, match.MethodMusicBrainz, 1, "", nil
		}
	}
	if provider == ids.SourceLastFM {
		if rejected[origin.Name] {
			return "", "", 0, "rejected", nil
		}
		return origin.Name, match.MethodName, 0.8, "", nil
	}
	// Search by name; tell namesakes apart by their albums.
	hits, err := p.SearchArtists(ctx, origin.Name, 10)
	if err != nil {
		if errors.Is(err, providers.ErrUnsupported) {
			return "", "", 0, provider + " can't search artists", nil
		}
		return "", "", 0, "", err
	}
	var cands []match.ArtistCandidate
	for _, h := range hits {
		hpid := h.Artist.ProviderIDs[provider]
		if hpid == "" || rejected[hpid] {
			continue
		}
		cands = append(cands, match.ArtistCandidate{ProviderID: hpid, Name: h.Artist.Name})
	}
	var titles []string
	for _, al := range origin.Albums {
		titles = append(titles, al.Title)
	}
	fetched := 0
	for i := range cands {
		if fetched >= 3 || match.NormalizeName(cands[i].Name) != match.NormalizeName(origin.Name) {
			continue
		}
		fetched++
		a, err := p.GetArtist(ctx, cands[i].ProviderID, providers.FetchOptions{SoftDeadline: time.Now().Add(20 * time.Second)})
		if err != nil {
			if ctx.Err() != nil {
				return "", "", 0, "", ctx.Err()
			}
			continue
		}
		for _, al := range a.Albums {
			cands[i].Albums = append(cands[i].Albums, al.Title)
		}
	}
	pid, score = match.Artist(origin.Name, titles, cands)
	if pid == "" {
		return "", "", 0, "no confident match for " + origin.Name, nil
	}
	return pid, match.MethodName, score, "", nil
}

// originArtist decodes the origin provider's record of an artist (nil if there is none).
func (s *Service) originArtist(ctx context.Context, ent *store.Entity) (*model.Artist, error) {
	recs, err := s.Store.SourceRecords(ctx, store.Artist, ent.ID)
	if err != nil {
		return nil, err
	}
	for _, r := range recs {
		if r.Provider != ent.Origin {
			continue
		}
		var a model.Artist
		if err := json.Unmarshal(r.Payload, &a); err != nil {
			return nil, fmt.Errorf("decode %s record of %s: %w", r.Provider, ent.ID, err)
		}
		return &a, nil
	}
	return nil, nil
}

// matchAlbums links a matched provider's albums (from its artist data) to the artist's origin albums. An album
// Lidarr has whose link is new is refreshed from the provider in the background. Nothing is unlinked: a provider
// that leaves an album out doesn't make an earlier match wrong.
func (s *Service) matchAlbums(ctx context.Context, artistID, provider string, a *model.Artist) error {
	if a.Albums == nil || !a.AlbumsComplete {
		return nil // no discography (refused, or cut short): try again next refresh
	}
	ent, err := s.Store.GetEntity(ctx, store.Artist, artistID)
	if err != nil || ent == nil {
		return err
	}
	origin, err := s.originArtist(ctx, ent)
	if err != nil || origin == nil {
		return err
	}
	listed := make([]string, len(origin.Albums))
	for i, al := range origin.Albums {
		listed[i] = al.ID
	}
	aliased, err := s.Store.Aliased(ctx, store.Album, listed)
	if err != nil {
		return err
	}
	cands := make([]match.Candidate, 0, len(origin.Albums))
	idx := map[string]int{}
	for _, al := range origin.Albums {
		if aliased[al.ID] == "" {
			idx[al.ID] = len(cands)
			cands = append(cands, match.Candidate{ID: al.ID, Title: al.Title, Date: al.ReleaseDate, Type: al.Type,
				Secondary: al.SecondaryTypes, TrackCount: al.TrackCount, Refs: al.Refs})
		}
	}
	// A merged duplicate's store links count for the album it was merged into.
	for _, al := range origin.Albums {
		i, ok := idx[aliased[al.ID]]
		if !ok {
			continue
		}
		for k, v := range al.Refs {
			if cands[i].Refs == nil {
				cands[i].Refs = map[string][]string{}
			}
			cands[i].Refs[k] = append(cands[i].Refs[k], v...)
		}
	}
	items := make([]match.Item, 0, len(a.Albums))
	for _, al := range a.Albums {
		if al.ProviderID == "" {
			continue
		}
		items = append(items, albumItem(provider, al))
	}
	decs, err := s.Store.Decisions(ctx, store.Album, "", provider)
	if err != nil {
		return err
	}
	var decisions []match.Decision
	for _, d := range decs {
		decisions = append(decisions, match.Decision{ProviderID: d.ProviderID, CandidateID: d.EntityID, Reject: d.Decision == store.DecisionReject})
	}
	matched, unmatched := match.Albums(cands, items, decisions)
	linked, conflicts := 0, 0
	for _, r := range matched {
		if !r.Primary {
			continue
		}
		changed, err := s.linkTo(ctx, store.Album, r.CandidateID, provider, r.ProviderID, r.Method, r.Score)
		if err != nil {
			if errors.Is(err, ErrLinkConflict) {
				conflicts++
				s.Log.Debug("album match not linked", "album", r.CandidateID, "provider", provider, "err", err)
				continue
			}
			return err
		}
		if !changed {
			continue
		}
		linked++
		if e, _ := s.Store.GetEntity(ctx, store.Album, r.CandidateID); e != nil && (e.InLibrary || e.LastRefreshedAt > 0) && s.Queue != nil {
			_ = s.Queue.EnqueueRefresh(context.WithoutCancel(ctx), store.Album, r.CandidateID, provider, PriorityMatch)
		}
	}
	s.Log.Debug("albums matched", "artist", artistID, "provider", provider, "matched", len(matched), "new links", linked,
		"unmatched", len(unmatched), "conflicts", conflicts)
	return nil
}

// albumItem describes a provider album for matching.
func albumItem(provider string, al model.AlbumSummary) match.Item {
	it := match.Item{ProviderID: al.ProviderID, Title: al.Title, Date: al.ReleaseDate, Type: al.Type,
		Secondary: al.SecondaryTypes, TrackCount: al.TrackCount, RefKeys: []string{provider}}
	if provider == ids.SourceDiscogs && len(al.ProviderID) > 1 {
		switch al.ProviderID[0] {
		case 'm':
			it.RefKeys, it.RefID = []string{"discogs-master"}, al.ProviderID[1:]
		case 'r':
			it.RefKeys, it.RefID = []string{"discogs-release"}, al.ProviderID[1:]
		}
	}
	return it
}

// ---------------------------------------------------------------- the user's choices

// ProviderLink describes an entity's link to one enabled provider, for the UI.
type ProviderLink struct {
	Provider   string
	Label      string
	ProviderID string
	Method     string
	Score      float64
	URL        string
	Origin     bool   // the entity comes from this provider
	Attempt    string // last automatic attempt's result, when not linked
	AttemptAt  time.Time
	Matchable  bool // the user can link or unlink it
}

// ProviderLinks lists an entity's links to the enabled providers (origin first).
func (s *Service) ProviderLinks(ctx context.Context, t, id string) ([]ProviderLink, error) {
	ent, err := s.Store.GetEntity(ctx, t, id)
	if err != nil || ent == nil {
		return nil, err
	}
	details, err := s.Store.LinkDetails(ctx, t, id)
	if err != nil {
		return nil, err
	}
	byProv := map[string]store.LinkInfo{}
	for _, l := range details {
		if cur, ok := byProv[l.Provider]; !ok || l.CreatedAt > cur.CreatedAt {
			byProv[l.Provider] = l
		}
	}
	var out []ProviderLink
	for _, e := range s.Registry.All() {
		name := e.Provider.Name()
		if !e.Enabled && byProv[name].ProviderID == "" {
			continue
		}
		pl := ProviderLink{Provider: name, Label: providerLabel(name), Origin: ent.Origin == name, Matchable: matchable(ent, name)}
		if l, ok := byProv[name]; ok {
			pl.ProviderID, pl.Method, pl.Score = l.ProviderID, l.Method, l.Score
			pl.URL = providerURL(name, t, l.ProviderID)
		} else if t == store.Artist {
			at, res, _ := s.Store.MatchAttempt(ctx, t, id, name)
			if at > 0 {
				pl.Attempt, pl.AttemptAt = res, time.Unix(at, 0)
			}
		}
		if pl.Origin {
			out = append([]ProviderLink{pl}, out...)
		} else {
			out = append(out, pl)
		}
	}
	return out, nil
}

// ProviderLabel is a provider's display name.
func ProviderLabel(name string) string { return providerLabel(name) }

func providerLabel(name string) string {
	switch name {
	case ids.SourceMusicBrainz:
		return "MusicBrainz"
	case ids.SourceDiscogs:
		return "Discogs"
	case ids.SourceDeezer:
		return "Deezer"
	case ids.SourceSpotify:
		return "Spotify"
	case ids.SourceLastFM:
		return "Last.fm"
	}
	return name
}

// providerURL is the provider's web page for an ID ("" if unknown).
func providerURL(provider, t, pid string) string {
	switch provider {
	case ids.SourceMusicBrainz:
		if t == store.Album {
			return "https://musicbrainz.org/release-group/" + pid
		}
		return "https://musicbrainz.org/artist/" + pid
	case ids.SourceDeezer:
		return "https://www.deezer.com/" + t + "/" + pid
	case ids.SourceSpotify:
		return "https://open.spotify.com/" + t + "/" + pid
	case ids.SourceDiscogs:
		if t == store.Artist {
			return "https://www.discogs.com/artist/" + pid
		}
		if len(pid) > 1 && pid[0] == 'm' {
			return "https://www.discogs.com/master/" + pid[1:]
		}
		if len(pid) > 1 && pid[0] == 'r' {
			return "https://www.discogs.com/release/" + pid[1:]
		}
	case ids.SourceLastFM:
		if _, err := ids.Normalize(pid); t == store.Artist && err != nil { // an MBID has no Last.fm URL of its own
			return "https://www.last.fm/music/" + strings.ReplaceAll(pid, " ", "+")
		}
	}
	return ""
}

// SetMatch links an entity to a provider ID the user chose, remembers the choice and fetches the provider's data.
func (s *Service) SetMatch(ctx context.Context, t, id, provider, pid string) error {
	ent, err := s.entity(ctx, t, id)
	if err != nil {
		return err
	}
	if !matchable(ent, provider) {
		return conflict("this %s comes from %s; it can't be matched to %s", t, providerLabel(ent.Origin), providerLabel(provider))
	}
	if pid, err = ParseProviderID(provider, t, pid); err != nil {
		return err
	}
	if p, enabled := s.Registry.Get(provider); p == nil || !enabled {
		return conflict("%s is disabled", providerLabel(provider))
	}
	if _, err := s.linkTo(ctx, t, id, provider, pid, match.MethodManual, 1); err != nil {
		if errors.Is(err, ErrLinkConflict) {
			return conflict("%s", strings.TrimPrefix(err.Error(), ErrLinkConflict.Error()+": "))
		}
		return err
	}
	if err := s.Store.SetDecision(ctx, t, id, provider, pid, store.DecisionLink); err != nil {
		return err
	}
	_ = s.Store.ClearMatchAttempts(ctx, t, id, provider)
	if s.Queue != nil {
		return s.Queue.EnqueueRefresh(context.WithoutCancel(ctx), t, id, provider, 5)
	}
	return nil
}

// Unmatch removes an entity's link to a provider and its data from that provider, and remembers not to match that
// provider ID again.
func (s *Service) Unmatch(ctx context.Context, t, id, provider string) error {
	ent, err := s.entity(ctx, t, id)
	if err != nil {
		return err
	}
	if !matchable(ent, provider) {
		return conflict("%s comes from %s; that link can't be removed", t, providerLabel(provider))
	}
	links, err := s.Store.LinkDetails(ctx, t, id)
	if err != nil {
		return err
	}
	if err := s.Store.ClearDecisions(ctx, t, id, provider); err != nil {
		return err
	}
	for _, l := range links {
		if l.Provider != provider {
			continue
		}
		if err := s.Store.SetDecision(ctx, t, id, provider, l.ProviderID, store.DecisionReject); err != nil {
			return err
		}
	}
	if err := s.Store.Unlink(ctx, t, id, provider); err != nil {
		return err
	}
	if err := s.Store.DeleteSourceRecord(ctx, t, id, provider); err != nil {
		return err
	}
	_ = s.Store.SetMatchAttempt(ctx, t, id, provider, "unlinked by you")
	if t == store.Artist {
		// The albums were matched through this artist: drop their links too (all but the ones the user set).
		albums, err := s.Store.AlbumsOfArtist(ctx, id)
		if err != nil {
			return err
		}
		for _, aid := range albums {
			al, err := s.Store.LinkDetails(ctx, store.Album, aid)
			if err != nil {
				return err
			}
			for _, l := range al {
				if l.Provider != provider || l.Method == "" || l.Method == match.MethodManual {
					continue
				}
				if err := s.Store.Unlink(ctx, store.Album, aid, provider); err != nil {
					return err
				}
				if err := s.Store.DeleteSourceRecord(ctx, store.Album, aid, provider); err != nil {
					return err
				}
				if _, err := s.render(ctx, store.Album, aid); err != nil {
					if !errors.Is(err, ErrUnavailable) {
						return err
					}
					_ = s.Store.DeleteRendered(ctx, store.Album, aid) // nothing left to serve it from: fetch it anew
				}
			}
		}
	}
	if _, err := s.render(ctx, t, id); err != nil && !errors.Is(err, ErrUnavailable) {
		return err
	}
	return nil
}

// RematchArtist forgets rejected matches and failed attempts on a provider and queues a new match.
func (s *Service) RematchArtist(ctx context.Context, id, provider string) error {
	ent, err := s.entity(ctx, store.Artist, id)
	if err != nil {
		return err
	}
	if !matchable(ent, provider) {
		return conflict("artist comes from %s", providerLabel(ent.Origin))
	}
	if err := s.Store.ClearDecisions(ctx, store.Artist, id, provider); err != nil {
		return err
	}
	if err := s.Store.ClearMatchAttempts(ctx, store.Artist, id, provider); err != nil {
		return err
	}
	if s.Queue == nil {
		return fmt.Errorf("%w: the background worker isn't running", ErrUnavailable)
	}
	return s.Queue.EnqueueMatch(context.WithoutCancel(ctx), store.Artist, id, provider, 5)
}

// UnmatchedGroup lists a matched provider's albums that no album of the artist is linked to (other editions,
// albums MusicBrainz doesn't have, or matches too uncertain to make).
type UnmatchedGroup struct {
	Provider string
	Label    string
	Albums   []UnmatchedAlbum
}

type UnmatchedAlbum struct {
	ProviderID, Title, Type, Date, URL string
}

// UnmatchedAlbums reports, per matched provider, the artist's albums on it that aren't linked.
func (s *Service) UnmatchedAlbums(ctx context.Context, artistID string) ([]UnmatchedGroup, error) {
	ent, err := s.Store.GetEntity(ctx, store.Artist, artistID)
	if err != nil || ent == nil {
		return nil, err
	}
	recs, err := s.Store.SourceRecords(ctx, store.Artist, artistID)
	if err != nil {
		return nil, err
	}
	var out []UnmatchedGroup
	for _, r := range recs {
		if r.Provider == ent.Origin || !matchable(ent, r.Provider) {
			continue
		}
		var a model.Artist
		if err := json.Unmarshal(r.Payload, &a); err != nil {
			return nil, err
		}
		g := UnmatchedGroup{Provider: r.Provider, Label: providerLabel(r.Provider)}
		for _, al := range a.Albums {
			if al.ProviderID == "" {
				continue
			}
			if linked, err := s.Store.LinkedEntity(ctx, store.Album, r.Provider, al.ProviderID); err != nil {
				return nil, err
			} else if linked != "" {
				continue
			}
			g.Albums = append(g.Albums, UnmatchedAlbum{ProviderID: al.ProviderID, Title: al.Title, Type: al.Type,
				Date: al.ReleaseDate, URL: providerURL(r.Provider, store.Album, al.ProviderID)})
		}
		if len(g.Albums) > 0 {
			out = append(out, g)
		}
	}
	return out, nil
}

var (
	reDeezerURL  = regexp.MustCompile(`deezer\.com/(?:[a-z]{2}/)?(artist|album)/(\d+)`)
	reSpotifyURL = regexp.MustCompile(`(?:open\.spotify\.com/(?:intl-[a-z-]+/)?|spotify:)(artist|album)[/:]([A-Za-z0-9]{22})`)
	reDiscogsURL = regexp.MustCompile(`discogs\.com/(?:[^/]+/)?(artist|master|release)/(\d+)`)
	reLastFMURL  = regexp.MustCompile(`last\.fm/(?:[a-z]{2}/)?music/([^/?#]+)`)
)

// ParseProviderID accepts a provider ID or a link to the provider's page and returns the ID Tagarr uses.
func ParseProviderID(provider, t, in string) (string, error) {
	in = strings.TrimSpace(in)
	bad := fmt.Errorf("%w: that doesn't look like a %s %s ID or link", ErrInvalid, providerLabel(provider), t)
	switch provider {
	case ids.SourceDeezer:
		if m := reDeezerURL.FindStringSubmatch(in); m != nil {
			if m[1] != t {
				return "", bad
			}
			return m[2], nil
		}
		if isDigits(in) {
			return in, nil
		}
	case ids.SourceSpotify:
		if m := reSpotifyURL.FindStringSubmatch(in); m != nil {
			if m[1] != t {
				return "", bad
			}
			return m[2], nil
		}
		if len(in) == 22 && regexp.MustCompile(`^[A-Za-z0-9]+$`).MatchString(in) {
			return in, nil
		}
	case ids.SourceDiscogs:
		if m := reDiscogsURL.FindStringSubmatch(in); m != nil {
			switch {
			case t == store.Artist && m[1] == "artist":
				return m[2], nil
			case t == store.Album && m[1] == "master":
				return "m" + m[2], nil
			case t == store.Album && m[1] == "release":
				return "r" + m[2], nil
			}
			return "", bad
		}
		if t == store.Artist && isDigits(in) {
			return in, nil
		}
		if t == store.Album && len(in) > 1 && (in[0] == 'm' || in[0] == 'r') && isDigits(in[1:]) {
			return in, nil
		}
	case ids.SourceLastFM:
		if t != store.Artist {
			return "", bad
		}
		if m := reLastFMURL.FindStringSubmatch(in); m != nil {
			name, err := url.PathUnescape(strings.ReplaceAll(m[1], "+", " "))
			if err == nil && name != "" {
				return name, nil
			}
		}
		if in != "" && !strings.Contains(in, "/") {
			return in, nil
		}
	}
	return "", bad
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
