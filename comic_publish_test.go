package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"atelier/internal/cbz"
	"atelier/internal/epubfxl"
)

func comicSizedPNG(t *testing.T, width, height int, fill color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.SetRGBA(x, y, fill)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func comicPublishReadyDoc(t *testing.T, artPath string) ComicDoc {
	t.Helper()
	ref := ComicMediaRef{
		ArtifactID: "img_art",
		Kind:       "image",
		Path:       artPath,
		MimeType:   "image/png",
		Width:      1600,
		Height:     2400,
	}
	fullPanel := func(id string) ComicPanel {
		return ComicPanel{
			ID: id,
			Points: []ComicPoint{
				{X: 0, Y: 0}, {X: 1, Y: 0}, {X: 1, Y: 1}, {X: 0, Y: 1},
			},
			Image: &ComicPanelImage{Ref: ref, Fit: comicFitCover, FocusX: 0.5, FocusY: 0.5, Zoom: 1},
		}
	}
	return ComicDoc{
		SchemaVersion: comicSchemaVersion,
		Name:          "Starlight Runner",
		Publication: &ComicPublication{
			Subtitle:         "Issue One",
			Author:           "Ada Lovelace",
			Illustrator:      "Grace Hopper",
			Publisher:        "Analytical Press",
			Description:      "A courier races a solar flare across the belt.",
			Series:           "Starlight",
			SeriesNumber:     "1",
			Language:         "en",
			PublicationDate:  "2026-12-03",
			Copyright:        "© 2026 Ada Lovelace",
			ISBN:             "9780306406157",
			Keywords:         "sci-fi, space, adventure",
			AgeRange:         "Teen",
			ReadingDirection: comicReadingLTR,
			AIContent:        "No AI-generated artwork",
		},
		Pages: []ComicPage{
			{
				ID:     "pg_cover",
				Aspect: "comic",
				Role:   comicRoleFrontCover,
				Alt:    "Cover showing the courier ship diving through orange light.",
				Panels: []ComicPanel{fullPanel("pan_cover")},
				Texts:  []ComicText{{ID: "txt_cover", Kind: comicTextKindCaption, Text: "STARLIGHT", X: 0.1, Y: 0.05, Width: 0.8, Height: 0.12, Size: 1.8}},
			},
			{
				ID:     "pg_1",
				Aspect: "comic",
				Alt:    "The launch bay doors open.",
				Panels: []ComicPanel{fullPanel("pan_1")},
				Texts:  []ComicText{{ID: "txt_1", Kind: comicTextKindBalloon, Text: "Punch it!", X: 0.15, Y: 0.2, Width: 0.4, Height: 0.14, Size: 1.2}},
			},
			{
				ID:     "pg_back",
				Aspect: "comic",
				Role:   comicRoleBackCover,
				Alt:    "Back cover starfield.",
				Panels: []ComicPanel{fullPanel("pan_back")},
			},
		},
	}
}

func savePublishFixture(t *testing.T, storage ConfigStorage, doc ComicDoc) string {
	t.Helper()
	artifacts := filepath.Join(storage.History, "conversations", "2026/12/conv_pub", "artifacts")
	if err := os.MkdirAll(artifacts, 0755); err != nil {
		t.Fatalf("MkdirAll artifacts: %v", err)
	}
	artPath := filepath.Join(artifacts, "img_art.png")
	if err := os.WriteFile(artPath, comicSizedPNG(t, 40, 60, color.RGBA{R: 30, G: 60, B: 120, A: 255}), 0644); err != nil {
		t.Fatalf("write art: %v", err)
	}
	for pIdx := range doc.Pages {
		for panIdx := range doc.Pages[pIdx].Panels {
			if doc.Pages[pIdx].Panels[panIdx].Image != nil {
				doc.Pages[pIdx].Panels[panIdx].Image.Ref.Path = artPath
			}
		}
	}
	content, err := writeComicArtifact(artifacts, doc)
	if err != nil {
		t.Fatalf("writeComicArtifact: %v", err)
	}
	writeSearchConversation(t, storage, "2026/12/conv_pub",
		searchConversationFixture("conv_pub", "Starlight", "2026-12-03T10:00:00Z"),
		searchTurnFixture("turn_000001", "assistant", "2026-12-03T10:05:00Z", content),
	)
	return content.ArtifactID
}

func waitForComicExport(t *testing.T, app *App, convID, opID string) ComicExportOperation {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		for _, op := range app.ListComicExports(convID) {
			if op.ID == opID && comicExportTerminal(op.Status) {
				return op
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for export %s to finish", opID)
	return ComicExportOperation{}
}

func TestComicExportProblems(t *testing.T) {
	dir := t.TempDir()
	artPath := filepath.Join(dir, "art.png")
	if err := os.WriteFile(artPath, comicPNG(t), 0644); err != nil {
		t.Fatalf("write art: %v", err)
	}

	valid := comicPublishReadyDoc(t, artPath)
	problems, warnings := comicExportProblems(valid)
	if len(problems) != 0 {
		t.Fatalf("valid book has problems: %v", problems)
	}
	// Only the AI-content reminder warning is expected on this clean doc.
	if len(warnings) != 1 || !strings.Contains(warnings[0], "AI-generated") {
		t.Fatalf("valid book warnings = %v", warnings)
	}

	broken := valid
	broken.Name = ""
	pub := *valid.Publication
	pub.Author = ""
	pub.ISBN = "9780306406150" // bad check digit
	pub.PublicationDate = "2026-13-40"
	pub.Language = "not_a_tag!"
	broken.Publication = &pub
	problems, _ = comicExportProblems(broken)
	joined := strings.Join(problems, "\n")
	for _, want := range []string{"no title", "author is required", "ISBN", "publication date", "language"} {
		if !strings.Contains(joined, want) {
			t.Errorf("problems missing %q:\n%s", want, joined)
		}
	}
}

// Author and Illustrator are comma-separated fields, and the EPUB is the one
// format that can credit several people: each name becomes its own element
// there, while the CBZ's single Writer and Penciller elements and the PDF's
// /Author string keep the names as typed.
func TestComicExportCreditsSeveralCreators(t *testing.T) {
	doc := comicPublishReadyDoc(t, "")
	doc.Publication.Author = "Ada Lovelace, Grace Hopper"
	doc.Publication.Illustrator = "Quentin Blake, Posy Simmonds"
	// A saved revision carries the identifier its first save minted.
	if err := validateComicDoc(&doc); err != nil {
		t.Fatalf("validateComicDoc: %v", err)
	}
	// Neither pack builder decodes a page; the EPUB only measures it.
	pages := make([]comicEncodedPage, len(doc.Pages))
	for index := range pages {
		pages[index] = comicEncodedPage{data: []byte{0xff, 0xd8, 0xff}, width: 800, height: 1200}
	}

	epub, err := buildComicEPUB(doc, pages, time.Now(), true)
	if err != nil {
		t.Fatalf("buildComicEPUB: %v", err)
	}
	if report := epubfxl.Check(epub); !report.Valid() {
		t.Fatalf("epubfxl.Check errors: %v", report.Errors)
	}
	pkg := zipEntryText(t, epub, epubfxl.PackageEntry)
	for _, want := range []string{
		`<dc:creator id="author">Ada Lovelace</dc:creator>`,
		`<dc:creator id="author-2">Grace Hopper</dc:creator>`,
		`<dc:contributor id="illustrator">Quentin Blake</dc:contributor>`,
		`<dc:contributor id="illustrator-2">Posy Simmonds</dc:contributor>`,
	} {
		if !strings.Contains(pkg, want) {
			t.Fatalf("the package document misses %q:\n%s", want, pkg)
		}
	}

	archive, err := buildComicCBZ(doc, pages, time.Now())
	if err != nil {
		t.Fatalf("buildComicCBZ: %v", err)
	}
	info := zipEntryText(t, archive, cbz.InfoEntry)
	for _, want := range []string{`<Writer>Ada Lovelace, Grace Hopper</Writer>`, `<Penciller>Quentin Blake, Posy Simmonds</Penciller>`} {
		if !strings.Contains(info, want) {
			t.Fatalf("ComicInfo.xml misses %q:\n%s", want, info)
		}
	}

	if fields := comicPDFInfoFields(doc, time.Now()); !strings.Contains(fields, "/Author (Ada Lovelace, Grace Hopper)") {
		t.Fatalf("the PDF does not keep the names as typed: %s", fields)
	}
}

// zipEntryText reads one text entry out of an in-memory archive.
func zipEntryText(t *testing.T, archive []byte, name string) string {
	t.Helper()
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatalf("%s: the output is not a ZIP archive: %v", name, err)
	}
	for _, file := range reader.File {
		if file.Name != name {
			continue
		}
		rc, err := file.Open()
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		defer rc.Close()
		data, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return string(data)
	}
	t.Fatalf("%s is not in the archive", name)
	return ""
}

func TestComicPublishFullHandshake(t *testing.T) {
	config := editTestHome(t)
	doc := comicPublishReadyDoc(t, "")
	artifactID := savePublishFixture(t, config.Storage, doc)
	outDir := t.TempDir()
	app := NewApp()

	op, err := app.SubmitComicExport(ComicExportRequest{
		ConversationID: "conv_pub",
		ArtifactID:     artifactID,
		Formats:        []string{comicFormatEPUB, comicFormatPDF, comicFormatCBZ, comicFormatPages, comicFormatCover},
		OutputDir:      outDir,
		BaseName:       "starlight-1",
		LongEdge:       600,
		JPEGQuality:    85,
		CoverPreset:    "kobo",
		CoverFormat:    "jpeg",
		AllowUpscale:   true,
		PageFormat:     "jpeg",
		IncludeCover:   false,
	})
	if err != nil {
		t.Fatalf("SubmitComicExport failed: %v", err)
	}
	if op.Status != comicExportAwaitingPages {
		t.Fatalf("status = %q, want awaiting-pages", op.Status)
	}
	// 3 pages + 1 cover render.
	if op.Expected != 4 || len(op.Renders) != 4 {
		t.Fatalf("expected 4 renders, got expected=%d len=%d", op.Expected, len(op.Renders))
	}

	// Wrong-size image must be refused cleanly without ending the job.
	wrongPNG := base64.StdEncoding.EncodeToString(comicSizedPNG(t, 10, 10, color.RGBA{R: 255, A: 255}))
	if _, err := app.SubmitComicExportPage(op.ID, op.Renders[0].ID, 10, 10, wrongPNG); err == nil || !strings.Contains(err.Error(), "asked for") {
		t.Fatalf("wrong-size SubmitComicExportPage error = %v, want size mismatch", err)
	}

	// Feed every requested render at its exact pixel size.
	for _, render := range op.Renders {
		raw := comicSizedPNG(t, render.Width, render.Height, color.RGBA{R: 40, G: 80, B: 140, A: 255})
		if _, err := app.SubmitComicExportPage(op.ID, render.ID, render.Width, render.Height, base64.StdEncoding.EncodeToString(raw)); err != nil {
			t.Fatalf("SubmitComicExportPage(%s): %v", render.ID, err)
		}
	}

	done := waitForComicExport(t, app, "conv_pub", op.ID)
	if done.Status != comicExportCompleted {
		t.Fatalf("final status = %q (error: %q), want completed", done.Status, done.Error)
	}
	if len(done.Files) != 5 {
		t.Fatalf("files = %+v, want 5 published outputs", done.Files)
	}

	// Verify EPUB passes the structural checker.
	epubData, err := os.ReadFile(filepath.Join(outDir, "starlight-1.epub"))
	if err != nil {
		t.Fatalf("read epub: %v", err)
	}
	if report := epubfxl.Check(epubData); !report.Valid() {
		t.Fatalf("epubfxl.Check errors: %v", report.Errors)
	} else if report.Pages != 3 {
		t.Fatalf("epub pages = %d, want 3", report.Pages)
	}

	// Verify CBZ passes the checker.
	cbzData, err := os.ReadFile(filepath.Join(outDir, "starlight-1.cbz"))
	if err != nil {
		t.Fatalf("read cbz: %v", err)
	}
	if report := cbz.Check(cbzData); !report.Valid() {
		t.Fatalf("cbz.Check errors: %v", report.Errors)
	} else if report.Pages != 3 {
		t.Fatalf("cbz pages = %d, want 3", report.Pages)
	}

	// Verify PDF has embedded Comic Neue and title.
	pdfData, err := os.ReadFile(filepath.Join(outDir, "starlight-1.pdf"))
	if err != nil {
		t.Fatalf("read pdf: %v", err)
	}
	if !bytes.HasPrefix(pdfData, []byte("%PDF")) || !bytes.Contains(pdfData, []byte("/BaseFont /ComicNeue-Bold")) || !bytes.Contains(pdfData, []byte("/Title (Starlight Runner)")) {
		t.Fatalf("PDF missing expected markers")
	}

	// Verify page images omitted the front cover (IncludeCover: false → 2 files).
	pageEntries, err := os.ReadDir(filepath.Join(outDir, "starlight-1-pages"))
	if err != nil {
		t.Fatalf("read pages dir: %v", err)
	}
	if len(pageEntries) != 2 {
		t.Fatalf("pages dir count = %d, want 2 (front cover excluded)", len(pageEntries))
	}

	// Verify cover image exists at the requested Kobo-fitted size (preserving comic aspect, height 2400).
	coverFile, err := os.Open(filepath.Join(outDir, "starlight-1-cover.jpg"))
	if err != nil {
		t.Fatalf("open cover: %v", err)
	}
	cfg, format, err := image.DecodeConfig(coverFile)
	coverFile.Close()
	if err != nil || format != "jpeg" || cfg.Height != 2400 || cfg.Width < 1500 || cfg.Width > 1600 {
		t.Fatalf("cover = %s %dx%d err=%v, want jpeg ~1551x2400", format, cfg.Width, cfg.Height, err)
	}

	// Re-submitting without Overwrite must be refused.
	if _, err := app.SubmitComicExport(ComicExportRequest{
		ConversationID: "conv_pub",
		ArtifactID:     artifactID,
		Formats:        []string{comicFormatPDF},
		OutputDir:      outDir,
		BaseName:       "starlight-1",
	}); err == nil || !strings.Contains(err.Error(), "already exist") {
		t.Fatalf("overwrite refusal error = %v", err)
	}
}

// comicPublishingDoc is comicPublishReadyDoc with a comic's publishing pages
// around its story — a typed title-and-copyright page, a dedication, two
// character introductions — and lettering of every kind on the story page.
func comicPublishingDoc(t *testing.T, artPath string) ComicDoc {
	doc := comicPublishReadyDoc(t, artPath)
	plain := func(id, text string) ComicText {
		return ComicText{ID: id, Kind: comicTextKindPlain, Text: text, X: 0.15, Y: 0.8, Width: 0.7, Height: 0.05, Size: 1}
	}
	doc.Pages = []ComicPage{
		doc.Pages[0],
		{ID: "pg_copyright", Aspect: "comic", Type: "title-copyright", Alt: "The title and the copyright line.",
			Panels: []ComicPanel{}, Texts: []ComicText{plain("txt_copyright", "© 2026 Ada Lovelace")}},
		{ID: "pg_1", Aspect: "comic", Alt: "The launch bay doors open.", Panels: []ComicPanel{{
			ID: "pan_1", Points: []ComicPoint{{X: 0, Y: 0}, {X: 1, Y: 0}, {X: 1, Y: 1}, {X: 0, Y: 1}},
			Image: &ComicPanelImage{Ref: ComicMediaRef{ArtifactID: "img_art", Kind: "image", Path: artPath, Width: 1600, Height: 2400}, Fit: comicFitCover, FocusX: 0.5, FocusY: 0.5, Zoom: 1},
		}}, Texts: []ComicText{
			{ID: "txt_1", Kind: comicTextKindBalloon, Text: "Punch it!", X: 0.15, Y: 0.2, Width: 0.4, Height: 0.14, Size: 1.2},
			{ID: "txt_caption", Kind: comicTextKindCaption, Text: "Later…", X: 0.1, Y: 0.5, Width: 0.3, Height: 0.06, Size: 1},
			{ID: "txt_sfx", Kind: comicTextKindSFX, Text: "WHOOSH", X: 0.6, Y: 0.6, Width: 0.2, Height: 0.1, Size: 1.8},
			plain("txt_plain", "  Meanwhile,\nelsewhere… "),
			{ID: "txt_blank", Kind: comicTextKindBalloon, Text: "   ", X: 0.1, Y: 0.1, Width: 0.2, Height: 0.1, Size: 1},
		}},
		{ID: "pg_dedication", Aspect: "comic", Type: "dedication", Alt: "For everyone who ever raced a flare.", Panels: []ComicPanel{}, Texts: []ComicText{plain("txt_for", "For…")}},
		{ID: "pg_intro_a", Aspect: "comic", Type: "character-intro", Alt: "The courier.", Panels: []ComicPanel{}, Texts: []ComicText{}},
		{ID: "pg_intro_b", Aspect: "comic", Type: "character-intro", Alt: "The dispatcher.", Panels: []ComicPanel{}, Texts: []ComicText{}},
		doc.Pages[2],
	}
	return doc
}

// Only story pages take a page number; a publishing page is named by its
// type in the table of contents, and a second page of one type is counted.
func TestComicExportLabelsNumberTheStoryAlone(t *testing.T) {
	doc := comicPublishingDoc(t, "")
	labels, numbers := comicExportLabels(doc)
	wantLabels := []string{"Cover", "Title & copyright", "Page 1", "Dedication", "Character introduction", "Character introduction 2", "Back cover"}
	if strings.Join(labels, "|") != strings.Join(wantLabels, "|") {
		t.Fatalf("labels = %v, want %v", labels, wantLabels)
	}
	if strings.Join(numbers, "|") != "||1||||" {
		t.Fatalf("numbers = %v, want only the story page numbered", numbers)
	}
}

// The EPUB reads its structure off the page types and voices the story's
// lettering: publishing pages take no page number and are named by type in
// the table of contents, the landmarks and each body say where a page sits,
// and a story page's image description carries the words lettered on it.
func TestBuildComicEPUBVoicesStoryLettering(t *testing.T) {
	doc := comicPublishingDoc(t, "")
	// The identifier every EPUB needs is minted by validation, as a save does.
	if err := validateComicDoc(&doc); err != nil {
		t.Fatalf("validateComicDoc: %v", err)
	}
	pages := make([]comicEncodedPage, len(doc.Pages))
	for index := range pages {
		pages[index] = comicEncodedPage{data: []byte{0xff, 0xd8, 0xff}, width: 800, height: 1200}
	}
	build := func(transcripts bool) []byte {
		t.Helper()
		epub, err := buildComicEPUB(doc, pages, time.Now(), transcripts)
		if err != nil {
			t.Fatalf("buildComicEPUB: %v", err)
		}
		if report := epubfxl.Check(epub); !report.Valid() {
			t.Fatalf("epubfxl.Check errors: %v", report.Errors)
		}
		return epub
	}

	epub := build(true)
	nav := zipEntryText(t, epub, epubfxl.NavEntry)
	for _, want := range []string{
		// The table of contents names a publishing page by its type.
		`<li><a href="page-0002.xhtml">Title &amp; copyright</a></li>`,
		`<li><a href="page-0004.xhtml">Dedication</a></li>`,
		`<li><a href="page-0005.xhtml">Character introduction</a></li>`,
		`<li><a href="page-0006.xhtml">Character introduction 2</a></li>`,
		// The page list numbers the story alone.
		`<li><a href="page-0003.xhtml">1</a></li>`,
		// One landmark per kind, in reading order: the first back-matter
		// page opens the back matter, the second is no landmark.
		`<li><a epub:type="cover" href="page-0001.xhtml">Cover</a></li>`,
		`<li><a epub:type="titlepage" href="page-0002.xhtml">Title page</a></li>`,
		`<li><a epub:type="bodymatter" href="page-0003.xhtml">Start of content</a></li>`,
		`<li><a epub:type="backmatter" href="page-0005.xhtml">Back matter</a></li>`,
	} {
		if !strings.Contains(nav, want) {
			t.Fatalf("the navigation document misses %q:\n%s", want, nav)
		}
	}
	if strings.Count(nav, `epub:type="backmatter"`) != 1 || strings.Contains(nav, `epub:type="dedication"`) {
		t.Fatalf("landmarks must be one per kind, and a dedication is none:\n%s", nav)
	}
	// The page list holds exactly the story page.
	pageList := nav[strings.Index(nav, `epub:type="page-list"`):strings.Index(nav, `epub:type="landmarks"`)]
	if got := strings.Count(pageList, "<li>"); got != 1 {
		t.Fatalf("the page list has %d entries, want the story page alone:\n%s", got, pageList)
	}
	for entry, want := range map[string]string{
		"OEBPS/page-0001.xhtml": `<body epub:type="cover">`,
		"OEBPS/page-0002.xhtml": `<body epub:type="frontmatter titlepage">`,
		"OEBPS/page-0003.xhtml": `<body epub:type="bodymatter">`,
		"OEBPS/page-0004.xhtml": `<body epub:type="frontmatter dedication">`,
		"OEBPS/page-0005.xhtml": `<body epub:type="backmatter">`,
		"OEBPS/page-0007.xhtml": `<body>`,
	} {
		if page := zipEntryText(t, epub, entry); !strings.Contains(page, want) {
			t.Fatalf("%s misses %q:\n%s", entry, want, page)
		}
	}
	// The story page's description is followed by its lettering, grouped by
	// kind — the plain text's stray whitespace collapsed, the blank balloon
	// left out.
	if page := zipEntryText(t, epub, "OEBPS/page-0003.xhtml"); !strings.Contains(page,
		`alt="The launch bay doors open. Speech: &quot;Punch it!&quot;. Caption: &quot;Later…&quot;. Sound effect: &quot;WHOOSH&quot;. Text: &quot;Meanwhile, elsewhere…&quot;."`) {
		t.Fatalf("the story page's description does not carry its lettering:\n%s", page)
	}
	// The cover's own lettering is a title, not speech: it stays unvoiced.
	if page := zipEntryText(t, epub, "OEBPS/page-0001.xhtml"); !strings.Contains(page, `alt="Cover showing the courier ship diving through orange light."`) {
		t.Fatalf("the cover's description changed:\n%s", page)
	}

	// An export asked to leave transcripts out writes the description alone.
	quiet := build(false)
	if page := zipEntryText(t, quiet, "OEBPS/page-0003.xhtml"); !strings.Contains(page, `alt="The launch bay doors open."`) {
		t.Fatalf("transcripts were not left out:\n%s", page)
	}

	// A transcript is not a description. With every page described but the
	// story page, the package makes no alternative-text claim — transcript or
	// not — and with the story page described too, it does.
	bare := doc
	bare.Pages[2].Alt = ""
	for _, transcripts := range []bool{true, false} {
		data, err := buildComicEPUB(bare, pages, time.Now(), transcripts)
		if err != nil {
			t.Fatalf("buildComicEPUB: %v", err)
		}
		if pkg := zipEntryText(t, data, epubfxl.PackageEntry); strings.Contains(pkg, "accessibilityFeature") {
			t.Fatalf("an undescribed story page earned an accessibility claim (transcripts=%v):\n%s", transcripts, pkg)
		}
	}
	if pkg := zipEntryText(t, epub, epubfxl.PackageEntry); !strings.Contains(pkg, `<meta property="schema:accessibilityFeature">alternativeText</meta>`) {
		t.Fatalf("a book with every page described does not claim alternativeText:\n%s", pkg)
	}
}

func TestComicPublishPDFOnlySkipsPageWait(t *testing.T) {
	config := editTestHome(t)
	doc := comicPublishReadyDoc(t, "")
	artifactID := savePublishFixture(t, config.Storage, doc)
	outDir := t.TempDir()
	app := NewApp()

	op, err := app.SubmitComicExport(ComicExportRequest{
		ConversationID: "conv_pub",
		ArtifactID:     artifactID,
		Formats:        []string{comicFormatPDF},
		OutputDir:      outDir,
		BaseName:       "only-pdf",
	})
	if err != nil {
		t.Fatalf("SubmitComicExport failed: %v", err)
	}
	if op.Expected != 0 || len(op.Renders) != 0 {
		t.Fatalf("PDF-only export should request 0 browser renders, got %d", op.Expected)
	}
	done := waitForComicExport(t, app, "conv_pub", op.ID)
	if done.Status != comicExportCompleted || len(done.Files) != 1 {
		t.Fatalf("PDF-only final = %+v", done)
	}
	if _, err := os.Stat(filepath.Join(outDir, "only-pdf.pdf")); err != nil {
		t.Fatalf("expected only-pdf.pdf: %v", err)
	}
}

func TestComicPublishCancelCleansStaging(t *testing.T) {
	config := editTestHome(t)
	doc := comicPublishReadyDoc(t, "")
	artifactID := savePublishFixture(t, config.Storage, doc)
	outDir := t.TempDir()
	app := NewApp()

	op, err := app.SubmitComicExport(ComicExportRequest{
		ConversationID: "conv_pub",
		ArtifactID:     artifactID,
		Formats:        []string{comicFormatCBZ},
		OutputDir:      outDir,
		LongEdge:       400,
	})
	if err != nil {
		t.Fatalf("SubmitComicExport: %v", err)
	}
	app.comicExportsMu.Lock()
	stagingDir := app.comicExports[op.ID].staging
	app.comicExportsMu.Unlock()

	if err := app.CancelComicExport(op.ID); err != nil {
		t.Fatalf("CancelComicExport: %v", err)
	}
	done := waitForComicExport(t, app, "conv_pub", op.ID)
	if done.Status != comicExportCancelled {
		t.Fatalf("status = %q, want cancelled", done.Status)
	}
	if _, err := os.Stat(stagingDir); !os.IsNotExist(err) {
		t.Fatalf("staging dir %q still exists after cancel", stagingDir)
	}
	entries, _ := os.ReadDir(outDir)
	if len(entries) != 0 {
		t.Fatalf("cancelled export left files in output dir: %v", entries)
	}
}

func TestCleanupComicExportStaging(t *testing.T) {
	stale, err := os.MkdirTemp("", comicExportStagePrefix)
	if err != nil {
		t.Fatalf("MkdirTemp stale: %v", err)
	}
	fresh, err := os.MkdirTemp("", comicExportStagePrefix)
	if err != nil {
		t.Fatalf("MkdirTemp fresh: %v", err)
	}
	defer os.RemoveAll(stale)
	defer os.RemoveAll(fresh)

	oldTime := time.Now().Add(-comicExportStaleAfter - time.Hour)
	if err := os.Chtimes(stale, oldTime, oldTime); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}
	cleanupComicExportStaging()
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale staging dir was not removed")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("fresh staging dir was mistakenly removed: %v", err)
	}
}

