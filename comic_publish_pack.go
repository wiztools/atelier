package main

// The packaging and publishing half of the comic export job (comic_publish.go):
// once every requested page PNG has landed in the staging directory, this turns
// them (and, for PDF, the document itself) into the requested bookstore files,
// runs the structural checks, and moves the finished outputs into the
// destination folder atomically.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	_ "image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"atelier/internal/cbz"
	"atelier/internal/epubfxl"
)

type comicStagedOutput struct {
	name  string // filename or folder name inside OutputDir
	path  string // staged path under run.staging/out/
	kind  string // comicFormat*
	isDir bool
}

type comicEncodedPage struct {
	data   []byte
	width  int
	height int
}

// executeComicExport runs once all browser-rendered PNGs are staged (or
// immediately for a PDF-only export). It always cleans up the staging
// directory and retires the run into history.
func (a *App) executeComicExport(ctx context.Context, run *comicExportRun) {
	defer os.RemoveAll(run.staging)

	staged, validation, extraWarnings, err := a.packageComicExport(ctx, run)
	if err != nil {
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			a.endComicExport(run, comicExportCancelled, "")
		} else {
			a.endComicExport(run, comicExportFailed, err.Error())
		}
		return
	}

	a.updateComicExport(run, func(op *ComicExportOperation) {
		op.Status = comicExportPublishing
		op.Stage = "publishing"
		op.Done = 0
		op.Total = len(staged)
	})
	published, err := publishComicOutputs(ctx, run.op.OutputDir, staged, run.request.Overwrite)
	if err != nil {
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			a.endComicExport(run, comicExportCancelled, "")
		} else {
			a.endComicExport(run, comicExportFailed, err.Error())
		}
		return
	}

	run.mu.Lock()
	run.op.Status = comicExportCompleted
	run.op.Stage = "done"
	run.op.Done = len(published)
	run.op.Total = len(published)
	run.op.Files = published
	run.op.Validation = validation
	run.op.Warnings = append(run.op.Warnings, extraWarnings...)
	run.op.UpdatedAt = time.Now().Format(time.RFC3339)
	snapshot := run.op
	run.mu.Unlock()
	a.retireComicExport(run, snapshot)
}

