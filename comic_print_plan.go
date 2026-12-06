package main

import (
	"errors"
	"fmt"
	"math"
)

// comicPrintBookletWarnPages is the page count past which a folded booklet
// stops staying flat.
const comicPrintBookletWarnPages = 48

// comicPrintCropAllowance is the margin around a shop sheet's bleed box that
// crop marks are drawn in.
const comicPrintCropAllowance = 18.0

// comicPrintSafeArea is how far lettering should stay inside a shop trim.
const comicPrintSafeArea = 18.0

// Resolution under which art is flagged: a print shop's 300 ppi, a desk
// printer's 150.
const (
	comicPrintShopMinPPI = 300
	comicPrintDeskMinPPI = 150
)

// comicPrintRect is a rectangle in PDF points, origin bottom-left.
type comicPrintRect struct{ X, Y, W, H float64 }

// comicPrintPlacement puts one page on a sheet. Page is an index into
// doc.Pages, or -1 for a blank. Target is where the page's trim box lands and
// may exceed Cell (fill); Cell is the clip. Bleed is how far the page's art
// extends past its trim — the file's bleed for a shop page of the trim's
// shape, 0 for everything else.
type comicPrintPlacement struct {
	Page   int
	Cell   comicPrintRect
	Target comicPrintRect
	Bleed  float64
}

type comicPrintSheet struct {
	W, H              float64
	Rotate180         bool
	Placements        []comicPrintPlacement
	TrimBox, BleedBox *comicPrintRect // shop only
	CropMarks         bool
	TestMark          string // "", "FRONT", "BACK" — the manual-duplex test sheet
}

type comicPrintFile struct {
	Suffix string // "-print", "-print-fronts", "-print-backs", "-print-test", "-shop", "-shop-cover"
	Sheets []comicPrintSheet
	Bleed  float64
}

type comicPrintPlan struct {
	Files    []comicPrintFile
	Warnings []string
	Blanks   int
	// logical is the sheets in reading order — Files before a manual-duplex
	// split into fronts and backs — which the preview lists.
	logical []comicPrintFile
	// twoSided marks single pages printed on both sides of each sheet, whose
	// consecutive pages are the front and back of one physical sheet.
	twoSided bool
}

// comicPrintNotes is what the layout pass learned that the preflight
// warnings report.
type comicPrintNotes struct {
	oversize          map[int]bool // actual size didn't fit; scaled to fit
	offShape          map[int]bool // a shop page fitted inside a trim of another shape
	blanksBeforeCover bool         // the padding sits just before the back cover
	insideBlanks      int          // blanks added behind the covers (BlankInsideCovers)
	noFrontCover      bool         // BlankInsideCovers asked, but no page is the front cover
	noBackCover       bool         // … or the back cover
}

// comicPrintPageList is the book's pages (doc indices) in reading order, with
// a blank (-1) after the front cover and before the back cover when the
// settings keep the inside covers blank. A missing cover is noted instead.
func comicPrintPageList(doc ComicDoc, s ComicPrintSettings, notes *comicPrintNotes) []int {
	front, back := -1, -1
	if s.BlankInsideCovers {
		front = comicCoverPage(doc, comicRoleFrontCover)
		back = comicCoverPage(doc, comicRoleBackCover)
		notes.noFrontCover, notes.noBackCover = front < 0, back < 0
	}
	pages := make([]int, 0, len(doc.Pages)+2)
	for i := range doc.Pages {
		if i == back {
			pages = append(pages, -1)
			notes.insideBlanks++
		}
		pages = append(pages, i)
		if i == front {
			pages = append(pages, -1)
			notes.insideBlanks++
		}
	}
	return pages
}

// comicPrintReadingOrder pads pages (doc indices) to a multiple of four, at
// least four: the back cover, when it is among the pages, stays last with the
// blanks (-1) just before it; otherwise the blanks go at the end.
func comicPrintReadingOrder(pages []int, backCover int) []int {
	total := (len(pages) + 3) / 4 * 4
	if total < 4 {
		total = 4
	}
	order := make([]int, total)
	for i := range order {
		order[i] = -1
	}
	next := 0
	for _, page := range pages {
		if backCover >= 0 && page == backCover {
			order[total-1] = page
			continue
		}
		order[next] = page
		next++
	}
	return order
}

