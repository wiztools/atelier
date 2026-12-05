package main

import (
	"encoding/base64"
	"encoding/json"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The sidecar carries what a bookstore's upload form asks for and nothing
// else: the fields the EPUB's package document carries, split one name per
// credit, the ISBN in its ISBN-13 spelling — and no project identifier, no
// local path.
func TestComicSubmissionMetadata(t *testing.T) {
	doc := comicPublishReadyDoc(t, "/private/project/art.png")
	metadata := comicSubmissionMetadataFor(doc)
	if metadata.Title != "Starlight Runner" || metadata.Subtitle != "Issue One" || metadata.Language != "en" || metadata.ReadingDirection != comicReadingLTR {
		t.Fatalf("metadata = %+v", metadata)
	}
	if strings.Join(metadata.Authors, ",") != "Ada Lovelace" || strings.Join(metadata.Illustrators, ",") != "Grace Hopper" {
		t.Fatalf("credits = %v / %v", metadata.Authors, metadata.Illustrators)
	}
	if metadata.Series == nil || metadata.Series.Name != "Starlight" || metadata.Series.Position == nil || *metadata.Series.Position != 1 {
		t.Fatalf("series = %+v", metadata.Series)
	}
	if metadata.ISBN != "9780306406157" || metadata.PublicationDate != "2026-12-03" || metadata.Publisher != "Analytical Press" {
		t.Fatalf("isbn/date/publisher = %q / %q / %q", metadata.ISBN, metadata.PublicationDate, metadata.Publisher)
	}
	if strings.Join(metadata.Keywords, ",") != "sci-fi,space,adventure" || metadata.AgeRange != "Teen" || metadata.AIContent != "No AI-generated artwork" {
		t.Fatalf("keywords/age/ai = %v / %q / %q", metadata.Keywords, metadata.AgeRange, metadata.AIContent)
	}
	encoded, err := json.Marshal(metadata)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, forbidden := range []string{"identifier", "art.png", "/private/", "schemaVersion"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("the submission metadata leaks %q: %s", forbidden, encoded)
		}
	}
	// The lists are always present, empty when the book names none; a series
	// number that is not a whole number is left out rather than garbled.
	bare := ComicDoc{Name: "Bare", Publication: &ComicPublication{Series: "Tales", SeriesNumber: "One"}}
	if got := comicSubmissionMetadataFor(bare); len(got.Authors) != 0 || got.Authors == nil || got.Illustrators == nil || got.Series == nil || got.Series.Position != nil || got.ISBN != "" {
		t.Fatalf("a bare book's metadata = %+v", got)
	}

	// The description sheet lays the same fields out to copy from, field by
	// field, leaving out the ones the book leaves empty — the language and
	// the reading direction excepted: every form asks for both, and a book
	// always has them.
	sheet := comicSubmissionDescription(doc)
	for _, want := range []string{
		"# Starlight Runner\n", "**Subtitle**\n\nIssue One", "**Author**\n\nAda Lovelace", "**Illustrator**\n\nGrace Hopper",
		"**Series**\n\nStarlight, book 1", "**ISBN**\n\n9780306406157", "**Reading direction**\n\nLeft to right",
		"**Keywords**\n\nsci-fi, space, adventure", "**Description**\n\nA courier races a solar flare across the belt.",
	} {
		if !strings.Contains(sheet, want) {
			t.Fatalf("the description sheet misses %q:\n%s", want, sheet)
		}
	}
	if sheet := comicSubmissionDescription(ComicDoc{Name: "Bare"}); !strings.HasPrefix(sheet, "# Bare\n") || strings.Contains(sheet, "**Author**") ||
		!strings.Contains(sheet, "**Language**\n\nen") || !strings.Contains(sheet, "**Reading direction**\n\nLeft to right") {
		t.Fatalf("an empty book's sheet must name only the language and the reading direction:\n%s", sheet)
	}
}

