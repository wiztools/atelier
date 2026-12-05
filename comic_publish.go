package main

// The comic book's publishing export — the job that turns a SAVED comic
// revision into bookstore files: a fixed-layout EPUB 3, a digital PDF, a CBZ
// archive, individual page images, and a store-ready cover image.
//
// The job is a handshake between Go and the editor, because the one
// compositor that draws a page exactly as the user sees it lives in the
// browser: Submit validates the book and the destination and returns the
// page images it needs (a page id and a pixel size each); the editor
// rasterizes them one at a time and hands each back through
// SubmitComicExportPage; once the last one lands Go packages every format
// from its staging directory and publishes the results into the output
// folder. Nothing reaches the output folder until every file is complete,
// so a cancelled or failed export never leaves a half-written book behind.
//
// Progress and cancellation follow the composition renderer's shape: a
// registry of runs on App, one event per state change (atelier:comic-export),
// and a Cancel binding that stops the run's context. The format-specific
// work lives in the leaf packages (internal/epubfxl, internal/cbz) and the
// PDF writer (comic_export.go); this file is the orchestration.

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"atelier/internal/document"
	"github.com/wailsapp/wails/v2/pkg/runtime"
)

// The export formats, by the name the request carries.
const (
	comicFormatEPUB     = "epub"
	comicFormatPDF      = "pdf"
	comicFormatPrint    = "print"
	comicFormatCBZ      = "cbz"
	comicFormatPages    = "pages"
	comicFormatCover    = "cover"
	comicFormatMetadata = "metadata"
)

// comicExportFormats orders the formats for pickers and error text.
var comicExportFormats = []string{comicFormatEPUB, comicFormatPDF, comicFormatPrint, comicFormatCBZ, comicFormatPages, comicFormatCover, comicFormatMetadata}

// Job states. The job waits for the editor's page images, packages them,
// publishes them, and ends in one of three ways.
const (
	comicExportAwaitingPages = "awaiting-pages"
	comicExportPackaging     = "packaging"
	comicExportPublishing    = "publishing"
	comicExportCompleted     = "completed"
	comicExportFailed        = "failed"
	comicExportCancelled     = "cancelled"
)

const (
	comicExportEventName = "atelier:comic-export"

	comicExportDefaultLongEdge    = 2560
	comicExportMinLongEdge        = 320
	comicExportMaxLongEdge        = 8192
	comicExportDefaultJPEGQuality = 90
	// comicExportPageIdleTimeout is how long a job waits for the editor's
	// page images before giving up — an editor closed mid-export would
	// otherwise strand a staging directory.
	comicExportPageIdleTimeout = 15 * time.Minute
	// comicExportPageMaxBytes caps one page image handed over the bridge.
	comicExportPageMaxBytes = 96 << 20
	// comicExportStagePrefix names the job's staging directories under the
	// system temp directory; the launch sweep recognizes them by it.
	comicExportStagePrefix = "atelier-comic-export-"
	// comicExportStaleAfter is how old an orphaned staging directory must be
	// before the launch sweep removes it — never one a running instance made.
	comicExportStaleAfter = 24 * time.Hour
	// comicExportHistoryCap bounds the finished jobs kept for a reopened
	// editor to list.
	comicExportHistoryCap = 16
)

// ComicExportRequest asks for an export of a SAVED revision — the composer's
// pinned-revision rule: the editor saves first, so what the user approved is
// what exports.
type ComicExportRequest struct {
	ConversationID string   `json:"conversationId"`
	ArtifactID     string   `json:"artifactId"`
	Formats        []string `json:"formats"`
	// OutputDir is the folder the finished files land in.
	OutputDir string `json:"outputDir"`
	// BaseName is the filename stem ("" uses the book's title).
	BaseName string `json:"baseName,omitempty"`
	// Overwrite lets the export replace files of the same name; without it,
	// an existing file refuses the export before anything is rendered.
	Overwrite bool `json:"overwrite,omitempty"`
	// LongEdge is the pixel length of a page's long side in the page images
	// (0 is the default). The EPUB's pages, the CBZ, and the page images all
	// come from one rasterization at this size.
	LongEdge    int    `json:"longEdge,omitempty"`
	JPEGQuality int    `json:"jpegQuality,omitempty"` // 1–100, 0 is the default
	CoverPreset string `json:"coverPreset,omitempty"` // a ComicCoverPreset name, or "original"
	CoverFormat string `json:"coverFormat,omitempty"` // "jpeg" (the default) or "png"
	// AllowUpscale consents to enlarging cover art that is smaller than the
	// chosen preset asks for. Without it, that cover export refuses.
	AllowUpscale bool `json:"allowUpscale,omitempty"`
	// PageFormat picks the individual page images' encoding: "jpeg" (the
	// default) or "png". PagePrefix is their filename stem ("" uses BaseName).
	// IncludeCover leaves the front cover among the page images.
	PageFormat   string `json:"pageFormat,omitempty"`
	PagePrefix   string `json:"pagePrefix,omitempty"`
	IncludeCover bool   `json:"includeCover"`
	// OmitTranscripts leaves a story page's lettering out of the EPUB's image
	// descriptions. An export voices it by default: a screen reader reads the
	// words the page shows, after the page's own description.
	OmitTranscripts bool `json:"omitTranscripts,omitempty"`
	// Print is the Print PDF format's layout and printer setup; nil takes the
	// defaults.
	Print *ComicPrintSettings `json:"print,omitempty"`
}