func TestRunLocalEPUBCheckParsing(t *testing.T) {
	dir := t.TempDir()
	passScript := filepath.Join(dir, "epubcheck-pass.sh")
	err := os.WriteFile(passScript, []byte(`#!/bin/sh
out=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--json" ]; then out="$2"; shift 2; else shift; fi
done
cat > "$out" <<'EOF'
{"checker":{"checkerVersion":"5.4.0","nFatal":0,"nError":0,"nWarning":1},"messages":[{"ID":"OPF-099","severity":"WARNING","message":"sample warning","locations":[{"path":"OEBPS/package.opf","line":12}]}]}
EOF
exit 0
`), 0755)
	if err != nil {
		t.Fatalf("write passScript: %v", err)
	}
	line, warns, err := runLocalEPUBCheck(context.Background(), passScript, "book.epub")
	if err != nil {
		t.Fatalf("passScript err: %v", err)
	}
	if !strings.Contains(line, "5.4.0") || len(warns) != 1 || !strings.Contains(warns[0], "OPF-099") {
		t.Fatalf("pass result = %q warns=%v", line, warns)
	}

	failScript := filepath.Join(dir, "epubcheck-fail.sh")
	err = os.WriteFile(failScript, []byte(`#!/bin/sh
out=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--json" ]; then out="$2"; shift 2; else shift; fi
done
cat > "$out" <<'EOF'
{"checker":{"checkerVersion":"5.4.0","nFatal":0,"nError":1,"nWarning":0},"messages":[{"ID":"RSC-005","severity":"ERROR","message":"bad viewport","locations":[{"path":"OEBPS/page-0001.xhtml","line":4}]}]}
EOF
exit 1
`), 0755)
	if err != nil {
		t.Fatalf("write failScript: %v", err)
	}
	if _, _, err := runLocalEPUBCheck(context.Background(), failScript, "book.epub"); err == nil || !strings.Contains(err.Error(), "RSC-005") {
		t.Fatalf("failScript err = %v, want RSC-005", err)
	}
}