// comicBookletOrder returns, per sheet side, the {left, right} page index
// (-1 = blank) of a saddle-stitched booklet of n pages. A back cover stays the
// last position with the blanks before it; rtl swaps every pair.
func comicBookletOrder(n int, backCover int, rtl bool) [][2]int {
	pages := make([]int, n)
	for i := range pages {
		pages[i] = i
	}
	return comicBookletSides(pages, backCover, rtl)
}

// comicBookletSides is comicBookletOrder over an explicit reading-order page
// list, which may already hold blanks (-1).
func comicBookletSides(pages []int, backCover int, rtl bool) [][2]int {
	order := comicPrintReadingOrder(pages, backCover)
	total := len(order)
	sides := make([][2]int, total/2)
	for s := range sides {
		// even side: (N-1-s, s); odd side: (s, N-1-s)
		l, r := s, total-1-s
		if s%2 == 0 {
			l, r = total-1-s, s
		}
		pair := [2]int{order[l], order[r]}
		if rtl {
			pair[0], pair[1] = pair[1], pair[0]
		}
		sides[s] = pair
	}
	return sides
}

// comicPrintPageSize is a page's trim size in points.
func comicPrintPageSize(page ComicPage) (float64, float64) {
	ratio, _ := comicPageAspect(page)
	return comicPDFPageSize(ratio)
}

// comicPrintTrimSize picks a shop file's trim: the page size most pages
// share, ties going to the earliest page.
func comicPrintTrimSize(doc ComicDoc) (float64, float64) {
	type size struct{ w, h float64 }
	counts := map[size]int{}
	var order []size // sizes by their first page
	for _, page := range doc.Pages {
		w, h := comicPrintPageSize(page)
		key := size{math.Round(w*100) / 100, math.Round(h*100) / 100}
		if counts[key] == 0 {
			order = append(order, key)
		}
		counts[key]++
	}
	var best size
	bestCount := 0
	for _, key := range order {
		if counts[key] > bestCount {
			best, bestCount = key, counts[key]
		}
	}
	return best.w, best.h
}