// ComicExportRender is one page image the editor must supply: which page, at
// what pixel size, and what to call it while it renders.
type ComicExportRender struct {
	ID     string `json:"id"`
	PageID string `json:"pageId"`
	Label  string `json:"label"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	// Cover marks the cover image's render — the front cover page, drawn at
	// the store preset's size rather than the page size.
	Cover bool `json:"cover,omitempty"`
}

// ComicExportFile is one published file.
type ComicExportFile struct {
	Path  string `json:"path"`
	Kind  string `json:"kind"`
	Bytes int64  `json:"bytes"`
}

// ComicExportOperation is the export job's state, returned by Submit and
// emitted on every change. Renders lists the page images still owed — the
// editor works down it, and it empties as they land.
type ComicExportOperation struct {
	ID             string              `json:"id"`
	ConversationID string              `json:"conversationId"`
	ArtifactID     string              `json:"artifactId"`
	Status         string              `json:"status"`
	Stage          string              `json:"stage"`
	Done           int                 `json:"done"`
	Total          int                 `json:"total"`
	Expected       int                 `json:"expected"`
	Received       int                 `json:"received"`
	Renders        []ComicExportRender `json:"renders"`
	Warnings       []string            `json:"warnings"`
	// Validation records what checked the EPUB, one line each: the built-in
	// structural check, and EPUBCheck when it was found.
	Validation []string          `json:"validation"`
	Files      []ComicExportFile `json:"files"`
	OutputDir  string            `json:"outputDir"`
	Error      string            `json:"error,omitempty"`
	StartedAt  string            `json:"startedAt"`
	UpdatedAt  string            `json:"updatedAt"`
}

// ComicCoverPreset is one store's cover image recommendation. The numbers are
// recommendations as published on 2026-12-03 — Apple's against Apple's own
// asset guide, Amazon's and Kobo's against the commonly published guides —
// and they change; confirm them against each store's current guidelines
// before upload.
type ComicCoverPreset struct {
	Name   string `json:"name"`
	Label  string `json:"label"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Note   string `json:"note"`
}

// comicCoverPresets is the picker's list, the original shape first.
var comicCoverPresets = []ComicCoverPreset{
	{Name: "original", Label: "Original — the cover page's own shape", Note: "The front cover at the page export resolution"},
	{Name: "amazon-kindle", Label: "Amazon Kindle — 1600 × 2560", Width: 1600, Height: 2560, Note: "Amazon's recommended cover size; the minimum is 1000 px on the longest side"},
	{Name: "apple-books", Label: "Apple Books — 1400 × 2100 or larger", Width: 1400, Height: 2100, Note: "At least 1400 px on the shortest side, JPEG or PNG"},
	{Name: "kobo", Label: "Kobo — 1600 × 2400", Width: 1600, Height: 2400, Note: "JPEG or PNG"},
}

// ListComicCoverPresets is the cover picker's data.
func (a *App) ListComicCoverPresets() []ComicCoverPreset {
	return append([]ComicCoverPreset{}, comicCoverPresets...)
}

// --- pre-flight ------------------------------------------------------------