func (a *App) packageComicExport(ctx context.Context, run *comicExportRun) ([]comicStagedOutput, []string, []string, error) {
	outDir := filepath.Join(run.staging, "out")
	if err := os.MkdirAll(outDir, 0755); err != nil {
		return nil, nil, nil, err
	}
	staged := []comicStagedOutput{}
	validation := []string{}
	extraWarnings := []string{}
	// What the export checked, for the validation report.
	checks := []comicValidationCheck{}
	now := time.Now().UTC()

	// Cache JPEG-encoded pages so EPUB, CBZ, and JPEG page-images share one encode pass.
	var jpegCache []comicEncodedPage
	loadJPEGs := func(stage string) ([]comicEncodedPage, error) {
		if jpegCache != nil {
			return jpegCache, nil
		}
		encoded := make([]comicEncodedPage, len(run.doc.Pages))
		for index := range run.doc.Pages {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			a.updateComicExport(run, func(op *ComicExportOperation) {
				op.Status = comicExportPackaging
				op.Stage = stage
				op.Done = index
				op.Total = len(run.doc.Pages)
			})
			page, err := encodeStagedPageJPEG(filepath.Join(run.staging, fmt.Sprintf("page-%04d.png", index+1)), run.request.JPEGQuality)
			if err != nil {
				return nil, fmt.Errorf("encoding page %d: %w", index+1, err)
			}
			encoded[index] = page
		}
		jpegCache = encoded
		return jpegCache, nil
	}

	if comicHasFormat(run.request.Formats, comicFormatEPUB) {
		pages, err := loadJPEGs("epub")
		if err != nil {
			return nil, nil, nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		a.updateComicExport(run, func(op *ComicExportOperation) {
			op.Status = comicExportPackaging
			op.Stage = "epub"
			op.Done = len(run.doc.Pages)
			op.Total = len(run.doc.Pages)
		})
		epubBytes, err := buildComicEPUB(run.doc, pages, now, !run.request.OmitTranscripts)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("building EPUB: %w", err)
		}
		report := epubfxl.Check(epubBytes)
		if !report.Valid() {
			return nil, nil, nil, fmt.Errorf("the built EPUB failed Atelier's structural check: %s", strings.Join(report.Errors, "; "))
		}
		validation = append(validation, fmt.Sprintf("Built-in EPUB 3.3 check passed (%d pages)", report.Pages))
		extraWarnings = append(extraWarnings, report.Warnings...)
		checks = append(checks, comicValidationCheck{
			Name: "Atelier EPUB structural check", Status: comicCheckPassed,
			Summary: fmt.Sprintf("passed (%d pages)", report.Pages), Details: report.Warnings,
		})

		name := run.plan.base + ".epub"
		target := filepath.Join(outDir, name)
		if err := writeComicStagedFile(target, epubBytes); err != nil {
			return nil, nil, nil, err
		}
		check, checkWarnings, checkErr := a.checkEPUBWithEPUBCheck(ctx, run.config, target)
		if checkErr != nil {
			return nil, nil, nil, checkErr
		}
		if check.Summary != "" {
			validation = append(validation, check.Summary)
		}
		extraWarnings = append(extraWarnings, checkWarnings...)
		checks = append(checks, check)
		staged = append(staged, comicStagedOutput{name: name, path: target, kind: comicFormatEPUB})
	}

	if comicHasFormat(run.request.Formats, comicFormatPDF) {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		a.updateComicExport(run, func(op *ComicExportOperation) {
			op.Status = comicExportPackaging
			op.Stage = "pdf"
			op.Done = 0
			op.Total = len(run.doc.Pages)
		})
		name := run.plan.base + ".pdf"
		target := filepath.Join(outDir, name)
		file, err := os.Create(target)
		if err != nil {
			return nil, nil, nil, err
		}
		renderErr := writeComicPDF(ctx, run.config, run.doc, file, ComicPDFRenderOptions{
			Progress: func(stage string, done, total int) {
				a.updateComicExport(run, func(op *ComicExportOperation) {
					op.Status = comicExportPackaging
					op.Stage = "pdf"
					op.Done = done
					op.Total = total
				})
			},
		})
		closeErr := file.Close()
		if renderErr != nil {
			return nil, nil, nil, fmt.Errorf("building PDF: %w", renderErr)
		}
		if closeErr != nil {
			return nil, nil, nil, closeErr
		}
		checks = append(checks, comicValidationCheck{
			Name: "PDF render", Status: comicCheckPassed, Summary: fmt.Sprintf("%d pages rendered", len(run.doc.Pages)),
		})
		staged = append(staged, comicStagedOutput{name: name, path: target, kind: comicFormatPDF})
	}

	if comicHasFormat(run.request.Formats, comicFormatPrint) && run.plan.print != nil {
		totalSheets := 0
		for _, file := range run.plan.print.Files {
			totalSheets += len(file.Sheets)
		}
		doneSheets := 0
		for _, printFile := range run.plan.print.Files {
			if err := ctx.Err(); err != nil {
				return nil, nil, nil, err
			}
			baseDone := doneSheets
			a.updateComicExport(run, func(op *ComicExportOperation) {
				op.Status = comicExportPackaging
				op.Stage = "print"
				op.Done = baseDone
				op.Total = totalSheets
			})
			name := run.plan.base + printFile.Suffix + ".pdf"
			target := filepath.Join(outDir, name)
			file, err := os.Create(target)
			if err != nil {
				return nil, nil, nil, err
			}
			renderErr := writeComicPrintPDF(ctx, run.config, run.doc, printFile, file, ComicPDFRenderOptions{
				Progress: func(stage string, done, total int) {
					if stage != "sheets" {
						return
					}
					a.updateComicExport(run, func(op *ComicExportOperation) {
						op.Status = comicExportPackaging
						op.Stage = "print"
						op.Done = baseDone + done
						op.Total = totalSheets
					})
				},
			})
			closeErr := file.Close()
			if renderErr != nil {
				return nil, nil, nil, fmt.Errorf("building print PDF: %w", renderErr)
			}
			if closeErr != nil {
				return nil, nil, nil, closeErr
			}
			doneSheets += len(printFile.Sheets)
			staged = append(staged, comicStagedOutput{name: name, path: target, kind: comicFormatPrint})
		}
		fileWord, sheetWord := "files", "sheets"
		if len(run.plan.print.Files) == 1 {
			fileWord = "file"
		}
		if totalSheets == 1 {
			sheetWord = "sheet"
		}
		checks = append(checks, comicValidationCheck{
			Name: "Print PDF render", Status: comicCheckPassed,
			Summary: fmt.Sprintf("%d %s, %d %s", len(run.plan.print.Files), fileWord, totalSheets, sheetWord),
		})
	}

	if comicHasFormat(run.request.Formats, comicFormatCBZ) {
		pages, err := loadJPEGs("cbz")
		if err != nil {
			return nil, nil, nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		a.updateComicExport(run, func(op *ComicExportOperation) {
			op.Status = comicExportPackaging
			op.Stage = "cbz"
			op.Done = len(run.doc.Pages)
			op.Total = len(run.doc.Pages)
		})
		cbzBytes, err := buildComicCBZ(run.doc, pages, now)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("building CBZ: %w", err)
		}
		report := cbz.Check(cbzBytes)
		if !report.Valid() {
			return nil, nil, nil, fmt.Errorf("the built CBZ failed validation: %s", strings.Join(report.Errors, "; "))
		}
		extraWarnings = append(extraWarnings, report.Warnings...)
		checks = append(checks, comicValidationCheck{
			Name: "ComicInfo.xml check", Status: comicCheckPassed,
			Summary: fmt.Sprintf("passed (%d pages)", report.Pages), Details: report.Warnings,
		})
		name := run.plan.base + ".cbz"
		target := filepath.Join(outDir, name)
		if err := writeComicStagedFile(target, cbzBytes); err != nil {
			return nil, nil, nil, err
		}
		staged = append(staged, comicStagedOutput{name: name, path: target, kind: comicFormatCBZ})
	}

	if comicHasFormat(run.request.Formats, comicFormatPages) {
		folderName := run.plan.base + "-pages"
		folderPath := filepath.Join(outDir, folderName)
		if err := os.MkdirAll(folderPath, 0755); err != nil {
			return nil, nil, nil, err
		}
		prefix := sanitizeFilename(run.request.PagePrefix)
		if prefix == "" {
			prefix = run.plan.base
		}
		var jpegs []comicEncodedPage
		if run.request.PageFormat != "png" {
			var err error
			jpegs, err = loadJPEGs("pages")
			if err != nil {
				return nil, nil, nil, err
			}
		}
		frontCover := comicCoverPage(run.doc, comicRoleFrontCover)
		written := 0
		for index := range run.doc.Pages {
			if err := ctx.Err(); err != nil {
				return nil, nil, nil, err
			}
			if !run.request.IncludeCover && index == frontCover {
				continue
			}
			written++
			a.updateComicExport(run, func(op *ComicExportOperation) {
				op.Status = comicExportPackaging
				op.Stage = "pages"
				op.Done = index + 1
				op.Total = len(run.doc.Pages)
			})
			if run.request.PageFormat == "png" {
				raw, err := os.ReadFile(filepath.Join(run.staging, fmt.Sprintf("page-%04d.png", index+1)))
				if err != nil {
					return nil, nil, nil, err
				}
				dest := filepath.Join(folderPath, fmt.Sprintf("%s-%03d.png", prefix, written))
				if err := writeComicStagedFile(dest, raw); err != nil {
					return nil, nil, nil, err
				}
			} else {
				dest := filepath.Join(folderPath, fmt.Sprintf("%s-%03d.jpg", prefix, written))
				if err := writeComicStagedFile(dest, jpegs[index].data); err != nil {
					return nil, nil, nil, err
				}
			}
		}
		staged = append(staged, comicStagedOutput{name: folderName, path: folderPath, kind: comicFormatPages, isDir: true})
	}

	if comicHasFormat(run.request.Formats, comicFormatCover) {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		a.updateComicExport(run, func(op *ComicExportOperation) {
			op.Status = comicExportPackaging
			op.Stage = "cover"
			op.Done = 0
			op.Total = 1
		})
		coverSource := filepath.Join(run.staging, "cover.png")
		var name string
		var data []byte
		if run.request.CoverFormat == "png" {
			raw, err := os.ReadFile(coverSource)
			if err != nil {
				return nil, nil, nil, err
			}
			name, data = run.plan.base+"-cover.png", raw
		} else {
			encoded, err := encodeStagedPageJPEG(coverSource, run.request.JPEGQuality)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("encoding cover image: %w", err)
			}
			name, data = run.plan.base+"-cover.jpg", encoded.data
		}
		target := filepath.Join(outDir, name)
		if err := writeComicStagedFile(target, data); err != nil {
			return nil, nil, nil, err
		}
		staged = append(staged, comicStagedOutput{name: name, path: target, kind: comicFormatCover})
	}

	// The sidecars go last: the validation report lists the files staged
	// before it, by name and size.
	if comicHasFormat(run.request.Formats, comicFormatMetadata) {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		a.updateComicExport(run, func(op *ComicExportOperation) {
			op.Status = comicExportPackaging
			op.Stage = "metadata"
			op.Done = 0
			op.Total = 1
		})
		sidecars, err := stageComicSubmission(run, outDir, staged, checks)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("writing the submission files: %w", err)
		}
		staged = append(staged, sidecars...)
		validation = append(validation, "Bookstore metadata, description sheet, and validation report written")
	}

	return staged, validation, extraWarnings, nil
}