func planComicPrint(doc ComicDoc, s ComicPrintSettings) (comicPrintPlan, error) {
	var plan comicPrintPlan
	n := len(doc.Pages)
	if n == 0 {
		return plan, errors.New("the book has no pages to print")
	}
	notes := comicPrintNotes{oversize: map[int]bool{}, offShape: map[int]bool{}}
	if s.Layout == comicPrintLayoutShop {
		files, blanks, err := planComicShop(doc, s, &notes)
		if err != nil {
			return plan, err
		}
		plan.Files, plan.logical, plan.Blanks = files, files, blanks
		plan.Warnings = comicPrintWarnings(doc, s, plan, notes)
		return plan, nil
	}
	paperW, paperH, ok := comicPrintPaperSize(s.Paper)
	if !ok {
		return plan, fmt.Errorf("unknown paper %q", s.Paper)
	}
	margin := s.MarginInches * 72

	// target sizes a page into its cell under the fit mode.
	target := func(page int, cell comicPrintRect) (w, h float64) {
		pw, ph := comicPrintPageSize(doc.Pages[page])
		scale := cell.W / pw
		if r := cell.H / ph; (s.Fit == comicPrintFitFill) == (r > scale) {
			scale = r
		}
		if s.Fit == comicPrintFitActual {
			if pw > cell.W || ph > cell.H {
				notes.oversize[page] = true
			} else {
				scale = 1
			}
		}
		return pw * scale, ph * scale
	}
	blank := func(cell comicPrintRect) comicPrintPlacement {
		return comicPrintPlacement{Page: -1, Cell: cell}
	}

	var sheets []comicPrintSheet
	var sheetW, sheetH float64
	backCover := comicCoverPage(doc, comicRoleBackCover)
	pages := comicPrintPageList(doc, s, &notes)
	switch s.Layout {
	case comicPrintLayoutBooklet:
		sheetW, sheetH = paperH, paperW
		rtl := doc.Publication != nil && doc.Publication.ReadingDirection == "rtl"
		sides := comicBookletSides(pages, backCover, rtl)
		plan.Blanks = len(sides)*2 - n
		notes.blanksBeforeCover = backCover >= 0 && plan.Blanks > notes.insideBlanks
		half := sheetW / 2
		cells := [2]comicPrintRect{
			{margin, margin, half - margin, sheetH - 2*margin},
			{half, margin, half - margin, sheetH - 2*margin},
		}
		for _, side := range sides {
			sheet := comicPrintSheet{W: sheetW, H: sheetH}
			for i, page := range side {
				cell := cells[i]
				if page < 0 {
					sheet.Placements = append(sheet.Placements, blank(cell))
					continue
				}
				tw, th := target(page, cell)
				x := half
				if i == 0 {
					x = half - tw
				}
				sheet.Placements = append(sheet.Placements, comicPrintPlacement{
					Page: page, Cell: cell,
					Target: comicPrintRect{x, cell.Y + (cell.H-th)/2, tw, th},
				})
			}
			sheets = append(sheets, sheet)
		}
	default: // single
		sheetW, sheetH = paperW, paperH
		cell := comicPrintRect{margin, margin, sheetW - 2*margin, sheetH - 2*margin}
		// One sheet per page; a double-sided odd book is padded so a back
		// cover stays on the outside — the blank goes just before it.
		order := make([]int, 0, len(pages)+1)
		for _, page := range pages {
			if page >= 0 && page == backCover && s.Duplex != comicPrintDuplexSingle && len(pages)%2 == 1 {
				order = append(order, -1)
				notes.blanksBeforeCover = true
			}
			order = append(order, page)
		}
		if s.Duplex == comicPrintDuplexManual && len(order)%2 == 1 {
			order = append(order, -1)
		}
		plan.Blanks = len(order) - n
		for _, page := range order {
			if page < 0 {
				sheets = append(sheets, comicPrintSheet{W: sheetW, H: sheetH, Placements: []comicPrintPlacement{blank(cell)}})
				continue
			}
			tw, th := target(page, cell)
			sheets = append(sheets, comicPrintSheet{W: sheetW, H: sheetH, Placements: []comicPrintPlacement{{
				Page: page, Cell: cell,
				Target: comicPrintRect{cell.X + (cell.W-tw)/2, cell.Y + (cell.H-th)/2, tw, th},
			}}})
		}
	}

	plan.logical = []comicPrintFile{{Suffix: "-print", Sheets: sheets}}
	plan.twoSided = s.Layout == comicPrintLayoutSingle && s.Duplex != comicPrintDuplexSingle
	plan.Warnings = comicPrintWarnings(doc, s, plan, notes)
	if s.Duplex != comicPrintDuplexManual {
		plan.Files = plan.logical
		return plan, nil
	}

	var fronts, backs []comicPrintSheet
	for i, sh := range sheets {
		if i%2 == 0 {
			fronts = append(fronts, sh)
		} else {
			backs = append(backs, sh)
		}
	}
	if s.ReverseBacks {
		for i, j := 0, len(backs)-1; i < j; i, j = i+1, j-1 {
			backs[i], backs[j] = backs[j], backs[i]
		}
	}
	if s.RotateBacks {
		for i := range backs {
			backs[i].Rotate180 = true
		}
	}
	plan.Files = []comicPrintFile{
		{Suffix: "-print-fronts", Sheets: fronts},
		{Suffix: "-print-backs", Sheets: backs},
		{Suffix: "-print-test", Sheets: []comicPrintSheet{
			{W: sheetW, H: sheetH, TestMark: "FRONT"},
			{W: sheetW, H: sheetH, TestMark: "BACK", Rotate180: s.RotateBacks},
		}},
	}
	return plan, nil
}

