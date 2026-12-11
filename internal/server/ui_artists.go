package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"tagarr/internal/ids"
	"tagarr/internal/lidarr"
	"tagarr/internal/merge"
	"tagarr/internal/model"
	"tagarr/internal/service"
	"tagarr/internal/store"
)

func (s *Server) artistRoutes(r chi.Router) {
	r.Get("/artists", s.handleArtists)
	r.Get("/artists/search", s.handleArtistProviderSearch)
	r.Post("/artists/import", s.handleArtistImport)
	r.Get("/artists/new", s.handleArtistNew)
	r.Post("/artists/new", s.handleArtistNew)
	r.Get("/artists/{id}", s.handleArtistEditor)
	r.Post("/artists/{id}/field/{field}", s.handleFieldSave(store.Artist))
	r.Post("/artists/{id}/field/{field}/reset", s.handleFieldReset(store.Artist))
	r.Post("/artists/{id}/hide/{album}", s.handleAlbumHide)
	r.Post("/artists/{id}/filters", s.handleTypeFilters)
	r.Post("/artists/{id}/albums", s.handleAlbumNew)
	r.Post("/artists/{id}/link", s.handleArtistLink)
	r.Post("/artists/{id}/refresh", s.handleRefresh(store.Artist))
	r.Post("/artists/{id}/match/{provider}", s.handleMatchSet(store.Artist))
	r.Post("/artists/{id}/match/{provider}/unlink", s.handleMatchUnlink(store.Artist))
	r.Post("/artists/{id}/match/{provider}/rematch", s.handleRematch)
	r.Post("/artists/{id}/delete", s.handleDelete(store.Artist))

	r.Get("/albums/{id}", s.handleAlbumEditor)
	r.Post("/albums/{id}/field/{field}", s.handleFieldSave(store.Album))
	r.Post("/albums/{id}/field/{field}/reset", s.handleFieldReset(store.Album))
	r.Post("/albums/{id}/tracks/{release}", s.handleTracksSave)
	r.Post("/albums/{id}/tracks/{release}/reset", s.handleTracksReset)
	r.Post("/albums/{id}/refresh", s.handleRefresh(store.Album))
	r.Post("/albums/{id}/match/{provider}", s.handleMatchSet(store.Album))
	r.Post("/albums/{id}/match/{provider}/unlink", s.handleMatchUnlink(store.Album))
	r.Post("/albums/{id}/delete", s.handleDelete(store.Album))
}

// userError maps service errors to a status and a message for the user.
func userError(err error) (int, string) {
	var re *service.RedirectError
	switch {
	case errors.Is(err, service.ErrInvalid), errors.Is(err, service.ErrConflict):
		return http.StatusUnprocessableEntity, err.Error()
	case errors.Is(err, service.ErrBadRequest):
		return http.StatusBadRequest, err.Error()
	case errors.Is(err, service.ErrNotFound):
		return http.StatusNotFound, "Not found."
	case errors.Is(err, service.ErrUnavailable):
		return http.StatusServiceUnavailable, err.Error()
	case errors.As(err, &re):
		return http.StatusConflict, "This entry moved to " + re.NewID + "."
	}
	return http.StatusInternalServerError, "Internal error: " + err.Error()
}

func (s *Server) errorPage(w http.ResponseWriter, r *http.Request, err error) {
	var re *service.RedirectError
	if errors.As(err, &re) {
		redirect(w, r, strings.Replace(r.URL.Path, chi.URLParam(r, "id"), re.NewID, 1))
		return
	}
	code, msg := userError(err)
	if code == http.StatusInternalServerError {
		s.Log.Error("ui request failed", "path", r.URL.Path, "err", err)
	}
	p := s.newPage(w, r, "Error", "", nil)
	p.Error = msg
	s.render(w, code, "error", p)
}

// fragmentError answers an HTMX request with an inline error (swapped into the element's error slot).
func (s *Server) fragmentError(w http.ResponseWriter, err error) {
	code, msg := userError(err)
	w.Header().Set("HX-Retarget", "#toast")
	w.Header().Set("HX-Reswap", "innerHTML")
	w.WriteHeader(code)
	s.fragment(w, "toast", msg)
}

// ---------------------------------------------------------------- artist list, search, import

type artistsData struct {
	Query string
	Rows  []store.ArtistRow
	Total int
	Page  int
	Pages int
}

const artistsPerPage = 50

func (s *Server) artistsData(r *http.Request) (*artistsData, error) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	rows, total, err := s.Store.ListArtists(r.Context(), q, artistsPerPage, (page-1)*artistsPerPage)
	if err != nil {
		return nil, err
	}
	return &artistsData{Query: q, Rows: rows, Total: total, Page: page, Pages: (total + artistsPerPage - 1) / artistsPerPage}, nil
}

