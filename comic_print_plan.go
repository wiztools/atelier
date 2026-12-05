package main

import (
	"errors"
	"fmt"
)

// comicPrintBookletWarnPages is the page count past which a folded booklet
// stops staying flat.
const comicPrintBookletWarnPages = 48

// comicPrintRect is a rectangle in PDF points, origin bottom-left.
type comicPrintRect struct{ X, Y, W, H float64 }

// comicPrintPlacement puts one page on a sheet. Page is an index into
// doc.Pages, or -1 for a blank. Target is where the page's trim box lands and
// may exceed Cell (fill); Cell is the clip.
type comicPrintPlacement struct {
	Page   int
	Cell   comicPrintRect
	Target comicPrintRect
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
}

// comicBookletOrder returns, per sheet side, the {left, right} page index
// (-1 = blank) of a saddle-stitched booklet of n pages. A back cover stays the
// last position with the blanks before it; rtl swaps every pair.
func comicBookletOrder(n int, backCover int, rtl bool) [][2]int {
	total := (n + 3) / 4 * 4
	if total < 4 {
		total = 4
	}
	order := make([]int, total)
	for i := range order {
		order[i] = -1
	}
	next := 0
	for page := 0; page < n; page++ {
		if page == backCover {
			continue
		}
		order[next] = page
		next++
	}
	if backCover >= 0 && backCover < n {
		order[total-1] = backCover
	}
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

func planComicPrint(doc ComicDoc, s ComicPrintSettings) (comicPrintPlan, error) {
	var plan comicPrintPlan
	n := len(doc.Pages)
	if n == 0 {
		return plan, errors.New("the book has no pages to print")
	}
	if s.Layout == comicPrintLayoutShop {
		return plan, errors.New("not implemented")
	}
	paperW, paperH, ok := comicPrintPaperSize(s.Paper)
	if !ok {
		return plan, fmt.Errorf("unknown paper %q", s.Paper)
	}
	margin := s.MarginInches * 72
	warned := map[int]bool{}

	// target sizes a page into its cell under the fit mode.
	target := func(page int, cell comicPrintRect) (w, h float64) {
		ratio, _ := comicPageAspect(doc.Pages[page])
		pw, ph := comicPDFPageSize(ratio)
		scale := cell.W / pw
		if r := cell.H / ph; (s.Fit == comicPrintFitFill) == (r > scale) {
			scale = r
		}
		if s.Fit == comicPrintFitActual {
			if pw > cell.W || ph > cell.H {
				if !warned[page] {
					warned[page] = true
					plan.Warnings = append(plan.Warnings, fmt.Sprintf("page %d is larger than its half-sheet at actual size; printed scaled to fit", page+1))
				}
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
	switch s.Layout {
	case comicPrintLayoutBooklet:
		sheetW, sheetH = paperH, paperW
		backCover := comicCoverPage(doc, comicRoleBackCover)
		rtl := doc.Publication != nil && doc.Publication.ReadingDirection == "rtl"
		sides := comicBookletOrder(n, backCover, rtl)
		plan.Blanks = len(sides)*2 - n
		if len(sides)*2 > comicPrintBookletWarnPages {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("a booklet of %d pages is thick to fold and staple; consider single pages or a print shop", len(sides)*2))
		}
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
		order := make([]int, 0, n+1)
		backCover := comicCoverPage(doc, comicRoleBackCover)
		for page := 0; page < n; page++ {
			if page == backCover && s.Duplex != comicPrintDuplexSingle && n%2 == 1 {
				order = append(order, -1)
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

	if s.Duplex != comicPrintDuplexManual {
		plan.Files = []comicPrintFile{{Suffix: "-print", Sheets: sheets}}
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