func TestPlanComicExportPrintTargets(t *testing.T) {
	doc := printTestDoc(8, true)
	doc.Name = "Booklet"
	for i := range doc.Pages {
		doc.Pages[i].ID = fmt.Sprintf("p%d", i)
	}
	doc.Pages[0].Role = comicRoleFrontCover
	plan := func(settings *ComicPrintSettings) (comicExportPlan, error) {
		return planComicExport(doc, ComicExportRequest{Formats: []string{comicFormatPrint}, Print: settings})
	}

	got, err := plan(&ComicPrintSettings{Layout: comicPrintLayoutBooklet, Duplex: comicPrintDuplexAuto})
	if err != nil || !reflect.DeepEqual(got.targets, []string{"Booklet-print.pdf"}) {
		t.Fatalf("booklet/auto targets = %v, %v", got.targets, err)
	}
	if len(got.renders) != 0 {
		t.Fatalf("print alone asked for %d page renders", len(got.renders))
	}

	got, err = plan(&ComicPrintSettings{Layout: comicPrintLayoutBooklet, Duplex: comicPrintDuplexManual})
	want := []string{"Booklet-print-fronts.pdf", "Booklet-print-backs.pdf", "Booklet-print-test.pdf"}
	if err != nil || !reflect.DeepEqual(got.targets, want) {
		t.Fatalf("manual targets = %v, %v", got.targets, err)
	}

	got, err = plan(&ComicPrintSettings{Layout: comicPrintLayoutShop, SeparateCover: true})
	want = []string{"Booklet-shop.pdf", "Booklet-shop-cover.pdf"}
	if err != nil || !reflect.DeepEqual(got.targets, want) {
		t.Fatalf("shop targets = %v, %v", got.targets, err)
	}
	if got.print == nil || len(got.print.Warnings) == 0 {
		t.Fatalf("expected print warnings on the plan: %+v", got.print)
	}
	for _, warning := range got.print.Warnings {
		if !slices.Contains(got.warnings, warning) {
			t.Fatalf("print warning %q missing from plan warnings %v", warning, got.warnings)
		}
	}

	got, err = plan(nil)
	if err != nil || len(got.targets) != 1 || got.print == nil || got.print.Files[0].Suffix != "-print" {
		t.Fatalf("default settings: %v, %+v, %v", got.targets, got.print, err)
	}

	if _, err := plan(&ComicPrintSettings{Layout: comicPrintLayoutBooklet, Duplex: comicPrintDuplexSingle}); err == nil {
		t.Fatal("an invalid setting must fail the plan")
	}
}