func (s *Server) handleArtists(w http.ResponseWriter, r *http.Request) {
	data, err := s.artistsData(r)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if r.Header.Get("HX-Request") == "true" && r.Header.Get("HX-Target") == "artist-table" {
		s.fragment(w, "artist-table", data)
		return
	}
	p := s.newPage(w, r, "Artists", "artists", data)
	p.Flash = deleteFlash(r.URL.Query().Get("ok"))
	s.render(w, http.StatusOK, "artists", p)
}

type providerSearchData struct {
	Query string
	Hits  []service.ProviderHit
	Error string
	CSRF  string
}

func (s *Server) handleArtistProviderSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	data := &providerSearchData{Query: q, CSRF: currentUser(r).Session.CSRF}
	if q != "" {
		hits, err := s.Svc.SearchProviderArtists(r.Context(), q)
		if err != nil {
			_, data.Error = userError(err)
		}
		data.Hits = hits
	}
	s.fragment(w, "provider-hits", data)
}

var uuidRe = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// extractID accepts a bare UUID or a URL containing one (e.g. a musicbrainz.org artist page).
func extractID(s string) string {
	if m := uuidRe.FindString(s); m != "" {
		return strings.ToLower(m)
	}
	return strings.TrimSpace(s)
}

func (s *Server) handleArtistImport(w http.ResponseWriter, r *http.Request) {
	var id string
	var err error
	if prov := r.PostFormValue("provider"); prov != "" && prov != "musicbrainz" {
		id, err = s.Svc.ImportProviderArtist(r.Context(), prov, r.PostFormValue("pid"))
	} else {
		id, err = s.Svc.ImportArtist(r.Context(), extractID(r.PostFormValue("id")))
	}
	if err != nil {
		if r.Header.Get("HX-Request") == "true" {
			s.fragmentError(w, err)
		} else {
			s.errorPage(w, r, err)
		}
		return
	}
	redirect(w, r, "/artists/"+id)
}

type newArtistData struct {
	Form  service.ManualArtist
	Types []string
}

func (s *Server) handleArtistNew(w http.ResponseWriter, r *http.Request) {
	data := &newArtistData{Types: service.ArtistTypes}
	p := s.newPage(w, r, "New manual artist", "artists", data)
	if r.Method == http.MethodGet {
		s.render(w, http.StatusOK, "artist_new", p)
		return
	}
	data.Form = service.ManualArtist{Name: r.PostFormValue("name"), SortName: r.PostFormValue("sortName"),
		Disambiguation: r.PostFormValue("disambiguation"), Type: r.PostFormValue("type"), Overview: r.PostFormValue("overview")}
	id, err := s.Svc.CreateManualArtist(r.Context(), data.Form)
	if err != nil {
		code, msg := userError(err)
		p.Error = msg
		s.render(w, code, "artist_new", p)
		return
	}
	redirect(w, r, "/artists/"+id+"?ok=created")
}

// ---------------------------------------------------------------- field rows

// fieldDef describes how a field is edited.
type fieldDef struct {
	Field   string
	Label   string
	Kind    string // text, textarea, select, list, types, links, images, date
	Options []string
	Help    string
}

var artistFieldDefs = []fieldDef{
	{Field: merge.FName, Label: "Name", Kind: "text"},
	{Field: merge.FSortName, Label: "Sort name", Kind: "text", Help: "Follows the name when only the name is overridden."},
	{Field: merge.FDisambiguation, Label: "Disambiguation", Kind: "text"},
	{Field: merge.FType, Label: "Type", Kind: "suggest", Options: service.ArtistTypes},
	{Field: merge.FStatus, Label: "Status", Kind: "select", Options: service.ArtistStatuses},
	{Field: merge.FOverview, Label: "Overview", Kind: "textarea"},
	{Field: merge.FGenres, Label: "Genres", Kind: "list", Help: "One per line."},
	{Field: merge.FAliases, Label: "Aliases", Kind: "list", Help: "One per line."},
	{Field: merge.FLinks, Label: "Links", Kind: "links", Help: "One URL per line; optionally \"label | URL\"."},
	{Field: merge.FImages, Label: "Images", Kind: "images", Help: "Image URLs are served to Lidarr as they are; Tagarr never downloads them."},
}