// buildComicEPUB maps the comic document and its encoded pages onto epubfxl.
// transcripts voices each story page's lettering in its image description;
// an export asked to leave them out passes false.
func buildComicEPUB(doc ComicDoc, pages []comicEncodedPage, now time.Time, transcripts bool) ([]byte, error) {
	pub := comicPublicationFor(doc)
	identifier := pub.Identifier
	if comicUUIDPattern.MatchString(identifier) {
		identifier = "urn:uuid:" + identifier
	}
	rights := pub.Copyright
	if pub.AIContent != "" {
		if rights != "" {
			rights += " — " + pub.AIContent
		} else {
			rights = pub.AIContent
		}
	}
	isbn := ""
	if normalized, ok := comicISBNValidation(pub.ISBN); ok {
		isbn = normalized
	}
	// Both credits are comma-separated in the comic — the spelling the CBZ's
	// single Writer and Penciller elements and the PDF's /Author string carry
	// as typed — and the EPUB is the one format that credits each person
	// separately.
	book := epubfxl.Book{
		Metadata: epubfxl.Metadata{
			Identifier:       identifier,
			ISBN:             isbn,
			Title:            strings.TrimSpace(doc.Name),
			Subtitle:         pub.Subtitle,
			Language:         pub.Language,
			Authors:          comicCommaList(pub.Author),
			Illustrators:     comicCommaList(pub.Illustrator),
			Publisher:        pub.Publisher,
			Description:      pub.Description,
			Copyright:        rights,
			PublicationDate:  pub.PublicationDate,
			Series:           pub.Series,
			SeriesNumber:     pub.SeriesNumber,
			Keywords:         comicCommaList(pub.Keywords),
			Modified:         now,
			ReadingDirection: pub.ReadingDirection,
		},
		Pages: make([]epubfxl.Page, len(doc.Pages)),
		Cover: comicCoverPage(doc, comicRoleFrontCover) == 0 || len(doc.Pages) > 0,
	}
	labels, numbers := comicExportLabels(doc)
	// Each landmark belongs to the first page of its kind, in reading order.
	landmarked := map[string]bool{}
	for index, page := range doc.Pages {
		book.Pages[index] = epubfxl.Page{
			Label:     labels[index],
			Number:    numbers[index],
			Alt:       strings.TrimSpace(page.Alt),
			Semantics: comicPageSemantics(page),
			Image: epubfxl.Image{
				Data:      pages[index].data,
				MediaType: "image/jpeg",
				Width:     pages[index].width,
				Height:    pages[index].height,
			},
		}
		if transcripts && comicPageIsStory(page) {
			book.Pages[index].Transcript = comicPageTranscript(page)
		}
		if kind, text := comicPageLandmark(page); kind != "" && !landmarked[kind] {
			landmarked[kind] = true
			book.Pages[index].Landmark, book.Pages[index].LandmarkText = kind, text
		}
	}
	return epubfxl.Bytes(book)
}

