package main

// comic_submission.go — the submission sidecars an export can write beside
// the book. A bookstore's upload form asks for the title, the contributors,
// a description, keywords, an age range, a language, and an ISBN; until now
// that information lived only inside the exported files, so a publisher
// retyped it into every store's form. These three files bring it out:
//
//   - the bookstore metadata, as JSON — the same fields the EPUB's package
//     document carries, and nothing else;
//   - the description sheet, as Markdown — the same fields laid out to copy
//     from, field by field;
//   - the validation report, as JSON — which checks the export ran, what
//     they found, and which files the export wrote.
//
// All three carry publication information only. The project's identifier,
// file paths, and production notes stay out, so the folder can be handed on
// as it stands.

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The sidecars' filename suffixes, relative to the export's base name. The
// plan lists them as targets and the packager writes the same three.
const (
	comicSubmissionMetadataSuffix    = "-metadata.json"
	comicSubmissionDescriptionSuffix = "-description.md"
	comicSubmissionValidationSuffix  = "-validation.json"
)

// comicSubmissionTargets names the sidecars an export will write.
func comicSubmissionTargets(base string) []string {
	return []string{base + comicSubmissionMetadataSuffix, base + comicSubmissionDescriptionSuffix, base + comicSubmissionValidationSuffix}
}

// --- bookstore metadata -------------------------------------------------------

// comicSubmissionSeries is the series a book belongs to: its name, and the
// book's position when the book states a whole number.
type comicSubmissionSeries struct {
	Name     string `json:"name"`
	Position *int   `json:"position,omitempty"`
}

// comicSubmissionMetadata is the bookstore submission metadata — what an
// upload form asks for, and nothing else. Authors and illustrators are one
// entry per name, as the EPUB credits them; the lists are always present
// (empty when the book names none) so a reader of the file never meets a
// missing key.
type comicSubmissionMetadata struct {
	Title            string                 `json:"title"`
	Subtitle         string                 `json:"subtitle,omitempty"`
	Description      string                 `json:"description,omitempty"`
	Language         string                 `json:"language"`
	Authors          []string               `json:"authors"`
	Illustrators     []string               `json:"illustrators"`
	Publisher        string                 `json:"publisher,omitempty"`
	PublicationDate  string                 `json:"publicationDate,omitempty"`
	Series           *comicSubmissionSeries `json:"series,omitempty"`
	ISBN             string                 `json:"isbn,omitempty"`
	Keywords         []string               `json:"keywords"`
	AgeRange         string                 `json:"ageRange,omitempty"`
	ReadingDirection string                 `json:"readingDirection"`
	Copyright        string                 `json:"copyright,omitempty"`
	AIContent        string                 `json:"aiContent,omitempty"`
}

// comicSubmissionMetadataFor reads the submission metadata off a saved book.
// The ISBN is its ISBN-13 spelling when it checks out (the form the EPUB's
// urn:identifier carries) and omitted when it does not — a store's form
// validates the number itself, and a wrong one typed twice helps nobody.
func comicSubmissionMetadataFor(doc ComicDoc) comicSubmissionMetadata {
	pub := comicPublicationFor(doc)
	metadata := comicSubmissionMetadata{
		Title:            strings.TrimSpace(doc.Name),
		Subtitle:         pub.Subtitle,
		Description:      pub.Description,
		Language:         pub.Language,
		Authors:          comicCommaList(pub.Author),
		Illustrators:     comicCommaList(pub.Illustrator),
		Publisher:        pub.Publisher,
		PublicationDate:  pub.PublicationDate,
		Keywords:         comicCommaList(pub.Keywords),
		AgeRange:         pub.AgeRange,
		ReadingDirection: pub.ReadingDirection,
		Copyright:        pub.Copyright,
		AIContent:        pub.AIContent,
	}
	if series := pub.Series; series != "" {
		entry := &comicSubmissionSeries{Name: series}
		if position, err := strconv.Atoi(strings.TrimSpace(pub.SeriesNumber)); err == nil && position > 0 {
			entry.Position = &position
		}
		metadata.Series = entry
	}
	if isbn, ok := comicISBNValidation(pub.ISBN); ok {
		metadata.ISBN = isbn
	}
	return metadata
}

// --- description sheet --------------------------------------------------------

// comicSubmissionDescription is the description sheet: the submission
// metadata as Markdown, one labeled block per field, for copying into a
// store's form. Only the fields the book fills are written.
func comicSubmissionDescription(doc ComicDoc) string {
	metadata := comicSubmissionMetadataFor(doc)
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", metadata.Title)
	field := func(label, value string) {
		if value = strings.TrimSpace(value); value != "" {
			fmt.Fprintf(&b, "**%s**\n\n%s\n\n", label, value)
		}
	}
	list := func(label string, values []string) { field(label, strings.Join(values, ", ")) }
	field("Subtitle", metadata.Subtitle)
	list("Author", metadata.Authors)
	list("Illustrator", metadata.Illustrators)
	field("Publisher", metadata.Publisher)
	field("Publication date", metadata.PublicationDate)
	if metadata.Series != nil {
		series := metadata.Series.Name
		if metadata.Series.Position != nil {
			series = fmt.Sprintf("%s, book %d", series, *metadata.Series.Position)
		}
		field("Series", series)
	}
	field("ISBN", metadata.ISBN)
	field("Age range", metadata.AgeRange)
	field("Language", metadata.Language)
	field("Reading direction", map[string]string{comicReadingLTR: "Left to right", comicReadingRTL: "Right to left"}[metadata.ReadingDirection])
	field("Keywords", strings.Join(metadata.Keywords, ", "))
	field("Description", metadata.Description)
	field("AI-generated content", metadata.AIContent)
	field("Copyright", metadata.Copyright)
	return b.String()
}