var albumFieldDefs = []fieldDef{
	{Field: merge.FTitle, Label: "Title", Kind: "text"},
	{Field: merge.FDisambiguation, Label: "Disambiguation", Kind: "text"},
	{Field: merge.FType, Label: "Type", Kind: "select", Options: lidarr.PrimaryTypes},
	{Field: merge.FSecondaryTypes, Label: "Secondary types", Kind: "types", Options: lidarr.SecondaryTypes, Help: "None checked = studio album."},
	{Field: merge.FReleaseDate, Label: "Release date", Kind: "date", Help: "YYYY, YYYY-MM or YYYY-MM-DD."},
	{Field: merge.FOverview, Label: "Overview", Kind: "textarea"},
	{Field: merge.FGenres, Label: "Genres", Kind: "list", Help: "One per line."},
	{Field: merge.FAliases, Label: "Aliases", Kind: "list", Help: "One per line."},
	{Field: merge.FLinks, Label: "Links", Kind: "links", Help: "One URL per line; optionally \"label | URL\"."},
	{Field: merge.FImages, Label: "Images", Kind: "images", Help: "Image URLs are served to Lidarr as they are; Tagarr never downloads them."},
}

func defFor(t, field string) (fieldDef, bool) {
	defs := artistFieldDefs
	if t == store.Album {
		defs = albumFieldDefs
	}
	for _, d := range defs {
		if d.Field == field {
			return d, true
		}
	}
	return fieldDef{}, false
}

// fieldRow is one editable field with its effective value and provenance.
type fieldRow struct {
	fieldDef
	Base       string // /artists/<id> or /albums/<id>
	Value      string
	Lines      string
	Checked    map[string]bool
	Images     []model.Image
	ImageTypes []string
	Source     string
	Overridden bool
	CanReset   bool
	ResetLabel string
	Error      string
	Saved      bool
	CSRF       string
}

func linksText(l []model.Link) string {
	var lines []string
	for _, x := range l {
		lines = append(lines, x.Type+" | "+x.URL)
	}
	return strings.Join(lines, "\n")
}

func newFieldRow(d fieldDef, base string, value any, source string, overridden, required, hasUpstream bool) *fieldRow {
	row := &fieldRow{fieldDef: d, Base: base, Source: source, Overridden: overridden, ImageTypes: model.ImageTypes,
		CanReset: overridden && (hasUpstream || !required), ResetLabel: "Reset to upstream"}
	if !hasUpstream {
		row.ResetLabel = "Clear" // nothing upstream to fall back to
	}
	switch v := value.(type) {
	case string:
		row.Value = v
	case []string:
		row.Lines = strings.Join(v, "\n")
		row.Checked = map[string]bool{}
		for _, x := range v {
			row.Checked[x] = true
		}
	case []model.Link:
		row.Lines = linksText(v)
	case []model.Image:
		row.Images = append(append([]model.Image(nil), v...), model.Image{}, model.Image{})
	}
	return row
}

func artistFieldValue(a *model.Artist, field string) any {
	switch field {
	case merge.FName:
		return a.Name
	case merge.FSortName:
		return a.SortName
	case merge.FDisambiguation:
		return a.Disambiguation
	case merge.FType:
		return a.Type
	case merge.FStatus:
		return a.Status
	case merge.FOverview:
		return a.Overview
	case merge.FGenres:
		return a.Genres
	case merge.FAliases:
		return a.Aliases
	case merge.FLinks:
		return a.Links
	case merge.FImages:
		return a.Images
	}
	return ""
}

func albumFieldValue(a *model.Album, field string) any {
	switch field {
	case merge.FTitle:
		return a.Title
	case merge.FDisambiguation:
		return a.Disambiguation
	case merge.FType:
		return a.Type
	case merge.FSecondaryTypes:
		return a.SecondaryTypes
	case merge.FReleaseDate:
		return a.ReleaseDate
	case merge.FOverview:
		return a.Overview
	case merge.FGenres:
		return a.Genres
	case merge.FAliases:
		return a.Aliases
	case merge.FLinks:
		return a.Links
	case merge.FImages:
		return a.Images
	}
	return ""
}

func artistRows(ed *service.ArtistEdit, csrf string) []*fieldRow {
	base := "/artists/" + ed.Entity.ID
	var rows []*fieldRow
	for _, d := range artistFieldDefs {
		rows = append(rows, newFieldRow(d, base, artistFieldValue(&ed.Merged, d.Field), ed.Provenance[d.Field],
			ed.Overridden[d.Field], d.Field == merge.FName, ed.HasRecords))
		rows[len(rows)-1].CSRF = csrf
	}
	return rows
}

func albumRows(ed *service.AlbumEdit, csrf string) []*fieldRow {
	base := "/albums/" + ed.Entity.ID
	var rows []*fieldRow
	for _, d := range albumFieldDefs {
		rows = append(rows, newFieldRow(d, base, albumFieldValue(&ed.Merged, d.Field), ed.Provenance[d.Field],
			ed.Overridden[d.Field], d.Field == merge.FTitle, ed.HasRecords))
		rows[len(rows)-1].CSRF = csrf
	}
	return rows
}