// comicPageSemantics is a page's place in the book as EPUB structural
// semantics — the epub:type tokens of its content document's body, which a
// reading system reads the way a reader reads a running head. The front
// cover is EPUB's cover and the back cover says nothing; the story is the
// body; a publishing page belongs to the partition its type sits in, and the
// front-matter types the vocabulary defines by name carry that term too, so
// a title page is findable as a title page.
func comicPageSemantics(page ComicPage) string {
	switch {
	case page.Role == comicRoleFrontCover:
		return "cover"
	case page.Role == comicRoleBackCover:
		return ""
	case comicPageIsStory(page):
		return "bodymatter"
	}
	entry := comicPageTypeOf(page)
	partition := map[string]string{comicSectionFront: "frontmatter", comicSectionBack: "backmatter"}[entry.Section]
	switch entry.Name {
	case "title-page", "title-copyright":
		return partition + " titlepage"
	case "copyright-page":
		return partition + " copyright-page"
	case "dedication":
		return partition + " dedication"
	}
	return partition
}

// comicPageLandmark is the landmarks entry a page lends itself to — the one
// epub:type naming it and the text a reading system may show — or empty when
// the page is no landmark. A cover's landmark is the writer's own. The story
// opens the body, a title or copyright page is the title page, and the first
// back-matter page of any kind opens the back matter; other front matter
// (a dedication) is found through the table of contents.
func comicPageLandmark(page ComicPage) (kind, text string) {
	switch {
	case page.Role != "":
		return "", ""
	case comicPageIsStory(page):
		return "bodymatter", "Start of content"
	}
	entry := comicPageTypeOf(page)
	switch {
	case entry.Name == "title-page" || entry.Name == "title-copyright" || entry.Name == "copyright-page":
		return "titlepage", "Title page"
	case entry.Section == comicSectionBack:
		return "backmatter", "Back matter"
	}
	return "", ""
}

