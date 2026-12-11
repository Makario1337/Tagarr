package server

import (
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"tagarr/internal/sources"
	"tagarr/internal/store"
)

func lookupDef(name string) (sources.Definition, bool) { return sources.Lookup(name) }

// sourceCard is one provider on the Sources page.
type sourceCard struct {
	Def       sources.Definition
	Cfg       store.ProviderConfig
	Status    sources.Status
	SecretSet map[string]bool   // secret fields with a stored value (the value itself never reaches the browser)
	Values    map[string]string // non-secret field values
	First     bool
	Last      bool
	CSRF      string
	Error     string
	Saved     bool
}

type sourcesData struct {
	Cards []*sourceCard
	CSRF  string
}

func (s *Server) sourceCards(csrf string) []*sourceCard {
	cfgs := s.Opts.Sources.Configs()
	var out []*sourceCard
	for i, c := range cfgs {
		def, ok := sources.Lookup(c.Name)
		if !ok {
			continue
		}
		card := &sourceCard{Def: def, Cfg: c, Status: s.Opts.Sources.Status(c.Name), SecretSet: map[string]bool{},
			Values: map[string]string{}, First: i == 0, Last: i == len(cfgs)-1, CSRF: csrf}
		for _, f := range def.Fields {
			if f.Secret {
				card.SecretSet[f.Key] = c.Settings[f.Key] != ""
			} else {
				card.Values[f.Key] = c.Settings[f.Key]
			}
		}
		out = append(out, card)
	}
	return out
}

func (s *Server) handleSources(w http.ResponseWriter, r *http.Request) {
	p := s.newPage(w, r, "Sources", "sources", nil)
	p.Data = &sourcesData{Cards: s.sourceCards(p.CSRF), CSRF: p.CSRF}
	s.render(w, http.StatusOK, "sources", p)
}

// parseSourceForm reads a provider form on top of the stored configuration. Empty secret fields keep the
// stored value unless "clear_<key>" is ticked.
func parseSourceForm(r *http.Request, stored store.ProviderConfig, def sources.Definition) (store.ProviderConfig, error) {
	c := stored
	c.Settings = map[string]string{}
	for k, v := range stored.Settings {
		c.Settings[k] = v
	}
	c.Enabled = r.PostFormValue("enabled") == "on"
	rate, err := strconv.Atoi(strings.TrimSpace(r.PostFormValue("rate_limit_ms")))
	if err != nil {
		return c, errors.New("the rate limit must be a whole number of milliseconds")
	}
	c.RateLimitMs = rate
	ttlH, err := strconv.ParseFloat(strings.TrimSpace(r.PostFormValue("cache_ttl_hours")), 64)
	if err != nil || math.IsNaN(ttlH) || math.IsInf(ttlH, 0) || ttlH > 1e6 {
		return c, errors.New("the cache TTL must be a number of hours")
	}
	c.CacheTTLSec = int(math.Round(ttlH * 3600))
	for _, f := range def.Fields {
		v := strings.TrimSpace(r.PostFormValue(f.Key))
		switch {
		case !f.Secret:
			c.Settings[f.Key] = v
		case r.PostFormValue("clear_"+f.Key) == "on":
			c.Settings[f.Key] = ""
		case v != "":
			c.Settings[f.Key] = v
		}
	}
	return c, nil
}

func (s *Server) sourceFromRequest(w http.ResponseWriter, r *http.Request) (store.ProviderConfig, sources.Definition, bool) {
	name := chi.URLParam(r, "name")
	def, ok := sources.Lookup(name)
	stored, ok2 := s.Opts.Sources.Config(name)
	if !ok || !ok2 {
		http.Error(w, "unknown provider", http.StatusNotFound)
		return store.ProviderConfig{}, def, false
	}
	return stored, def, true
}

func (s *Server) cardFor(r *http.Request, name string) *sourceCard {
	csrf := ""
	if cur := currentUser(r); cur != nil {
		csrf = cur.Session.CSRF
	}
	for _, c := range s.sourceCards(csrf) {
		if c.Def.Name == name {
			return c
		}
	}
	return nil
}

func (s *Server) handleSourceSave(w http.ResponseWriter, r *http.Request) {
	stored, def, ok := s.sourceFromRequest(w, r)
	if !ok {
		return
	}
	c, err := parseSourceForm(r, stored, def)
	if err == nil {
		err = s.Opts.Sources.Save(r.Context(), c)
	}
	if r.Header.Get("HX-Request") != "true" {
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
			return
		}
		redirect(w, r, "/sources")
		return
	}
	card := s.cardFor(r, def.Name)
	if err != nil {
		card.Error = err.Error()
		// Show what the user typed (except secrets), not the stored values.
		card.Cfg.Enabled, card.Cfg.RateLimitMs, card.Cfg.CacheTTLSec = c.Enabled, c.RateLimitMs, c.CacheTTLSec
		for _, f := range def.Fields {
			if !f.Secret {
				card.Values[f.Key] = c.Settings[f.Key]
			}
		}
	} else {
		card.Saved = true
	}
	s.fragment(w, "source-card", card)
}

func (s *Server) handleSourceTest(w http.ResponseWriter, r *http.Request) {
	stored, def, ok := s.sourceFromRequest(w, r)
	if !ok {
		return
	}
	c, err := parseSourceForm(r, stored, def)
	if err == nil {
		err = s.Opts.Sources.Test(r.Context(), c)
	}
	res := struct {
		OK  bool
		Msg string
	}{OK: err == nil, Msg: "Connection works."}
	if err != nil {
		res.Msg = err.Error()
	}
	s.fragment(w, "test-result", res)
}

// handleSourceMove moves a provider one step up or down (keyboard-friendly alternative to drag and drop).
func (s *Server) handleSourceMove(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	var names []string
	for _, c := range s.Opts.Sources.Configs() {
		names = append(names, c.Name)
	}
	idx := -1
	for i, n := range names {
		if n == name {
			idx = i
		}
	}
	if idx < 0 {
		http.Error(w, "unknown provider", http.StatusNotFound)
		return
	}
	switch j := idx + map[string]int{"up": -1, "down": 1}[r.URL.Query().Get("dir")]; {
	case j != idx && j >= 0 && j < len(names):
		names[idx], names[j] = names[j], names[idx]
		if err := s.Opts.Sources.Reorder(r.Context(), names); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	if r.Header.Get("HX-Request") != "true" {
		redirect(w, r, "/sources")
		return
	}
	csrf := currentUser(r).Session.CSRF
	s.fragment(w, "source-list", &sourcesData{Cards: s.sourceCards(csrf), CSRF: csrf})
}

// handleSourcesOrder stores the order after a drag and drop (form values "names", in order).
func (s *Server) handleSourcesOrder(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.Opts.Sources.Reorder(r.Context(), r.PostForm["names"]); err != nil {
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	csrf := currentUser(r).Session.CSRF
	s.fragment(w, "source-list", &sourcesData{Cards: s.sourceCards(csrf), CSRF: csrf})
}