var (
	comicDatePattern     = regexp.MustCompile(`^\d{4}(-\d{2}(-\d{2})?)?$`)
	comicLanguagePattern = regexp.MustCompile(`^[a-z]{2,3}(-[a-z0-9]{2,8})*$`)
	comicUUIDPattern     = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// comicDateValid accepts a year, a year and month, or a full date.
func comicDateValid(value string) bool {
	if !comicDatePattern.MatchString(value) {
		return false
	}
	parts := strings.Split(value, "-")
	if len(parts) >= 2 && (parts[1] < "01" || parts[1] > "12") {
		return false
	}
	if len(parts) == 3 && (parts[2] < "01" || parts[2] > "31") {
		return false
	}
	return true
}

// comicExportProblems is the pre-flight: what an export needs before it will
// run (problems — blocking) and what is legal but worth knowing (warnings).
// A book always saves without these; only an export insists on them.
func comicExportProblems(doc ComicDoc) (problems, warnings []string) {
	problems, warnings = []string{}, []string{}
	candidate := doc
	if err := validateComicDoc(&candidate); err != nil {
		return []string{err.Error()}, warnings
	}
	publication := comicPublicationFor(doc)
	if strings.TrimSpace(doc.Name) == "" || doc.Name == comicDefaultName {
		problems = append(problems, "the book has no title")
	}
	if publication.Author == "" {
		problems = append(problems, "the author is required — every bookstore asks for one")
	}
	if publication.ISBN != "" {
		if _, ok := comicISBNValidation(publication.ISBN); !ok {
			problems = append(problems, fmt.Sprintf("the ISBN %q does not check out — an ISBN-10 or an ISBN-13 ends in a check digit", publication.ISBN))
		}
	}
	if publication.PublicationDate != "" && !comicDateValid(publication.PublicationDate) {
		problems = append(problems, fmt.Sprintf("the publication date %q must be a year, a year and month, or a full date (2026, 2026-04, 2026-04-17)", publication.PublicationDate))
	}
	if !comicLanguagePattern.MatchString(publication.Language) {
		problems = append(problems, fmt.Sprintf("the language %q must be a language tag such as \"en\" or \"pt-BR\"", publication.Language))
	}
	if missing := comicMissingRefs(doc); len(missing) > 0 {
		problems = append(problems, fmt.Sprintf("the file for %s is missing on disk", strings.Join(missing, ", ")))
	}
	blank := []string{}
	for index, page := range doc.Pages {
		hasArt := false
		for _, panel := range page.Panels {
			if panel.Image != nil {
				hasArt = true
				break
			}
		}
		if !hasArt && len(page.Texts) == 0 {
			blank = append(blank, fmt.Sprint(index+1))
		}
	}
	switch {
	case len(blank) == len(doc.Pages):
		problems = append(problems, "every page is empty — there is nothing to export")
	case len(blank) == 1:
		warnings = append(warnings, fmt.Sprintf("page %s is empty", blank[0]))
	case len(blank) > 1:
		warnings = append(warnings, fmt.Sprintf("pages %s are empty", strings.Join(blank, ", ")))
	}
	if comicCoverPage(doc, comicRoleFrontCover) < 0 {
		warnings = append(warnings, "no page is marked as the front cover — page 1 will be the cover image")
	}
	shapes := map[string]bool{}
	for _, page := range doc.Pages {
		ratio, _ := comicPageAspect(page)
		shapes[fmt.Sprintf("%.4f", ratio)] = true
	}
	if len(shapes) > 1 {
		warnings = append(warnings, fmt.Sprintf("the pages have %d different shapes — reading systems will letterbox the ones that do not fit the screen", len(shapes)))
	}
	if publication.Description == "" {
		warnings = append(warnings, "no description — every bookstore asks for one")
	}
	if publication.SeriesNumber != "" && publication.Series == "" {
		warnings = append(warnings, "a series number is set without a series name")
	}
	if gaps := comicLetteringGaps(doc); len(gaps) > 0 {
		warnings = append(warnings, comicLetteringGapWarning(gaps))
	}
	if publication.AIContent != "" {
		warnings = append(warnings, "the AI-generated content declaration travels in the EPUB's rights statement; stores also ask for it on their upload forms")
	}
	return problems, warnings
}

// comicPageArtPixels estimates the pixel size the art on a page covers: the
// largest source resolution any panel's image contributes across the whole
// page. ok is false for a page with no art. A rendered page larger than this
// enlarges its art.
func comicPageArtPixels(page ComicPage) (int, bool) {
	best := 0
	for _, panel := range page.Panels {
		if panel.Image == nil || panel.Image.Ref.Width <= 0 || panel.Image.Ref.Height <= 0 {
			continue
		}
		minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
		for _, point := range panel.Points {
			minX, minY, maxX, maxY = math.Min(minX, point.X), math.Min(minY, point.Y), math.Max(maxX, point.X), math.Max(maxY, point.Y)
		}
		boxW, boxH := maxX-minX, maxY-minY
		if boxW <= 0 || boxH <= 0 {
			continue
		}
		// scale is page units per source pixel: contain fits inside the box,
		// cover fills it (and crops), so cover's image spans fewer page units.
		var scale float64
		if panel.Image.Fit == comicFitContain {
			scale = math.Min(boxW/float64(panel.Image.Ref.Width), boxH/float64(panel.Image.Ref.Height))
		} else {
			scale = math.Max(boxW/float64(panel.Image.Ref.Width), boxH/float64(panel.Image.Ref.Height)) * comicClampRange(panel.Image.Zoom, comicZoomMin, comicZoomMax, 1)
		}
		if scale > 0 {
			best = max(best, int(math.Round(1/scale)))
		}
	}
	return best, best > 0
}

// comicRasterSize is a page's pixel size at a long edge.
func comicRasterSize(ratio float64, longEdge int) (int, int) {
	if ratio >= 1 {
		return longEdge, max(1, int(math.Round(float64(longEdge)/ratio)))
	}
	return max(1, int(math.Round(float64(longEdge)*ratio))), longEdge
}

// comicCoverRenderSize resolves the cover image's pixel size for a preset.
// A preset whose shape matches the page is rendered to it exactly; one whose
// shape differs keeps the page's own shape at the preset's long edge — an
// image is never stretched to fit a store's box — and says so in note.
func comicCoverRenderSize(ratio float64, preset ComicCoverPreset) (width, height int, note string) {
	if preset.Width <= 0 || preset.Height <= 0 {
		width, height = comicRasterSize(ratio, comicExportDefaultLongEdge)
		return width, height, ""
	}
	if math.Abs(ratio-float64(preset.Width)/float64(preset.Height)) <= 0.02*ratio {
		return preset.Width, preset.Height, ""
	}
	width, height = comicRasterSize(ratio, max(preset.Width, preset.Height))
	return width, height, fmt.Sprintf("the cover keeps its own shape (width ÷ height %.3g); %s asks for %d × %d", ratio, preset.Label, preset.Width, preset.Height)
}

func comicCoverPresetFor(name string) ComicCoverPreset {
	for _, preset := range comicCoverPresets {
		if preset.Name == name {
			return preset
		}
	}
	return comicCoverPresets[0]
}

func comicHasFormat(formats []string, format string) bool {
	for _, candidate := range formats {
		if candidate == format {
			return true
		}
	}
	return false
}

// normalizeComicExportRequest trims, deduplicates, and defaults the request.
func normalizeComicExportRequest(req ComicExportRequest) ComicExportRequest {
	req.ConversationID = strings.TrimSpace(req.ConversationID)
	req.ArtifactID = strings.TrimSpace(req.ArtifactID)
	req.OutputDir = strings.TrimSpace(req.OutputDir)
	req.BaseName = strings.TrimSpace(req.BaseName)
	req.CoverPreset = strings.TrimSpace(req.CoverPreset)
	req.PagePrefix = strings.TrimSpace(req.PagePrefix)
	formats := []string{}
	for _, format := range req.Formats {
		format = strings.ToLower(strings.TrimSpace(format))
		if comicHasFormat(comicExportFormats, format) && !comicHasFormat(formats, format) {
			formats = append(formats, format)
		}
	}
	req.Formats = formats
	if req.LongEdge == 0 {
		req.LongEdge = comicExportDefaultLongEdge
	}
	req.LongEdge = max(comicExportMinLongEdge, min(comicExportMaxLongEdge, req.LongEdge))
	if req.JPEGQuality == 0 {
		req.JPEGQuality = comicExportDefaultJPEGQuality
	}
	req.JPEGQuality = max(1, min(100, req.JPEGQuality))
	if req.CoverFormat != "png" {
		req.CoverFormat = "jpeg"
	}
	if req.PageFormat != "png" {
		req.PageFormat = "jpeg"
	}
	return req
}

// comicExportPlan is what one export will write and render.
type comicExportPlan struct {
	base       string
	renders    []ComicExportRender
	targets    []string // relative to the output folder
	warnings   []string
	coverIndex int
	print      *comicPrintPlan // set when the print format is requested
}

// planComicExport lays the export out: the page renders (every page, plus
// the cover at its preset size when a cover is wanted), the files it will
// write, and the size warnings. The error is a blocking problem: a cover
// export with no cover page, or one that would enlarge cover art without
// consent.
func planComicExport(doc ComicDoc, req ComicExportRequest) (comicExportPlan, error) {
	plan := comicExportPlan{coverIndex: 0}
	plan.base = sanitizeFilename(req.BaseName)
	if plan.base == "" {
		plan.base = sanitizeFilename(doc.Name)
	}
	if plan.base == "" {
		plan.base = "comic"
	}
	if marked := comicCoverPage(doc, comicRoleFrontCover); marked >= 0 {
		plan.coverIndex = marked
	}
	// Page numbers belong to the story alone — the covers and the publishing
	// pages (a copyright page, a dedication, an about-the-creator page) take
	// none, as a printed comic's do — and every page is named for the render
	// list and the EPUB's table of contents.
	labels, _ := comicExportLabels(doc)
	needsPages := comicHasFormat(req.Formats, comicFormatEPUB) || comicHasFormat(req.Formats, comicFormatCBZ) || comicHasFormat(req.Formats, comicFormatPages)
	if needsPages {
		enlarged, largest := 0, 1.0
		for index, page := range doc.Pages {
			ratio, _ := comicPageAspect(page)
			width, height := comicRasterSize(ratio, req.LongEdge)
			plan.renders = append(plan.renders, ComicExportRender{
				ID: fmt.Sprintf("page-%04d", index+1), PageID: page.ID, Label: labels[index], Width: width, Height: height,
			})
			if art, ok := comicPageArtPixels(page); ok {
				factor := math.Max(float64(width), float64(height)) / float64(art)
				if factor > 1.02 {
					enlarged++
					largest = math.Max(largest, factor)
				}
			}
		}
		if enlarged > 0 {
			plan.warnings = append(plan.warnings, fmt.Sprintf("the %d px page images enlarge art that is smaller than that on %d of %d pages (by up to %.1f×)", req.LongEdge, enlarged, len(doc.Pages), largest))
		}
	}
	if comicHasFormat(req.Formats, comicFormatCover) {
		if comicCoverPage(doc, comicRoleFrontCover) < 0 {
			return plan, errors.New("the cover export needs a page marked as the front cover (set one from the page's tab)")
		}
		ratio, _ := comicPageAspect(doc.Pages[plan.coverIndex])
		preset := comicCoverPresetFor(req.CoverPreset)
		width, height, note := comicCoverRenderSize(ratio, preset)
		if note != "" {
			plan.warnings = append(plan.warnings, note)
		}
		if art, ok := comicPageArtPixels(doc.Pages[plan.coverIndex]); ok && !req.AllowUpscale && math.Max(float64(width), float64(height)) > float64(art)*1.02 {
			return plan, fmt.Errorf("the cover art is about %d px across and the %s image would enlarge it — upscaling needs your consent (tick “Allow enlarging the cover art”)", art, preset.Label)
		}
		plan.renders = append(plan.renders, ComicExportRender{
			ID: "cover", PageID: doc.Pages[plan.coverIndex].ID, Label: "Cover image", Width: width, Height: height, Cover: true,
		})
	}
	if comicHasFormat(req.Formats, comicFormatEPUB) {
		plan.targets = append(plan.targets, plan.base+".epub")
	}
	if comicHasFormat(req.Formats, comicFormatPDF) {
		plan.targets = append(plan.targets, plan.base+".pdf")
	}
	if comicHasFormat(req.Formats, comicFormatPrint) {
		var settings ComicPrintSettings
		if req.Print != nil {
			settings = *req.Print
		}
		settings, err := normalizeComicPrintSettings(settings, document.DefaultPaperSize())
		if err != nil {
			return plan, err
		}
		printPlan, err := planComicPrint(doc, settings)
		if err != nil {
			return plan, err
		}
		plan.print = &printPlan
		plan.warnings = append(plan.warnings, printPlan.Warnings...)
		for _, file := range printPlan.Files {
			plan.targets = append(plan.targets, plan.base+file.Suffix+".pdf")
		}
	}
	if comicHasFormat(req.Formats, comicFormatCBZ) {
		plan.targets = append(plan.targets, plan.base+".cbz")
	}
	if comicHasFormat(req.Formats, comicFormatCover) {
		extension := ".jpg"
		if req.CoverFormat == "png" {
			extension = ".png"
		}
		plan.targets = append(plan.targets, plan.base+"-cover"+extension)
	}
	if comicHasFormat(req.Formats, comicFormatPages) {
		plan.targets = append(plan.targets, plan.base+"-pages")
	}
	if comicHasFormat(req.Formats, comicFormatMetadata) {
		plan.targets = append(plan.targets, comicSubmissionTargets(plan.base)...)
	}
	return plan, nil
}

// comicExportLabels names every page for the render list and the EPUB's
// table of contents, and numbers the ones that take a page number: the
// covers by role, a story page by its number, and a publishing page by its
// type's label. Only story pages are numbered — a copyright page or a
// dedication takes none, as in a printed comic — and a second page of one
// type is counted, so two "Character introduction" entries stay apart.
// numbers[i] is empty for a page that takes no number.
func comicExportLabels(doc ComicDoc) (labels, numbers []string) {
	labels = make([]string, len(doc.Pages))
	numbers = make([]string, len(doc.Pages))
	number := 0
	ofType := map[string]int{}
	for index, page := range doc.Pages {
		switch {
		case page.Role == comicRoleFrontCover:
			labels[index] = "Cover"
		case page.Role == comicRoleBackCover:
			labels[index] = "Back cover"
		case comicPageIsStory(page):
			number++
			numbers[index] = fmt.Sprint(number)
			labels[index] = "Page " + numbers[index]
		default:
			entry := comicPageTypeOf(page)
			ofType[entry.Name]++
			labels[index] = entry.Label
			if ofType[entry.Name] > 1 {
				labels[index] = fmt.Sprintf("%s %d", entry.Label, ofType[entry.Name])
			}
		}
	}
	return labels, numbers
}

// --- the job ---------------------------------------------------------------

// comicExportRun is one live export job.
type comicExportRun struct {
	mu           sync.Mutex
	op           ComicExportOperation
	cancel       context.CancelFunc
	staging      string
	config       AppConfig
	doc          ComicDoc
	request      ComicExportRequest
	plan         comicExportPlan
	complete     chan struct{}
	completeOnce sync.Once
}

func (run *comicExportRun) snapshot() ComicExportOperation {
	run.mu.Lock()
	defer run.mu.Unlock()
	return run.op
}

func comicExportTerminal(status string) bool {
	return status == comicExportCompleted || status == comicExportFailed || status == comicExportCancelled
}

func comicBulletList(items []string) string {
	return "• " + strings.Join(items, "\n• ")
}

// loadComicRevisionForExport finds and validates the saved revision an export
// pins. An empty conversation or artifact id refuses up front.
func loadComicRevisionForExport(config AppConfig, conversationID, artifactID string) (ComicDoc, error) {
	if strings.TrimSpace(conversationID) == "" || strings.TrimSpace(artifactID) == "" {
		return ComicDoc{}, errors.New("an export needs the saved revision of a comic — save the book first")
	}
	return loadComicRevision(config, conversationID, artifactID)
}

// SubmitComicExport validates the book and the destination, stages the job,
// and returns the page images the editor must supply. Nothing is written to
// the output folder until every file is complete. One export per
// conversation at a time.
func (a *App) SubmitComicExport(req ComicExportRequest) (ComicExportOperation, error) {
	config, err := loadReadyConfig()
	if err != nil {
		return ComicExportOperation{}, err
	}
	req = normalizeComicExportRequest(req)
	if len(req.Formats) == 0 {
		return ComicExportOperation{}, errors.New("choose at least one export format")
	}
	doc, err := loadComicRevisionForExport(config, req.ConversationID, req.ArtifactID)
	if err != nil {
		return ComicExportOperation{}, err
	}
	problems, warnings := comicExportProblems(doc)
	plan, planErr := planComicExport(doc, req)
	if planErr != nil {
		problems = append(problems, planErr.Error())
	}
	outputDir, err := filepath.Abs(req.OutputDir)
	if err != nil {
		return ComicExportOperation{}, err
	}
	if info, statErr := os.Stat(outputDir); statErr != nil || !info.IsDir() {
		problems = append(problems, fmt.Sprintf("the output folder %q does not exist", req.OutputDir))
	}
	existing := []string{}
	if !req.Overwrite {
		for _, target := range plan.targets {
			if _, statErr := os.Stat(filepath.Join(outputDir, target)); statErr == nil {
				existing = append(existing, target)
			}
		}
	}
	if len(existing) > 0 {
		problems = append(problems, fmt.Sprintf("these files already exist in the output folder — turn on “Replace existing files” to overwrite them: %s", strings.Join(existing, ", ")))
	}
	if len(problems) > 0 {
		return ComicExportOperation{}, errors.New("the book is not ready to export:\n" + comicBulletList(problems))
	}

	a.comicExportsMu.Lock()
	if a.comicExports == nil {
		a.comicExports = map[string]*comicExportRun{}
	}
	for _, run := range a.comicExports {
		if run.op.ConversationID == req.ConversationID && !comicExportTerminal(run.op.Status) {
			a.comicExportsMu.Unlock()
			return ComicExportOperation{}, errors.New("an export is already running for this comic — cancel it first")
		}
	}
	staging, err := os.MkdirTemp("", comicExportStagePrefix)
	if err != nil {
		a.comicExportsMu.Unlock()
		return ComicExportOperation{}, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	nowText := time.Now().Format(time.RFC3339)
	allWarnings := append(append([]string{}, warnings...), plan.warnings...)
	initialStatus := comicExportAwaitingPages
	initialStage := "pages"
	if len(plan.renders) == 0 {
		// Nothing to rasterize: a PDF renders in Go and the submission
		// sidecars are written from the saved book.
		initialStatus = comicExportPackaging
		initialStage = comicFormatPDF
		if !comicHasFormat(req.Formats, comicFormatPDF) {
			initialStage = comicFormatMetadata
			if comicHasFormat(req.Formats, comicFormatPrint) {
				initialStage = comicFormatPrint
			}
		}
	}
	run := &comicExportRun{
		cancel:   cancel,
		staging:  staging,
		config:   config,
		doc:      doc,
		request:  req,
		plan:     plan,
		complete: make(chan struct{}),
		op: ComicExportOperation{
			ID:             randomID("cexp"),
			ConversationID: req.ConversationID,
			ArtifactID:     req.ArtifactID,
			Status:         initialStatus,
			Stage:          initialStage,
			Total:          len(plan.renders),
			Expected:       len(plan.renders),
			Renders:        plan.renders,
			Warnings:       allWarnings,
			Validation:     []string{},
			Files:          []ComicExportFile{},
			OutputDir:      outputDir,
			StartedAt:      nowText,
			UpdatedAt:      nowText,
		},
	}
	if len(plan.renders) == 0 {
		run.completeOnce.Do(func() { close(run.complete) })
	}
	a.comicExports[run.op.ID] = run
	a.comicExportsMu.Unlock()
	a.emitComicExport(run.snapshot())
	go a.awaitComicExportPages(ctx, run)
	return run.snapshot(), nil
}

// ChooseComicExportFolder opens a native folder picker for the export dialog.
// An empty string means the user cancelled.
func (a *App) ChooseComicExportFolder(defaultDir string) (string, error) {
	if a.ctx == nil {
		return "", errors.New("the window is not ready")
	}
	options := runtime.OpenDialogOptions{
		Title:                "Choose export folder",
		CanCreateDirectories: true,
	}
	if dir := strings.TrimSpace(defaultDir); dir != "" {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			options.DefaultDirectory = dir
		}
	}
	return runtime.OpenDirectoryDialog(a.ctx, options)
}

// awaitComicExportPages waits for the editor's page images, then packages.
// It ends the job itself when the wait fails: a Cancel, or an editor that
// never finished (its idle timeout).
func (a *App) awaitComicExportPages(ctx context.Context, run *comicExportRun) {
	defer run.cancel()
	select {
	case <-run.complete:
		a.executeComicExport(ctx, run)
	case <-ctx.Done():
		a.endComicExport(run, comicExportCancelled, "")
	case <-time.After(comicExportPageIdleTimeout):
		a.endComicExport(run, comicExportFailed, "the editor did not supply every page image in time — the export was cancelled")
	}
}

// SubmitComicExportPage hands Go one rasterized page: the render it answers,
// its real pixel size, and the PNG bytes (base64, as the bridge carries
// them). The image must match the requested size exactly — a page drawn at
// another size would change the EPUB's viewport. The last page in starts the
// packager.
func (a *App) SubmitComicExportPage(operationID, renderID string, width, height int, pngBase64 string) (ComicExportOperation, error) {
	a.comicExportsMu.Lock()
	run, ok := a.comicExports[strings.TrimSpace(operationID)]
	a.comicExportsMu.Unlock()
	if !ok {
		return ComicExportOperation{}, fmt.Errorf("no export with id %q is running", operationID)
	}
	run.mu.Lock()
	if run.op.Status != comicExportAwaitingPages {
		status := run.op.Status
		run.mu.Unlock()
		return ComicExportOperation{}, fmt.Errorf("that export is no longer waiting for page images (it is %s)", status)
	}
	owed := -1
	for index, render := range run.op.Renders {
		if render.ID == renderID {
			owed = index
		}
	}
	if owed < 0 {
		snapshot := run.op
		run.mu.Unlock()
		return snapshot, nil // already received, or never asked for: nothing to do
	}
	render := run.op.Renders[owed]
	snapshot := run.op
	run.mu.Unlock()

	if len(pngBase64) > base64.StdEncoding.EncodedLen(comicExportPageMaxBytes) {
		return snapshot, errors.New("that page image is larger than the bridge carries")
	}
	data, err := base64.StdEncoding.DecodeString(pngBase64)
	if err != nil || len(data) == 0 {
		return snapshot, errors.New("the page image's bytes could not be decoded")
	}
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return snapshot, fmt.Errorf("the page image could not be read: %w", err)
	}
	if format != "png" {
		return snapshot, fmt.Errorf("the page image is a %s; the editor rasterizes PNG", format)
	}
	if config.Width != render.Width || config.Height != render.Height || (width != render.Width && width != 0) || (height != render.Height && height != 0) {
		return snapshot, fmt.Errorf("page image %q is %d × %d; the export asked for %d × %d", render.Label, config.Width, config.Height, render.Width, render.Height)
	}
	path := filepath.Join(run.staging, render.ID+".png")
	if err := writeComicStagedFile(path, data); err != nil {
		return snapshot, err
	}
	run.mu.Lock()
	if run.op.Status != comicExportAwaitingPages {
		run.mu.Unlock()
		os.Remove(path)
		return run.snapshot(), errors.New("that export was cancelled while the page image was arriving")
	}
	run.op.Received++
	run.op.Done = run.op.Received
	run.op.Renders = append(run.op.Renders[:owed:owed], run.op.Renders[owed+1:]...)
	run.op.UpdatedAt = time.Now().Format(time.RFC3339)
	snapshot = run.op
	finished := run.op.Received >= run.op.Expected
	run.mu.Unlock()
	a.emitComicExport(snapshot)
	if finished {
		run.completeOnce.Do(func() { close(run.complete) })
	}
	return snapshot, nil
}