// comicPageTranscript is a story page's lettering as the book wrote it,
// grouped by what each element is — speech, captions, sound effects, plain
// text — for the EPUB's image description. It is read off the document,
// never reconstructed from the rendered art: the words are exactly the ones
// that were lettered, in the order the page holds them.
func comicPageTranscript(page ComicPage) []epubfxl.TranscriptPart {
	groups := map[string][]string{}
	for _, text := range page.Texts {
		if line := strings.Join(strings.Fields(text.Text), " "); line != "" {
			groups[text.Kind] = append(groups[text.Kind], line)
		}
	}
	parts := []epubfxl.TranscriptPart{}
	for _, group := range []struct{ kind, singular, plural string }{
		{comicTextKindBalloon, "Speech", "Speech"},
		{comicTextKindCaption, "Caption", "Captions"},
		{comicTextKindSFX, "Sound effect", "Sound effects"},
		{comicTextKindPlain, "Text", "Text"},
	} {
		lines := groups[group.kind]
		if len(lines) == 0 {
			continue
		}
		label := group.singular
		if len(lines) > 1 {
			label = group.plural
		}
		parts = append(parts, epubfxl.TranscriptPart{Label: label, Lines: lines})
	}
	return parts
}

// buildComicCBZ maps the comic document and its encoded pages onto cbz.
func buildComicCBZ(doc ComicDoc, pages []comicEncodedPage, now time.Time) ([]byte, error) {
	pub := comicPublicationFor(doc)
	year, month, day := comicDateParts(pub.PublicationDate)
	isbn := ""
	if normalized, ok := comicISBNValidation(pub.ISBN); ok {
		isbn = normalized
	}
	book := cbz.Book{
		Modified: now,
		Metadata: &cbz.Metadata{
			Title:       strings.TrimSpace(doc.Name),
			Series:      pub.Series,
			Number:      pub.SeriesNumber,
			Summary:     pub.Description,
			Writer:      pub.Author,
			Penciller:   pub.Illustrator,
			Publisher:   pub.Publisher,
			Year:        year,
			Month:       month,
			Day:         day,
			LanguageISO: pub.Language,
			ISBN:        isbn,
			AgeRating:   comicCBZAgeRating(pub.AgeRange),
			Notes:       pub.AIContent,
		},
		Pages: make([]cbz.Page, len(doc.Pages)),
	}
	for index, page := range doc.Pages {
		cover := cbz.CoverNone
		switch page.Role {
		case comicRoleFrontCover:
			cover = cbz.CoverFront
		case comicRoleBackCover:
			cover = cbz.CoverBack
		}
		book.Pages[index] = cbz.Page{
			Image:     pages[index].data,
			Extension: ".jpg",
			Width:     pages[index].width,
			Height:    pages[index].height,
			Cover:     cover,
		}
	}
	return cbz.Bytes(book)
}

func comicDateParts(value string) (year, month, day string) {
	parts := strings.Split(strings.TrimSpace(value), "-")
	if len(parts) >= 1 {
		year = parts[0]
	}
	if len(parts) >= 2 {
		month = strings.TrimLeft(parts[1], "0")
	}
	if len(parts) >= 3 {
		day = strings.TrimLeft(parts[2], "0")
	}
	return year, month, day
}