// parseFieldForm turns a field form into the override's JSON value.
func parseFieldForm(r *http.Request, d fieldDef) (json.RawMessage, error) {
	if err := r.ParseForm(); err != nil {
		return nil, err
	}
	var v any
	switch d.Kind {
	case "list":
		lines := []string{}
		for _, l := range strings.Split(r.PostFormValue("value"), "\n") {
			lines = append(lines, strings.TrimSpace(l))
		}
		v = lines
	case "types":
		v = append([]string{}, r.PostForm["value"]...)
	case "links":
		links := []model.Link{}
		for _, l := range strings.Split(r.PostFormValue("value"), "\n") {
			l = strings.TrimSpace(l)
			if l == "" {
				continue
			}
			label, u, ok := strings.Cut(l, "|")
			if !ok {
				label, u = "", l
			}
			links = append(links, model.Link{Type: strings.TrimSpace(label), URL: strings.TrimSpace(u)})
		}
		v = links
	case "images":
		types, urls := r.PostForm["image_type"], r.PostForm["image_url"]
		imgs := []model.Image{}
		for i := range urls {
			if strings.TrimSpace(urls[i]) == "" {
				continue
			}
			typ := ""
			if i < len(types) {
				typ = types[i]
			}
			imgs = append(imgs, model.Image{Type: typ, URL: urls[i], Source: "manual"})
		}
		v = imgs
	default:
		v = r.PostFormValue("value")
	}
	return json.Marshal(v)
}

// fieldRowFor rebuilds one field row from the current state.
func (s *Server) fieldRowFor(r *http.Request, t, id, field string) (*fieldRow, error) {
	if t == store.Artist {
		ed, err := s.Svc.ArtistEditor(r.Context(), id)
		if err != nil {
			return nil, err
		}
		for _, row := range artistRows(ed, currentUser(r).Session.CSRF) {
			if row.Field == field {
				return row, nil
			}
		}
	} else {
		ed, err := s.Svc.AlbumEditor(r.Context(), id)
		if err != nil {
			return nil, err
		}
		for _, row := range albumRows(ed, currentUser(r).Session.CSRF) {
			if row.Field == field {
				return row, nil
			}
		}
	}
	return nil, service.ErrNotFound
}

func (s *Server) handleFieldSave(t string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, field := chi.URLParam(r, "id"), chi.URLParam(r, "field")
		d, ok := defFor(t, field)
		if !ok {
			http.Error(w, "unknown field", http.StatusNotFound)
			return
		}
		raw, err := parseFieldForm(r, d)
		if err == nil {
			err = s.Svc.SetOverride(r.Context(), t, id, field, raw)
		}
		row, rerr := s.fieldRowFor(r, t, id, field)
		if rerr != nil {
			s.fragmentError(w, rerr)
			return
		}
		if err != nil {
			_, row.Error = userError(err)
			// Keep what the user typed.
			if d.Kind == "text" || d.Kind == "textarea" || d.Kind == "date" || d.Kind == "suggest" {
				row.Value = r.PostFormValue("value")
			} else if d.Kind == "list" || d.Kind == "links" {
				row.Lines = r.PostFormValue("value")
			}
		} else {
			row.Saved = true
		}
		if r.Header.Get("HX-Request") != "true" {
			redirect(w, r, row.Base)
			return
		}
		s.fragment(w, "field-row", row)
	}
}

func (s *Server) handleFieldReset(t string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, field := chi.URLParam(r, "id"), chi.URLParam(r, "field")
		err := s.Svc.ResetOverride(r.Context(), t, id, field)
		row, rerr := s.fieldRowFor(r, t, id, field)
		if rerr != nil {
			s.fragmentError(w, rerr)
			return
		}
		if err != nil {
			_, row.Error = userError(err)
		}
		if r.Header.Get("HX-Request") != "true" {
			redirect(w, r, row.Base)
			return
		}
		s.fragment(w, "field-row", row)
	}
}

// ---------------------------------------------------------------- artist editor

type artistEditorData struct {
	Ed             *service.ArtistEdit
	Rows           []*fieldRow
	Disco          *discoData
	PrimaryTypes   []string
	SecondaryTypes []string
	Served         int
	CSRF           string
	Poster         string // image URLs: loaded by the browser, never fetched or stored by Tagarr
	Fanart         string
	Jobs           []store.Job // queued or running refreshes
	Match          *matchData
	Delete         *deleteData
}

// matchData is the "Providers" card: the entity's links to every enabled provider.
type matchData struct {
	Type      string // artist | album
	ID        string
	Links     []service.ProviderLink
	Unmatched []service.UnmatchedGroup
	CSRF      string
	Editable  bool // some provider can be linked or unlinked
}