// CancelComicExport stops a running export; the executor records the
// cancelled state, removes its staging directory, and emits it.
func (a *App) CancelComicExport(operationID string) error {
	a.comicExportsMu.Lock()
	run, ok := a.comicExports[strings.TrimSpace(operationID)]
	if ok && comicExportTerminal(run.op.Status) {
		ok = false
	}
	a.comicExportsMu.Unlock()
	if !ok {
		return fmt.Errorf("no export with id %q is running", operationID)
	}
	run.cancel()
	return nil
}

// ListComicExports snapshots the conversation's exports: the one in flight
// and the recently finished ones, newest first — a reopened editor seeds its
// rows from this. Never nil.
func (a *App) ListComicExports(conversationID string) []ComicExportOperation {
	ops := []ComicExportOperation{}
	conversationID = strings.TrimSpace(conversationID)
	if conversationID == "" {
		return ops
	}
	a.comicExportsMu.Lock()
	defer a.comicExportsMu.Unlock()
	for _, run := range a.comicExports {
		if run.op.ConversationID == conversationID {
			ops = append(ops, run.snapshot())
		}
	}
	for _, op := range a.comicExportHistory {
		if op.ConversationID == conversationID {
			ops = append(ops, op)
		}
	}
	sort.Slice(ops, func(i, j int) bool { return ops[i].StartedAt > ops[j].StartedAt })
	return ops
}

