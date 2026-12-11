// Package match pairs albums and artists of a secondary provider (Deezer, Spotify, Discogs ...) with the entities of
// the entity's origin provider (usually MusicBrainz).
//
// Evidence, strongest first:
//  1. A link curated in MusicBrainz (url-rels pointing at the provider's album/artist page). It wins outright,
//     whatever the titles say.
//  2. A fuzzy score from title, year, track count and type. Biased towards precision: titles must agree closely,
//     and an item whose two best candidates score the same is left unmatched.
//
// A match only lets the secondary provider add descriptive data (cover, overview, genres ...); it never changes
// the album list, titles or IDs that Lidarr is served, so a wrong fuzzy match costs a picture, not a library.
package match

import (
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// Methods recorded with a link.
const (
	MethodMusicBrainz = "musicbrainz" // linked in MusicBrainz
	MethodAuto        = "auto"        // fuzzy match
	MethodManual      = "manual"      // set by the user
	MethodName        = "name"        // artist matched by its (unique) name
)

// Candidate is an album of the origin provider's discography.
type Candidate struct {
	ID         string
	Title      string
	Date       string // YYYY-MM-DD, YYYY or ""
	Type       string // Album, EP, Single, Broadcast, Other
	Secondary  []string
	TrackCount int // 0 = unknown
	// Refs are provider IDs MusicBrainz links to this album, per provider key (see AlbumSummary.Refs).
	Refs map[string][]string
}

// Item is an album of the secondary provider.
type Item struct {
	ProviderID string
	Title      string
	Date       string
	Type       string
	Secondary  []string
	TrackCount int
	// RefKeys are the Refs keys that may hold this item's ID (e.g. "discogs-master" for a Discogs master).
	RefKeys []string
	// RefID is the item's ID as MusicBrainz writes it in Refs, when it differs from ProviderID (Discogs "m5542"
	// is "5542" there).
	RefID string
}

// Result is a match of one item.
type Result struct {
	ProviderID  string
	CandidateID string
	Method      string
	Score       float64 // 0..1
	// Primary: the best item for this candidate. A candidate gets one primary item per provider (the one Tagarr
	// links and fetches); other items matching the same candidate are usually other editions.
	Primary bool
}

// Decision is a user's choice that overrides matching.
type Decision struct {
	ProviderID  string
	CandidateID string // forced match; with Reject: the pair that must not match ("" = the item never matches)
	Reject      bool
}

// Thresholds of the fuzzy pass.
const (
	MinTitle = 0.88 // title similarity needed at all
	MinScore = 0.80 // overall score needed
	tieGap   = 0.02 // the best candidate must beat the second by this much
)

// Albums matches items against candidates. Decisions win over everything; then MusicBrainz links; then fuzzy
// scores. Unmatched items are returned in input order.
func Albums(cands []Candidate, items []Item, decisions []Decision) (matched []Result, unmatched []Item) {
	byID := map[string]*Candidate{}
	for i := range cands {
		byID[cands[i].ID] = &cands[i]
	}
	forced := map[string]string{}
	rejectAll := map[string]bool{}
	rejected := map[[2]string]bool{}
	for _, d := range decisions {
		switch {
		case d.Reject && d.CandidateID == "":
			rejectAll[d.ProviderID] = true
		case d.Reject:
			rejected[[2]string{d.ProviderID, d.CandidateID}] = true
		default:
			forced[d.ProviderID] = d.CandidateID
		}
	}
	// Index MusicBrainz links: provider ID → candidates that link to it.
	refIndex := map[string][]*Candidate{}
	for i := range cands {
		for key, list := range cands[i].Refs {
			for _, pid := range list {
				k := key + "\x00" + pid
				refIndex[k] = append(refIndex[k], &cands[i])
			}
		}
	}

	var out []Result
	for _, it := range items {
		if rejectAll[it.ProviderID] {
			unmatched = append(unmatched, it)
			continue
		}
		if cid, ok := forced[it.ProviderID]; ok && byID[cid] != nil {
			out = append(out, Result{ProviderID: it.ProviderID, CandidateID: cid, Method: MethodManual, Score: 1})
			continue
		}
		// MusicBrainz links.
		var linked []*Candidate
		refID := it.RefID
		if refID == "" {
			refID = it.ProviderID
		}
		for _, key := range it.RefKeys {
			for _, c := range refIndex[key+"\x00"+refID] {
				if !rejected[[2]string{it.ProviderID, c.ID}] && !containsCand(linked, c) {
					linked = append(linked, c)
				}
			}
		}
		if len(linked) > 0 {
			best, bestScore := linked[0], -1.0
			for _, c := range linked { // several release groups link the same page (rare): take the closest
				if s, _ := Score(*c, it); s > bestScore {
					best, bestScore = c, s
				}
			}
			out = append(out, Result{ProviderID: it.ProviderID, CandidateID: best.ID, Method: MethodMusicBrainz, Score: 1})
			continue
		}
		// Fuzzy.
		type scored struct {
			c *Candidate
			s float64
		}
		var top []scored
		for i := range cands {
			c := &cands[i]
			if rejected[[2]string{it.ProviderID, c.ID}] {
				continue
			}
			s, ok := Score(*c, it)
			if ok && s >= MinScore {
				top = append(top, scored{c, s})
			}
		}
		sort.SliceStable(top, func(a, b int) bool { return top[a].s > top[b].s })
		if len(top) == 0 || (len(top) > 1 && top[0].s-top[1].s < tieGap) {
			unmatched = append(unmatched, it)
			continue
		}
		out = append(out, Result{ProviderID: it.ProviderID, CandidateID: top[0].c.ID, Method: MethodAuto, Score: round(top[0].s)})
	}

	// One primary item per candidate: manual > MusicBrainz link > score; ties: the plainer title (no qualifiers).
	rank := map[string]int{MethodManual: 3, MethodMusicBrainz: 2, MethodAuto: 1}
	itemByID := map[string]Item{}
	for _, it := range items {
		itemByID[it.ProviderID] = it
	}
	best := map[string]int{}
	for i, r := range out {
		j, ok := best[r.CandidateID]
		if !ok {
			best[r.CandidateID] = i
			continue
		}
		o := out[j]
		better := rank[r.Method] > rank[o.Method] ||
			(rank[r.Method] == rank[o.Method] && r.Score > o.Score) ||
			(rank[r.Method] == rank[o.Method] && r.Score == o.Score &&
				len(itemByID[r.ProviderID].Title) < len(itemByID[o.ProviderID].Title))
		if better {
			best[r.CandidateID] = i
		}
	}
	for _, i := range best {
		out[i].Primary = true
	}
	return out, unmatched
}

func containsCand(l []*Candidate, c *Candidate) bool {
	for _, x := range l {
		if x == c {
			return true
		}
	}
	return false
}

func round(f float64) float64 { return math.Round(f*1000) / 1000 }

// Score rates how well an item fits a candidate (0..1). ok is false when the titles disagree too much to match at
// all. Missing years or track counts don't count against a match: their weight is spread over the rest.
func Score(c Candidate, it Item) (float64, bool) {
	ts := TitleSimilarity(c.Title, it.Title)
	if ts < MinTitle {
		return ts, false
	}
	type part struct{ w, v float64 }
	parts := []part{{0.6, ts}}
	cy, iy := year(c.Date), year(it.Date)
	if cy > 0 && iy > 0 {
		v := 0.0
		switch d := abs(cy - iy); {
		case d == 0:
			v = 1
		case d == 1:
			v = 0.7
		case d <= 3:
			v = 0.3 // remasters and late digital releases often carry a later date
		}
		parts = append(parts, part{0.15, v})
	}
	if c.TrackCount > 0 && it.TrackCount > 0 {
		a, b := float64(c.TrackCount), float64(it.TrackCount)
		v := 1 - math.Abs(a-b)/math.Max(a, b)
		parts = append(parts, part{0.15, v})
	}
	if c.Type != "" && it.Type != "" {
		v := 0.0
		if strings.EqualFold(c.Type, it.Type) {
			v = 1
		} else if isShort(c.Type) == isShort(it.Type) {
			v = 0.5 // EP vs single are often confused between services
		}
		if hasCompilation(c.Secondary) != hasCompilation(it.Secondary) {
			v *= 0.5
		}
		parts = append(parts, part{0.10, v})
	}
	total := func(ps []part) float64 {
		var sum, w float64
		for _, p := range ps {
			sum += p.w * p.v
			w += p.w
		}
		return sum / w
	}
	s := total(parts)
	if hasQualifier(c.Title) || hasQualifier(it.Title) {
		// A deluxe or remastered edition is expected to be later and longer: judge it on title and type alone.
		var keep []part
		keep = append(keep, parts[0])
		if c.Type != "" && it.Type != "" {
			keep = append(keep, parts[len(parts)-1])
		}
		s = max(s, total(keep))
	}
	return s, true
}

// hasQualifier reports whether NormalizeTitle drops an edition qualifier from s.
func hasQualifier(s string) bool { return NormalizeTitle(s) != foldText(s) }

func isShort(t string) bool {
	t = strings.ToLower(t)
	return t == "single" || t == "ep"
}

func hasCompilation(s []string) bool {
	for _, x := range s {
		if strings.EqualFold(x, "Compilation") {
			return true
		}
	}
	return false
}

func abs(i int) int {
	if i < 0 {
		return -i
	}
	return i
}

func year(d string) int {
	if len(d) < 4 {
		return 0
	}
	y := 0
	for _, r := range d[:4] {
		if r < '0' || r > '9' {
			return 0
		}
		y = y*10 + int(r-'0')
	}
	return y
}

// qualifier matches edition/format words that services append to titles. Only bracketed or dash-suffixed
// qualifiers are removed, never words of the title itself ("OK Computer OKNOTOK 1997 2017" keeps its words).
var qualifierWords = `(deluxe|expanded|anniversary|remaster(ed)?|edition|version|bonus|reissue|special|collector'?s|` +
	`legacy|super|single|ep|live|mono|stereo|explicit|clean|radio edit|\d{4}|\d+(th|st|nd|rd))`
var (
	reBracket = regexp.MustCompile(`\s*[\(\[]([^\)\]]*)[\)\]]`)
	reDash    = regexp.MustCompile(`\s+[-–—]\s+([^-–—]+)$`)
	reQual    = regexp.MustCompile(`(?i)\b` + qualifierWords + `\b`)
)

// NormalizeTitle lowercases, folds accents and punctuation, and drops edition qualifiers in brackets or after a
// dash ("Dummy (Deluxe Edition)" → "dummy", "Third - Single" → "third").
func NormalizeTitle(s string) string {
	s = reBracket.ReplaceAllStringFunc(s, func(m string) string {
		inner := reBracket.FindStringSubmatch(m)[1]
		if reQual.MatchString(inner) {
			return ""
		}
		return m
	})
	if m := reDash.FindStringSubmatch(s); m != nil && reQual.MatchString(m[1]) {
		s = s[:len(s)-len(m[0])]
	}
	return foldText(s)
}

// NormalizeName folds an artist name for comparisons ("The Beatles" = "Beatles, The" = "beatles").
func NormalizeName(s string) string {
	f := foldText(s)
	f = strings.TrimPrefix(f, "the ")
	f = strings.TrimSuffix(f, " the")
	return f
}

var ligatures = strings.NewReplacer("æ", "ae", "œ", "oe", "ø", "o", "ß", "ss", "ł", "l", "đ", "d", "þ", "th", "ð", "d", "&", " and ")

// FoldTitle folds case, accents and punctuation but keeps every word ("S.U.L." = "s u l"); unlike NormalizeTitle it
// keeps edition qualifiers, so "Dummy" and "Dummy (Live)" stay different.
func FoldTitle(s string) string { return foldText(s) }

func foldText(s string) string {
	s = ligatures.Replace(strings.ToLower(s))
	var b strings.Builder
	space := true
	for _, r := range norm.NFKD.String(s) {
		switch {
		case unicode.Is(unicode.Mn, r):
			continue // combining accents
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			space = false
		default:
			if !space {
				b.WriteByte(' ')
				space = true
			}
		}
	}
	return strings.TrimSpace(b.String())
}

// TitleSimilarity compares two titles after normalization: 1 for equal, otherwise the Dice coefficient of their
// character bigrams.
func TitleSimilarity(a, b string) float64 {
	na, nb := NormalizeTitle(a), NormalizeTitle(b)
	if na == "" || nb == "" {
		if foldText(a) == foldText(b) {
			return 1
		}
		return 0
	}
	if na == nb {
		return 1
	}
	return dice(na, nb)
}

// NameSimilarity is TitleSimilarity for artist names.
func NameSimilarity(a, b string) float64 {
	na, nb := NormalizeName(a), NormalizeName(b)
	if na == nb {
		return 1
	}
	return dice(na, nb)
}

func dice(a, b string) float64 {
	ga, gb := bigrams(a), bigrams(b)
	if len(ga) == 0 || len(gb) == 0 {
		return 0
	}
	n := 0
	for g, ca := range ga {
		if cb, ok := gb[g]; ok {
			n += min(ca, cb)
		}
	}
	total := 0
	for _, c := range ga {
		total += c
	}
	for _, c := range gb {
		total += c
	}
	return 2 * float64(n) / float64(total)
}

func bigrams(s string) map[string]int {
	r := []rune(s)
	out := map[string]int{}
	for i := 0; i+1 < len(r); i++ {
		out[string(r[i:i+2])]++
	}
	return out
}

// ArtistCandidate is a secondary provider's search hit for an artist.
type ArtistCandidate struct {
	ProviderID string
	Name       string
	// Albums are the hit's album titles, if fetched (used to tell artists with the same name apart).
	Albums []string
}

// Artist picks the provider artist for an origin artist by name. Exactly one hit with the same (normalized) name
// matches; several are told apart by how many album titles they share with the origin discography (at least two,
// and clearly more than the runner-up). Returns "" when unsure.
func Artist(name string, albums []string, hits []ArtistCandidate) (providerID string, score float64) {
	var same []ArtistCandidate
	for _, h := range hits {
		if NormalizeName(h.Name) == NormalizeName(name) {
			same = append(same, h)
		}
	}
	switch len(same) {
	case 0:
		return "", 0
	case 1:
		if len(albums) == 0 || len(same[0].Albums) == 0 || overlap(albums, same[0].Albums) > 0 {
			return same[0].ProviderID, 0.9
		}
		return "", 0 // same name, but nothing in common: probably another artist
	}
	bestID, best, second := "", 0, 0
	for _, h := range same {
		n := overlap(albums, h.Albums)
		if n > best {
			bestID, second, best = h.ProviderID, best, n
		} else if n > second {
			second = n
		}
	}
	if best >= 2 && best > second {
		return bestID, 0.85
	}
	return "", 0
}

func overlap(a, b []string) int {
	set := map[string]bool{}
	for _, t := range a {
		set[NormalizeTitle(t)] = true
	}
	n := 0
	seen := map[string]bool{}
	for _, t := range b {
		k := NormalizeTitle(t)
		if set[k] && !seen[k] {
			n++
			seen[k] = true
		}
	}
	return n
}
