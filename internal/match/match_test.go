package match

import (
	"testing"
)

func TestNormalizeTitle(t *testing.T) {
	cases := map[string]string{
		"Dummy":                                "dummy",
		"Dummy (Deluxe Edition)":               "dummy",
		"Dummy [Remastered 2014]":              "dummy",
		"Third - Single":                       "third",
		"Roseland NYC Live (25th Anniversary)": "roseland nyc live",
		"OK Computer OKNOTOK 1997 2017":        "ok computer oknotok 1997 2017",
		"Sigur Rós – Ágætis byrjun":            "sigur ros agaetis byrjun",
		"Rock & Roll":                          "rock and roll",
		"(What's the Story) Morning Glory?":    "what s the story morning glory",
		"Hail to the Thief (Live Session)":     "hail to the thief",
		"Glory Times - Original Mix":           "glory times original mix",
	}
	for in, want := range cases {
		if got := NormalizeTitle(in); got != want {
			t.Errorf("NormalizeTitle(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMusicBrainzLinkWinsOverTitle(t *testing.T) {
	cands := []Candidate{
		{ID: "rg-dummy", Title: "Dummy", Date: "1994-08-22", Type: "Album", Refs: map[string][]string{"deezer": {"111"}}},
		{ID: "rg-third", Title: "Third", Date: "2008-04-28", Type: "Album"},
	}
	items := []Item{
		// Retitled on the service, but MusicBrainz links it: the link wins.
		{ProviderID: "111", Title: "Totally Different Title", Type: "Album", RefKeys: []string{"deezer"}},
		{ProviderID: "222", Title: "Third", Date: "2008-04-28", Type: "Album", RefKeys: []string{"deezer"}},
	}
	m, un := Albums(cands, items, nil)
	if len(un) != 0 || len(m) != 2 {
		t.Fatalf("matched %+v unmatched %+v", m, un)
	}
	if m[0].CandidateID != "rg-dummy" || m[0].Method != MethodMusicBrainz || m[0].Score != 1 {
		t.Errorf("link match = %+v", m[0])
	}
	if m[1].CandidateID != "rg-third" || m[1].Method != MethodAuto {
		t.Errorf("fuzzy match = %+v", m[1])
	}
}

func TestRefKeysAreSeparate(t *testing.T) {
	// A Discogs *release* 5542 must not match through a *master* 5542 link.
	cands := []Candidate{{ID: "rg", Title: "Dummy", Refs: map[string][]string{"discogs-master": {"5542"}}}}
	m, _ := Albums(cands, []Item{{ProviderID: "5542", Title: "Something Else", RefKeys: []string{"discogs-release"}}}, nil)
	if len(m) != 0 {
		t.Fatalf("matched across key types: %+v", m)
	}
	m, _ = Albums(cands, []Item{{ProviderID: "5542", Title: "Something Else", RefKeys: []string{"discogs-master"}}}, nil)
	if len(m) != 1 || m[0].Method != MethodMusicBrainz {
		t.Fatalf("master link not used: %+v", m)
	}
}

func TestFuzzyCases(t *testing.T) {
	cands := []Candidate{
		{ID: "dummy", Title: "Dummy", Date: "1994-08-22", Type: "Album", TrackCount: 11},
		{ID: "okc", Title: "OK Computer", Date: "1997-05-21", Type: "Album", TrackCount: 12},
		{ID: "okn", Title: "OK Computer OKNOTOK 1997 2017", Date: "2017-06-23", Type: "Album", TrackCount: 23},
		{ID: "glory-single", Title: "Glory Box", Date: "1995-01-09", Type: "Single", TrackCount: 4},
		{ID: "selftitled", Title: "Portishead", Date: "1997-09-29", Type: "Album", TrackCount: 11},
		{ID: "noyear", Title: "Roseland NYC Live", Type: "Album", Secondary: []string{"Live"}},
	}
	cases := []struct {
		name string
		item Item
		want string // "" = unmatched
	}{
		{"deluxe edition", Item{ProviderID: "1", Title: "Dummy (Deluxe Edition)", Date: "2014-01-01", Type: "Album", TrackCount: 22}, "dummy"},
		{"plain title", Item{ProviderID: "2", Title: "Dummy", Date: "1994-08-22", Type: "Album", TrackCount: 11}, "dummy"},
		{"oknotok stays itself", Item{ProviderID: "3", Title: "OK Computer OKNOTOK 1997 2017", Date: "2017-06-23", Type: "Album", TrackCount: 23}, "okn"},
		{"ok computer stays itself", Item{ProviderID: "4", Title: "OK Computer", Date: "1997-05-21", Type: "Album", TrackCount: 12}, "okc"},
		{"single vs album of the same name", Item{ProviderID: "5", Title: "Glory Box", Date: "1995-01-09", Type: "Single", TrackCount: 4}, "glory-single"},
		{"self-titled album", Item{ProviderID: "6", Title: "Portishead", Date: "1997-09-29", Type: "Album", TrackCount: 11}, "selftitled"},
		{"missing year and tracks", Item{ProviderID: "7", Title: "Roseland NYC Live"}, "noyear"},
		{"unrelated title", Item{ProviderID: "8", Title: "Third", Date: "2008-04-28", Type: "Album"}, ""},
		{"similar but different", Item{ProviderID: "9", Title: "Dummy Run", Type: "Album"}, ""},
		{"far-off year", Item{ProviderID: "10", Title: "Dummy", Date: "2020-01-01", Type: "Single", TrackCount: 1}, ""},
	}
	for _, c := range cases {
		m, _ := Albums(cands, []Item{c.item}, nil)
		got := ""
		if len(m) == 1 {
			got = m[0].CandidateID
		}
		if got != c.want {
			t.Errorf("%s: matched %q, want %q (%+v)", c.name, got, c.want, m)
		}
	}
}

func TestTiesStayUnmatched(t *testing.T) {
	// Two release groups with the same title and nothing else to tell them apart.
	cands := []Candidate{{ID: "a", Title: "Greatest Hits"}, {ID: "b", Title: "Greatest Hits"}}
	m, un := Albums(cands, []Item{{ProviderID: "x", Title: "Greatest Hits"}}, nil)
	if len(m) != 0 || len(un) != 1 {
		t.Fatalf("tie matched: %+v", m)
	}
}

func TestOnePrimaryPerCandidate(t *testing.T) {
	cands := []Candidate{{ID: "dummy", Title: "Dummy", Date: "1994-08-22", Type: "Album", TrackCount: 11,
		Refs: map[string][]string{"deezer": {"300"}}}}
	items := []Item{
		{ProviderID: "100", Title: "Dummy (Deluxe Edition)", Date: "2014", Type: "Album", TrackCount: 22, RefKeys: []string{"deezer"}},
		{ProviderID: "200", Title: "Dummy", Date: "1994-08-22", Type: "Album", TrackCount: 11, RefKeys: []string{"deezer"}},
		{ProviderID: "300", Title: "Dummy (Remastered)", Date: "2014", Type: "Album", TrackCount: 11, RefKeys: []string{"deezer"}},
	}
	m, _ := Albums(cands, items, nil)
	if len(m) != 3 {
		t.Fatalf("matched %d, want 3 editions", len(m))
	}
	var primaries []string
	for _, r := range m {
		if r.Primary {
			primaries = append(primaries, r.ProviderID)
		}
	}
	// The MusicBrainz-linked edition is primary, even though another scores higher on title.
	if len(primaries) != 1 || primaries[0] != "300" {
		t.Fatalf("primaries = %v", primaries)
	}
}

func TestDecisions(t *testing.T) {
	cands := []Candidate{{ID: "dummy", Title: "Dummy", Refs: map[string][]string{"deezer": {"1"}}}, {ID: "third", Title: "Third"}}
	items := []Item{
		{ProviderID: "1", Title: "Dummy", RefKeys: []string{"deezer"}},
		{ProviderID: "2", Title: "Third"},
		{ProviderID: "3", Title: "Live at Somewhere"},
	}
	m, un := Albums(cands, items, []Decision{
		{ProviderID: "1", CandidateID: "dummy", Reject: true}, // even a MusicBrainz link can be rejected
		{ProviderID: "2", Reject: true},                       // never match this item
		{ProviderID: "3", CandidateID: "third"},               // forced
	})
	if len(m) != 1 || m[0].ProviderID != "3" || m[0].CandidateID != "third" || m[0].Method != MethodManual {
		t.Fatalf("matched %+v", m)
	}
	if len(un) != 2 {
		t.Fatalf("unmatched %+v", un)
	}
}

func TestArtist(t *testing.T) {
	disco := []string{"Dummy", "Portishead", "Third"}
	if id, _ := Artist("Portishead", disco, []ArtistCandidate{{ProviderID: "1", Name: "Portishead"}, {ProviderID: "2", Name: "Portishead Tribute Band"}}); id != "1" {
		t.Errorf("unique name: %q", id)
	}
	if id, _ := Artist("The Beatles", nil, []ArtistCandidate{{ProviderID: "1", Name: "Beatles"}}); id != "1" {
		t.Errorf("leading article: %q", id)
	}
	// Two artists named "Low": the one sharing albums wins; with no evidence, nothing matches.
	hits := []ArtistCandidate{
		{ProviderID: "a", Name: "Low", Albums: []string{"Something Else"}},
		{ProviderID: "b", Name: "Low", Albums: []string{"Things We Lost in the Fire", "Double Negative (Remastered)", "Secret Name"}},
	}
	if id, _ := Artist("Low", []string{"Things We Lost in the Fire", "Double Negative", "Hey What"}, hits); id != "b" {
		t.Errorf("ambiguous name with evidence: %q", id)
	}
	hits[0].Albums, hits[1].Albums = nil, nil
	if id, _ := Artist("Low", []string{"Double Negative"}, hits); id != "" {
		t.Errorf("ambiguous name without evidence matched %q", id)
	}
	if id, _ := Artist("Portishead", disco, []ArtistCandidate{{ProviderID: "x", Name: "Portishead", Albums: []string{"Unrelated"}}}); id != "" {
		t.Errorf("same name, disjoint albums matched %q", id)
	}
}
