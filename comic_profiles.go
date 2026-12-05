package main

// comic_profiles.go — publishing profiles: a publisher's and its creators'
// standing details, kept once and copied into each new book. Without them
// every book of a series retyped the same publisher, copyright line,
// language, age range, keywords and AI note into Book Details, and the
// publishing pages built from them (about the creator, a character
// introduction, a back cover) had nowhere reusable to read a biography or a
// portrait from.
//
// A profile is COPIED, never linked. Applying one fills Book Details and the
// generators read it at the moment a page is built; nothing in a saved book
// points back at the profile, so editing a profile can never silently change
// a book that was already finished — the rule the publishing model asks of
// reusable information.
//
// The profiles live in ONE registry file at the storage root, the asset
// aliases' shape (asset_aliases.go): deliberately not in config.json, whose
// whole-file auto-save would race a list another editor is writing. Reads
// are fail-soft; the write path refuses to overwrite a file it cannot read.
//
// Images (a publisher's logo, a creator's portrait, a character's portrait)
// are ComicMediaRefs — measured references to images that already exist in a
// conversation or a library, resolved through the comic editor's own picker.
// Nothing is copied and no second image store exists: a page built from a
// profile carries the same reference a tray-dropped image would.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// currentComicProfileSchemaVersion bumps when a profile gains fields. Readers
// ignore the version; older files keep loading.
const currentComicProfileSchemaVersion = 1

// Size limits: names are short labels, the rows are a handful of people and
// characters, and free text (a biography, a rights statement) is capped so a
// stray paste cannot grow the registry without bound.
const (
	comicProfileNameMaxRunes = 72
	comicProfileRowsMax      = 50
	comicProfileTextMaxRunes = 8000

	comicProfileIDPrefix        = "cpr"
	comicProfileCreatorPrefix   = "cpc"
	comicProfileCharacterPrefix = "cch"
)

// The roles a profile's creator takes in a book's credits. "both" is one
// person writing and drawing.
const (
	comicProfileRoleAuthor      = "author"
	comicProfileRoleIllustrator = "illustrator"
	comicProfileRoleBoth        = "both"
)

// ComicProfilePublisher is the publisher a profile's books go out under.
type ComicProfilePublisher struct {
	Name    string `json:"name"`
	Website string `json:"website,omitempty"`
	// About is the publisher's own short description — what an about-the-
	// publisher page prints.
	About string         `json:"about,omitempty"`
	Logo  *ComicMediaRef `json:"logo,omitempty"`
}

// ComicProfileCreator is one contributor: a name, the role they take, and
// the standing text and portrait an about-the-creator page is built from.
type ComicProfileCreator struct {
	ID       string         `json:"id"`
	Name     string         `json:"name"`
	Role     string         `json:"role"`
	Bio      string         `json:"bio,omitempty"`
	Website  string         `json:"website,omitempty"`
	Portrait *ComicMediaRef `json:"portrait,omitempty"`
}

// ComicProfileCharacter is a recurring character of the profile's series:
// the name, description, and portrait a character-introduction page is built
// from, the same on every book the character appears in.
type ComicProfileCharacter struct {
	ID       string         `json:"id"`
	Name     string         `json:"name"`
	Bio      string         `json:"bio,omitempty"`
	Portrait *ComicMediaRef `json:"portrait,omitempty"`
}

// ComicProfileBook is the Book Details every book of the profile starts from.
// What is left out is per-book by nature: the title, the description, the
// ISBN, the publication date, and the credits (which the creators above
// name). Copyright may contain "{year}", which the editor resolves to the
// book's own year when the profile is applied.
type ComicProfileBook struct {
	Series           string `json:"series,omitempty"`
	Language         string `json:"language,omitempty"`
	ReadingDirection string `json:"readingDirection,omitempty"`
	AgeRange         string `json:"ageRange,omitempty"`
	Copyright        string `json:"copyright,omitempty"`
	Keywords         string `json:"keywords,omitempty"`
	AIContent        string `json:"aiContent,omitempty"`
}

// ComicProfile is one publishing profile: a publisher, its creators, the
// series' recurring characters, and the book details its books start from.
type ComicProfile struct {
	ID         string                  `json:"id"`
	Name       string                  `json:"name"`
	Publisher  ComicProfilePublisher   `json:"publisher"`
	Creators   []ComicProfileCreator   `json:"creators"`
	Characters []ComicProfileCharacter `json:"characters"`
	Book       ComicProfileBook        `json:"book"`
	UpdatedAt  string                  `json:"updatedAt"`
}

// comicProfileRegistry is the on-disk shape.
type comicProfileRegistry struct {
	SchemaVersion int            `json:"schemaVersion"`
	Profiles      []ComicProfile `json:"profiles"`
}

