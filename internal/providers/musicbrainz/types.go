package musicbrainz

// MusicBrainz ws/2 JSON shapes (only the fields Tagarr uses).

type mbRating struct {
	Value *float64 `json:"value"`
	Votes int      `json:"votes-count"`
}

type mbNamed struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

type mbAlias struct {
	Name string  `json:"name"`
	Type *string `json:"type"`
}

type mbRelation struct {
	Type       string `json:"type"`
	TargetType string `json:"target-type"`
	URL        *struct {
		Resource string `json:"resource"`
	} `json:"url"`
}

type mbLifeSpan struct {
	Ended bool `json:"ended"`
}

type mbArtist struct {
	ID             string       `json:"id"`
	Name           string       `json:"name"`
	SortName       string       `json:"sort-name"`
	Disambiguation string       `json:"disambiguation"`
	Type           *string      `json:"type"`
	LifeSpan       mbLifeSpan   `json:"life-span"`
	Aliases        []mbAlias    `json:"aliases"`
	Genres         []mbNamed    `json:"genres"`
	Tags           []mbNamed    `json:"tags"`
	Rating         *mbRating    `json:"rating"`
	Relations      []mbRelation `json:"relations"`
	Score          int          `json:"score"` // search only
}

type mbArtistCredit struct {
	Name       string `json:"name"`
	JoinPhrase string `json:"joinphrase"`
	Artist     struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		SortName string `json:"sort-name"`
	} `json:"artist"`
}

type mbReleaseGroup struct {
	ID               string           `json:"id"`
	Title            string           `json:"title"`
	Disambiguation   string           `json:"disambiguation"`
	PrimaryType      *string          `json:"primary-type"`
	SecondaryTypes   []string         `json:"secondary-types"`
	FirstReleaseDate string           `json:"first-release-date"`
	ArtistCredit     []mbArtistCredit `json:"artist-credit"`
	Genres           []mbNamed        `json:"genres"`
	Rating           *mbRating        `json:"rating"`
	Relations        []mbRelation     `json:"relations"`
	Aliases          []mbAlias        `json:"aliases"`
	Releases         []mbRelease      `json:"releases"` // lookup with inc=releases
	Score            int              `json:"score"`    // search only
}

type mbRelease struct {
	ID             string           `json:"id"`
	Title          string           `json:"title"`
	Status         *string          `json:"status"`
	Disambiguation string           `json:"disambiguation"`
	Date           string           `json:"date"`
	ReleaseEvents  []mbReleaseEvent `json:"release-events"`
	LabelInfo      []struct {
		Label *struct {
			Name string `json:"name"`
		} `json:"label"`
	} `json:"label-info"`
	Media           []mbMedium       `json:"media"`
	ArtistCredit    []mbArtistCredit `json:"artist-credit"`
	ReleaseGroup    *mbReleaseGroup  `json:"release-group"`
	Relations       []mbRelation     `json:"relations"`
	CoverArtArchive struct {
		Artwork bool `json:"artwork"`
		Front   bool `json:"front"`
	} `json:"cover-art-archive"`
}

type mbReleaseEvent struct {
	Date string `json:"date"`
	Area *struct {
		Name string `json:"name"`
	} `json:"area"`
}

type mbMedium struct {
	Position int       `json:"position"`
	Title    string    `json:"title"`
	Format   *string   `json:"format"`
	Tracks   []mbTrack `json:"tracks"`
}

type mbTrack struct {
	ID           string           `json:"id"`
	Number       string           `json:"number"`
	Position     int              `json:"position"`
	Title        string           `json:"title"`
	Length       *int             `json:"length"`
	ArtistCredit []mbArtistCredit `json:"artist-credit"`
	Recording    struct {
		ID           string           `json:"id"`
		Length       *int             `json:"length"`
		Video        bool             `json:"video"`
		ArtistCredit []mbArtistCredit `json:"artist-credit"`
	} `json:"recording"`
}

type mbRGBrowse struct {
	Count         int              `json:"release-group-count"`
	Offset        int              `json:"release-group-offset"`
	ReleaseGroups []mbReleaseGroup `json:"release-groups"`
}

type mbReleaseBrowse struct {
	Count    int         `json:"release-count"`
	Offset   int         `json:"release-offset"`
	Releases []mbRelease `json:"releases"`
}

type mbArtistSearch struct {
	Artists []mbArtist `json:"artists"`
}

type mbRGSearch struct {
	ReleaseGroups []mbReleaseGroup `json:"release-groups"`
}

type mbRecording struct {
	ID       string      `json:"id"`
	Releases []mbRelease `json:"releases"`
}
