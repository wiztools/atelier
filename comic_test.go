package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func testImageRef(id string) ComicMediaRef {
	return ComicMediaRef{ArtifactID: id, Path: "/tmp/" + id + ".png", Kind: "image", Width: 800, Height: 600}
}

// comicRect builds a clockwise axis-aligned rectangle — the 4-point panel.
func comicRect(x, y, w, h float64) []ComicPoint {
	return []ComicPoint{
		{X: x, Y: y},
		{X: x + w, Y: y},
		{X: x + w, Y: y + h},
		{X: x, Y: y + h},
	}
}

// comicBowtie builds the canonical self-crossing quadrilateral: two triangles
// joined at a pinch, the shape a careless vertex drag produces.
func comicBowtie() []ComicPoint {
	return []ComicPoint{
		{X: 0.1, Y: 0.1},
		{X: 0.9, Y: 0.9},
		{X: 0.9, Y: 0.1},
		{X: 0.1, Y: 0.9},
	}
}

func validComicDoc() ComicDoc {
	return ComicDoc{
		SchemaVersion: comicSchemaVersion,
		Name:          "Issue #1",
		Pages: []ComicPage{{
			ID:     "p1",
			Aspect: "comic",
			Panels: []ComicPanel{
				{ID: "pnl1", Points: comicRect(0.05, 0.05, 0.9, 0.4)},
				{ID: "pnl2", Points: comicRect(0.05, 0.5, 0.44, 0.45), Image: &ComicPanelImage{Ref: testImageRef("img_1")}},
			},
		}},
		Unplaced: []ComicMediaRef{testImageRef("img_2")},
		Style:    ComicStyle{Gutter: comicGutterDefault, Border: comicBorderDefault},
	}
}

func TestComicArtifactExtension(t *testing.T) {
	cases := []struct {
		content HistoryContent
		want    string
	}{
		{HistoryContent{Type: "comic", Path: "artifacts/cbc_a.json", MimeType: "application/json"}, ".json"},
		{HistoryContent{Type: "comic", MimeType: "application/json"}, ".json"},
		{HistoryContent{Type: "comic", Path: "artifacts/cbc_a.txt", MimeType: "text/plain"}, ""},
		{HistoryContent{Type: "composition", Path: "artifacts/cmp_a.json", MimeType: "application/json"}, ""},
		{HistoryContent{Type: "video", Path: "artifacts/vid_a.json"}, ""},
	}
	for _, tc := range cases {
		if got := comicArtifactExtension(tc.content); got != tc.want {
			t.Fatalf("comicArtifactExtension(%+v) = %q, want %q", tc.content, got, tc.want)
		}
	}
}

func TestValidateComicDocNormalizes(t *testing.T) {
	doc := ComicDoc{
		Name:          "  ",
		SchemaVersion: 0,
		Pages: []ComicPage{{
			ID:     "p1",
			Aspect: "",
			Panels: []ComicPanel{
				// Counterclockwise winding and out-of-range vertices
				// normalize onto the canonical form.
				{ID: "pnl1", Points: []ComicPoint{
					{X: 0, Y: 0.4},
					{X: 0.9, Y: 0.4},
					{X: 0.9, Y: 0.05},
					{X: 0, Y: 0.05},
				}},
				// Overlap with panel 1 is LEGAL — the inset idiom; paint
				// order resolves it.
				{ID: "pnl2", Points: comicRect(0.6, 0.3, 0.35, 0.3), Image: &ComicPanelImage{
					Ref:    testImageRef("img_1"),
					Fit:    "",
					FocusX: -1,
					FocusY: 2,
					Zoom:   9,
				}},
			},
		}},
		Style: ComicStyle{Gutter: -3, Border: 2},
	}
	if err := validateComicDoc(&doc); err != nil {
		t.Fatalf("validateComicDoc returned error: %v", err)
	}
	if doc.Name != comicDefaultName || doc.SchemaVersion != comicSchemaVersion {
		t.Fatalf("name/schema = %q/%d", doc.Name, doc.SchemaVersion)
	}
	if doc.Pages[0].Aspect != comicDefaultAspect {
		t.Fatalf("aspect = %q, want the default preset", doc.Pages[0].Aspect)
	}
	panel1 := doc.Pages[0].Panels[0]
	if got := comicSignedArea(panel1.Points); got <= 0 {
		t.Fatalf("panel winding = %g signed area, want positive (clockwise)", got)
	}
	image := doc.Pages[0].Panels[1].Image
	if image.Fit != comicFitCover || image.FocusX != comicFocusMin || image.FocusY != comicFocusMax || image.Zoom != comicZoomMax {
		t.Fatalf("image = %+v, want cover default and clamped focus/zoom", image)
	}
	if doc.Style.Gutter != comicGutterMin || doc.Style.Border != comicBorderMax {
		t.Fatalf("style = %+v, want clamped gutter/border", doc.Style)
	}

	// Nil slices normalize to empty arrays so the wire never carries null.
	empty := ComicDoc{Pages: []ComicPage{{ID: "p1"}}}
	if err := validateComicDoc(&empty); err != nil {
		t.Fatalf("empty doc returned error: %v", err)
	}
	if empty.Unplaced == nil || empty.Pages[0].Panels == nil {
		t.Fatal("empty doc kept nil slices")
	}
	if empty.Pages[0].Aspect != comicDefaultAspect {
		t.Fatalf("empty doc aspect = %q", empty.Pages[0].Aspect)
	}
}

