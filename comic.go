package main

// The comic book workspace's document format — the page-and-panel JSON a
// comic artifact (cbc_<hex>.json) carries: an ordered book of pages, each
// with its own aspect ratio and an ordered list of panels, each panel a
// POLYGON of normalized page coordinates with an optional image clipped
// inside it. Polygon-first is the founding decision: a regular panel is just
// the 4-point case, so rectangular grids cost nothing while irregular panels
// — the comic grammar this editor exists for — are the same schema, not a
// bolt-on. This file owns the schema, the validation/normalization rules,
// seeding, and the artifact writer; the binding layer (comic_editor.go) and
// the frontend's comicModel.ts mirror it, the composition trio's shape. Like
// composition.go the document references media by artifact id + absolute
// path (the cross-conversation mention shape) with a facts snapshot — here
// just the pixel size, measured by stdlib image_dims.go, so no ffprobe, no
// CLI, and no key sit behind this editor at all. Text elements (captions,
// speech balloons) are deliberately deferred: the page/panel structure
// leaves room for a future element array without a schema bump.

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// Schema 2 added the publication block, per-page cover roles and alt
	// text; schema 3 added the per-page type and the plain lettering kind.
	// Every schema-2 and schema-3 field is optional, so an older document
	// parses, validates, and re-saves unchanged (parseComicDoc lifts its
	// version).
	comicSchemaVersion = 3
	// Soft limits the editor enforces client-side; validation refuses beyond
	// them so a runaway paste can't build an unrenderable book.
	comicMaxPages          = 200
	comicMaxPanelsPerPage  = 24
	comicMaxPanelVertices  = 16
	comicMaxUnplacedImages = 50
	comicMaxTextsPerPage   = 20

	// A panel smaller than this fraction of the page area is a degenerate
	// sliver — it cannot hold a readable image or a visible border.
	comicMinPanelArea = 0.001

	comicGutterMin     = 0.0
	comicGutterMax     = 0.15
	comicGutterDefault = 0.02
	comicBorderMin     = 0.0
	comicBorderMax     = 0.03
	comicBorderDefault = 0.004

	comicFocusMin     = 0.0
	comicFocusMax     = 1.0
	comicFocusDefault = 0.5
	comicZoomMin      = 1.0
	comicZoomMax      = 4.0

	comicCustomAspectMin = 0.25
	comicCustomAspectMax = 4.0

	comicTextKindBalloon = "balloon"
	comicTextKindCaption = "caption"
	comicTextKindSFX     = "sfx"
	// comicTextKindPlain is borderless lettering — a title, a credit, a
	// copyright line — drawn with an outline so it reads over art. It is the
	// publishing kind: the lettering the other three kinds shape as comic
	// speech (a bubble, a narration box, a burst) would misread on a
	// title page or a cover.
	comicTextKindPlain = "plain"

	comicTextMinDimension = 0.02
	comicTextSizeMin      = 0.5
	comicTextSizeMax      = 4.0

	comicFitCover   = "cover"
	comicFitContain = "contain"

	comicDefaultAspect = "comic"
	comicDefaultName   = "Untitled comic"

	// Page roles name the covers. A cover is an ordinary page — composed like
	// any other — that an export treats specially: the front cover becomes the
	// publication's cover image and first page, the back cover its last.
	comicRoleFrontCover = "front-cover"
	comicRoleBackCover  = "back-cover"

	// Reading direction is the book's page progression: left-to-right or
	// right-to-left (manga).
	comicReadingLTR = "ltr"
	comicReadingRTL = "rtl"

	// comicDefaultLanguage is the publication language when none is set.
	comicDefaultLanguage = "en"

	// comicOriginalAspect seeds image-per-page imports with each image's own
	// aspect ratio — no letterboxing, nothing cropped.
	comicOriginalAspect = "original"
)

// comicAspectPresets names the page shapes the editor offers. "comic" is the
// standard US comic page (6.625″ × 10.25″); the rest cover manga, the two
// graphic-novel trims (6″ × 9″ and 7″ × 10″), the A5 comic (148 × 210 mm),
// the Instagram carousel portrait, the webtoon-style tall strip, and the
// common screens. Values are width ÷ height.
var comicAspectPresets = map[string]float64{
	"comic":               6.625 / 10.25,
	"manga":               5.0 / 7.5,
	"graphic-novel":       6.0 / 9.0,
	"large-graphic-novel": 7.0 / 10.0,
	"a5-comic":            148.0 / 210.0,
	"portrait":            3.0 / 4.0,
	"instagram":           4.0 / 5.0,
	"square":              1.0,
	"landscape":           4.0 / 3.0,
	"widescreen":          16.0 / 9.0,
	"tall":                9.0 / 16.0,
}

// comicAspectPresetNames orders the presets for pickers and error text — a
// map alone would randomize both.
var comicAspectPresetNames = []string{"comic", "manga", "graphic-novel", "large-graphic-novel", "a5-comic", "portrait", "instagram", "square", "landscape", "widescreen", "tall"}

// The three sections of a book, in reading order. A page's section follows
// from its type (comicPageSection): a cover is neither — its role places it.
const (
	comicSectionFront = "front"
	comicSectionStory = "story"
	comicSectionBack  = "back"
)

// comicPageType is one entry of the page-type vocabulary — what a page IS,
// independent of how it is drawn. Type names the semantics an export reads:
// a front- or back-matter page carries no printed page number, the EPUB's
// table of contents calls it by its label instead of "Page N", and it sits in
// that section's landmark. A story page (the empty type) is numbered and
// listed as always.
type comicPageType struct {
	Name string
	// Label is the export's table-of-contents text.
	Label string
	// Section is front, story, or back — comicSectionFront and its siblings.
	Section string
	// Order is the canonical position within the section: a dedication
	// follows the copyright page, an about-the-creator page precedes the
	// acknowledgements. Insert places a new page before the first page of its
	// section whose order is greater.
	Order int
}