// endComicExport files a terminal state from outside the executor (a Cancel
// while waiting for pages, or the idle timeout), removes the staging
// directory, and deregisters the run.
func (a *App) endComicExport(run *comicExportRun, status, message string) {
	run.mu.Lock()
	if comicExportTerminal(run.op.Status) {
		run.mu.Unlock()
		return
	}
	run.op.Status, run.op.Error = status, message
	run.op.UpdatedAt = time.Now().Format(time.RFC3339)
	snapshot := run.op
	run.mu.Unlock()
	os.RemoveAll(run.staging)
	a.retireComicExport(run, snapshot)
}

func (a *App) emitComicExport(op ComicExportOperation) {
	if a.ctx == nil {
		return
	}
	runtime.EventsEmit(a.ctx, comicExportEventName, op)
}

// retireComicExport moves a finished run out of the registry and into the
// history (bounded), then emits the final state.
func (a *App) retireComicExport(run *comicExportRun, op ComicExportOperation) {
	a.comicExportsMu.Lock()
	delete(a.comicExports, op.ID)
	if a.comicExportHistory == nil {
		a.comicExportHistory = map[string]ComicExportOperation{}
	}
	a.comicExportHistory[op.ID] = op
	if len(a.comicExportHistory) > comicExportHistoryCap {
		oldest := ""
		oldestAt := ""
		for id, candidate := range a.comicExportHistory {
			if oldest == "" || candidate.UpdatedAt < oldestAt {
				oldest, oldestAt = id, candidate.UpdatedAt
			}
		}
		delete(a.comicExportHistory, oldest)
	}
	a.comicExportsMu.Unlock()
	run.cancel()
	a.emitComicExport(op)
}