func TestValidateComicDocRefusals(t *testing.T) {
	page := func(id string, panels ...ComicPanel) ComicPage {
		return ComicPage{ID: id, Panels: panels}
	}
	panel := func(id string, points []ComicPoint) ComicPanel {
		return ComicPanel{ID: id, Points: points}
	}
	imagePanel := func(id string, image *ComicPanelImage) ComicPanel {
		return ComicPanel{ID: id, Points: comicRect(0.1, 0.1, 0.5, 0.5), Image: image}
	}
	tooManyPages := make([]ComicPage, comicMaxPages+1)
	for i := range tooManyPages {
		tooManyPages[i] = page("p" + string(rune('a'+i%26)) + string(rune('a'+i/26)))
	}
	tooManyPanels := make([]ComicPanel, comicMaxPanelsPerPage+1)
	for i := range tooManyPanels {
		tooManyPanels[i] = panel("pnl"+string(rune('a'+i%26))+string(rune('a'+i/26)), comicRect(0, 0, 0.2, 0.2))
	}
	tooManyVertices := make([]ComicPoint, comicMaxPanelVertices+1)
	for i := range tooManyVertices {
		tooManyVertices[i] = ComicPoint{X: 0.1, Y: 0.1}
	}
	tooManyUnplaced := make([]ComicMediaRef, comicMaxUnplacedImages+1)
	for i := range tooManyUnplaced {
		tooManyUnplaced[i] = testImageRef("img" + string(rune('a'+i%26)) + string(rune('a'+i/26)))
	}
	cases := []struct {
		name string
		doc  ComicDoc
		want string
	}{
		{"no pages", ComicDoc{}, "at least one page"},
		{"too many pages", ComicDoc{Pages: tooManyPages}, fmt.Sprintf("at most %d pages", comicMaxPages)},
		{"too many panels", ComicDoc{Pages: []ComicPage{{ID: "p1", Panels: tooManyPanels}}}, "at most 24 panels"},
		{"too many vertices", ComicDoc{Pages: []ComicPage{page("p1", panel("pnl1", tooManyVertices))}}, "at most 16 vertices"},
		{"too few vertices", ComicDoc{Pages: []ComicPage{page("p1", panel("pnl1", comicRect(0, 0, 0.5, 0.5)[:2]))}}, "at least 3 vertices"},
		{"unknown aspect", ComicDoc{Pages: []ComicPage{{ID: "p1", Aspect: "cinemascope"}}}, "unknown aspect"},
		{"zero custom aspect", ComicDoc{Pages: []ComicPage{{ID: "p1", Aspect: "custom"}}}, "positive width ÷ height"},
		{"negative custom aspect", ComicDoc{Pages: []ComicPage{{ID: "p1", Aspect: "custom", CustomAspect: -2}}}, "positive width ÷ height"},
		{"empty page id", ComicDoc{Pages: []ComicPage{{Panels: []ComicPanel{}}}}, "empty id"},
		{"empty panel id", ComicDoc{Pages: []ComicPage{page("p1", panel("", comicRect(0, 0, 0.5, 0.5)))}}, "empty id"},
		{"duplicate page id", ComicDoc{Pages: []ComicPage{page("p1"), page("p1")}}, "reuses id"},
		{"duplicate panel id across pages", ComicDoc{Pages: []ComicPage{page("p1", panel("pnl1", comicRect(0, 0, 0.5, 0.5))), page("p2", panel("pnl1", comicRect(0, 0, 0.5, 0.5)))}}, "reuses id"},
		{"bowtie panel", ComicDoc{Pages: []ComicPage{page("p1", panel("pnl1", comicBowtie()))}}, "crosses itself"},
		{"degenerate sliver", ComicDoc{Pages: []ComicPage{page("p1", panel("pnl1", []ComicPoint{{X: 0, Y: 0}, {X: 1, Y: 0}, {X: 0, Y: 0.0001}}))}}, "too small"},
		{"non-finite vertex", ComicDoc{Pages: []ComicPage{page("p1", panel("pnl1", []ComicPoint{{X: 0, Y: 0}, {X: math.NaN(), Y: 0.5}, {X: 0.5, Y: 0.5}}))}}, "non-finite"},
		{"video in panel", ComicDoc{Pages: []ComicPage{page("p1", imagePanel("pnl1", &ComicPanelImage{Ref: ComicMediaRef{ArtifactID: "vid_1", Kind: "video", Path: "/tmp/vid.mp4", Width: 100, Height: 100}}))}}, "comic panels hold images"},
		{"unmeasured image in panel", ComicDoc{Pages: []ComicPage{page("p1", imagePanel("pnl1", &ComicPanelImage{Ref: ComicMediaRef{ArtifactID: "img_1", Kind: "image", Path: "/tmp/img.png"}}))}}, "never measured"},
		{"unknown fit", ComicDoc{Pages: []ComicPage{page("p1", imagePanel("pnl1", &ComicPanelImage{Ref: testImageRef("img_1"), Fit: "stretch"}))}}, "image fit must be"},
		{"video unplaced", ComicDoc{Pages: []ComicPage{page("p1")}, Unplaced: []ComicMediaRef{{ArtifactID: "aud_1", Kind: "audio", Path: "/tmp/a.wav", Width: 1, Height: 1}}}, "stills only"},
		{"unmeasured unplaced", ComicDoc{Pages: []ComicPage{page("p1")}, Unplaced: []ComicMediaRef{{ArtifactID: "img_1", Kind: "image", Path: "/tmp/i.png"}}}, "never measured"},
		{"too many unplaced", ComicDoc{Pages: []ComicPage{page("p1")}, Unplaced: tooManyUnplaced}, "at most 50 unplaced images"},
		{"unknown page role", ComicDoc{Pages: []ComicPage{{ID: "p1", Role: "insert"}}}, "unknown role"},
		{"front cover not first", ComicDoc{Pages: []ComicPage{page("p1"), {ID: "p2", Role: comicRoleFrontCover}}}, "front cover must be the first page"},
		{"back cover not last", ComicDoc{Pages: []ComicPage{{ID: "p1", Role: comicRoleBackCover}, page("p2")}}, "back cover must be the last page"},
		{"two front covers", ComicDoc{Pages: []ComicPage{{ID: "p1", Role: comicRoleFrontCover}, {ID: "p2", Role: comicRoleFrontCover}}}, "second front cover"},
		{"back cover repeated before the end", ComicDoc{Pages: []ComicPage{{ID: "p1", Role: comicRoleBackCover}, {ID: "p2", Role: comicRoleBackCover}}}, "back cover must be the last page"},
		{
			"unknown reading direction",
			ComicDoc{Pages: []ComicPage{page("p1")}, Publication: &ComicPublication{ReadingDirection: "vertical"}},
			"reading direction must be",
		},
		{"unknown page type", ComicDoc{Pages: []ComicPage{{ID: "p1", Type: "colophon"}}}, "unknown type"},
		{"typed cover", ComicDoc{Pages: []ComicPage{{ID: "p1", Role: comicRoleFrontCover, Type: "title-page"}}}, "takes no page type"},
		{"typed back cover", ComicDoc{Pages: []ComicPage{{ID: "p1", Role: comicRoleBackCover, Type: "dedication"}}}, "takes no page type"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := tc.doc
			err := validateComicDoc(&doc)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("validateComicDoc error = %v, want it to contain %q", err, tc.want)
			}
		})
	}

	// Overlapping panels are comic grammar, not an error — an inset over a
	// splash panel validates alongside the plain grid.
	inset := validComicDoc()
	inset.Pages[0].Panels = append(inset.Pages[0].Panels, ComicPanel{ID: "pnl3", Points: comicRect(0.2, 0.2, 0.3, 0.3)})
	if err := validateComicDoc(&inset); err != nil {
		t.Fatalf("overlapping panels must validate, got %v", err)
	}
}

