package main

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"
)

// comicPrintCropMarkGap is how far outside the bleed box a crop mark starts.
const comicPrintCropMarkGap = 3.0

// comicPrintCropMarkWeight is a crop mark's line width in points.
const comicPrintCropMarkWeight = 0.25

// comicHelveticaBoldWidths is the standard-14 Helvetica-Bold advance of each
// letter and the space, in 1/1000 em (Adobe's AFM) — what centering the test
// sheet's words needs.
var comicHelveticaBoldWidths = func() map[rune]int {
	widths := map[rune]int{' ': 278}
	upper := []int{722, 722, 722, 722, 667, 611, 778, 722, 278, 556, 722, 611, 833, 722, 778, 667, 778, 722, 667, 611, 722, 667, 944, 667, 667, 611}
	lower := []int{556, 611, 556, 611, 556, 333, 611, 611, 278, 278, 556, 278, 889, 611, 611, 611, 611, 389, 556, 333, 611, 556, 778, 556, 556, 500}
	for i := 0; i < 26; i++ {
		widths['A'+rune(i)] = upper[i]
		widths['a'+rune(i)] = lower[i]
	}
	return widths
}()

// comicHelveticaBoldWidth is text's width in points at size.
func comicHelveticaBoldWidth(text string, size float64) float64 {
	units := 0
	for _, r := range text {
		units += comicHelveticaBoldWidths[r]
	}
	return float64(units) * size / 1000
}

// comicPrintForm is one page drawn as a Form XObject at a bleed.
type comicPrintForm struct {
	page  int
	bleed float64
}