// planComicShop lays out a print-shop file: one page per sheet at trim size,
// with the bleed and the crop-mark allowance around it, padded to a multiple
// of four in reading order. With SeparateCover the covers go to their own
// four-page file (front, inside front, inside back, back) and the interior
// pads at its end.
func planComicShop(doc ComicDoc, s ComicPrintSettings, notes *comicPrintNotes) ([]comicPrintFile, int, error) {
	bleed := comicPrintBleedPoints(s.Bleed)
	allowance := 0.0
	if s.CropMarks {
		allowance = comicPrintCropAllowance
	}
	trimW, trimH := comicPrintTrimSize(doc)
	inset := bleed + allowance
	trim := comicPrintRect{inset, inset, trimW, trimH}
	bleedBox := comicPrintRect{allowance, allowance, trimW + 2*bleed, trimH + 2*bleed}

	sheet := func(page int) comicPrintSheet {
		trimBox, bleedBoxCopy := trim, bleedBox
		placement := comicPrintPlacement{Page: page, Cell: bleedBox}
		if page >= 0 {
			pw, ph := comicPrintPageSize(doc.Pages[page])
			if math.Abs(pw-trimW) < 0.01 && math.Abs(ph-trimH) < 0.01 {
				placement.Target = trim
				placement.Bleed = bleed
			} else {
				// A page of another shape is fitted inside the trim on
				// white; it gets no bleed.
				notes.offShape[page] = true
				scale := math.Min(trimW/pw, trimH/ph)
				w, h := pw*scale, ph*scale
				placement.Cell = trim
				placement.Target = comicPrintRect{inset + (trimW-w)/2, inset + (trimH-h)/2, w, h}
			}
		}
		return comicPrintSheet{
			W: trimW + 2*inset, H: trimH + 2*inset,
			Placements: []comicPrintPlacement{placement},
			TrimBox:    &trimBox, BleedBox: &bleedBoxCopy, CropMarks: s.CropMarks,
		}
	}
	file := func(suffix string, order []int) comicPrintFile {
		f := comicPrintFile{Suffix: suffix, Bleed: bleed}
		for _, page := range order {
			f.Sheets = append(f.Sheets, sheet(page))
		}
		return f
	}

	front := comicCoverPage(doc, comicRoleFrontCover)
	back := comicCoverPage(doc, comicRoleBackCover)
	if !s.SeparateCover {
		order := comicPrintReadingOrder(comicPrintPageList(doc, s, notes), back)
		blanks := len(order) - len(doc.Pages)
		notes.blanksBeforeCover = back >= 0 && blanks > notes.insideBlanks
		return []comicPrintFile{file("-shop", order)}, blanks, nil
	}
	if front < 0 || back < 0 {
		return nil, 0, errors.New("covers as a separate file need pages marked as the front cover and the back cover")
	}
	var interior []int
	for i := range doc.Pages {
		if i != front && i != back {
			interior = append(interior, i)
		}
	}
	var files []comicPrintFile
	blanks := 0
	if len(interior) > 0 {
		order := comicPrintReadingOrder(interior, -1)
		blanks = len(order) - len(interior)
		files = append(files, file("-shop", order))
	}
	files = append(files, file("-shop-cover", []int{front, -1, -1, back}))
	return files, blanks, nil
}

// comicPrintWarnings is the plan's preflight: book-level notes first (a
// booklet too thick to fold, the blanks added), then each page's in page
// order — scaled or refitted pages, low-resolution art, lettering too near a
// shop trim. Pages are numbered from 1 by their place in the document.
func comicPrintWarnings(doc ComicDoc, s ComicPrintSettings, plan comicPrintPlan, notes comicPrintNotes) []string {
	var warnings []string
	seen := map[string]bool{}
	add := func(format string, args ...any) {
		w := fmt.Sprintf(format, args...)
		if !seen[w] {
			seen[w] = true
			warnings = append(warnings, w)
		}
	}
	shop := s.Layout == comicPrintLayoutShop
	if s.Layout == comicPrintLayoutBooklet {
		if total := len(doc.Pages) + plan.Blanks; total > comicPrintBookletWarnPages {
			add("a %d-page booklet may not fold flat under one staple", total)
		}
	}
	switch {
	case notes.insideBlanks == 2:
		add("2 blank pages added inside the front and back covers")
	case notes.insideBlanks == 1 && notes.noFrontCover:
		add("1 blank page added inside the back cover")
	case notes.insideBlanks == 1:
		add("1 blank page added inside the front cover")
	}
	if notes.noFrontCover {
		add("no page is marked as the front cover; inside front cover not left blank")
	}
	if notes.noBackCover {
		add("no page is marked as the back cover; inside back cover not left blank")
	}
	if padding := plan.Blanks - notes.insideBlanks; padding > 0 {
		where := "at the end"
		if notes.blanksBeforeCover {
			where = "before the back cover"
		}
		if padding == 1 {
			add("1 blank page added %s", where)
		} else {
			add("%d blank pages added %s", padding, where)
		}
	}

	// Where each page landed: its scale on the sheet and the bleed it
	// prints with.
	type placed struct{ scale, bleed float64 }
	where := map[int]placed{}
	for _, f := range plan.logical {
		for _, sh := range f.Sheets {
			for _, p := range sh.Placements {
				if p.Page < 0 || p.Page >= len(doc.Pages) {
					continue
				}
				pw, _ := comicPrintPageSize(doc.Pages[p.Page])
				where[p.Page] = placed{scale: p.Target.W / pw, bleed: p.Bleed}
			}
		}
	}
	cellWord := "half-sheet"
	if s.Layout == comicPrintLayoutSingle {
		cellWord = "sheet"
	}
	minPPI := comicPrintDeskMinPPI
	if shop {
		minPPI = comicPrintShopMinPPI
	}
	for index, page := range doc.Pages {
		at, ok := where[index]
		if !ok {
			continue
		}
		number := index + 1
		if notes.oversize[index] {
			add("page %d is larger than its %s at actual size; printed scaled to fit", number, cellWord)
		}
		if notes.offShape[index] {
			add("page %d is a different shape from the trim; printed fitted on white", number)
		}
		if ppi, ok := comicPrintLowestPPI(page, at.scale, at.bleed); ok && ppi < minPPI {
			add("page %d: art prints at %d ppi (%d recommended)", number, ppi, minPPI)
		}
		if shop && comicPrintLetteringNearTrim(page, at.scale) {
			add("page %d: lettering sits within 0.25″ of the trim", number)
		}
	}
	return warnings
}