func TestPlanComicPrintBinding(t *testing.T) {
	app := NewApp()
	doc := printTestDoc(8, false)
	doc.Name = "My Comic"
	for i := range doc.Pages {
		doc.Pages[i].ID = fmt.Sprintf("p%d", i)
	}
	preview, err := app.PlanComicPrint(doc, ComicPrintSettings{Layout: comicPrintLayoutBooklet, Duplex: comicPrintDuplexAuto, Paper: comicPrintPaperLetter})
	if err != nil {
		t.Fatalf("PlanComicPrint: %v", err)
	}
	if len(preview.Sheets) != 4 || !reflect.DeepEqual(preview.Files, []string{"My Comic-print.pdf"}) {
		t.Fatalf("preview = %+v", preview)
	}
	doc.Name = ""
	preview, _ = app.PlanComicPrint(doc, ComicPrintSettings{Layout: comicPrintLayoutBooklet, Duplex: comicPrintDuplexAuto})
	if !reflect.DeepEqual(preview.Files, []string{"comic-print.pdf"}) {
		t.Fatalf("unnamed doc files = %v", preview.Files)
	}
	if _, err := app.PlanComicPrint(doc, ComicPrintSettings{Layout: comicPrintLayoutBooklet, Duplex: comicPrintDuplexSingle}); err == nil {
		t.Fatal("booklet + single-sided must return the normalization error")
	}
}

