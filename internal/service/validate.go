package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"tagarr/internal/ids"
	"tagarr/internal/lidarr"
	"tagarr/internal/merge"
	"tagarr/internal/model"
	"tagarr/internal/providers"
	"tagarr/internal/store"
)

// ErrInvalid wraps validation errors (shown to the user as-is).
var ErrInvalid = errors.New("invalid value")

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

// ArtistStatuses are the values Lidarr knows.
var ArtistStatuses = []string{"active", "ended"}

// ArtistTypes offered in the editor (free text is allowed, these are suggestions).
var ArtistTypes = []string{"Person", "Group", "Orchestra", "Choir", "Character", "Other"}

func canonical(v string, allowed []string) (string, bool) {
	for _, a := range allowed {
		if strings.EqualFold(strings.TrimSpace(v), a) {
			return a, true
		}
	}
	return "", false
}

var dateRe = regexp.MustCompile(`^(\d{4})(?:-(\d{1,2}))?(?:-(\d{1,2}))?$`)

// NormalizeDate accepts YYYY, YYYY-MM or YYYY-MM-DD (or "") and returns YYYY-MM-DD (or ""): the contract only
// allows full dates or null.
func NormalizeDate(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	m := dateRe.FindStringSubmatch(s)
	if m == nil {
		return "", invalid("date %q: use YYYY, YYYY-MM or YYYY-MM-DD", s)
	}
	mo, d := m[2], m[3]
	if mo == "" {
		mo = "1"
	}
	if d == "" {
		d = "1"
	}
	t, err := time.Parse("2006-1-2", m[1]+"-"+mo+"-"+d)
	if err != nil {
		return "", invalid("date %q does not exist", s)
	}
	return t.Format("2006-01-02"), nil
}

// HTTPURL accepts absolute http(s) URLs only (no javascript:, data: ... — Lidarr renders links and images).
// The URL is only checked syntactically, never fetched.
func HTTPURL(s string) (string, error) {
	s = strings.TrimSpace(s)
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || strings.ContainsAny(s, " \t\r\n\"<>") {
		return "", invalid("%q is not an http(s) URL", s)
	}
	if len(s) > 2000 {
		return "", invalid("URL too long")
	}
	return s, nil
}

func cleanList(in []string, maxItems, maxLen int, what string) ([]string, error) {
	out := []string{}
	seen := map[string]bool{}
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v == "" || seen[strings.ToLower(v)] {
			continue
		}
		if len(v) > maxLen {
			return nil, invalid("%s %q is too long", what, v)
		}
		seen[strings.ToLower(v)] = true
		out = append(out, v)
	}
	if len(out) > maxItems {
		return nil, invalid("too many %ss (max %d)", what, maxItems)
	}
	return out, nil
}

func cleanText(s string, max int, what string, required bool) (string, error) {
	s = strings.TrimSpace(s)
	if required && s == "" {
		return "", invalid("%s can't be empty", what)
	}
	if len(s) > max {
		return "", invalid("%s is too long (max %d characters)", what, max)
	}
	if strings.ContainsAny(s, "\x00") {
		return "", invalid("%s contains invalid characters", what)
	}
	return s, nil
}

func fieldAllowed(t, field string) bool {
	list := merge.ArtistFields
	if t == store.Album {
		list = merge.AlbumFields
	}
	for _, f := range list {
		if f == field {
			return true
		}
	}
	return false
}