// comicPrintLowestPPI is the lowest resolution any of the page's panel images
// prints at, placed at scale (and with the bleed's moved panels); ok is false
// when the page has no measured image.
func comicPrintLowestPPI(page ComicPage, scale, bleed float64) (int, bool) {
	pw, ph := comicPrintPageSize(page)
	if bleed > 0 {
		page = comicBleedPage(page, pw, ph, bleed)
	}
	lowest, ok := 0, false
	for _, panel := range page.Panels {
		img := panel.Image
		if img == nil || img.Ref.Width <= 0 {
			continue
		}
		rect := comicImagePlacementRect(panel.Points, img.Ref.Width, img.Ref.Height, img.Fit, img.FocusX, img.FocusY, img.Zoom, pw, ph)
		inches := rect.w * scale / 72
		if inches <= 0 {
			continue
		}
		ppi := int(math.Floor(float64(img.Ref.Width) / inches))
		if !ok || ppi < lowest {
			lowest, ok = ppi, true
		}
	}
	return lowest, ok
}

// comicPrintLetteringNearTrim reports whether any lettering box comes closer
// than the safe area to a trim edge, measured at the page's placed scale.
func comicPrintLetteringNearTrim(page ComicPage, scale float64) bool {
	pw, ph := comicPrintPageSize(page)
	w, h := pw*scale, ph*scale
	for _, text := range page.Texts {
		if text.X*w < comicPrintSafeArea || (1-text.X-text.Width)*w < comicPrintSafeArea ||
			text.Y*h < comicPrintSafeArea || (1-text.Y-text.Height)*h < comicPrintSafeArea {
			return true
		}
	}
	return false
}

// comicPrintPreview describes the plan one line per sheet, in reading order:
// a booklet's sheet sides as "Sheet K front: [8 | 1]" (document page numbers
// from 1), a single-sided page or shop sheet as "Sheet K: Page 1" (double-sided single pages, "Sheet K front: Page 1" / "Sheet K back: Page 2") by its export label, a
// shop cover file's as "Cover sheet K: Cover"; blanks read "blank".
func comicPrintPreview(doc ComicDoc, plan comicPrintPlan) []string {
	labels, _ := comicExportLabels(doc)
	valid := func(page int) bool { return page >= 0 && page < len(doc.Pages) }
	number := func(page int) string {
		if !valid(page) {
			return "blank"
		}
		return fmt.Sprint(page + 1)
	}
	label := func(page int) string {
		if !valid(page) {
			return "blank"
		}
		return labels[page]
	}
	files := plan.logical
	if files == nil {
		files = plan.Files
	}
	var lines []string
	for _, f := range files {
		prefix := "Sheet"
		if f.Suffix == "-shop-cover" {
			prefix = "Cover sheet"
		}
		for i, sh := range f.Sheets {
			switch len(sh.Placements) {
			case 2:
				side := "front"
				if i%2 == 1 {
					side = "back"
				}
				lines = append(lines, fmt.Sprintf("%s %d %s: [%s | %s]", prefix, i/2+1, side,
					number(sh.Placements[0].Page), number(sh.Placements[1].Page)))
			case 1:
				if plan.twoSided {
					side := "front"
					if i%2 == 1 {
						side = "back"
					}
					lines = append(lines, fmt.Sprintf("%s %d %s: %s", prefix, i/2+1, side, label(sh.Placements[0].Page)))
					continue
				}
				lines = append(lines, fmt.Sprintf("%s %d: %s", prefix, i+1, label(sh.Placements[0].Page)))
			}
		}
	}
	return lines
}