func (s *Server) matchData(r *http.Request, t, id, csrf string) *matchData {
	m := &matchData{Type: t, ID: id, CSRF: csrf}
	m.Links, _ = s.Svc.ProviderLinks(r.Context(), t, id)
	linked := false
	for _, l := range m.Links {
		m.Editable = m.Editable || l.Matchable
		linked = linked || l.ProviderID != ""
	}
	if !m.Editable && !linked {
		m.Links = nil // a manual entity: nothing to show (it has its own "Link to MusicBrainz" card)
	}
	if t == store.Artist {
		m.Unmatched, _ = s.Svc.UnmatchedAlbums(r.Context(), id)
	}
	return m
}

type discoData struct {
	ArtistID       string
	Entries        []merge.DiscographyEntry
	ExPrimary      map[string]bool
	ExSecondary    map[string]bool
	PrimaryTypes   []string
	SecondaryTypes []string
	Served         int
	CSRF           string
	Covers         map[string]string           // album ID → cover URL (albums with a rendered document)
	Matches        map[string][]store.LinkInfo // album ID → links to matched providers
}

func (s *Server) discoData(r *http.Request, ed *service.ArtistEdit) *discoData {
	d := &discoData{ArtistID: ed.Entity.ID, Entries: ed.Discography, ExPrimary: map[string]bool{}, ExSecondary: map[string]bool{},
		PrimaryTypes: lidarr.PrimaryTypes, SecondaryTypes: append([]string{"Studio"}, lidarr.SecondaryTypes...),
		CSRF: currentUser(r).Session.CSRF}
	var l []string
	if ok, _ := ed.Overrides.Get(merge.FExcludePrimary, &l); ok {
		for _, x := range l {
			d.ExPrimary[x] = true
		}
	}
	l = nil
	if ok, _ := ed.Overrides.Get(merge.FExcludeSecondary, &l); ok {
		for _, x := range l {
			d.ExSecondary[x] = true
		}
	}
	sort.SliceStable(d.Entries, func(i, j int) bool {
		a, b := d.Entries[i], d.Entries[j]
		if (a.ReleaseDate == "") != (b.ReleaseDate == "") {
			return a.ReleaseDate != ""
		}
		return a.ReleaseDate < b.ReleaseDate
	})
	idList := make([]string, 0, len(d.Entries))
	for _, e := range d.Entries {
		if e.Excluded == "" {
			d.Served++
		}
		idList = append(idList, e.ID)
	}
	d.Covers, _ = s.Store.RenderedCovers(r.Context(), idList)
	d.Matches, _ = s.Store.MatchedLinks(r.Context(), store.Album, idList)
	return d
}

// pickImage returns the URL of the first image of the preferred types.
func pickImage(images []model.Image, types ...string) string {
	for _, t := range types {
		for _, im := range images {
			if strings.EqualFold(im.Type, t) && im.URL != "" {
				return im.URL
			}
		}
	}
	return ""
}

func (s *Server) handleArtistEditor(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if alias, _ := s.Store.ResolveAlias(r.Context(), store.Artist, strings.ToLower(id)); alias != "" {
		redirect(w, r, "/artists/"+alias)
		return
	}
	ed, err := s.Svc.ArtistEditor(r.Context(), id)
	if err != nil {
		s.errorPage(w, r, err)
		return
	}
	title := ed.Merged.Name
	if title == "" {
		title = ed.Entity.ID
	}
	p := s.newPage(w, r, title, "artists", nil)
	jobs, _ := s.Store.OpenJobs(r.Context(), store.Artist, ed.Entity.ID)
	p.Data = &artistEditorData{Ed: ed, Rows: artistRows(ed, p.CSRF), Disco: s.discoData(r, ed), CSRF: p.CSRF,
		Poster: pickImage(ed.Merged.Images, "poster", "logo", "fanart"), Fanart: pickImage(ed.Merged.Images, "fanart", "banner"), Jobs: jobs,
		Match:  s.matchData(r, store.Artist, ed.Entity.ID, p.CSRF),
		Delete: s.deleteData(r, store.Artist, &ed.Entity, p.CSRF)}
	p.Flash = matchFlash(r.URL.Query().Get("ok"))
	switch r.URL.Query().Get("ok") {
	case "created":
		p.Flash = "Manual artist created. Search for it in Lidarr's \"Add New\" to add it."
	case "linked":
		p.Flash = "Linked to MusicBrainz. Lidarr moves the artist to this ID on its next refresh of it."
	case "refresh":
		p.Flash = "Refresh queued for the artist and its albums. Covers and tracks appear as the jobs finish (see Jobs)."
	}
	s.render(w, http.StatusOK, "artist", p)
}