// comicProfilesMu serializes the registry's load-modify-write cycle — Wails
// bindings run on separate goroutines, and two near-simultaneous saves must
// not lose one to the other's stale read.
var comicProfilesMu sync.Mutex

// comicProfilesPath is the registry file at the storage root. Empty when no
// root is configured (hand-built partial test configs) — callers refuse
// rather than write into the working directory.
func comicProfilesPath(storage ConfigStorage) string {
	if strings.TrimSpace(storage.Root) == "" {
		return ""
	}
	return filepath.Join(storage.Root, "publishing_profiles.json")
}

// loadComicProfiles reads the registry, fail-soft: a missing or corrupt file
// yields no profiles so a metadata hiccup can never block an editor. A
// profile is dropped only when it has no name at all — there is nothing to
// show for it; every other profile comes back as stored, since the rules
// that would refuse it are the write path's, and a read that quietly
// filtered profiles would hand the next save a list with them gone.
func loadComicProfiles(storage ConfigStorage) []ComicProfile {
	path := comicProfilesPath(storage)
	if path == "" {
		return []ComicProfile{}
	}
	var stored comicProfileRegistry
	if err := readJSONFile(path, &stored); err != nil {
		return []ComicProfile{}
	}
	profiles := []ComicProfile{}
	for _, profile := range stored.Profiles {
		if strings.TrimSpace(profile.Name) == "" {
			continue
		}
		profiles = append(profiles, profile)
	}
	return profiles
}

// saveComicProfiles writes the registry atomically. Unlike the read, a
// corrupt EXISTING file refuses the write: saving over it would silently
// reset every profile the user ever made, and a metadata store that destroys
// user data on write is worse than one that errors.
func saveComicProfiles(storage ConfigStorage, profiles []ComicProfile) error {
	path := comicProfilesPath(storage)
	if path == "" {
		return fmt.Errorf("publishing profiles: storage root is not configured")
	}
	var existing comicProfileRegistry
	if err := readJSONFile(path, &existing); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("the publishing profiles file is unreadable: %w", err)
	}
	if profiles == nil {
		profiles = []ComicProfile{}
	}
	return writeJSONFile(path, comicProfileRegistry{SchemaVersion: currentComicProfileSchemaVersion, Profiles: profiles})
}

// --- normalization ------------------------------------------------------------

// profileName trims a name or title to one line and caps its length.
func profileName(value string) string {
	value = strings.Join(strings.Fields(value), " ")
	if runes := []rune(value); len(runes) > comicProfileNameMaxRunes {
		value = string(runes[:comicProfileNameMaxRunes])
	}
	return value
}

// profileText trims a free-text field and caps its length.
func profileText(value string) string {
	return strings.TrimSpace(compactString(value, comicProfileTextMaxRunes))
}

// profileImage keeps an image reference only if a page could be built from
// it: a measured image with a file behind it. Anything else (a video ref, an
// unmeasured one, an empty path) is dropped rather than refused — a profile
// is saved whole, and a stale portrait must not block the biography.
func profileImage(ref *ComicMediaRef) *ComicMediaRef {
	if ref == nil || ref.Kind != "image" || ref.Width <= 0 || ref.Height <= 0 || strings.TrimSpace(ref.Path) == "" {
		return nil
	}
	kept := *ref
	kept.ArtifactID = strings.TrimSpace(kept.ArtifactID)
	kept.Path = strings.TrimSpace(kept.Path)
	return &kept
}

// profileWebsite checks a website address: empty is fine, anything else must
// be an http(s) URL, since the address is printed on a page.
func profileWebsite(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	lower := strings.ToLower(value)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		return "", fmt.Errorf("a website address starts with http:// or https://, not %q", value)
	}
	return value, nil
}