// NormalizeOverride validates an override value for an entity type and returns its canonical JSON.
func NormalizeOverride(t, field string, raw json.RawMessage) (json.RawMessage, error) {
	if !fieldAllowed(t, field) {
		return nil, invalid("%s has no field %q", t, field)
	}
	str := func() (string, error) {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return "", invalid("%s must be a string", field)
		}
		return s, nil
	}
	strs := func() ([]string, error) {
		var l []string
		if err := json.Unmarshal(raw, &l); err != nil {
			return nil, invalid("%s must be a list of strings", field)
		}
		return l, nil
	}
	var v any
	switch field {
	case merge.FName, merge.FTitle:
		s, err := str()
		if err == nil {
			v, err = cleanText(s, 500, field, true)
		}
		if err != nil {
			return nil, err
		}
	case merge.FSortName, merge.FDisambiguation:
		s, err := str()
		if err == nil {
			v, err = cleanText(s, 500, field, false)
		}
		if err != nil {
			return nil, err
		}
	case merge.FOverview:
		s, err := str()
		if err == nil {
			v, err = cleanText(s, 20000, field, false)
		}
		if err != nil {
			return nil, err
		}
	case merge.FType:
		s, err := str()
		if err != nil {
			return nil, err
		}
		if t == store.Album {
			c, ok := canonical(s, lidarr.PrimaryTypes)
			if !ok {
				return nil, invalid("album type must be one of %s", strings.Join(lidarr.PrimaryTypes, ", "))
			}
			v = c
		} else {
			if c, ok := canonical(s, ArtistTypes); ok {
				s = c
			}
			if v, err = cleanText(s, 50, "type", false); err != nil {
				return nil, err
			}
		}
	case merge.FStatus:
		s, err := str()
		if err != nil {
			return nil, err
		}
		c, ok := canonical(s, ArtistStatuses)
		if !ok {
			return nil, invalid("status must be active or ended")
		}
		v = c
	case merge.FReleaseDate:
		s, err := str()
		if err == nil {
			v, err = NormalizeDate(s)
		}
		if err != nil {
			return nil, err
		}
	case merge.FAliases, merge.FGenres:
		l, err := strs()
		if err == nil {
			v, err = cleanList(l, 200, 200, strings.TrimSuffix(field, "es"))
		}
		if err != nil {
			return nil, err
		}
	case merge.FSecondaryTypes, merge.FExcludeSecondary, merge.FExcludePrimary:
		l, err := strs()
		if err != nil {
			return nil, err
		}
		allowed := lidarr.SecondaryTypes
		switch field {
		case merge.FExcludePrimary:
			allowed = lidarr.PrimaryTypes
		case merge.FExcludeSecondary:
			allowed = append([]string{"Studio"}, lidarr.SecondaryTypes...)
		}
		out := []string{}
		for _, x := range l {
			c, ok := canonical(x, allowed)
			if !ok {
				return nil, invalid("unknown type %q (allowed: %s)", x, strings.Join(allowed, ", "))
			}
			out = providers.AppendUnique(out, c)
		}
		v = out
	case merge.FHiddenAlbums:
		l, err := strs()
		if err != nil {
			return nil, err
		}
		out := []string{}
		for _, x := range l {
			id, err := ids.Normalize(x)
			if err != nil {
				return nil, invalid("album ID %q: %v", x, err)
			}
			out = providers.AppendUnique(out, id)
		}
		v = out
	case merge.FLinks:
		var l []model.Link
		if err := json.Unmarshal(raw, &l); err != nil {
			return nil, invalid("links must be a list of {type, url}")
		}
		out := []model.Link{}
		for _, x := range l {
			u, err := HTTPURL(x.URL)
			if err != nil {
				return nil, err
			}
			typ := strings.TrimSpace(x.Type)
			if typ == "" {
				typ = providers.LinkLabel(u)
			}
			if len(typ) > 50 {
				return nil, invalid("link type too long")
			}
			out = append(out, model.Link{Type: typ, URL: u})
		}
		if len(out) > 100 {
			return nil, invalid("too many links")
		}
		v = out
	case merge.FImages:
		var l []model.Image
		if err := json.Unmarshal(raw, &l); err != nil {
			return nil, invalid("images must be a list of {type, url}")
		}
		out := []model.Image{}
		for _, x := range l {
			typ, ok := canonical(x.Type, model.ImageTypes)
			if !ok {
				return nil, invalid("image type must be one of %s", strings.Join(model.ImageTypes, ", "))
			}
			u, err := HTTPURL(x.URL)
			if err != nil {
				return nil, err
			}
			src := x.Source
			if src == "" {
				src = "manual"
			}
			out = append(out, model.Image{Type: typ, URL: u, Source: src})
		}
		if len(out) > 50 {
			return nil, invalid("too many images")
		}
		v = out
	case merge.FReleases:
		var rels []model.Release
		if err := json.Unmarshal(raw, &rels); err != nil {
			return nil, invalid("releases: %v", err)
		}
		if err := normalizeReleases(rels); err != nil {
			return nil, err
		}
		v = rels
	default:
		return nil, invalid("field %q can't be edited", field)
	}
	return json.Marshal(v)
}

// normalizeReleases checks a track list override and renumbers tracks per medium.
func normalizeReleases(rels []model.Release) error {
	if len(rels) > 100 {
		return invalid("too many releases")
	}
	seen := map[string]bool{}
	for ri := range rels {
		r := &rels[ri]
		id, err := ids.Normalize(r.ID)
		if err != nil {
			return invalid("release ID %q: %v", r.ID, err)
		}
		r.ID = id
		if seen[id] {
			return invalid("duplicate release ID %s", id)
		}
		seen[id] = true
		if r.Title, err = cleanText(r.Title, 500, "release title", true); err != nil {
			return err
		}
		if r.Status == "" {
			r.Status = "Official"
		}
		if c, ok := canonical(r.Status, lidarr.ReleaseStatuses); ok {
			r.Status = c
		} else {
			return invalid("release status must be one of %s", strings.Join(lidarr.ReleaseStatuses, ", "))
		}
		if r.ReleaseDate, err = NormalizeDate(r.ReleaseDate); err != nil {
			return err
		}
		if len(r.Tracks) > 1000 {
			return invalid("too many tracks")
		}
		pos := map[int]int{}
		media := map[int]bool{}
		for _, m := range r.Media {
			media[m.Position] = true
		}
		for ti := range r.Tracks {
			tr := &r.Tracks[ti]
			if tr.ID, err = ids.Normalize(tr.ID); err != nil {
				return invalid("track ID: %v", err)
			}
			if tr.RecordingID, err = ids.Normalize(tr.RecordingID); err != nil {
				return invalid("recording ID: %v", err)
			}
			if seen[tr.ID] {
				return invalid("duplicate track ID %s", tr.ID)
			}
			seen[tr.ID] = true
			if tr.Title, err = cleanText(tr.Title, 500, "track title", true); err != nil {
				return err
			}
			if tr.ArtistID == "" {
				return invalid("track %q has no artist", tr.Title)
			}
			if tr.DurationMs < 0 || tr.DurationMs > 24*3600*1000 {
				return invalid("track %q: bad duration", tr.Title)
			}
			if tr.MediumNumber < 1 {
				tr.MediumNumber = 1
			}
			pos[tr.MediumNumber]++
			tr.Position = pos[tr.MediumNumber]
			if _, err := strconv.Atoi(tr.Number); err != nil && strings.TrimSpace(tr.Number) != "" {
				tr.Number = strings.TrimSpace(tr.Number) // keep vinyl-style numbers such as "A1"
			} else {
				tr.Number = strconv.Itoa(tr.Position)
			}
			if !media[tr.MediumNumber] {
				media[tr.MediumNumber] = true
				r.Media = append(r.Media, model.Medium{Position: tr.MediumNumber, Format: "Digital Media"})
			}
		}
		sortStable(r.Media, func(a, b model.Medium) bool { return a.Position < b.Position })
	}
	return nil
}