func (s *Server) renderDisco(w http.ResponseWriter, r *http.Request, artistID string) {
	ed, err := s.Svc.ArtistEditor(r.Context(), artistID)
	if err != nil {
		s.fragmentError(w, err)
		return
	}
	s.fragment(w, "discography", s.discoData(r, ed))
}

func (s *Server) handleAlbumHide(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	hidden := r.URL.Query().Get("hidden") == "1"
	if err := s.Svc.SetAlbumHidden(r.Context(), id, chi.URLParam(r, "album"), hidden); err != nil {
		s.fragmentError(w, err)
		return
	}
	if r.Header.Get("HX-Request") != "true" {
		redirect(w, r, "/artists/"+id)
		return
	}
	s.renderDisco(w, r, id)
}

func (s *Server) handleTypeFilters(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.Svc.SetTypeFilters(r.Context(), id, r.PostForm["primary"], r.PostForm["secondary"]); err != nil {
		s.fragmentError(w, err)
		return
	}
	if r.Header.Get("HX-Request") != "true" {
		redirect(w, r, "/artists/"+id)
		return
	}
	s.renderDisco(w, r, id)
}

func (s *Server) handleAlbumNew(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	tracks, err := service.ParseTrackLines(r.PostFormValue("tracks"))
	var albumID string
	if err == nil {
		albumID, err = s.Svc.CreateManualAlbum(r.Context(), id, service.ManualAlbum{
			Title: r.PostFormValue("title"), Type: r.PostFormValue("type"), ReleaseDate: r.PostFormValue("releaseDate"), Tracks: tracks})
	}
	if err != nil {
		if r.Header.Get("HX-Request") == "true" {
			s.fragmentError(w, err)
		} else {
			s.errorPage(w, r, err)
		}
		return
	}
	redirect(w, r, "/albums/"+albumID+"?ok=created")
}

func (s *Server) handleArtistLink(w http.ResponseWriter, r *http.Request) {
	newID, err := s.Svc.LinkArtist(r.Context(), chi.URLParam(r, "id"), extractID(r.PostFormValue("mbid")))
	if err != nil {
		if r.Header.Get("HX-Request") == "true" {
			s.fragmentError(w, err)
		} else {
			s.errorPage(w, r, err)
		}
		return
	}
	redirect(w, r, "/artists/"+newID+"?ok=linked")
}

func (s *Server) handleRefresh(t string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		if err := s.Svc.RefreshNow(r.Context(), t, id); err != nil {
			s.errorPage(w, r, err)
			return
		}
		redirect(w, r, "/"+t+"s/"+id+"?ok=refresh")
	}
}

func (s *Server) handleDelete(t string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		back := "/artists"
		if t == store.Album {
			if e, _ := s.Store.GetEntity(r.Context(), store.Album, strings.ToLower(id)); e != nil && e.ArtistID != "" {
				back = "/artists/" + e.ArtistID
			}
		}
		res, err := s.Svc.Delete(r.Context(), t, id, s.lidarrClient(r.Context()), r.PostFormValue("delete_files") == "on")
		if err != nil {
			s.errorPage(w, r, err)
			return
		}
		code := "deleted-" + t
		if res.Hidden {
			code = "hidden-album"
		}
		if res.InLidarr {
			code += "-lidarr"
		}
		redirect(w, r, back+"?ok="+code)
	}
}

// deleteData fills the "delete-entity" partial.
type deleteData struct {
	Action, What, Confirm, Button, Blocked, CSRF string
	Lidarr, InLibrary                            bool
}

func (s *Server) deleteData(r *http.Request, t string, e *store.Entity, csrf string) *deleteData {
	d := &deleteData{Action: "/" + t + "s/" + e.ID + "/delete", CSRF: csrf, InLibrary: e.InLibrary,
		Lidarr: s.lidarrClient(r.Context()) != nil}
	where := "in Tagarr"
	if d.Lidarr {
		where = "in Lidarr and Tagarr"
	}
	switch {
	case t == store.Artist:
		d.What = "Deletes this artist with all its albums, fetched data and your edits."
		d.Confirm, d.Button = "Delete this artist "+where+"?", "Delete artist"
	case e.Origin == ids.SourceManual:
		d.What = "Deletes this manual album."
		d.Confirm, d.Button = "Delete this album "+where+"?", "Delete album"
	default:
		d.What = "The album stays in " + service.ProviderLabel(e.Origin) + "'s album list, so it is hidden on the artist instead (Show brings it back)."
		d.Confirm, d.Button = "Delete this album "+where+"?", "Delete album"
		if e.ArtistID == "" {
			d.Blocked = "This album has no artist to hide it on."
		}
		return d
	}
	if !d.Lidarr && e.InLibrary {
		d.Blocked = "Lidarr has this " + t + ": connect Lidarr in Settings to delete it from here, or delete it in Lidarr first."
	}
	return d
}