// A metadata export writes the three sidecars beside the book, and the
// validation report records what the export checked and wrote — by file name
// alone — plus which pages carry no description of their own.
func TestComicPublishWritesSubmissionSidecars(t *testing.T) {
	config := editTestHome(t)
	artifactID := savePublishFixture(t, config.Storage, comicPublishingDoc(t, ""))
	outDir := t.TempDir()
	app := NewApp()
	op, err := app.SubmitComicExport(ComicExportRequest{
		ConversationID: "conv_pub",
		ArtifactID:     artifactID,
		Formats:        []string{comicFormatEPUB, comicFormatMetadata},
		OutputDir:      outDir,
		BaseName:       "starlight-2",
		LongEdge:       600,
	})
	if err != nil {
		t.Fatalf("SubmitComicExport failed: %v", err)
	}
	for _, render := range op.Renders {
		raw := comicSizedPNG(t, render.Width, render.Height, color.RGBA{R: 40, G: 80, B: 140, A: 255})
		if _, err := app.SubmitComicExportPage(op.ID, render.ID, render.Width, render.Height, base64.StdEncoding.EncodeToString(raw)); err != nil {
			t.Fatalf("SubmitComicExportPage(%s): %v", render.ID, err)
		}
	}
	done := waitForComicExport(t, app, "conv_pub", op.ID)
	if done.Status != comicExportCompleted {
		t.Fatalf("final status = %q (error: %q)", done.Status, done.Error)
	}
	kinds := map[string]string{}
	for _, file := range done.Files {
		kinds[filepath.Base(file.Path)] = file.Kind
	}
	want := map[string]string{
		"starlight-2.epub":            comicFormatEPUB,
		"starlight-2-metadata.json":   comicFormatMetadata,
		"starlight-2-description.md":  "description",
		"starlight-2-validation.json": "validation",
	}
	if len(done.Files) != len(want) {
		t.Fatalf("files = %+v, want the book and three sidecars", done.Files)
	}
	for name, kind := range want {
		if kinds[name] != kind {
			t.Fatalf("file %q has kind %q, want %q (all: %v)", name, kinds[name], kind, kinds)
		}
	}

	var metadata comicSubmissionMetadata
	decodeFile(t, filepath.Join(outDir, "starlight-2-metadata.json"), &metadata)
	if metadata.Title != "Starlight Runner" || len(metadata.Authors) != 1 || metadata.Series == nil || *metadata.Series.Position != 1 {
		t.Fatalf("the written metadata = %+v", metadata)
	}

	var report comicValidationReport
	decodeFile(t, filepath.Join(outDir, "starlight-2-validation.json"), &report)
	if report.GeneratedAt == "" || report.AppVersion == "" {
		t.Fatalf("the report carries no timestamp or version: %+v", report)
	}
	if report.Book.Title != "Starlight Runner" || report.Book.Pages != 7 || report.Book.StoryPages != 1 {
		t.Fatalf("the report's book = %+v", report.Book)
	}
	if !report.Export.Transcripts || report.Export.LongEdge != 600 || strings.Join(report.Export.Formats, ",") != "epub,metadata" {
		t.Fatalf("the report's export = %+v", report.Export)
	}
	// Every page of the fixture carries a description.
	if report.Access.Pages != 7 || report.Access.Described != 7 || len(report.Access.PagesWithoutDescription) != 0 || !report.Access.Transcripts {
		t.Fatalf("the report's accessibility = %+v", report.Access)
	}
	// The preflight's note about the AI declaration rode into the report.
	if len(report.Preflight.Warnings) == 0 || !strings.Contains(strings.Join(report.Preflight.Warnings, "\n"), "AI-generated content declaration") {
		t.Fatalf("the report's preflight warnings = %v", report.Preflight.Warnings)
	}
	byName := map[string]comicValidationCheck{}
	for _, check := range report.Checks {
		byName[check.Name] = check
	}
	if structural := byName["Atelier EPUB structural check"]; structural.Status != comicCheckPassed || structural.Summary != "passed (7 pages)" {
		t.Fatalf("the structural check = %+v", structural)
	}
	// EPUBCheck's record says which way it went: passed, or not installed on
	// this machine (the test seam pins tool detection off).
	if epubcheck := byName["EPUBCheck"]; (epubcheck.Status != comicCheckPassed && epubcheck.Status != comicCheckNotInstalled) || epubcheck.Summary == "" {
		t.Fatalf("the EPUBCheck record = %+v", epubcheck)
	}
	// The report lists the book staged before it, by name and size — never a
	// local path — and not itself.
	if len(report.Files) != 1 || report.Files[0].Name != "starlight-2.epub" || report.Files[0].Kind != comicFormatEPUB || report.Files[0].Bytes <= 0 {
		t.Fatalf("the report's files = %+v", report.Files)
	}
	raw, err := os.ReadFile(filepath.Join(outDir, "starlight-2-validation.json"))
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	if strings.Contains(string(raw), outDir) || strings.Contains(string(raw), "conv_pub") {
		t.Fatalf("the report leaks a local path or a conversation id:\n%s", raw)
	}
}

func decodeFile(t *testing.T, path string, target any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", filepath.Base(path), err)
	}
	if err := json.Unmarshal(data, target); err != nil {
		t.Fatalf("%s is not the JSON it claims to be: %v\n%s", filepath.Base(path), err, data)
	}
}