// writeComicPrintPDF writes one planned print file: each sheet a page at the
// paper's size, each comic page placed on it a Form XObject drawn by the
// digital PDF's own page drawing (comicPageContent) — so lettering stays
// vector in the embedded font — scaled onto its target and clipped to its
// cell. A page used in the file is drawn once per bleed and placed by
// reference. Shop sheets carry their TrimBox and BleedBox and, when asked,
// crop marks; a manual-duplex test sheet carries its FRONT/BACK words and
// an arrow toward the top. A rotated sheet is drawn turned half a turn. The
// context is consulted between images, forms, and sheets.
func writeComicPrintPDF(ctx context.Context, config AppConfig, doc ComicDoc, file comicPrintFile, w io.Writer, options ComicPDFRenderOptions) error {
	if missing := comicMissingRefs(doc); len(missing) > 0 {
		return fmt.Errorf("the comic's export needs every image on disk — missing: %s", strings.Join(missing, ", "))
	}
	if err := validateComicDoc(&doc); err != nil {
		return err
	}
	lettering, err := comicLetteringFontOnce()
	if err != nil {
		return err
	}
	report := func(stage string, done, total int) {
		if options.Progress != nil {
			options.Progress(stage, done, total)
		}
	}

	// The forms the file needs, in the order their pages are first placed.
	var forms []comicPrintForm
	formIndex := map[comicPrintForm]int{}
	testMark := false
	for _, sheet := range file.Sheets {
		testMark = testMark || sheet.TestMark != ""
		for _, p := range sheet.Placements {
			if p.Page < 0 {
				continue
			}
			if p.Page >= len(doc.Pages) {
				return fmt.Errorf("the print plan places page %d of a %d-page book", p.Page+1, len(doc.Pages))
			}
			key := comicPrintForm{p.Page, p.Bleed}
			if _, ok := formIndex[key]; !ok {
				formIndex[key] = len(forms)
				forms = append(forms, key)
			}
		}
	}

	builder := newComicPDFBuilder(w)
	const catalogID, pagesID = 1, 2
	builder.reserve()
	builder.reserve()
	infoID := builder.reserve()

	// Only the placed pages' art and lettering are embedded: a file that
	// places no page (the test sheets) carries neither.
	used := doc
	used.Pages = nil
	seen := map[int]bool{}
	for _, form := range forms {
		if !seen[form.page] {
			seen[form.page] = true
			used.Pages = append(used.Pages, doc.Pages[form.page])
		}
	}
	resources, imageIndex, err := comicPDFWriteResources(ctx, config, used, builder, report)
	if err != nil {
		return err
	}

	formIDs := make([]int, len(forms))
	for i, form := range forms {
		if err := ctx.Err(); err != nil {
			return err
		}
		page := doc.Pages[form.page]
		pageW, pageH := comicPrintPageSize(page)
		box := comicPrintRect{0, 0, pageW, pageH}
		if b := form.bleed; b > 0 {
			box = comicPrintRect{-b, -b, pageW + 2*b, pageH + 2*b}
		}
		content := comicPageContent(page, doc.Style, lettering, imageIndex, pageW, pageH, form.bleed)
		formIDs[i] = builder.streamAt(0, " /Type /XObject /Subtype /Form /BBox "+comicPrintBox(box)+" /Resources "+resources, content)
	}

	helveticaID := 0
	if testMark {
		helveticaID = builder.raw("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica-Bold /Encoding /WinAnsiEncoding >>")
	}

	kids := make([]int, len(file.Sheets))
	for i := range kids {
		kids[i] = builder.reserve()
	}
	for i, sheet := range file.Sheets {
		if err := ctx.Err(); err != nil {
			return err
		}
		var stream strings.Builder
		if sheet.Rotate180 {
			fmt.Fprintf(&stream, "-1 0 0 -1 %.2f %.2f cm\n", sheet.W, sheet.H)
		}
		var xobjects []string
		named := map[int]bool{}
		for _, p := range sheet.Placements {
			if p.Page < 0 {
				continue
			}
			index := formIndex[comicPrintForm{p.Page, p.Bleed}]
			if !named[index] {
				named[index] = true
				xobjects = append(xobjects, fmt.Sprintf("/Pg%d %d 0 R", index, formIDs[index]))
			}
			pageW, pageH := comicPrintPageSize(doc.Pages[p.Page])
			fmt.Fprintf(&stream, "q %.2f %.2f %.2f %.2f re W n %.5f 0 0 %.5f %.2f %.2f cm /Pg%d Do Q\n",
				p.Cell.X, p.Cell.Y, p.Cell.W, p.Cell.H, p.Target.W/pageW, p.Target.H/pageH, p.Target.X, p.Target.Y, index)
		}
		if sheet.CropMarks && sheet.TrimBox != nil && sheet.BleedBox != nil {
			comicPrintCropMarks(&stream, sheet)
		}
		if sheet.TestMark != "" {
			comicPrintTestMark(&stream, sheet)
		}

		entries := []string{}
		if sheet.TestMark != "" {
			entries = append(entries, fmt.Sprintf("/Font << /HB %d 0 R >>", helveticaID))
		}
		if len(xobjects) > 0 {
			entries = append(entries, fmt.Sprintf("/XObject << %s >>", strings.Join(xobjects, " ")))
		}
		boxes := ""
		if sheet.TrimBox != nil {
			boxes += " /TrimBox " + comicPrintBox(*sheet.TrimBox)
		}
		if sheet.BleedBox != nil {
			boxes += " /BleedBox " + comicPrintBox(*sheet.BleedBox)
		}
		contentID := builder.streamAt(0, "", []byte(stream.String()))
		builder.rawAt(kids[i], "<< /Type /Page /Parent %d 0 R /MediaBox [0 0 %.2f %.2f]%s /Resources << %s >> /Contents %d 0 R >>",
			pagesID, sheet.W, sheet.H, boxes, strings.Join(entries, " "), contentID)
		report("sheets", i+1, len(file.Sheets))
	}

	kidRefs := make([]string, len(kids))
	for i, kid := range kids {
		kidRefs[i] = fmt.Sprintf("%d 0 R", kid)
	}
	builder.rawAt(pagesID, "<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kidRefs, " "), len(kids))
	builder.rawAt(catalogID, "<< /Type /Catalog /Pages %d 0 R >>", pagesID)
	builder.put(infoID, "<< "+comicPDFInfoFields(doc, time.Now())+" >>")
	return builder.finish(infoID)
}

// comicPrintBox is a page-box array: lower-left and upper-right corners.
func comicPrintBox(r comicPrintRect) string {
	return fmt.Sprintf("[%.2f %.2f %.2f %.2f]", r.X, r.Y, r.X+r.W, r.Y+r.H)
}

// comicPrintCropMarks draws two marks at each trim corner, on the trim
// lines' extensions: from just outside the bleed box out to the sheet's edge.
func comicPrintCropMarks(stream *strings.Builder, sheet comicPrintSheet) {
	trim, bleed := *sheet.TrimBox, *sheet.BleedBox
	left, right := bleed.X-comicPrintCropMarkGap, bleed.X+bleed.W+comicPrintCropMarkGap
	bottom, top := bleed.Y-comicPrintCropMarkGap, bleed.Y+bleed.H+comicPrintCropMarkGap
	fmt.Fprintf(stream, "q 0 0 0 RG %.2f w\n", comicPrintCropMarkWeight)
	for _, y := range []float64{trim.Y, trim.Y + trim.H} {
		fmt.Fprintf(stream, "%.2f %.2f m %.2f %.2f l S\n", left, y, 0.0, y)
		fmt.Fprintf(stream, "%.2f %.2f m %.2f %.2f l S\n", right, y, sheet.W, y)
	}
	for _, x := range []float64{trim.X, trim.X + trim.W} {
		fmt.Fprintf(stream, "%.2f %.2f m %.2f %.2f l S\n", x, bottom, x, 0.0)
		fmt.Fprintf(stream, "%.2f %.2f m %.2f %.2f l S\n", x, top, x, sheet.H)
	}
	stream.WriteString("Q\n")
}

// comicPrintTestMark draws a manual-duplex test sheet: its side's word large
// in the middle, an arrow above it pointing to the sheet's top, and a small
// "Top of the sheet" near the top edge — printed and fed back, the sheet
// shows which way the printer turns the paper.
func comicPrintTestMark(stream *strings.Builder, sheet comicPrintSheet) {
	const wordSize, noteSize = 72.0, 12.0
	cx, cy := sheet.W/2, sheet.H/2
	text := func(value string, size, baseline float64) {
		fmt.Fprintf(stream, "BT /HB %.2f Tf 1 0 0 1 %.2f %.2f Tm %s Tj ET\n",
			size, cx-comicHelveticaBoldWidth(value, size)/2, baseline, comicPDFTextString(value))
	}
	stream.WriteString("q 0 0 0 rg\n")
	// The word's caps (0.72 em tall) centered on the sheet.
	text(sheet.TestMark, wordSize, cy-wordSize*0.36)
	// The arrow: a shaft and a head, pointing up.
	const shaft, head, headHeight = 12.0, 36.0, 50.0
	foot, tip := cy+wordSize*0.36+24, cy+wordSize*0.36+144
	neck := tip - headHeight
	fmt.Fprintf(stream, "%.2f %.2f m %.2f %.2f l %.2f %.2f l %.2f %.2f l %.2f %.2f l %.2f %.2f l %.2f %.2f l h f\n",
		cx-shaft, foot, cx+shaft, foot, cx+shaft, neck, cx+head, neck, cx, tip, cx-head, neck, cx-shaft, neck)
	text("Top of the sheet", noteSize, sheet.H-40)
	stream.WriteString("Q\n")
}