// updateComicExport applies a transition under the run's lock and emits it.
func (a *App) updateComicExport(run *comicExportRun, mutate func(op *ComicExportOperation)) {
	run.mu.Lock()
	mutate(&run.op)
	run.op.UpdatedAt = time.Now().Format(time.RFC3339)
	snapshot := run.op
	run.mu.Unlock()
	a.emitComicExport(snapshot)
}

// writeComicStagedFile lands bytes in the staging directory whole: a
// temporary name, then a rename, so a reader never sees a half-written page.
func writeComicStagedFile(path string, data []byte) error {
	temp := path + ".part"
	if err := os.WriteFile(temp, data, 0644); err != nil {
		os.Remove(temp)
		return err
	}
	return os.Rename(temp, path)
}

// cleanupComicExportStaging removes staging directories a previous process
// left behind. Only day-old ones: a staging directory younger than that may
// belong to a running instance sharing the temp directory.
func cleanupComicExportStaging() {
	entries, err := os.ReadDir(os.TempDir())
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-comicExportStaleAfter)
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), comicExportStagePrefix) {
			continue
		}
		if info, err := entry.Info(); err == nil && info.ModTime().Before(cutoff) {
			os.RemoveAll(filepath.Join(os.TempDir(), entry.Name()))
		}
	}
}