// comicCBZAgeRating maps free-form age strings to ComicRack's closed vocabulary
// when there is an obvious match, otherwise omits the field rather than failing.
func comicCBZAgeRating(ageRange string) string {
	switch strings.ToLower(strings.TrimSpace(ageRange)) {
	case "all ages", "everyone", "kids", "children", "e":
		return "Everyone"
	case "teen", "teens", "ya", "12+", "13+", "t":
		return "Teen"
	case "mature", "16+", "17+", "m":
		return "Mature"
	case "adult", "18+", "adults":
		return "Adult"
	default:
		return ""
	}
}

// encodeStagedPageJPEG reads a staged PNG, flattens transparency onto white
// (JPEG has no alpha), and encodes at the requested quality.
func encodeStagedPageJPEG(path string, quality int) (comicEncodedPage, error) {
	file, err := os.Open(path)
	if err != nil {
		return comicEncodedPage{}, err
	}
	defer file.Close()
	decoded, _, err := image.Decode(file)
	if err != nil {
		return comicEncodedPage{}, err
	}
	bounds := decoded.Bounds()
	canvas := image.NewRGBA(image.Rect(0, 0, bounds.Dx(), bounds.Dy()))
	draw.Draw(canvas, canvas.Bounds(), &image.Uniform{C: color.White}, image.Point{}, draw.Src)
	draw.Draw(canvas, canvas.Bounds(), decoded, bounds.Min, draw.Over)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, canvas, &jpeg.Options{Quality: quality}); err != nil {
		return comicEncodedPage{}, err
	}
	return comicEncodedPage{data: buf.Bytes(), width: bounds.Dx(), height: bounds.Dy()}, nil
}

// publishComicOutputs moves every staged file/folder into outputDir. Checks
// overwrite again right before moving (a file could appear while rendering),
// and falls back to copy+rename when temp and output sit on different volumes.
func publishComicOutputs(ctx context.Context, outputDir string, staged []comicStagedOutput, overwrite bool) ([]ComicExportFile, error) {
	if !overwrite {
		for _, item := range staged {
			if _, err := os.Stat(filepath.Join(outputDir, item.name)); err == nil {
				return nil, fmt.Errorf("%q already exists in the output folder — turn on “Replace existing files” to overwrite it", item.name)
			}
		}
	}
	files := make([]ComicExportFile, 0, len(staged))
	for _, item := range staged {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dest := filepath.Join(outputDir, item.name)
		if overwrite {
			if err := os.RemoveAll(dest); err != nil {
				return nil, err
			}
		}
		if err := movePathOrCopy(item.path, dest, item.isDir); err != nil {
			return nil, fmt.Errorf("publishing %s: %w", item.name, err)
		}
		size, err := pathByteSize(dest)
		if err != nil {
			size = 0
		}
		files = append(files, ComicExportFile{Path: dest, Kind: item.kind, Bytes: size})
	}
	return files, nil
}