// normalizeComicProfile checks a profile and fills what can be filled: every
// string trimmed, ids minted where missing, roles held to the vocabulary,
// image references kept only when a page could use them. A row without a
// name is an unfinished edit and is dropped; a NAMED row that breaks a rule
// is refused, so a mistyped role is heard and not lost. The error names the
// first thing a profile cannot be saved with.
func normalizeComicProfile(profile *ComicProfile) error {
	profile.ID = strings.TrimSpace(profile.ID)
	profile.Name = profileName(profile.Name)
	if profile.Name == "" {
		return fmt.Errorf("a publishing profile needs a name")
	}
	var err error
	if profile.Publisher.Website, err = profileWebsite(profile.Publisher.Website); err != nil {
		return err
	}
	profile.Publisher.Name = profileName(profile.Publisher.Name)
	profile.Publisher.About = profileText(profile.Publisher.About)
	profile.Publisher.Logo = profileImage(profile.Publisher.Logo)

	creators := []ComicProfileCreator{}
	for _, row := range profile.Creators {
		if row.Name = profileName(row.Name); row.Name == "" || len(creators) == comicProfileRowsMax {
			continue
		}
		if err := normalizeComicProfileCreator(&row); err != nil {
			return err
		}
		creators = append(creators, row)
	}
	profile.Creators = creators

	characters := []ComicProfileCharacter{}
	for _, row := range profile.Characters {
		if row.Name = profileName(row.Name); row.Name == "" || len(characters) == comicProfileRowsMax {
			continue
		}
		row.ID = strings.TrimSpace(row.ID)
		if row.ID == "" {
			row.ID = randomID(comicProfileCharacterPrefix)
		}
		row.Bio = profileText(row.Bio)
		row.Portrait = profileImage(row.Portrait)
		characters = append(characters, row)
	}
	profile.Characters = characters

	book := &profile.Book
	book.Series = profileName(book.Series)
	book.AgeRange = profileName(book.AgeRange)
	book.Copyright = profileText(book.Copyright)
	book.Keywords = profileText(book.Keywords)
	book.AIContent = profileText(book.AIContent)
	book.Language = strings.ToLower(strings.TrimSpace(book.Language))
	if book.Language != "" && !comicLanguagePattern.MatchString(book.Language) {
		return fmt.Errorf("the language %q must be a language tag such as \"en\" or \"pt-BR\"", book.Language)
	}
	book.ReadingDirection = strings.ToLower(strings.TrimSpace(book.ReadingDirection))
	switch book.ReadingDirection {
	case "", comicReadingLTR, comicReadingRTL:
	default:
		return fmt.Errorf("the reading direction must be %q or %q, not %q", comicReadingLTR, comicReadingRTL, book.ReadingDirection)
	}
	profile.UpdatedAt = strings.TrimSpace(profile.UpdatedAt)
	return nil
}

// normalizeComicProfileCreator checks one named creator row.
func normalizeComicProfileCreator(row *ComicProfileCreator) error {
	row.ID = strings.TrimSpace(row.ID)
	if row.ID == "" {
		row.ID = randomID(comicProfileCreatorPrefix)
	}
	row.Role = strings.ToLower(strings.TrimSpace(row.Role))
	if row.Role == "" {
		row.Role = comicProfileRoleAuthor
	}
	switch row.Role {
	case comicProfileRoleAuthor, comicProfileRoleIllustrator, comicProfileRoleBoth:
	default:
		return fmt.Errorf("%s's role must be author, illustrator, or both, not %q", row.Name, row.Role)
	}
	var err error
	if row.Website, err = profileWebsite(row.Website); err != nil {
		return err
	}
	row.Bio = profileText(row.Bio)
	row.Portrait = profileImage(row.Portrait)
	return nil
}

// --- bindings -----------------------------------------------------------------

// ListComicProfiles returns every saved profile, oldest first. Never nil.
func (a *App) ListComicProfiles() ([]ComicProfile, error) {
	config, err := loadReadyConfig()
	if err != nil {
		return nil, err
	}
	comicProfilesMu.Lock()
	defer comicProfilesMu.Unlock()
	return loadComicProfiles(config.Storage), nil
}

// SaveComicProfile adds a profile (minting its id) or replaces the one with
// its id, and returns the profile as it was saved.
func (a *App) SaveComicProfile(profile ComicProfile) (ComicProfile, error) {
	config, err := loadReadyConfig()
	if err != nil {
		return ComicProfile{}, err
	}
	if err := normalizeComicProfile(&profile); err != nil {
		return ComicProfile{}, err
	}
	profile.UpdatedAt = time.Now().Format(time.RFC3339)
	comicProfilesMu.Lock()
	defer comicProfilesMu.Unlock()
	profiles := loadComicProfiles(config.Storage)
	if profile.ID == "" {
		profile.ID = randomID(comicProfileIDPrefix)
		profiles = append(profiles, profile)
	} else {
		replaced := false
		for index, existing := range profiles {
			if existing.ID == profile.ID {
				profiles[index] = profile
				replaced = true
				break
			}
		}
		if !replaced {
			profiles = append(profiles, profile)
		}
	}
	if err := saveComicProfiles(config.Storage, profiles); err != nil {
		return ComicProfile{}, err
	}
	return profile, nil
}

// DeleteComicProfile removes a profile. An unknown id refuses: a profile the
// caller still holds must not appear deleted when it never was.
func (a *App) DeleteComicProfile(id string) error {
	config, err := loadReadyConfig()
	if err != nil {
		return err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("deleting a publishing profile needs its id")
	}
	comicProfilesMu.Lock()
	defer comicProfilesMu.Unlock()
	profiles := loadComicProfiles(config.Storage)
	kept := make([]ComicProfile, 0, len(profiles))
	for _, profile := range profiles {
		if profile.ID != id {
			kept = append(kept, profile)
		}
	}
	if len(kept) == len(profiles) {
		return fmt.Errorf("no publishing profile with id %q", id)
	}
	return saveComicProfiles(config.Storage, kept)
}