func TestComicSelfIntersects(t *testing.T) {
	cases := []struct {
		name   string
		points []ComicPoint
		want   bool
	}{
		{"rectangle", comicRect(0.1, 0.1, 0.8, 0.8), false},
		{"concave L", []ComicPoint{
			{X: 0.1, Y: 0.1}, {X: 0.9, Y: 0.1}, {X: 0.9, Y: 0.5},
			{X: 0.5, Y: 0.5}, {X: 0.5, Y: 0.9}, {X: 0.1, Y: 0.9},
		}, false},
		{"vertex touching far edge", []ComicPoint{
			{X: 0.1, Y: 0.1}, {X: 0.9, Y: 0.1}, {X: 0.5, Y: 0.5}, {X: 0.9, Y: 0.9}, {X: 0.1, Y: 0.9},
		}, false},
		{"bowtie", comicBowtie(), true},
		{"pentagram", func() []ComicPoint {
			star := make([]ComicPoint, 5)
			for i := range star {
				angle := math.Pi/2 + float64(i)*4*math.Pi/5
				star[i] = ComicPoint{X: 0.5 + 0.4*math.Cos(angle), Y: 0.5 - 0.4*math.Sin(angle)}
			}
			return star
		}(), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := comicSelfIntersects(tc.points); got != tc.want {
				t.Fatalf("comicSelfIntersects(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestValidateComicDocTexts(t *testing.T) {
	// Texts normalize: clamped boxes and tail points, defaulted font scale,
	// a caption's stray tail dropped, nil slices filled.
	doc := ComicDoc{Pages: []ComicPage{{
		ID: "p1",
		Texts: []ComicText{
			{ID: "txt1", Kind: comicTextKindBalloon, X: -1, Y: 0.2, Width: 0.2, Height: 0.1, Text: "Hello!", Size: 0,
				Tail: &ComicTail{X: 2, Y: 0.6}},
			{ID: "txt2", Kind: comicTextKindCaption, X: 0.05, Y: 0.02, Width: 0.3, Height: 0.05, Text: "Meanwhile…", Size: 9,
				Tail: &ComicTail{X: 0.5, Y: 0.5}},
			{ID: "txt3", Kind: comicTextKindSFX, X: 0.6, Y: 0.1, Width: 0.15, Height: 0.12, Text: "POW!"},
			{ID: "txt4", Kind: comicTextKindPlain, X: 0.1, Y: 0.8, Width: 0.8, Height: 0.05, Text: "© 2026", Tail: &ComicTail{X: 0.5, Y: 0.5}},
		},
	}}}
	if err := validateComicDoc(&doc); err != nil {
		t.Fatalf("validateComicDoc returned error: %v", err)
	}
	balloon := doc.Pages[0].Texts[0]
	if balloon.X != 0 || balloon.Size != 1 {
		t.Fatalf("balloon = %+v, want clamped box and defaulted size", balloon)
	}
	if balloon.Tail == nil || balloon.Tail.X != 1 || balloon.Tail.Y != 0.6 {
		t.Fatalf("balloon tail = %+v, want clamped to the page", balloon.Tail)
	}
	caption := doc.Pages[0].Texts[1]
	if caption.Size != comicTextSizeMax {
		t.Fatalf("caption size = %g, want the ceiling", caption.Size)
	}
	if caption.Tail != nil {
		t.Fatalf("caption tail = %+v, want dropped", caption.Tail)
	}
	if doc.Pages[0].Texts[2].Kind != comicTextKindSFX {
		t.Fatalf("sfx = %+v", doc.Pages[0].Texts[2])
	}
	if plain := doc.Pages[0].Texts[3]; plain.Kind != comicTextKindPlain || plain.Tail != nil || plain.Size != 1 {
		t.Fatalf("plain = %+v, want kept, tailless, defaulted size", plain)
	}

	tooMany := make([]ComicText, comicMaxTextsPerPage+1)
	for i := range tooMany {
		tooMany[i] = ComicText{ID: fmt.Sprintf("txt_%02d", i), Kind: comicTextKindCaption, X: 0.1, Y: 0.1, Width: 0.2, Height: 0.05}
	}
	cases := []struct {
		name string
		text ComicText
		want string
	}{
		{"unknown kind", ComicText{ID: "t", Kind: "whisper", X: 0.1, Y: 0.1, Width: 0.2, Height: 0.05}, "kind must be"},
		{"empty id", ComicText{Kind: comicTextKindCaption, X: 0.1, Y: 0.1, Width: 0.2, Height: 0.05}, "empty id"},
		{"duplicate id", ComicText{ID: "px", Kind: comicTextKindCaption, X: 0.1, Y: 0.1, Width: 0.2, Height: 0.05}, "reuses id"},
		{"non-finite box", ComicText{ID: "t", Kind: comicTextKindBalloon, X: math.NaN(), Y: 0.1, Width: 0.2, Height: 0.05}, "non-finite"},
		{"box too small", ComicText{ID: "t", Kind: comicTextKindBalloon, X: 0.1, Y: 0.1, Width: 0.01, Height: 0.05}, "too small"},
		{"non-finite tail", ComicText{ID: "t", Kind: comicTextKindBalloon, X: 0.1, Y: 0.1, Width: 0.2, Height: 0.05, Tail: &ComicTail{X: math.Inf(1), Y: 0.5}}, "non-finite tail"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			candidate := ComicDoc{Pages: []ComicPage{{ID: "px", Texts: []ComicText{tc.text}}}}
			err := validateComicDoc(&candidate)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("validateComicDoc error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
	overflow := ComicDoc{Pages: []ComicPage{{ID: "px", Texts: tooMany}}}
	if err := validateComicDoc(&overflow); err == nil || !strings.Contains(err.Error(), "at most 20 text elements") {
		t.Fatalf("overflow error = %v", err)
	}
}

// The page-type vocabulary is the contract three exports read (numbering,
// the table of contents, landmarks), so its shape is pinned: unique names,
// a label and a known section for every entry, the story page first, and
// orders that are unique within a section — Insert relies on the order to
// place a new page, and two entries sharing one would make that ambiguous.
func TestComicPageTypes(t *testing.T) {
	names := map[string]bool{}
	orders := map[string]map[int]string{}
	for index, entry := range comicPageTypes {
		if names[entry.Name] {
			t.Fatalf("page type %q is listed twice", entry.Name)
		}
		names[entry.Name] = true
		if strings.TrimSpace(entry.Label) == "" {
			t.Fatalf("page type %q has no label", entry.Name)
		}
		if entry.Section != comicSectionFront && entry.Section != comicSectionStory && entry.Section != comicSectionBack {
			t.Fatalf("page type %q has unknown section %q", entry.Name, entry.Section)
		}
		if index == 0 && (entry.Name != "" || entry.Section != comicSectionStory) {
			t.Fatalf("the first page type must be the story page, got %+v", entry)
		}
		if entry.Section == comicSectionStory && entry.Name != "" {
			t.Fatalf("page type %q is a typed story page; only the empty type is story content", entry.Name)
		}
		if orders[entry.Section] == nil {
			orders[entry.Section] = map[int]string{}
		}
		if other, taken := orders[entry.Section][entry.Order]; taken {
			t.Fatalf("page types %q and %q share order %d in section %q", other, entry.Name, entry.Order, entry.Section)
		}
		orders[entry.Section][entry.Order] = entry.Name
	}
	if got := comicPageTypeNames(); len(got) != len(comicPageTypes)-1 || got[0] != "title-page" {
		t.Fatalf("comicPageTypeNames() = %v, want every non-story type in order", got)
	}

	// A cover takes the section of the end it sits at; an untyped interior
	// page is story; a typed one belongs to its type's section.
	if comicPageSection(ComicPage{Role: comicRoleFrontCover}) != comicSectionFront {
		t.Fatal("the front cover is front matter")
	}
	if comicPageSection(ComicPage{Role: comicRoleBackCover}) != comicSectionBack {
		t.Fatal("the back cover is back matter")
	}
	if !comicPageIsStory(ComicPage{}) {
		t.Fatal("an untyped interior page is a story page")
	}
	if comicPageIsStory(ComicPage{Type: "dedication"}) || comicPageSection(ComicPage{Type: "dedication"}) != comicSectionFront {
		t.Fatal("a dedication is front matter, not story")
	}
	if comicPageIsStory(ComicPage{Role: comicRoleFrontCover}) {
		t.Fatal("the front cover is not story content")
	}
	// A mistyped page reads as a story page rather than panicking a display.
	if entry := comicPageTypeOf(ComicPage{Type: "colophon"}); entry.Name != "" {
		t.Fatalf("an unknown type resolved to %+v, want the story page", entry)
	}

	// Validation trims the type and keeps it; an older document's untyped
	// pages round-trip.
	typed := validComicDoc()
	typed.Pages[0].Type = "  dedication "
	if err := validateComicDoc(&typed); err != nil {
		t.Fatalf("typed page refused: %v", err)
	}
	if typed.Pages[0].Type != "dedication" || typed.SchemaVersion != comicSchemaVersion {
		t.Fatalf("type/schema = %q/%d, want trimmed type and the current schema", typed.Pages[0].Type, typed.SchemaVersion)
	}
	legacy, err := json.Marshal(validComicDoc())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(legacy), `"type"`) {
		t.Fatalf("an untyped page must not carry a type on the wire: %s", legacy)
	}
}

func TestComicPageAspect(t *testing.T) {
	if ratio, name := comicPageAspect(ComicPage{Aspect: "manga"}); ratio != 5.0/7.5 || name != "manga" {
		t.Fatalf("manga = %g/%q", ratio, name)
	}
	if ratio, name := comicPageAspect(ComicPage{Aspect: "instagram"}); ratio != 4.0/5.0 || name != "instagram" {
		t.Fatalf("instagram = %g/%q", ratio, name)
	}
	if ratio, name := comicPageAspect(ComicPage{Aspect: "graphic-novel"}); ratio != 6.0/9.0 || name != "graphic-novel" {
		t.Fatalf("graphic novel = %g/%q", ratio, name)
	}
	if ratio, name := comicPageAspect(ComicPage{Aspect: "large-graphic-novel"}); ratio != 7.0/10.0 || name != "large-graphic-novel" {
		t.Fatalf("large graphic novel = %g/%q", ratio, name)
	}
	if ratio, name := comicPageAspect(ComicPage{Aspect: "a5-comic"}); ratio != 148.0/210.0 || name != "a5-comic" {
		t.Fatalf("A5 comic = %g/%q", ratio, name)
	}
	if ratio, _ := comicPageAspect(ComicPage{Aspect: "custom", CustomAspect: 0.1}); ratio != comicCustomAspectMin {
		t.Fatalf("extreme custom = %g, want clamped to %g", ratio, comicCustomAspectMin)
	}
	if ratio, name := comicPageAspect(ComicPage{Aspect: "hand-edited"}); name != comicDefaultAspect || ratio != comicAspectPresets[comicDefaultAspect] {
		t.Fatalf("unknown aspect = %g/%q, want the default preset", ratio, name)
	}
	if ratio, _ := comicPageAspect(ComicPage{}); ratio != comicAspectPresets[comicDefaultAspect] {
		t.Fatalf("empty aspect = %g, want the default preset", ratio)
	}
}

func TestSeedComicDoc(t *testing.T) {
	doc := seedComicDoc("  ", []ComicMediaRef{testImageRef("img_1"), testImageRef("img_2")})
	if doc.Name != comicDefaultName {
		t.Fatalf("name = %q", doc.Name)
	}
	if len(doc.Pages) != 1 || doc.Pages[0].Aspect != comicDefaultAspect || len(doc.Pages[0].Panels) != 0 {
		t.Fatalf("pages = %+v, want one blank page in the default format", doc.Pages)
	}
	if len(doc.Unplaced) != 2 || doc.Unplaced[0].ArtifactID != "img_1" || doc.Unplaced[1].ArtifactID != "img_2" {
		t.Fatalf("unplaced = %+v, want the refs in reference order", doc.Unplaced)
	}
	if doc.Style.Gutter != comicGutterDefault || doc.Style.Border != comicBorderDefault {
		t.Fatalf("style = %+v, want the house defaults", doc.Style)
	}
	if err := validateComicDoc(&doc); err != nil {
		t.Fatalf("seeded doc must validate: %v", err)
	}
}

func TestWriteComicArtifact(t *testing.T) {
	dir := t.TempDir()
	content, err := writeComicArtifact(dir, validComicDoc())
	if err != nil {
		t.Fatalf("writeComicArtifact: %v", err)
	}
	if content.Type != "comic" || !strings.HasPrefix(content.ArtifactID, "cbc_") || content.MimeType != "application/json" {
		t.Fatalf("content = %+v", content)
	}
	data, err := os.ReadFile(filepath.Join(dir, filepath.Base(content.Path)))
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	parsed, err := parseComicDoc(data)
	if err != nil {
		t.Fatalf("parse back: %v", err)
	}
	if len(parsed.Pages) != 1 || len(parsed.Pages[0].Panels) != 2 || len(parsed.Unplaced) != 1 {
		t.Fatalf("parsed doc = %+v", parsed)
	}
	if _, err := writeComicArtifact(dir, ComicDoc{}); err == nil {
		t.Fatal("a pageless doc must refuse to write")
	}
}

func TestComicMissingRefs(t *testing.T) {
	dir := t.TempDir()
	present := filepath.Join(dir, "img_here.png")
	if err := os.WriteFile(present, []byte("bytes"), 0644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	ref := func(id, path string) ComicMediaRef {
		ref := testImageRef(id)
		ref.Path = path
		return ref
	}
	doc := validComicDoc()
	doc.Pages[0].Panels[1].Image.Ref = ref("img_here", present)
	// The same absent id appears placed and unplaced — one report entry.
	doc.Unplaced = []ComicMediaRef{ref("img_gone", "/does/not/exist.png")}
	doc.Pages[0].Panels[0].Image = &ComicPanelImage{Ref: ref("img_gone", "/does/not/exist.png")}
	missing := comicMissingRefs(doc)
	if len(missing) != 1 || missing[0] != "img_gone" {
		t.Fatalf("missing = %v, want only img_gone once", missing)
	}
}

func TestComicPublicationNormalizes(t *testing.T) {
	doc := validComicDoc()
	doc.Publication = &ComicPublication{
		Author:           "  Ada Lovelace  ",
		Language:         " EN-GB ",
		ReadingDirection: " RTL ",
		Keywords:         " robots, space ,",
	}
	if err := validateComicDoc(&doc); err != nil {
		t.Fatalf("validateComicDoc returned error: %v", err)
	}
	publication := doc.Publication
	if publication.Author != "Ada Lovelace" || publication.Language != "en-gb" || publication.ReadingDirection != comicReadingRTL {
		t.Fatalf("publication was not trimmed and cased: %+v", publication)
	}
	if !uuidPattern.MatchString(publication.Identifier) {
		t.Fatalf("identifier = %q, want a version-4 UUID", publication.Identifier)
	}
	// The identifier is the book's for life: a second save keeps it.
	first := publication.Identifier
	if err := validateComicDoc(&doc); err != nil {
		t.Fatalf("second validate: %v", err)
	}
	if doc.Publication.Identifier != first {
		t.Fatalf("identifier changed across saves: %q then %q", first, doc.Publication.Identifier)
	}
	other := &ComicPublication{}
	if err := normalizeComicPublication(other); err != nil {
		t.Fatalf("normalize empty publication: %v", err)
	}
	if other.Language != comicDefaultLanguage || other.ReadingDirection != comicReadingLTR {
		t.Fatalf("defaults = %+v, want language %q and direction %q", other, comicDefaultLanguage, comicReadingLTR)
	}
	if other.Identifier == first || !uuidPattern.MatchString(other.Identifier) {
		t.Fatalf("a second book minted identifier %q", other.Identifier)
	}
	// A schema-1 document has no publication block and stays without one.
	if publication := comicPublicationFor(validComicDoc()); publication.Language != comicDefaultLanguage || publication.ReadingDirection != comicReadingLTR {
		t.Fatalf("a schema-1 book exports as %+v", publication)
	}
	// The document round-trips through the artifact writer with the block.
	dir := t.TempDir()
	content, err := writeComicArtifact(dir, doc)
	if err != nil {
		t.Fatalf("writeComicArtifact: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, filepath.Base(content.Path)))
	if err != nil {
		t.Fatalf("read artifact: %v", err)
	}
	reloaded, err := parseComicDoc(data)
	if err != nil {
		t.Fatalf("parseComicDoc: %v", err)
	}
	if reloaded.Publication == nil || reloaded.Publication.Identifier != first || reloaded.Publication.ReadingDirection != comicReadingRTL {
		t.Fatalf("the publication block did not round-trip: %+v", reloaded.Publication)
	}
	// A schema-1 document (no block, version 1) still opens.
	legacy, _ := json.Marshal(ComicDoc{SchemaVersion: 1, Name: "Old", Pages: []ComicPage{{ID: "p1", Aspect: "comic"}}})
	lifted, err := parseComicDoc(legacy)
	if err != nil || lifted.Publication != nil || lifted.SchemaVersion != comicSchemaVersion {
		t.Fatalf("a schema-1 document failed to open: %+v, %v", lifted, err)
	}
}

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func TestComicISBNValidation(t *testing.T) {
	cases := []struct {
		isbn string
		want string
	}{
		{"978-0-306-40615-7", "9780306406157"},
		{"9780306406157", "9780306406157"},
		{"0-306-40615-2", "9780306406157"},
		{"0306406152", "9780306406157"},
		// The classic check-digit failure: the last digit is off by one.
		{"978-0-306-40615-8", ""},
		{"0-306-40615-7", ""},
		{"not an isbn", ""},
		{"978030640615", ""},
	}
	for _, tc := range cases {
		got, ok := comicISBNValidation(tc.isbn)
		if got != tc.want || ok != (tc.want != "") {
			t.Fatalf("comicISBNValidation(%q) = %q, %v; want %q", tc.isbn, got, ok, tc.want)
		}
	}
}

func TestSeedComicPages(t *testing.T) {
	wide := testImageRef("wide")
	wide.Width, wide.Height = 1600, 1000
	tall := testImageRef("tall")
	tall.Width, tall.Height = 800, 1600
	doc := seedComicPages("Imported", []ComicMediaRef{wide, tall}, comicOriginalAspect, "")
	if err := validateComicDoc(&doc); err != nil {
		t.Fatalf("seeded pages did not validate: %v", err)
	}
	if len(doc.Pages) != 2 || len(doc.Unplaced) != 0 {
		t.Fatalf("pages = %d, unplaced = %d; want one page per image and an empty tray", len(doc.Pages), len(doc.Unplaced))
	}
	if doc.Pages[0].Role != comicRoleFrontCover || doc.Pages[1].Role != "" {
		t.Fatalf("roles = %q, %q; want the first image to be the front cover", doc.Pages[0].Role, doc.Pages[1].Role)
	}
	// Each page takes its own image's ratio, and the image sits contained on
	// a full-bleed panel — nothing letterboxed, nothing cropped.
	if ratio, _ := comicPageAspect(doc.Pages[0]); math.Abs(ratio-1.6) > 1e-9 {
		t.Fatalf("wide page ratio = %g, want 1.6", ratio)
	}
	if ratio, _ := comicPageAspect(doc.Pages[1]); math.Abs(ratio-0.5) > 1e-9 {
		t.Fatalf("tall page ratio = %g, want 0.5", ratio)
	}
	for _, page := range doc.Pages {
		if len(page.Panels) != 1 || page.Panels[0].Image == nil || page.Panels[0].Image.Fit != comicFitContain {
			t.Fatalf("page %s did not get one contained full-bleed panel: %+v", page.ID, page.Panels)
		}
		if len(page.Panels[0].Points) != 4 {
			t.Fatalf("page %s panel has %d points, want the full-bleed rectangle's 4", page.ID, len(page.Panels[0].Points))
		}
	}
	// A named preset shapes every page alike; the placement follows fit.
	shaped := seedComicPages("Shaped", []ComicMediaRef{wide, tall}, "portrait", comicFitCover)
	if ratio, _ := comicPageAspect(shaped.Pages[0]); math.Abs(ratio-0.75) > 1e-9 || shaped.Pages[0].Panels[0].Image.Fit != comicFitCover {
		t.Fatalf("preset seed = %g / %q, want 0.75 / cover", ratio, shaped.Pages[0].Panels[0].Image.Fit)
	}
	// The page cap holds, and an empty import still opens on a blank page.
	refs := make([]ComicMediaRef, comicMaxPages+5)
	for i := range refs {
		refs[i] = testImageRef(fmt.Sprintf("img%d", i))
	}
	capped := seedComicPages("Capped", refs, comicOriginalAspect, "")
	if len(capped.Pages) != comicMaxPages {
		t.Fatalf("capped seed built %d pages, want %d", len(capped.Pages), comicMaxPages)
	}
	empty := seedComicPages("Empty", nil, comicOriginalAspect, "")
	if len(empty.Pages) != 1 || empty.Pages[0].Role != "" {
		t.Fatalf("empty seed = %+v, want one blank story page", empty.Pages)
	}
}

func TestComicCoverRolesValidate(t *testing.T) {
	doc := validComicDoc()
	doc.Pages[0].Role = comicRoleFrontCover
	doc.Pages = append(doc.Pages, ComicPage{ID: "p2", Role: comicRoleBackCover, Alt: "  The back cover.  "})
	if err := validateComicDoc(&doc); err != nil {
		t.Fatalf("covers at the spine's ends must validate: %v", err)
	}
	if doc.Pages[1].Alt != "The back cover." {
		t.Fatalf("alt was not trimmed: %q", doc.Pages[1].Alt)
	}
	if comicCoverPage(doc, comicRoleFrontCover) != 0 || comicCoverPage(doc, comicRoleBackCover) != 1 || comicCoverPage(doc, "insert") != -1 {
		t.Fatal("comicCoverPage did not find the covers")
	}
	if got := comicCommaList(" robots, space ,, "); len(got) != 2 || got[0] != "robots" || got[1] != "space" {
		t.Fatalf("comicCommaList = %q", got)
	}
}