// comicPageTypes is the page-type vocabulary in reading order. The story page
// is the empty type and stands first. Every name is unique; the index below
// is built from this slice.
var comicPageTypes = []comicPageType{
	{Name: "", Label: "Story page", Section: comicSectionStory, Order: 0},
	{Name: "title-page", Label: "Title page", Section: comicSectionFront, Order: 1},
	{Name: "title-copyright", Label: "Title & copyright", Section: comicSectionFront, Order: 2},
	{Name: "copyright-page", Label: "Copyright", Section: comicSectionFront, Order: 3},
	{Name: "dedication", Label: "Dedication", Section: comicSectionFront, Order: 4},
	{Name: "series-intro", Label: "About the series", Section: comicSectionFront, Order: 5},
	{Name: "toc", Label: "Contents", Section: comicSectionFront, Order: 6},
	{Name: "about-creator", Label: "About the creator", Section: comicSectionBack, Order: 1},
	{Name: "about-publisher", Label: "About the publisher", Section: comicSectionBack, Order: 2},
	{Name: "character-intro", Label: "Character introduction", Section: comicSectionBack, Order: 3},
	{Name: "more-adventures", Label: "More adventures", Section: comicSectionBack, Order: 4},
	{Name: "promo", Label: "Also available", Section: comicSectionBack, Order: 5},
	{Name: "activity", Label: "Activity", Section: comicSectionBack, Order: 6},
	{Name: "acknowledgements", Label: "Acknowledgements", Section: comicSectionBack, Order: 7},
	{Name: "transcript", Label: "Story transcript", Section: comicSectionBack, Order: 8},
	{Name: "custom", Label: "Extras", Section: comicSectionBack, Order: 9},
}

// comicPageTypeByName indexes the vocabulary. The story page is indexed under
// "" too, so a lookup never misses for a document page.
var comicPageTypeByName = func() map[string]comicPageType {
	index := make(map[string]comicPageType, len(comicPageTypes))
	for _, entry := range comicPageTypes {
		index[entry.Name] = entry
	}
	return index
}()

// comicPageTypeNames lists the non-story types for pickers and error text.
func comicPageTypeNames() []string {
	names := make([]string, 0, len(comicPageTypes)-1)
	for _, entry := range comicPageTypes {
		if entry.Name != "" {
			names = append(names, entry.Name)
		}
	}
	return names
}

// comicPageTypeOf resolves a page's type entry: its own, or the story page
// for an untyped or mistyped one (validation refuses the latter on save; this
// is the display-sane reading for a document still being edited).
func comicPageTypeOf(page ComicPage) comicPageType {
	if entry, ok := comicPageTypeByName[strings.TrimSpace(page.Type)]; ok {
		return entry
	}
	return comicPageTypeByName[""]
}

// comicPageSection names a page's section. A cover is its own thing: the
// front cover opens the book and the back cover closes it, so they take the
// section of the end they sit at — the front cover is front matter to a
// reader, the back cover back matter — which keeps them out of the page list
// and the body's landmark, where a numbered story page belongs.
func comicPageSection(page ComicPage) string {
	if page.Role == comicRoleFrontCover {
		return comicSectionFront
	}
	if page.Role == comicRoleBackCover {
		return comicSectionBack
	}
	return comicPageTypeOf(page).Section
}

// comicPageIsStory reports whether a page is story content: an interior page
// of the story type. Only story pages take a printed page number, join the
// EPUB's page list, and carry the bodymatter landmark.
func comicPageIsStory(page ComicPage) bool {
	return page.Role == "" && comicPageTypeOf(page).Section == comicSectionStory
}