// --- validation report --------------------------------------------------------

// comicValidationCheck is one check an export ran, as the validation report
// records it. Status is passed, not-installed, or skipped; Summary is the
// line the export shows; Details are the check's own findings.
type comicValidationCheck struct {
	Name    string   `json:"name"`
	Status  string   `json:"status"`
	Summary string   `json:"summary,omitempty"`
	Details []string `json:"details,omitempty"`
}

// The check statuses.
const (
	comicCheckPassed       = "passed"
	comicCheckNotInstalled = "not installed"
)

// comicValidationReport is the validation-report sidecar: the checks the
// export ran and what they found. Files are named by name alone — never a
// local path — and nothing about the project rides along, so the folder can
// be handed on as it stands.
type comicValidationReport struct {
	GeneratedAt string                   `json:"generatedAt"`
	AppVersion  string                   `json:"appVersion"`
	Book        comicReportBook          `json:"book"`
	Export      comicReportExport        `json:"export"`
	Preflight   comicReportPreflight     `json:"preflight"`
	Checks      []comicValidationCheck   `json:"checks"`
	Access      comicReportAccessibility `json:"accessibility"`
	Files       []comicReportFile        `json:"files"`
}

// comicReportBook is what the report says about the book itself.
type comicReportBook struct {
	Title      string `json:"title"`
	Pages      int    `json:"pages"`
	StoryPages int    `json:"storyPages"`
}

// comicReportExport is the configuration the export ran with.
type comicReportExport struct {
	Formats     []string `json:"formats"`
	LongEdge    int      `json:"longEdgePx"`
	JPEGQuality int      `json:"jpegQuality"`
	CoverPreset string   `json:"coverPreset,omitempty"`
	Transcripts bool     `json:"transcripts"`
}

// comicReportPreflight is what the export's own readiness check found before
// anything was written. Problems block an export, so a report only ever
// exists for a book that had none.
type comicReportPreflight struct {
	Warnings []string `json:"warnings"`
}

// comicReportAccessibility is the state of the book's text alternatives as
// exported: how many pages carry a description of their own, and which do
// not — named by their table-of-contents label.
type comicReportAccessibility struct {
	Pages                   int      `json:"pages"`
	Described               int      `json:"described"`
	PagesWithoutDescription []string `json:"pagesWithoutDescription"`
	Transcripts             bool     `json:"transcripts"`
}

// comicReportFile is one file the export wrote.
type comicReportFile struct {
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	Bytes int64  `json:"bytes"`
}

// comicValidationReportFor assembles the report for a finished export.
func comicValidationReportFor(run *comicExportRun, checks []comicValidationCheck, files []comicReportFile) comicValidationReport {
	doc := run.doc
	req := run.request
	labels, _ := comicExportLabels(doc)
	storyPages, described := 0, 0
	undescribed := []string{}
	for index, page := range doc.Pages {
		if comicPageIsStory(page) {
			storyPages++
		}
		if strings.TrimSpace(page.Alt) != "" {
			described++
		} else {
			undescribed = append(undescribed, labels[index])
		}
	}
	run.mu.Lock()
	preflight := append([]string{}, run.op.Warnings...)
	run.mu.Unlock()
	return comicValidationReport{
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		AppVersion:  strings.TrimSpace(version),
		Book:        comicReportBook{Title: strings.TrimSpace(doc.Name), Pages: len(doc.Pages), StoryPages: storyPages},
		Export: comicReportExport{
			Formats:     append([]string{}, req.Formats...),
			LongEdge:    req.LongEdge,
			JPEGQuality: req.JPEGQuality,
			CoverPreset: req.CoverPreset,
			Transcripts: !req.OmitTranscripts,
		},
		Preflight: comicReportPreflight{Warnings: preflight},
		Checks:    checks,
		Access: comicReportAccessibility{
			Pages:                   len(doc.Pages),
			Described:               described,
			PagesWithoutDescription: undescribed,
			Transcripts:             !req.OmitTranscripts,
		},
		Files: files,
	}
}

// --- staging ------------------------------------------------------------------

// stageComicSubmission writes the three sidecars into the staging folder and
// returns them as staged outputs. checks are the checks the export ran so
// far; the report lists the files staged before it, by name and size.
func stageComicSubmission(run *comicExportRun, outDir string, staged []comicStagedOutput, checks []comicValidationCheck) ([]comicStagedOutput, error) {
	files := make([]comicReportFile, 0, len(staged))
	for _, item := range staged {
		size, err := pathByteSize(item.path)
		if err != nil {
			size = 0
		}
		files = append(files, comicReportFile{Name: item.name, Kind: item.kind, Bytes: size})
	}
	report := comicValidationReportFor(run, checks, files)
	metadata, err := json.MarshalIndent(comicSubmissionMetadataFor(run.doc), "", "  ")
	if err != nil {
		return nil, err
	}
	reportJSON, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return nil, err
	}
	base := run.plan.base
	written := []comicStagedOutput{}
	for _, file := range []struct {
		name, kind string
		data       []byte
	}{
		{base + comicSubmissionMetadataSuffix, comicFormatMetadata, append(metadata, '\n')},
		{base + comicSubmissionDescriptionSuffix, "description", []byte(comicSubmissionDescription(run.doc))},
		{base + comicSubmissionValidationSuffix, "validation", append(reportJSON, '\n')},
	} {
		target := filepath.Join(outDir, file.name)
		if err := writeComicStagedFile(target, file.data); err != nil {
			return nil, err
		}
		written = append(written, comicStagedOutput{name: file.name, path: target, kind: file.kind})
	}
	return written, nil
}