func deleteFlash(code string) string {
	lidarr := strings.HasSuffix(code, "-lidarr")
	switch strings.TrimSuffix(code, "-lidarr") {
	case "deleted-artist":
		if lidarr {
			return "Artist deleted in Lidarr and in Tagarr."
		}
		return "Artist deleted in Tagarr (Lidarr didn't have it)."
	case "deleted-album":
		if lidarr {
			return "Album deleted in Lidarr and in Tagarr."
		}
		return "Album deleted in Tagarr (Lidarr didn't have it)."
	case "hidden-album":
		if lidarr {
			return "Album deleted in Lidarr and hidden here, so Lidarr doesn't get it back. Show it again to bring it back."
		}
		return "Album hidden (Lidarr didn't have it). Show it again to bring it back."
	}
	return ""
}

// ---------------------------------------------------------------- album editor

type trackRow struct {
	Index    int
	ID       string
	Number   string
	Title    string
	Duration string
	Medium   int
}

type releaseView struct {
	AlbumID string
	model.Release
	Rows       []trackRow
	Overridden bool
	CanReset   bool
	Error      string
	Saved      bool
	CSRF       string
}

type albumEditorData struct {
	Ed       *service.AlbumEdit
	Rows     []*fieldRow
	Releases []*releaseView
	CSRF     string
	Cover    string
	Jobs     []store.Job
	Match    *matchData
	Delete   *deleteData
}

func releaseViews(ed *service.AlbumEdit, csrf string) []*releaseView {
	var out []*releaseView
	for _, rel := range ed.Merged.Releases {
		v := &releaseView{AlbumID: ed.Entity.ID, Release: rel, Overridden: ed.Overridden[merge.FReleases],
			CanReset: ed.Overridden[merge.FReleases] && ed.HasRecords, CSRF: csrf}
		for i, t := range rel.Tracks {
			v.Rows = append(v.Rows, trackRow{Index: i, ID: t.ID, Number: t.Number, Title: t.Title,
				Duration: service.FormatDuration(t.DurationMs), Medium: t.MediumNumber})
		}
		n := len(v.Rows)
		// Hidden empty rows that "Add track" reveals one at a time.
		for i := 0; i < 10; i++ {
			v.Rows = append(v.Rows, trackRow{Index: n + i, Medium: 1})
		}
		out = append(out, v)
	}
	return out
}

func (s *Server) handleAlbumEditor(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if alias, _ := s.Store.ResolveAlias(r.Context(), store.Album, strings.ToLower(id)); alias != "" {
		redirect(w, r, "/albums/"+alias)
		return
	}
	ed, err := s.Svc.AlbumEditor(r.Context(), id)
	if err != nil {
		s.errorPage(w, r, err)
		return
	}
	title := ed.Merged.Title
	if title == "" {
		title = ed.Entity.ID
	}
	p := s.newPage(w, r, title, "artists", nil)
	jobs, _ := s.Store.OpenJobs(r.Context(), store.Album, ed.Entity.ID)
	p.Data = &albumEditorData{Ed: ed, Rows: albumRows(ed, p.CSRF), Releases: releaseViews(ed, p.CSRF), CSRF: p.CSRF,
		Cover: pickImage(ed.Merged.Images, "cover", "disc"), Jobs: jobs, Match: s.matchData(r, store.Album, ed.Entity.ID, p.CSRF),
		Delete: s.deleteData(r, store.Album, &ed.Entity, p.CSRF)}
	p.Flash = matchFlash(r.URL.Query().Get("ok"))
	switch r.URL.Query().Get("ok") {
	case "created":
		p.Flash = "Manual album created. Lidarr adds it on its next refresh of the artist."
	case "refresh":
		p.Flash = "Refresh queued."
	}
	s.render(w, http.StatusOK, "album", p)
}