// ComicMediaRef pins one image artifact the comic uses — CompositionMediaRef
// scaled to stills: an absolute Path plus the owning conversation (the
// cross-conversation reference shape), and a facts snapshot of the pixel
// size measured when the ref enters the document. The renderer re-reads the
// file at render time, so a stale snapshot costs crop precision, never
// correctness.
type ComicMediaRef struct {
	ArtifactID     string `json:"artifactId"`
	ConversationID string `json:"conversationId,omitempty"`
	// Path is the absolute path of the artifact file on disk.
	Path     string `json:"path"`
	MimeType string `json:"mimeType,omitempty"`
	// Kind is always "image" — the comic takes stills only.
	Kind   string `json:"kind"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

// ComicPoint is one polygon vertex in normalized page coordinates — [0,1] on
// both axes, y growing downward (SVG space). Normalized points keep the
// document resolution-independent: the page's aspect ratio decides the
// pixel canvas at render time, never the stored geometry.
type ComicPoint struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// ComicPanelImage is the image clipped inside a panel. Fit "cover" (the
// default) fills the polygon and crops the overflow around a focal point —
// dragging the image inside the panel moves the focus; "contain" fits the
// whole image inside the polygon and rests it on the panel's empty color.
// Zoom multiplies the cover scale so a panel can push in on a detail. The
// fields are always written (no omitempty): the editor emits explicit values,
// so a document missing them is a hand-written one, and validation clamps the
// zero decode onto the sane reading (fit → cover, zoom → 1, focus stays 0 —
// the top-left corner it names).
type ComicPanelImage struct {
	Ref ComicMediaRef `json:"ref"`
	Fit string        `json:"fit"`
	// FocusX/FocusY pick which part of the image a cover crop shows — the
	// normalized focal point, 0.5/0.5 (dead center) in editor-written docs.
	FocusX float64 `json:"focusX"`
	FocusY float64 `json:"focusY"`
	// Zoom multiplies the cover scale, clamped to [1,4]; 1 = fill exactly.
	Zoom float64 `json:"zoom"`
}

// ComicPanel is one frame on the page: a closed polygon of 3–16 vertices
// with an optional image. The polygon IS the schema — a rectangular panel is
// the 4-point case, so a regular grid and a jagged irregular frame validate
// and render identically. Panels may overlap (comic grammar's insets and
// breakouts): later panels in the page's array paint on top. Panels carry no
// per-panel border in v1 — the book's Style draws every frame the same,
// which keeps the document small and the inspector honest; a per-panel
// override (borderless splash pages) is a deliberate later addition.
type ComicPanel struct {
	ID     string           `json:"id"`
	Points []ComicPoint     `json:"points"`
	Image  *ComicPanelImage `json:"image,omitempty"`
}

// ComicTail aims a balloon at its speaker: one normalized point on the PAGE
// (not the box — a dragged balloon keeps its aim), where the tail's tip
// points. The tail's base sits on the bubble's edge toward the tip, computed
// at render time.
type ComicTail struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// ComicText is one lettering element on a page — a speech balloon (an
// ellipse with an optional tail), a caption box (a rectangle, the
// narrator's voice), a sound-effect burst (a jagged star), or plain text (no
// shape: a title, a credit, or a copyright line, drawn with an outline so it
// reads over art). The box is a normalized rectangle the shape fits inside
// (and plain text is laid out inside); text wraps inside it at the element's
// font scale. Texts are PAGE-level, not panel children: balloons and
// captions float over or between panels freely, and later texts paint over
// earlier ones (array order is paint order, panels' rule).
type ComicText struct {
	ID     string  `json:"id"`
	Kind   string  `json:"kind"`
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
	Text   string  `json:"text"`
	// Size is the font scale multiplier, clamped to [0.5, 4]; always
	// written (the editor emits explicit values — a hand-written document
	// without one, or with a non-positive one, reads the default 1).
	Size float64    `json:"size"`
	Tail *ComicTail `json:"tail,omitempty"`
}

// ComicPage is one page of the book: its own aspect ratio and its panels in
// paint order. Aspect names a comicAspectPresets entry, or "custom" to take
// CustomAspect (width ÷ height) directly. Role is "" or a cover role
// (comicRoleFrontCover / comicRoleBackCover); a front cover must be the first
// page and a back cover the last. Alt is the page's accessibility description —
// what the page shows, for readers who can't see it. Type is "" (a story
// page) or a comicPageTypes name saying what the page IS — a copyright page,
// a dedication, an about-the-creator page — which an export reads for page
// numbering, the table of contents, and landmarks. A cover carries no type:
// its role already says what it is.
type ComicPage struct {
	ID           string       `json:"id"`
	Aspect       string       `json:"aspect,omitempty"`
	CustomAspect float64      `json:"customAspect,omitempty"`
	Role         string       `json:"role,omitempty"`
	Type         string       `json:"type,omitempty"`
	Alt          string       `json:"alt,omitempty"`
	Panels       []ComicPanel `json:"panels"`
	Texts        []ComicText  `json:"texts"`
}

// ComicStyle is the book's chrome: the gutter between panels and the panel
// border stroke, both fractions of page width so the whole book scales with
// the export size untouched.
type ComicStyle struct {
	Gutter float64 `json:"gutter,omitempty"`
	Border float64 `json:"border,omitempty"`
}

// ComicPublication is the book's publishing metadata — what an export writes
// into the EPUB package document, the PDF info dictionary, and the publishing
// notes. The book's title is ComicDoc.Name. Saving never refuses on these
// fields (a half-typed ISBN must not block a layout save): validateComicDoc
// trims them and normalizes the two that have defaults, and
// comicPublicationProblems names what an export needs before it will run.
// Identifier is the book's stable UUID, minted once on the first save that
// carries a publication block and never regenerated — it is the EPUB's
// dc:identifier, so a re-export must keep it or reading systems treat the
// book as a new publication. Keywords are comma-separated.
type ComicPublication struct {
	Subtitle         string `json:"subtitle,omitempty"`
	Author           string `json:"author,omitempty"`
	Illustrator      string `json:"illustrator,omitempty"`
	Publisher        string `json:"publisher,omitempty"`
	Description      string `json:"description,omitempty"`
	Series           string `json:"series,omitempty"`
	SeriesNumber     string `json:"seriesNumber,omitempty"`
	Language         string `json:"language,omitempty"`
	PublicationDate  string `json:"publicationDate,omitempty"`
	Copyright        string `json:"copyright,omitempty"`
	ISBN             string `json:"isbn,omitempty"`
	Keywords         string `json:"keywords,omitempty"`
	AgeRange         string `json:"ageRange,omitempty"`
	ReadingDirection string `json:"readingDirection,omitempty"`
	AIContent        string `json:"aiContent,omitempty"`
	Identifier       string `json:"identifier,omitempty"`
}

// ComicDoc is the whole editable book — what a cbc_ artifact stores and what
// the editor edits. Revisions are immutable snapshots: every save writes a
// fresh artifact (the composition rule). Unplaced holds images picked into
// the document but not yet assigned a panel — the seeded draft's holding
// area ("nothing is arranged"): they persist with the book, so a reopen
// never loses an image the user picked but hadn't placed. Publication is nil
// until the book's details are filled in.
type ComicDoc struct {
	SchemaVersion int               `json:"schemaVersion"`
	Name          string            `json:"name,omitempty"`
	Pages         []ComicPage       `json:"pages"`
	Unplaced      []ComicMediaRef   `json:"unplaced"`
	Style         ComicStyle        `json:"style"`
	Publication   *ComicPublication `json:"publication,omitempty"`
}

// comicArtifactExtension reports ".json" when a history content entry is a
// comic artifact. The Type field is the identity (several things could share
// .json); the extension check keeps a hand-renamed artifact from masquerading
// — the same two-step read as compositionArtifactExtension.
func comicArtifactExtension(content HistoryContent) string {
	if content.Type != "comic" {
		return ""
	}
	if strings.ToLower(filepath.Ext(content.Path)) == ".json" {
		return ".json"
	}
	if strings.EqualFold(content.MimeType, "application/json") {
		return ".json"
	}
	return ""
}

// parseComicDoc decodes artifact bytes into a document. Schema versions above
// the current one refuse — a newer document may carry meanings this build
// would silently drop.
func parseComicDoc(data []byte) (ComicDoc, error) {
	var doc ComicDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return ComicDoc{}, fmt.Errorf("the comic document is not valid JSON: %w", err)
	}
	if doc.SchemaVersion > comicSchemaVersion {
		return ComicDoc{}, fmt.Errorf("comic document schema %d is newer than this build understands (%d)", doc.SchemaVersion, comicSchemaVersion)
	}
	if doc.SchemaVersion < comicSchemaVersion {
		doc.SchemaVersion = comicSchemaVersion
	}
	return doc, nil
}

// comicFinite reports whether every value is finite (NaN and ±Inf must never
// reach a persisted document — they poison every later comparison).
func comicFinite(values ...float64) bool {
	for _, value := range values {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return false
		}
	}
	return true
}

// comicClampRange pulls a value into [min, max], sending a non-finite value
// to the fallback.
func comicClampRange(value, min, max, fallback float64) float64 {
	if !comicFinite(value) {
		return fallback
	}
	if value < min {
		return min
	}
	if value > max {
		return max
	}
	return value
}

// comicPageAspect resolves a page's width ÷ height: a preset by name, the
// page's own custom ratio clamped to the sane extremes (a 25:1 sliver is a
// mistake, not a format), or the default preset when the name is unknown —
// a hand-edited document still renders.
func comicPageAspect(page ComicPage) (float64, string) {
	if page.Aspect == "custom" && comicFinite(page.CustomAspect) && page.CustomAspect > 0 {
		return comicClampRange(page.CustomAspect, comicCustomAspectMin, comicCustomAspectMax, 1), "custom"
	}
	if ratio, ok := comicAspectPresets[page.Aspect]; ok {
		return ratio, page.Aspect
	}
	return comicAspectPresets[comicDefaultAspect], comicDefaultAspect
}

// comicSignedArea is the shoelace signed area — positive when the polygon
// winds clockwise in y-down space (the editor's SVG screen orientation).
func comicSignedArea(points []ComicPoint) float64 {
	sum := 0.0
	for i := range points {
		a := points[i]
		b := points[(i+1)%len(points)]
		sum += a.X*b.Y - b.X*a.Y
	}
	return sum / 2
}

// comicNormalizeWinding rewrites the ring to clockwise so both spellings of
// the same shape round-trip to the same bytes — a hand-authored
// counterclockwise polygon normalizes on save like any other clamp.
func comicNormalizeWinding(points []ComicPoint) {
	if comicSignedArea(points) < 0 {
		for i, j := 0, len(points)-1; i < j; i, j = i+1, j-1 {
			points[i], points[j] = points[j], points[i]
		}
	}
}

// comicCross is the z component of (b−a) × (p−a): which side of the line
// a→b the point p sits on.
func comicCross(a, b, p ComicPoint) float64 {
	return (b.X-a.X)*(p.Y-a.Y) - (b.Y-a.Y)*(p.X-a.X)
}

// comicSegmentsCross reports whether segment a1→a2 properly crosses b1→b2 —
// the strict straddle test. Touching at a point or riding collinear does not
// count (a vertex may legitimately sit on a far edge), and adjacent edges
// share a vertex by construction, so they can never read as a crossing.
func comicSegmentsCross(a1, a2, b1, b2 ComicPoint) bool {
	d1 := comicCross(b1, b2, a1)
	d2 := comicCross(b1, b2, a2)
	d3 := comicCross(a1, a2, b1)
	d4 := comicCross(a1, a2, b2)
	return ((d1 > 0 && d2 < 0) || (d1 < 0 && d2 > 0)) &&
		((d3 > 0 && d4 < 0) || (d3 < 0 && d4 > 0))
}

// comicSelfIntersects reports whether any two non-adjacent edges of the ring
// properly cross — the bowtie a careless vertex drag can produce and the one
// polygon state the editor refuses to build. n ≤ comicMaxPanelVertices, so
// the quadratic walk is nothing.
func comicSelfIntersects(points []ComicPoint) bool {
	n := len(points)
	for i := 0; i < n; i++ {
		for j := i + 1; j < n; j++ {
			if j == i+1 || (i == 0 && j == n-1) {
				continue // adjacent edges share a vertex
			}
			if comicSegmentsCross(points[i], points[(i+1)%n], points[j], points[(j+1)%n]) {
				return true
			}
		}
	}
	return false
}

// validateComicDoc checks and normalizes a document in place — the Go half
// of a contract the frontend's comicModel mirrors. Normalizing (canonical
// winding, clamped style and image values, filled defaults) matches what the
// editor does interactively, so a save that reaches an untouched rule still
// round-trips; the errors are for the states the editor refuses to build:
// self-intersecting or degenerate polygons, duplicate ids, unmeasured or
// non-image refs. Overlapping panels are deliberately LEGAL — insets and
// breakouts are comic grammar, and paint order resolves them.
func validateComicDoc(doc *ComicDoc) error {
	doc.Name = strings.TrimSpace(doc.Name)
	if doc.Name == "" {
		doc.Name = comicDefaultName
	}
	doc.SchemaVersion = comicSchemaVersion
	if len(doc.Pages) == 0 {
		return errors.New("a comic needs at least one page")
	}
	if len(doc.Pages) > comicMaxPages {
		return fmt.Errorf("a comic supports at most %d pages, got %d", comicMaxPages, len(doc.Pages))
	}
	if len(doc.Unplaced) > comicMaxUnplacedImages {
		return fmt.Errorf("a comic holds at most %d unplaced images, got %d", comicMaxUnplacedImages, len(doc.Unplaced))
	}
	doc.Style.Gutter = comicClampRange(doc.Style.Gutter, comicGutterMin, comicGutterMax, comicGutterDefault)
	doc.Style.Border = comicClampRange(doc.Style.Border, comicBorderMin, comicBorderMax, comicBorderDefault)
	if doc.Unplaced == nil {
		doc.Unplaced = []ComicMediaRef{}
	}
	if doc.Publication != nil {
		if err := normalizeComicPublication(doc.Publication); err != nil {
			return err
		}
	}

	seenIDs := map[string]bool{}
	claimID := func(id, label string) error {
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("%s has an empty id", label)
		}
		if seenIDs[id] {
			return fmt.Errorf("%s reuses id %q", label, id)
		}
		seenIDs[id] = true
		return nil
	}

	// The covers are pinned: one of each, the front cover first and the back
	// cover last. An export reads them off the spine's ends, so a cover
	// stranded in the middle would be both wrong and unnoticeable.
	frontCover, backCover := "", ""
	for pi := range doc.Pages {
		page := &doc.Pages[pi]
		label := fmt.Sprintf("page %d", pi+1)
		if err := claimID(page.ID, label); err != nil {
			return err
		}
		switch page.Role {
		case "", comicRoleFrontCover, comicRoleBackCover:
		default:
			return fmt.Errorf("%s has unknown role %q — a page is a story page, the front cover, or the back cover", label, page.Role)
		}
		page.Alt = strings.TrimSpace(page.Alt)
		switch page.Role {
		case comicRoleFrontCover:
			if frontCover != "" {
				return fmt.Errorf("%s is a second front cover — %s is already the front cover", label, frontCover)
			}
			if pi != 0 {
				return fmt.Errorf("the front cover must be the first page, but %s is page %d", label, pi+1)
			}
			frontCover = label
		case comicRoleBackCover:
			if backCover != "" {
				return fmt.Errorf("%s is a second back cover — %s is already the back cover", label, backCover)
			}
			if pi != len(doc.Pages)-1 {
				return fmt.Errorf("the back cover must be the last page, but %s is page %d of %d", label, pi+1, len(doc.Pages))
			}
			backCover = label
		}
		// The type says what an interior page is. A cover carries none — its
		// role already says it — and a type outside the vocabulary is a hand
		// edit.
		page.Type = strings.TrimSpace(page.Type)
		if page.Type != "" {
			if _, known := comicPageTypeByName[page.Type]; !known {
				return fmt.Errorf("%s has unknown type %q — a page is a story page (no type) or one of: %s", label, page.Type, strings.Join(comicPageTypeNames(), ", "))
			}
			if page.Role != "" {
				return fmt.Errorf("%s is a cover, which takes no page type, but carries %q", label, page.Type)
			}
		}
		switch page.Aspect {
		case "", "custom":
		default:
			if _, ok := comicAspectPresets[page.Aspect]; !ok {
				return fmt.Errorf("%s has unknown aspect %q — use a preset (%s) or \"custom\"", label, page.Aspect, strings.Join(comicAspectPresetNames, ", "))
			}
		}
		if page.Aspect == "" {
			page.Aspect = comicDefaultAspect
		}
		if page.Aspect == "custom" {
			if !comicFinite(page.CustomAspect) || page.CustomAspect <= 0 {
				return fmt.Errorf("%s's custom aspect must be a positive width ÷ height", label)
			}
			page.CustomAspect = comicClampRange(page.CustomAspect, comicCustomAspectMin, comicCustomAspectMax, 1)
		}
		if page.Panels == nil {
			page.Panels = []ComicPanel{}
		}
		if len(page.Panels) > comicMaxPanelsPerPage {
			return fmt.Errorf("%s supports at most %d panels, got %d", label, comicMaxPanelsPerPage, len(page.Panels))
		}
		for ii := range page.Panels {
			panel := &page.Panels[ii]
			panelLabel := fmt.Sprintf("%s panel %d", label, ii+1)
			if err := claimID(panel.ID, panelLabel); err != nil {
				return err
			}
			if len(panel.Points) < 3 {
				return fmt.Errorf("%s needs at least 3 vertices, got %d", panelLabel, len(panel.Points))
			}
			if len(panel.Points) > comicMaxPanelVertices {
				return fmt.Errorf("%s supports at most %d vertices, got %d", panelLabel, comicMaxPanelVertices, len(panel.Points))
			}
			for vi := range panel.Points {
				point := &panel.Points[vi]
				if !comicFinite(point.X, point.Y) {
					return fmt.Errorf("%s has a non-finite vertex", panelLabel)
				}
				// The editor clamps drags to the page; a hand edit slightly
				// out of range normalizes the same way.
				point.X = comicClampRange(point.X, 0, 1, 0)
				point.Y = comicClampRange(point.Y, 0, 1, 0)
			}
			// Self-intersection before area: a bowtie's two lobes cancel in
			// the shoelace formula, so the shape error must be named before
			// the sliver error can masquerade as one.
			comicNormalizeWinding(panel.Points)
			if comicSelfIntersects(panel.Points) {
				return fmt.Errorf("%s crosses itself — a panel polygon may not bowtie", panelLabel)
			}
			if area := math.Abs(comicSignedArea(panel.Points)); area < comicMinPanelArea {
				return fmt.Errorf("%s is too small to be a panel (area %g of the page; the minimum is %g)", panelLabel, area, comicMinPanelArea)
			}
			if panel.Image != nil {
				image := panel.Image
				if image.Ref.Kind != "image" {
					return fmt.Errorf("%s's image references %s media — comic panels hold images", panelLabel, comicRefKindPhrase(image.Ref.Kind))
				}
				if image.Ref.Width <= 0 || image.Ref.Height <= 0 {
					return fmt.Errorf("%s's image was never measured (no pixel size)", panelLabel)
				}
				switch image.Fit {
				case "", comicFitCover, comicFitContain:
				default:
					return fmt.Errorf("%s's image fit must be %q or %q, got %q", panelLabel, comicFitCover, comicFitContain, image.Fit)
				}
				if image.Fit == "" {
					image.Fit = comicFitCover
				}
				image.FocusX = comicClampRange(image.FocusX, comicFocusMin, comicFocusMax, comicFocusDefault)
				image.FocusY = comicClampRange(image.FocusY, comicFocusMin, comicFocusMax, comicFocusDefault)
				image.Zoom = comicClampRange(image.Zoom, comicZoomMin, comicZoomMax, 1)
			}
		}
		if err := comicNormalizeTexts(page, label, claimID); err != nil {
			return err
		}
	}

	for ui := range doc.Unplaced {
		ref := &doc.Unplaced[ui]
		if ref.Kind != "image" {
			return fmt.Errorf("unplaced image %d references %s media — the comic takes stills only", ui+1, comicRefKindPhrase(ref.Kind))
		}
		if ref.Width <= 0 || ref.Height <= 0 {
			return fmt.Errorf("unplaced image %d was never measured (no pixel size)", ui+1)
		}
	}
	return nil
}

// comicNormalizeTexts checks and normalizes one page's lettering — the
// texts walk of validateComicDoc. Normalizing (clamped boxes and tail
// points, defaulted font scale, a non-balloon's stray tail dropped)
// matches what the editor does interactively; the errors are for the states
// the editor refuses to build: unknown kinds, sub-floor boxes, non-finite
// geometry, duplicate ids.
func comicNormalizeTexts(page *ComicPage, label string, claimID func(id, label string) error) error {
	if page.Texts == nil {
		page.Texts = []ComicText{}
	}
	if len(page.Texts) > comicMaxTextsPerPage {
		return fmt.Errorf("%s supports at most %d text elements, got %d", label, comicMaxTextsPerPage, len(page.Texts))
	}
	for ti := range page.Texts {
		text := &page.Texts[ti]
		textLabel := fmt.Sprintf("%s text %d", label, ti+1)
		if err := claimID(text.ID, textLabel); err != nil {
			return err
		}
		switch text.Kind {
		case comicTextKindBalloon, comicTextKindCaption, comicTextKindSFX, comicTextKindPlain:
		default:
			return fmt.Errorf("%s's kind must be %q, %q, %q, or %q, got %q", textLabel, comicTextKindBalloon, comicTextKindCaption, comicTextKindSFX, comicTextKindPlain, text.Kind)
		}
		if !comicFinite(text.X, text.Y, text.Width, text.Height) {
			return fmt.Errorf("%s has a non-finite box", textLabel)
		}
		text.X = comicClampRange(text.X, 0, 1, 0)
		text.Y = comicClampRange(text.Y, 0, 1, 0)
		text.Width = comicClampRange(text.Width, 0, 1, 0)
		text.Height = comicClampRange(text.Height, 0, 1, 0)
		if text.Width < comicTextMinDimension || text.Height < comicTextMinDimension {
			return fmt.Errorf("%s's box is too small (the minimum is %g of the page per side)", textLabel, comicTextMinDimension)
		}
		if !comicFinite(text.Size) || text.Size <= 0 {
			text.Size = 1
		}
		text.Size = comicClampRange(text.Size, comicTextSizeMin, comicTextSizeMax, 1)
		if text.Kind != comicTextKindBalloon {
			text.Tail = nil // only balloons aim at a speaker
			continue
		}
		if text.Tail == nil {
			continue
		}
		if !comicFinite(text.Tail.X, text.Tail.Y) {
			return fmt.Errorf("%s has a non-finite tail point", textLabel)
		}
		text.Tail.X = comicClampRange(text.Tail.X, 0, 1, 0)
		text.Tail.Y = comicClampRange(text.Tail.Y, 0, 1, 0)
	}
	return nil
}

// orPhrase words an unknown media kind for errors.
func comicRefKindPhrase(kind string) string {
	if strings.TrimSpace(kind) == "" {
		return "unknown"
	}
	return kind
}

// comicDocSummary words the save turn's one-line record.
func comicDocSummary(doc ComicDoc) string {
	panels := 0
	for _, page := range doc.Pages {
		panels += len(page.Panels)
	}
	aspect := comicDefaultAspect
	if len(doc.Pages) > 0 {
		_, aspect = comicPageAspect(doc.Pages[0])
	}
	return fmt.Sprintf("%s · %s · %s format", comicPlural(len(doc.Pages), "page"), comicPlural(panels, "panel"), aspect)
}

// comicPlural renders "1 page" / "3 pages".
func comicPlural(count int, noun string) string {
	if count == 1 {
		return fmt.Sprintf("1 %s", noun)
	}
	return fmt.Sprintf("%d %ss", count, noun)
}

// comicCoverPage finds the page carrying a role (its index and the page), or
// -1 when the book has none.
func comicCoverPage(doc ComicDoc, role string) int {
	for pi := range doc.Pages {
		if doc.Pages[pi].Role == role {
			return pi
		}
	}
	return -1
}

// normalizeComicPublication trims the publication block and fills its two
// defaults — language and reading direction — so a saved book always tells
// an export both. The identifier is minted here too: the first save of a
// book with publication details gives it the UUID every later export reuses.
// Only the enum can fail: the direction comes from a picker, so a value
// outside it is a hand edit. The free-text fields are trimmed and stored as
// typed — comicPublicationProblems judges them when an export needs them.
func normalizeComicPublication(publication *ComicPublication) error {
	publication.Subtitle = strings.TrimSpace(publication.Subtitle)
	publication.Author = strings.TrimSpace(publication.Author)
	publication.Illustrator = strings.TrimSpace(publication.Illustrator)
	publication.Publisher = strings.TrimSpace(publication.Publisher)
	publication.Description = strings.TrimSpace(publication.Description)
	publication.Series = strings.TrimSpace(publication.Series)
	publication.SeriesNumber = strings.TrimSpace(publication.SeriesNumber)
	publication.Language = strings.ToLower(strings.TrimSpace(publication.Language))
	if publication.Language == "" {
		publication.Language = comicDefaultLanguage
	}
	publication.PublicationDate = strings.TrimSpace(publication.PublicationDate)
	publication.Copyright = strings.TrimSpace(publication.Copyright)
	publication.ISBN = strings.TrimSpace(publication.ISBN)
	publication.Keywords = strings.TrimSpace(publication.Keywords)
	publication.AgeRange = strings.TrimSpace(publication.AgeRange)
	publication.ReadingDirection = strings.ToLower(strings.TrimSpace(publication.ReadingDirection))
	switch publication.ReadingDirection {
	case "":
		publication.ReadingDirection = comicReadingLTR
	case comicReadingLTR, comicReadingRTL:
	default:
		return fmt.Errorf("the reading direction must be %q or %q, got %q", comicReadingLTR, comicReadingRTL, publication.ReadingDirection)
	}
	publication.AIContent = strings.TrimSpace(publication.AIContent)
	if strings.TrimSpace(publication.Identifier) == "" {
		publication.Identifier = comicNewUUID()
	}
	return nil
}

// comicNewUUID mints a version-4 (random) UUID — the book identifier an EPUB
// carries as urn:uuid. crypto/rand, like every other id the app mints; if the
// system RNG ever refused, the clock still yields a UUID-shaped identifier
// rather than failing a save over it.
func comicNewUUID() string {
	var bytes [16]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		seed := time.Now().UnixNano() ^ int64(os.Getpid())<<32
		for i := range bytes {
			seed ^= seed << 13
			seed ^= seed >> 7
			seed ^= seed << 17
			bytes[i] = byte(seed)
		}
	}
	bytes[6] = (bytes[6] & 0x0f) | 0x40 // version 4
	bytes[8] = (bytes[8] & 0x3f) | 0x80 // RFC 4122 variant
	hex := fmt.Sprintf("%x", bytes)
	return hex[0:8] + "-" + hex[8:12] + "-" + hex[12:16] + "-" + hex[16:20] + "-" + hex[20:32]
}

// comicPublicationFor resolves the publication details an export reads: the
// book's own block when it has one, otherwise the defaults a schema-1
// document implies (no author, English, left-to-right).
func comicPublicationFor(doc ComicDoc) ComicPublication {
	if doc.Publication != nil {
		return *doc.Publication
	}
	return ComicPublication{Language: comicDefaultLanguage, ReadingDirection: comicReadingLTR}
}

// comicCommaList splits a comma-separated field — keywords, or the names of
// several writers or illustrators — trimmed and empty-free.
func comicCommaList(field string) []string {
	result := []string{}
	for _, item := range strings.Split(field, ",") {
		if item = strings.TrimSpace(item); item != "" {
			result = append(result, item)
		}
	}
	return result
}

// comicISBNValidation reports whether an ISBN-10 or ISBN-13 checks out, and
// returns its ISBN-13 spelling when the check passes.
func comicISBNValidation(isbn string) (string, bool) {
	digits := strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(isbn, "-", ""), " ", ""))
	check10 := func(s string) bool {
		if len(s) != 10 {
			return false
		}
		sum := 0
		for i := 0; i < 9; i++ {
			if s[i] < '0' || s[i] > '9' {
				return false
			}
			sum += int(s[i]-'0') * (10 - i)
		}
		if s[9] != 'X' && (s[9] < '0' || s[9] > '9') {
			return false
		}
		if s[9] == 'X' {
			sum += 10
		} else {
			sum += int(s[9] - '0')
		}
		return sum%11 == 0
	}
	check13 := func(s string) bool {
		if len(s) != 13 {
			return false
		}
		sum := 0
		for i := 0; i < 13; i++ {
			if s[i] < '0' || s[i] > '9' {
				return false
			}
			if i == 12 {
				if (10-sum%10)%10 != int(s[i]-'0') {
					return false
				}
				break
			}
			if i%2 == 1 {
				sum += 3 * int(s[i]-'0')
			} else {
				sum += int(s[i] - '0')
			}
		}
		return true
	}
	switch {
	case check13(digits):
		return digits, true
	case check10(digits):
		// ISBN-10 converts to 978 + the first nine digits + a fresh check.
		base := "978" + digits[:9]
		sum := 0
		for i := 0; i < 12; i++ {
			value := int(base[i] - '0')
			if i%2 == 1 {
				value *= 3
			}
			sum += value
		}
		return base + fmt.Sprint((10-sum%10)%10), true
	}
	return "", false
}

// seedComicDoc builds a starting book from resolved image refs — the
// seeded-only contract: images land in the unplaced tray exactly as if the
// user had picked them from the picker in that order, and nothing is
// arranged (no panels are built — arranging the frames is the human's half
// of the loop). One blank page in the default format opens ready to draw on.
func seedComicDoc(name string, refs []ComicMediaRef) ComicDoc {
	doc := ComicDoc{
		SchemaVersion: comicSchemaVersion,
		Name:          strings.TrimSpace(name),
		Pages: []ComicPage{{
			ID:     randomID("cpg"),
			Aspect: comicDefaultAspect,
			Panels: []ComicPanel{},
			Texts:  []ComicText{},
		}},
		Unplaced: []ComicMediaRef{},
		Style:    ComicStyle{Gutter: comicGutterDefault, Border: comicBorderDefault},
	}
	if doc.Name == "" {
		doc.Name = comicDefaultName
	}
	doc.Unplaced = append(doc.Unplaced, refs...)
	return doc
}

// comicSeedFit contains the placement an image-per-page seed writes. "contain"
// is the default: the whole image rests inside the page on the empty colour,
// and nothing is ever cropped without the user asking.
var comicSeedFit = map[string]bool{comicFitContain: true, comicFitCover: true}

// seedComicPages builds a book with ONE image per page — the imported-comic
// path, where the art already IS the page: each ref becomes a page carrying
// a single full-bleed panel. The page takes its shape from pageAspect (a
// preset name) or, when pageAspect is comicOriginalAspect, from the image's
// own ratio, so nothing is letterboxed or cropped. fit names the panel
// placement (contain unless the caller asks for cover). The first image is
// the front cover. Refs past the page cap are dropped — the caller reports
// the count.
func seedComicPages(name string, refs []ComicMediaRef, pageAspect, fit string) ComicDoc {
	if !comicSeedFit[fit] {
		fit = comicFitContain
	}
	pages := make([]ComicPage, 0, min(len(refs), comicMaxPages))
	for index, ref := range refs {
		if index >= comicMaxPages {
			break
		}
		aspect, custom := pageAspect, 0.0
		if aspect == "" || aspect == comicOriginalAspect {
			ratio := 1.0
			if ref.Width > 0 && ref.Height > 0 {
				ratio = comicClampRange(float64(ref.Width)/float64(ref.Height), comicCustomAspectMin, comicCustomAspectMax, 1)
			}
			aspect, custom = "custom", ratio
		} else if _, ok := comicAspectPresets[aspect]; !ok {
			aspect = comicDefaultAspect
		}
		role := ""
		if index == 0 {
			role = comicRoleFrontCover
		}
		pages = append(pages, ComicPage{
			ID:     randomID("cpg"),
			Aspect: aspect, CustomAspect: custom,
			Role: role,
			Panels: []ComicPanel{{
				ID:     randomID("pnl"),
				Points: []ComicPoint{{X: 0, Y: 0}, {X: 1, Y: 0}, {X: 1, Y: 1}, {X: 0, Y: 1}},
				Image:  &ComicPanelImage{Ref: ref, Fit: fit, FocusX: comicFocusDefault, FocusY: comicFocusDefault, Zoom: 1},
			}},
			Texts: []ComicText{},
		})
	}
	doc := ComicDoc{
		SchemaVersion: comicSchemaVersion,
		Name:          strings.TrimSpace(name),
		Pages:         pages,
		Unplaced:      []ComicMediaRef{},
		Style:         ComicStyle{Gutter: comicGutterDefault, Border: comicBorderDefault},
	}
	if doc.Name == "" {
		doc.Name = comicDefaultName
	}
	if len(doc.Pages) == 0 {
		// An import that brought nothing still opens on a blank page.
		doc.Pages = seedComicDoc(name, nil).Pages
	}
	return doc
}

// writeComicArtifact persists a document as a fresh cbc_<hex>.json artifact —
// the identity the editor reopens, the assets panel lists, and an export
// pins. The write is verified by parsing it back (the content-detected
// idiom: junk never lands under a cbc_ name).
func writeComicArtifact(artifactsDir string, doc ComicDoc) (HistoryContent, error) {
	if err := validateComicDoc(&doc); err != nil {
		return HistoryContent{}, err
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return HistoryContent{}, err
	}
	data = append(data, '\n')
	if _, err := parseComicDoc(data); err != nil {
		return HistoryContent{}, fmt.Errorf("the rendered comic document failed its own parse: %w", err)
	}
	artifactID := randomID("cbc")
	filename := artifactID + ".json"
	if err := os.WriteFile(filepath.Join(artifactsDir, filename), data, 0644); err != nil {
		return HistoryContent{}, err
	}
	return HistoryContent{
		Type:       "comic",
		ArtifactID: artifactID,
		Path:       filepath.ToSlash(filepath.Join("artifacts", filename)),
		MimeType:   "application/json",
	}, nil
}

// comicMissingRefs lists the artifact ids whose files are gone on disk — the
// composer's identify-only report. An id reports missing when ANY reference
// to it names a missing file (the same art placed twice with divergent paths
// must not hide the dangling one behind the live one). The document keeps
// the entries (the book stays intact); the editor flags them and an export
// refuses while any remain.
func comicMissingRefs(doc ComicDoc) []string {
	seen := map[string]bool{}
	order := []string{}
	dangling := map[string]bool{}
	check := func(ref ComicMediaRef) {
		if ref.ArtifactID == "" {
			return
		}
		if !seen[ref.ArtifactID] {
			seen[ref.ArtifactID] = true
			order = append(order, ref.ArtifactID)
		}
		if _, err := os.Stat(ref.Path); err != nil {
			dangling[ref.ArtifactID] = true
		}
	}
	for _, page := range doc.Pages {
		for _, panel := range page.Panels {
			if panel.Image != nil {
				check(panel.Image.Ref)
			}
		}
	}
	for _, ref := range doc.Unplaced {
		check(ref)
	}
	missing := []string{}
	for _, id := range order {
		if dangling[id] {
			missing = append(missing, id)
		}
	}
	return missing
}