func movePathOrCopy(src, dst string, isDir bool) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	} else if !isCrossDeviceErr(err) {
		return err
	}
	if !isDir {
		return copyFileAtomic(src, dst)
	}
	if err := os.MkdirAll(dst, 0755); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := copyFileAtomic(filepath.Join(src, entry.Name()), filepath.Join(dst, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func isCrossDeviceErr(err error) bool {
	var linkErr *os.LinkError
	return errors.As(err, &linkErr) && errors.Is(linkErr.Err, syscall.EXDEV)
}

func copyFileAtomic(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".atelier-part"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

func pathByteSize(path string) (int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	if !info.IsDir() {
		return info.Size(), nil
	}
	var total int64
	entries, err := os.ReadDir(path)
	if err != nil {
		return 0, err
	}
	for _, entry := range entries {
		if sub, err := entry.Info(); err == nil {
			total += sub.Size()
		}
	}
	return total, nil
}

// epubCheckReport matches the JSON produced by `epubcheck <file> --json <out>`.
type epubCheckReport struct {
	Checker struct {
		CheckerVersion string `json:"checkerVersion"`
		NFatal         int    `json:"nFatal"`
		NError         int    `json:"nError"`
		NWarning       int    `json:"nWarning"`
	} `json:"checker"`
	Messages []struct {
		ID        string `json:"ID"`
		Severity  string `json:"severity"`
		Message   string `json:"message"`
		Locations []struct {
			Path   string `json:"path"`
			Line   int    `json:"line"`
			Column int    `json:"column"`
		} `json:"locations"`
	} `json:"messages"`
}

const localEPUBCheckTimeout = 2 * time.Minute

// checkEPUBWithEPUBCheck runs the locally installed EPUBCheck CLI when one is
// available, surfacing errors as export failures and warnings as notices. When
// EPUBCheck is not installed, it reports that plainly without blocking export.
// The returned record is the check as the validation report names it.
func (a *App) checkEPUBWithEPUBCheck(ctx context.Context, config AppConfig, epubPath string) (comicValidationCheck, []string, error) {
	resolved, ok := resolveLocalEPUBCheckBinary(config)
	if !ok {
		return comicValidationCheck{
			Name: "EPUBCheck", Status: comicCheckNotInstalled,
			Summary: "EPUBCheck not installed (structural check only; install epubcheck for full store conformance)",
		}, nil, nil
	}
	line, warnings, err := runLocalEPUBCheck(ctx, resolved.path, epubPath)
	return comicValidationCheck{Name: "EPUBCheck", Status: comicCheckPassed, Summary: line, Details: warnings}, warnings, err
}

func runLocalEPUBCheck(ctx context.Context, binary, epubPath string) (string, []string, error) {
	runCtx, cancel := context.WithTimeout(ctx, localEPUBCheckTimeout)
	defer cancel()
	reportFile, err := os.CreateTemp("", "atelier-epubcheck-*.json")
	if err != nil {
		return "", nil, err
	}
	reportPath := reportFile.Name()
	reportFile.Close()
	defer os.Remove(reportPath)

	cmd := commandContext(runCtx, binary, epubPath, "--json", reportPath)
	output, runErr := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return "", nil, ctx.Err()
	}
	raw, readErr := os.ReadFile(reportPath)
	if readErr != nil || len(bytes.TrimSpace(raw)) == 0 {
		if runErr != nil {
			detail := strings.TrimSpace(string(output))
			if detail == "" {
				detail = runErr.Error()
			}
			return "", nil, fmt.Errorf("EPUBCheck failed to run: %s", detail)
		}
		return "EPUBCheck passed", nil, nil
	}
	var parsed epubCheckReport
	if err := json.Unmarshal(raw, &parsed); err != nil {
		if runErr != nil {
			return "", nil, fmt.Errorf("EPUBCheck failed (%v) and its JSON report could not be parsed: %w", runErr, err)
		}
		return "", nil, fmt.Errorf("EPUBCheck report could not be parsed: %w", err)
	}
	errs := []string{}
	warns := []string{}
	for _, msg := range parsed.Messages {
		entry := strings.TrimSpace(msg.Message)
		if msg.ID != "" {
			entry = fmt.Sprintf("[%s] %s", msg.ID, entry)
		}
		if len(msg.Locations) > 0 && msg.Locations[0].Path != "" {
			loc := msg.Locations[0].Path
			if msg.Locations[0].Line > 0 {
				loc = fmt.Sprintf("%s:%d", loc, msg.Locations[0].Line)
			}
			entry = fmt.Sprintf("%s (%s)", entry, loc)
		}
		switch strings.ToUpper(strings.TrimSpace(msg.Severity)) {
		case "FATAL", "ERROR":
			errs = append(errs, entry)
		case "WARNING":
			warns = append(warns, "EPUBCheck warning: "+entry)
		}
	}
	if parsed.Checker.NFatal > 0 || parsed.Checker.NError > 0 || len(errs) > 0 {
		summary := strings.Join(errs, "; ")
		if summary == "" {
			summary = fmt.Sprintf("%d fatal, %d error(s)", parsed.Checker.NFatal, parsed.Checker.NError)
		}
		return "", warns, fmt.Errorf("EPUBCheck rejected the exported EPUB: %s", summary)
	}
	version := strings.TrimSpace(parsed.Checker.CheckerVersion)
	if version != "" {
		return fmt.Sprintf("EPUBCheck %s passed (%d warning(s))", version, len(warns)), warns, nil
	}
	return fmt.Sprintf("EPUBCheck passed (%d warning(s))", len(warns)), warns, nil
}
