package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestComicProfilesLifecycle(t *testing.T) {
	config := editTestHome(t)
	app := NewApp()

	profiles, err := app.ListComicProfiles()
	if err != nil || profiles == nil || len(profiles) != 0 {
		t.Fatalf("a fresh install lists %v (err %v), want an empty list", profiles, err)
	}

	logo, portrait := testImageRef("img_logo"), testImageRef("img_ada")
	saved, err := app.SaveComicProfile(ComicProfile{
		Name:      "  Fruit   on the Run  ",
		Publisher: ComicProfilePublisher{Name: " Analytical\nPress ", Website: " https://example.press ", About: " A small press. ", Logo: &logo},
		Creators: []ComicProfileCreator{
			// An unfinished row is dropped, and takes nothing with it.
			{Name: "   ", Bio: "never saved"},
			{Name: "Ada  Lovelace", Role: "AUTHOR", Bio: " Writes the books. ", Website: " https://ada.example ", Portrait: &portrait},
			// No role is the author's; a portrait no page could draw is dropped.
			{Name: "Grace Hopper", Portrait: &ComicMediaRef{ArtifactID: "vid_g", Kind: "video", Path: "/tmp/g.mp4", Width: 1, Height: 1}},
		},
		Characters: []ComicProfileCharacter{{Name: " The   Banana ", Bio: " A runaway. "}},
		Book:       ComicProfileBook{Series: " Fruit ", Language: " EN ", ReadingDirection: " LTR ", Copyright: " © {year} Analytical Press ", Keywords: " fruit, adventure "},
	})
	if err != nil {
		t.Fatalf("SaveComicProfile: %v", err)
	}
	if !strings.HasPrefix(saved.ID, comicProfileIDPrefix+"_") || saved.UpdatedAt == "" {
		t.Fatalf("a new profile gets an id and a timestamp: %+v", saved.ID)
	}
	if saved.Name != "Fruit on the Run" || saved.Publisher.Name != "Analytical Press" || saved.Publisher.Website != "https://example.press" || saved.Publisher.About != "A small press." {
		t.Fatalf("the profile's names were not normalized: %+v", saved)
	}
	if saved.Publisher.Logo == nil || saved.Publisher.Logo.ArtifactID != "img_logo" {
		t.Fatalf("a usable logo was dropped: %+v", saved.Publisher.Logo)
	}
	if len(saved.Creators) != 2 {
		t.Fatalf("creators = %+v, want the two named rows", saved.Creators)
	}
	ada, grace := saved.Creators[0], saved.Creators[1]
	if ada.Name != "Ada Lovelace" || ada.Role != comicProfileRoleAuthor || ada.Bio != "Writes the books." || ada.Website != "https://ada.example" || ada.Portrait == nil || !strings.HasPrefix(ada.ID, comicProfileCreatorPrefix+"_") {
		t.Fatalf("the first creator = %+v", ada)
	}
	if grace.Role != comicProfileRoleAuthor || grace.Portrait != nil {
		t.Fatalf("the second creator = %+v, want the default role and no unusable portrait", grace)
	}
	if len(saved.Characters) != 1 || saved.Characters[0].Name != "The Banana" || saved.Characters[0].Bio != "A runaway." || !strings.HasPrefix(saved.Characters[0].ID, comicProfileCharacterPrefix+"_") {
		t.Fatalf("characters = %+v", saved.Characters)
	}
	book := saved.Book
	if book.Series != "Fruit" || book.Language != "en" || book.ReadingDirection != comicReadingLTR || book.Copyright != "© {year} Analytical Press" || book.Keywords != "fruit, adventure" {
		t.Fatalf("book defaults = %+v", book)
	}

	// The registry is one JSON file at the storage root.
	raw, err := os.ReadFile(comicProfilesPath(config.Storage))
	if err != nil {
		t.Fatalf("read the registry: %v", err)
	}
	if !strings.Contains(string(raw), `"schemaVersion": 1`) || !strings.Contains(string(raw), `"Fruit on the Run"`) {
		t.Fatalf("the registry does not hold the profile:\n%s", raw)
	}

	// Saving with the id replaces that profile and mints nothing.
	saved.Publisher.Website = "https://new.example"
	replaced, err := app.SaveComicProfile(saved)
	if err != nil || replaced.ID != saved.ID {
		t.Fatalf("SaveComicProfile (replace) = %v / %q, want the same id %q", err, replaced.ID, saved.ID)
	}
	profiles, err = app.ListComicProfiles()
	if err != nil || len(profiles) != 1 || profiles[0].Publisher.Website != "https://new.example" || profiles[0].Name != "Fruit on the Run" {
		t.Fatalf("after replacing: %v (err %v)", profiles, err)
	}

	if err := app.DeleteComicProfile(saved.ID); err != nil {
		t.Fatalf("DeleteComicProfile: %v", err)
	}
	if profiles, err = app.ListComicProfiles(); err != nil || len(profiles) != 0 {
		t.Fatalf("after deleting: %v (err %v)", profiles, err)
	}
	if err := app.DeleteComicProfile(saved.ID); err == nil || !strings.Contains(err.Error(), "no publishing profile") {
		t.Fatalf("deleting an unknown profile = %v, want a refusal", err)
	}
	if err := app.DeleteComicProfile(" "); err == nil {
		t.Fatal("deleting without an id was accepted")
	}
}