func TestExecuteComicExportPrint(t *testing.T) {
	config := editTestHome(t)
	doc := comicPublishReadyDoc(t, "")
	artifactID := savePublishFixture(t, config.Storage, doc)
	outDir := t.TempDir()
	app := NewApp()
	settings := ComicPrintSettings{Layout: comicPrintLayoutBooklet, Duplex: comicPrintDuplexManual, Paper: comicPrintPaperLetter}

	op, err := app.SubmitComicExport(ComicExportRequest{
		ConversationID: "conv_pub", ArtifactID: artifactID,
		Formats: []string{comicFormatPrint, comicFormatMetadata}, OutputDir: outDir, BaseName: "pr",
		Print: &settings,
	})
	if err != nil {
		t.Fatalf("SubmitComicExport: %v", err)
	}
	if op.Expected != 0 || op.Status != comicExportPackaging || op.Stage != comicFormatPrint {
		t.Fatalf("a print-only export needs no page renders and starts at the print stage: %+v", op)
	}
	done := waitForComicExport(t, app, "conv_pub", op.ID)
	if done.Status != comicExportCompleted {
		t.Fatalf("final = %q (%s)", done.Status, done.Error)
	}
	for _, name := range []string{"pr-print-fronts.pdf", "pr-print-backs.pdf", "pr-print-test.pdf"} {
		raw, err := os.ReadFile(filepath.Join(outDir, name))
		if err != nil || !bytes.HasPrefix(raw, []byte("%PDF-")) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	normalized, _ := normalizeComicPrintSettings(settings, "")
	printPlan, _ := planComicPrint(doc, normalized)
	sheets := 0
	for _, file := range printPlan.Files {
		sheets += len(file.Sheets)
	}
	var report comicValidationReport
	raw, err := os.ReadFile(filepath.Join(outDir, "pr-validation.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatal(err)
	}
	wantSummary := fmt.Sprintf("3 files, %d sheets", sheets)
	found := false
	for _, check := range report.Checks {
		if check.Name == "Print PDF render" {
			found = true
			if check.Status != comicCheckPassed || check.Summary != wantSummary {
				t.Fatalf("check = %+v, want summary %q", check, wantSummary)
			}
		}
	}
	if !found {
		t.Fatalf("no Print PDF render check in %+v", report.Checks)
	}
}
