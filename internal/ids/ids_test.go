package ids

import (
	"bufio"
	"os"
	"regexp"
	"testing"
)

func TestGenerateDeterministicV5(t *testing.T) {
	a := Generate(SourceDeezer, Artist, "27")
	b := Generate(SourceDeezer, Artist, "27")
	if a != b {
		t.Fatalf("not deterministic: %s vs %s", a, b)
	}
	if err := ValidateGenerated(a); err != nil {
		t.Fatal(err)
	}
	// Entity type is part of the name: Deezer reuses integer IDs across entity types.
	if Generate(SourceDeezer, Album, "27") == a {
		t.Fatal("artist and album with the same source ID must differ")
	}
	if Generate(SourceDiscogs, Artist, "27") == a {
		t.Fatal("different sources must differ")
	}
}

func TestPinnedNamespace(t *testing.T) {
	if Namespace.String() != "38ca63b5-951b-45c8-ba11-28bb5ab18a06" {
		t.Fatal("namespace changed: every generated ID would change")
	}
	// Regression pin: computed once, must stay stable forever (changing it breaks every Lidarr library).
	if got := Generate(SourceDeezer, Artist, "27"); got != "268a870e-9d02-5e4a-a284-b9d184294d9c" {
		t.Fatalf("deezer:artist:27 = %s, pinned %s", got, "268a870e-9d02-5e4a-a284-b9d184294d9c")
	}
}

func TestValidateMBID(t *testing.T) {
	for _, ok := range []string{
		"8f6bd1e4-fbe1-4f50-aa9b-94c450ec0f11", // v4 artist
		"48140466-cff6-3222-bd55-63c27e43190d", // v3 release group (real!)
	} {
		if err := ValidateMBID(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	v5 := Generate(SourceManual, Artist, "x")
	if err := ValidateMBID(v5); err == nil {
		t.Errorf("v5 accepted as MBID")
	}
	if err := ValidateMBID("nope"); err == nil {
		t.Errorf("garbage accepted")
	}
	if err := ValidateGenerated("8f6bd1e4-fbe1-4f50-aa9b-94c450ec0f11"); err == nil {
		t.Errorf("v4 accepted as generated")
	}
}

func TestForSource(t *testing.T) {
	id, err := ForSource(SourceMusicBrainz, Artist, "8F6BD1E4-FBE1-4F50-AA9B-94C450EC0F11")
	if err != nil || id != "8f6bd1e4-fbe1-4f50-aa9b-94c450ec0f11" {
		t.Fatalf("got %q %v", id, err)
	}
	id, err = ForSource(SourceSpotify, Track, "abc")
	if err != nil || Version(id) != 5 {
		t.Fatalf("got %q %v", id, err)
	}
	if _, err := ForSource(SourceMusicBrainz, Artist, Generate(SourceManual, Artist, "x")); err == nil {
		t.Fatal("v5 MBID must be rejected")
	}
}

func TestNormalize(t *testing.T) {
	if _, err := Normalize("not-a-uuid"); err == nil {
		t.Fatal("accepted garbage")
	}
	if _, err := Normalize("{8f6bd1e4-fbe1-4f50-aa9b-94c450ec0f11}"); err == nil {
		t.Fatal("accepted braces form")
	}
}

// Every UUID in the captured official responses (real MBIDs, current and old) must pass ValidateMBID and none
// may be v5. This is the fixture-level half of the dump check documented in the contract.
func TestFixtureMBIDsAreNeverV5(t *testing.T) {
	re := regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	files := []string{
		"../../testdata/official/artist_portishead.json",
		"../../testdata/official/album_dummy.json",
		"../../testdata/official/search_all_portishead_trimmed.json",
	}
	seen := map[int]int{}
	for _, f := range files {
		fh, err := os.Open(f)
		if err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(fh)
		sc.Buffer(make([]byte, 1<<20), 1<<24)
		for sc.Scan() {
			for _, id := range re.FindAllString(sc.Text(), -1) {
				if err := ValidateMBID(id); err != nil {
					t.Errorf("%s: %v", f, err)
				}
				seen[Version(id)]++
			}
		}
		fh.Close()
	}
	if seen[5] != 0 || seen[4] == 0 || seen[3] == 0 {
		t.Fatalf("unexpected version distribution %v (expect v3 and v4, no v5)", seen)
	}
}