// A profile is refused whole when a named part breaks a rule — the error is
// heard, not quietly trimmed away.
func TestComicProfilesRefuseWhatTheyCannotSave(t *testing.T) {
	editTestHome(t)
	app := NewApp()
	cases := []struct {
		name    string
		profile ComicProfile
		want    string
	}{
		{"no name", ComicProfile{}, "needs a name"},
		{"a name of only spaces", ComicProfile{Name: "   "}, "needs a name"},
		{"the publisher's website", ComicProfile{Name: "P", Publisher: ComicProfilePublisher{Website: "example.press"}}, "starts with http:// or https://"},
		{"a creator's website", ComicProfile{Name: "P", Creators: []ComicProfileCreator{{Name: "Ada", Website: "ada at example dot com"}}}, "starts with http:// or https://"},
		{"a creator's role", ComicProfile{Name: "P", Creators: []ComicProfileCreator{{Name: "Ada", Role: "editor"}}}, `Ada's role must be author, illustrator, or both, not "editor"`},
		{"the language", ComicProfile{Name: "P", Book: ComicProfileBook{Language: "not a tag"}}, "language tag"},
		{"the reading direction", ComicProfile{Name: "P", Book: ComicProfileBook{ReadingDirection: "up"}}, "reading direction must be"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := app.SaveComicProfile(tc.profile); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("SaveComicProfile error = %v, want it to contain %q", err, tc.want)
			}
			if profiles, err := app.ListComicProfiles(); err != nil || len(profiles) != 0 {
				t.Fatalf("a refused profile was written: %v (err %v)", profiles, err)
			}
		})
	}

	// Reading direction ltr and rtl both stand, and so does an empty one.
	for _, direction := range []string{"", comicReadingLTR, comicReadingRTL, "RTL"} {
		saved, err := app.SaveComicProfile(ComicProfile{Name: "P " + direction, Book: ComicProfileBook{ReadingDirection: direction}})
		if err != nil {
			t.Fatalf("reading direction %q was refused: %v", direction, err)
		}
		if want := strings.ToLower(direction); saved.Book.ReadingDirection != want {
			t.Fatalf("reading direction = %q, want %q", saved.Book.ReadingDirection, want)
		}
	}
}

// The read is fail-soft and the write is loud: a corrupt registry lists as
// empty so an editor still opens, and saving over it refuses rather than
// resetting every profile the user made.
func TestComicProfilesSurviveACorruptRegistry(t *testing.T) {
	config := editTestHome(t)
	path := comicProfilesPath(config.Storage)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0644); err != nil {
		t.Fatalf("write the corrupt registry: %v", err)
	}
	app := NewApp()
	if profiles, err := app.ListComicProfiles(); err != nil || len(profiles) != 0 {
		t.Fatalf("a corrupt registry lists %v (err %v), want nothing and no error", profiles, err)
	}
	if _, err := app.SaveComicProfile(ComicProfile{Name: "P"}); err == nil || !strings.Contains(err.Error(), "unreadable") {
		t.Fatalf("saving over a corrupt registry = %v, want a refusal", err)
	}
	if raw, _ := os.ReadFile(path); string(raw) != "{not json" {
		t.Fatalf("the corrupt registry was overwritten:\n%s", raw)
	}

	// A profile with no name is the one thing a read drops; everything else
	// comes back as stored, whatever a later rule would say about it.
	if err := os.WriteFile(path, []byte(`{"schemaVersion":1,"profiles":[{"id":"cpr_x","name":"Kept","creators":[{"id":"cpc_a","name":"Ada","role":"editor"}]},{"id":"cpr_y","name":"  "}]}`), 0644); err != nil {
		t.Fatalf("write the registry: %v", err)
	}
	profiles, err := app.ListComicProfiles()
	if err != nil || len(profiles) != 1 || profiles[0].Name != "Kept" || len(profiles[0].Creators) != 1 || profiles[0].Creators[0].Role != "editor" {
		t.Fatalf("the read filtered or lost a stored profile: %+v (err %v)", profiles, err)
	}

	// Without a storage root nothing is written anywhere.
	if comicProfilesPath(ConfigStorage{}) != "" {
		t.Fatal("an unconfigured storage root still named a registry path")
	}
	if err := saveComicProfiles(ConfigStorage{}, nil); err == nil {
		t.Fatal("saving without a storage root was accepted")
	}
}

// Wails bindings run on separate goroutines: saves racing each other must
// each land, not lose one to the other's stale read.
func TestComicProfilesSavesRace(t *testing.T) {
	editTestHome(t)
	app := NewApp()
	const count = 12
	var wg sync.WaitGroup
	errs := make([]error, count)
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = app.SaveComicProfile(ComicProfile{Name: fmt.Sprintf("Profile %02d", i)})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("save %d: %v", i, err)
		}
	}
	profiles, err := app.ListComicProfiles()
	if err != nil || len(profiles) != count {
		t.Fatalf("after %d racing saves the registry holds %d profiles (err %v)", count, len(profiles), err)
	}
}