// parseTrackRows reads the track table of one release. Rows are ordered by their "order" field, rows with an
// empty title or a ticked "remove" box are dropped.
func parseTrackRows(r *http.Request) ([]service.TrackInput, error) {
	if err := r.ParseForm(); err != nil {
		return nil, err
	}
	f := r.PostForm
	remove := map[string]bool{}
	for _, x := range f["remove"] {
		remove[x] = true
	}
	type row struct {
		order float64
		idx   int
		in    service.TrackInput
	}
	var rows []row
	for i, title := range f["title"] {
		idx := fmt.Sprint(i)
		if i < len(f["index"]) {
			idx = f["index"][i]
		}
		if strings.TrimSpace(title) == "" || remove[idx] {
			continue
		}
		get := func(k string) string {
			if i < len(f[k]) {
				return strings.TrimSpace(f[k][i])
			}
			return ""
		}
		dur, err := service.ParseDuration(get("duration"))
		if err != nil {
			return nil, fmt.Errorf("%w: track %q: %v", service.ErrInvalid, title, err)
		}
		medium, _ := strconv.Atoi(get("medium"))
		order, err := strconv.ParseFloat(get("order"), 64)
		if err != nil {
			order = float64(i + 1)
		}
		rows = append(rows, row{order: order, idx: i, in: service.TrackInput{ID: get("id"), Title: title, DurationMs: dur,
			MediumNumber: medium, Number: get("number")}})
	}
	sort.SliceStable(rows, func(a, b int) bool {
		if rows[a].in.MediumNumber != rows[b].in.MediumNumber {
			return rows[a].in.MediumNumber < rows[b].in.MediumNumber
		}
		return rows[a].order < rows[b].order
	})
	out := make([]service.TrackInput, len(rows))
	for i, x := range rows {
		out[i] = x.in
	}
	return out, nil
}

func (s *Server) releaseFragment(w http.ResponseWriter, r *http.Request, albumID, releaseID string, saveErr error) {
	ed, err := s.Svc.AlbumEditor(r.Context(), albumID)
	if err != nil {
		s.fragmentError(w, err)
		return
	}
	for _, v := range releaseViews(ed, currentUser(r).Session.CSRF) {
		if strings.EqualFold(v.ID, releaseID) {
			if saveErr != nil {
				_, v.Error = userError(saveErr)
			} else {
				v.Saved = true
			}
			s.fragment(w, "release", v)
			return
		}
	}
	s.fragmentError(w, fmt.Errorf("%w: release %s", service.ErrNotFound, releaseID))
}

func (s *Server) handleTracksSave(w http.ResponseWriter, r *http.Request) {
	albumID, releaseID := chi.URLParam(r, "id"), chi.URLParam(r, "release")
	rows, err := parseTrackRows(r)
	if err == nil {
		err = s.Svc.SetReleaseTracks(r.Context(), albumID, releaseID, rows, r.PostFormValue("all_releases") == "on")
	}
	if r.Header.Get("HX-Request") != "true" {
		if err != nil {
			s.errorPage(w, r, err)
			return
		}
		redirect(w, r, "/albums/"+albumID)
		return
	}
	s.releaseFragment(w, r, albumID, releaseID, err)
}

func (s *Server) handleTracksReset(w http.ResponseWriter, r *http.Request) {
	albumID := chi.URLParam(r, "id")
	if err := s.Svc.ResetOverride(r.Context(), store.Album, albumID, merge.FReleases); err != nil {
		s.errorPage(w, r, err)
		return
	}
	redirect(w, r, "/albums/"+albumID)
}

// mbURL links an ID to musicbrainz.org (only for real MBIDs).
func mbURL(t, id string) string {
	if ids.ValidateMBID(id) != nil {
		return ""
	}
	if t == store.Album {
		t = "release-group"
	}
	return "https://musicbrainz.org/" + t + "/" + url.PathEscape(id)
}

// ---------------------------------------------------------------- provider matches

func matchFlash(code string) string {
	if f := deleteFlash(code); f != "" {
		return f
	}
	switch code {
	case "matched":
		return "Linked. The provider's data is fetched in the background; refresh this page in a moment."
	case "unmatched":
		return "Unlinked. Tagarr won't match that provider ID to this again."
	case "rematch":
		return "Searching again in the background (see Jobs)."
	}
	return ""
}

func (s *Server) handleMatchSet(t string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		if err := s.Svc.SetMatch(r.Context(), t, id, chi.URLParam(r, "provider"), r.PostFormValue("pid")); err != nil {
			s.errorPage(w, r, err)
			return
		}
		redirect(w, r, "/"+t+"s/"+id+"?ok=matched")
	}
}

func (s *Server) handleMatchUnlink(t string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		if err := s.Svc.Unmatch(r.Context(), t, id, chi.URLParam(r, "provider")); err != nil {
			s.errorPage(w, r, err)
			return
		}
		redirect(w, r, "/"+t+"s/"+id+"?ok=unmatched")
	}
}

func (s *Server) handleRematch(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if err := s.Svc.RematchArtist(r.Context(), id, chi.URLParam(r, "provider")); err != nil {
		s.errorPage(w, r, err)
		return
	}
	redirect(w, r, "/artists/"+id+"?ok=rematch")
}