// cancelComicExports stops every running export — the shutdown path.
func (a *App) cancelComicExports() {
	a.comicExportsMu.Lock()
	runs := make([]*comicExportRun, 0, len(a.comicExports))
	for _, run := range a.comicExports {
		runs = append(runs, run)
	}
	a.comicExportsMu.Unlock()
	for _, run := range runs {
		run.cancel()
	}
}

// ComicPrintPreview is the Print PDF dialog's preview: what the layout
// produces for the book as it stands, saved or not.
type ComicPrintPreview struct {
	Sheets   []string `json:"sheets"`
	Files    []string `json:"files"`
	Warnings []string `json:"warnings"`
	Blanks   int      `json:"blanks"`
}

// PlanComicPrint lays the in-memory book out for the dialog's preview. It
// takes the document rather than a saved revision so the preview follows
// unsaved edits; the export itself still pins a saved revision.
func (a *App) PlanComicPrint(doc ComicDoc, settings ComicPrintSettings) (ComicPrintPreview, error) {
	// Validation defaults an empty name; the file names follow the name as
	// typed, like the export's.
	name := doc.Name
	if err := validateComicDoc(&doc); err != nil {
		return ComicPrintPreview{}, err
	}
	settings, err := normalizeComicPrintSettings(settings, document.DefaultPaperSize())
	if err != nil {
		return ComicPrintPreview{}, err
	}
	plan, err := planComicPrint(doc, settings)
	if err != nil {
		return ComicPrintPreview{}, err
	}
	base := sanitizeFilename(name)
	if base == "" {
		base = "comic"
	}
	preview := ComicPrintPreview{Sheets: comicPrintPreview(doc, plan), Files: []string{}, Warnings: plan.Warnings, Blanks: plan.Blanks}
	if preview.Warnings == nil {
		preview.Warnings = []string{}
	}
	for _, file := range plan.Files {
		preview.Files = append(preview.Files, base+file.Suffix+".pdf")
	}
	return preview, nil
}
