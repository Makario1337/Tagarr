package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"tagarr/internal/model"
	"tagarr/internal/store"
)

const dupMBID = "9a1c0e3e-7d6b-4f3a-9c2e-1b2a3c4d5e6f"

// addDuplicate makes MusicBrainz list Dummy twice (another entry with the same title, date and type).
func addDuplicate(f *fakeMB, disambiguation, date string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a := f.artists[artistMBID]
	a.Albums = append(a.Albums, model.AlbumSummary{ID: dupMBID, Title: "DUMMY", Type: "Album",
		ReleaseStatuses: []string{"Official"}, ReleaseDate: date, Disambiguation: disambiguation})
	f.artists[artistMBID] = a
	al := f.albums[albumMBID]
	al.ID = dupMBID
	f.albums[dupMBID] = al
}

func TestDuplicateAlbumsAreServedOnce(t *testing.T) {
	ctx := context.Background()
	svc, fake := newSvc(t)
	addDuplicate(fake, "", "1994-08-22")
	ar := artistRes(t, svc, artistMBID)
	if got := albumTitles(ar); got != "Dummy|Roseland NYC Live" {
		t.Fatalf("albums %s", got)
	}
	for _, al := range *ar.Albums {
		if al.ID == albumMBID && (len(al.OldIDs) != 1 || al.OldIDs[0] != dupMBID) {
			t.Errorf("survivor oldids %v (Lidarr merges the duplicate through them)", al.OldIDs)
		}
	}
	_, err := svc.AlbumJSON(ctx, dupMBID)
	var re *RedirectError
	if !errors.As(err, &re) || re.NewID != albumMBID {
		t.Fatalf("duplicate should redirect to the survivor, got %v", err)
	}
	// A refresh doesn't bring the duplicate back.
	if err := svc.Refresh(ctx, store.Artist, artistMBID, ""); err != nil {
		t.Fatal(err)
	}
	if e, _ := svc.Store.GetEntity(ctx, store.Album, dupMBID); e != nil {
		t.Error("duplicate re-created by the refresh")
	}
	if got := albumTitles(artistRes(t, svc, artistMBID)); got != "Dummy|Roseland NYC Live" {
		t.Errorf("after refresh: %s", got)
	}
	// The artist page lists it once too.
	ed, err := svc.ArtistEditor(ctx, artistMBID)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range ed.Discography {
		if d.ID == dupMBID {
			t.Error("artist page lists the duplicate")
		}
	}
}

func TestDuplicateKeepsTheAlbumLidarrHas(t *testing.T) {
	ctx := context.Background()
	svc, fake := newSvc(t)
	addDuplicate(fake, "explicit", "1994-08-22") // told apart at first
	artistRes(t, svc, artistMBID)
	albumRes(t, svc, dupMBID) // Lidarr has the other entry
	if got := albumTitles(artistRes(t, svc, artistMBID)); len(strings.Split(got, "|")) != 3 {
		t.Fatalf("distinct albums merged: %s", got)
	}
	// Someone removes the disambiguation upstream: now they are duplicates.
	fake.mu.Lock()
	a := fake.artists[artistMBID]
	a.Albums[2].Disambiguation = ""
	fake.artists[artistMBID] = a
	fake.mu.Unlock()
	if err := svc.Refresh(ctx, store.Artist, artistMBID, ""); err != nil {
		t.Fatal(err)
	}
	if to, _ := svc.Store.ResolveAlias(ctx, store.Album, albumMBID); to != dupMBID {
		t.Errorf("the album Lidarr has should survive; %s → %q", albumMBID, to)
	}
}

func TestSimilarAlbumsAreNotMerged(t *testing.T) {
	for name, date := range map[string]string{"other date": "1995-01-01", "no full date": "1994"} {
		svc, fake := newSvc(t)
		addDuplicate(fake, "", date)
		if got := albumTitles(artistRes(t, svc, artistMBID)); len(strings.Split(got, "|")) != 3 {
			t.Errorf("%s: %s", name, got)
		}
	}
}
