package main

import (
	"math"
	"reflect"
	"testing"
)

func printTestDoc(n int, backCover bool) ComicDoc {
	doc := ComicDoc{}
	for i := 0; i < n; i++ {
		page := ComicPage{ID: "p", Aspect: "comic"}
		if backCover && i == n-1 {
			page.Role = comicRoleBackCover
		}
		doc.Pages = append(doc.Pages, page)
	}
	return doc
}

func printTestSettings(layout, duplex string) ComicPrintSettings {
	return ComicPrintSettings{Layout: layout, Duplex: duplex, Paper: comicPrintPaperLetter,
		Fit: comicPrintFitFit, MarginInches: 0.25, Bleed: comicPrintBleedEighth}
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

func TestComicBookletOrder(t *testing.T) {
	cases := []struct {
		name    string
		n, back int
		rtl     bool
		want    [][2]int
	}{
		{"eight", 8, -1, false, [][2]int{{7, 0}, {1, 6}, {5, 2}, {3, 4}}},
		{"five with back cover", 5, 4, false, [][2]int{{4, 0}, {1, -1}, {-1, 2}, {3, -1}}},
		{"eight rtl", 8, -1, true, [][2]int{{0, 7}, {6, 1}, {2, 5}, {4, 3}}},
		{"one", 1, -1, false, [][2]int{{-1, 0}, {-1, -1}}},
	}
	for _, c := range cases {
		if got := comicBookletOrder(c.n, c.back, c.rtl); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestPlanComicPrintBookletGeometry(t *testing.T) {
	doc := printTestDoc(8, false)
	plan, err := planComicPrint(doc, printTestSettings(comicPrintLayoutBooklet, comicPrintDuplexAuto))
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Files) != 1 || plan.Files[0].Suffix != "-print" || len(plan.Files[0].Sheets) != 4 {
		t.Fatalf("files: %+v", plan.Files)
	}
	sh := plan.Files[0].Sheets[0]
	if sh.W != 792 || sh.H != 612 {
		t.Fatalf("sheet %vx%v", sh.W, sh.H)
	}
	l, r := sh.Placements[0], sh.Placements[1]
	if l.Cell != (comicPrintRect{18, 18, 378, 576}) || r.Cell != (comicPrintRect{396, 18, 378, 576}) {
		t.Fatalf("cells %+v %+v", l.Cell, r.Cell)
	}
	if !near(l.Target.X+l.Target.W, 396) || !near(r.Target.X, 396) {
		t.Errorf("targets do not hug the fold: %+v %+v", l.Target, r.Target)
	}
	ratio, _ := comicPageAspect(doc.Pages[0])
	pw, ph := comicPDFPageSize(ratio)
	scale := math.Min(378/pw, 576/ph)
	if !near(l.Target.W, pw*scale) || !near(l.Target.H, ph*scale) {
		t.Errorf("fit scale: %+v", l.Target)
	}
	if !near(l.Target.Y+l.Target.H/2, 306) || !near(r.Target.Y+r.Target.H/2, 306) {
		t.Errorf("not vertically centered")
	}

	s := printTestSettings(comicPrintLayoutBooklet, comicPrintDuplexAuto)
	s.Fit = comicPrintFitFill
	plan, _ = planComicPrint(doc, s)
	f := plan.Files[0].Sheets[0].Placements[0].Target
	fillScale := math.Max(378/pw, 576/ph)
	if !near(f.W, pw*fillScale) || !near(f.H, ph*fillScale) || f.W < 378-1e-6 || f.H < 576-1e-6 {
		t.Errorf("fill target %+v", f)
	}

	// The comic page is wider than a half-sheet cell, so actual falls back to
	// fit under a warning.
	s.Fit = comicPrintFitActual
	plan, _ = planComicPrint(doc, s)
	a := plan.Files[0].Sheets[0].Placements[0].Target
	if !near(a.W, pw*scale) || !near(a.H, ph*scale) {
		t.Errorf("actual fallback target %+v", a)
	}
	want := "page 8 is larger than its half-sheet at actual size; printed scaled to fit"
	found := false
	for _, w := range plan.Warnings {
		found = found || w == want
	}
	if !found {
		t.Errorf("warnings: %v", plan.Warnings)
	}

	// On a tabloid half-sheet the page fits, so actual is scale 1.
	s.Paper = comicPrintPaperTabloid
	plan, _ = planComicPrint(doc, s)
	a = plan.Files[0].Sheets[0].Placements[0].Target
	if !near(a.W, pw) || !near(a.H, ph) || len(plan.Warnings) != 0 {
		t.Errorf("actual target %+v warnings %v", a, plan.Warnings)
	}
}

func TestPlanComicPrintManualDuplexBalanced(t *testing.T) {
	doc := printTestDoc(5, true)
	s := printTestSettings(comicPrintLayoutBooklet, comicPrintDuplexManual)
	plan, err := planComicPrint(doc, s)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Files) != 3 || plan.Files[0].Suffix != "-print-fronts" || plan.Files[1].Suffix != "-print-backs" || plan.Files[2].Suffix != "-print-test" {
		t.Fatalf("files %+v", plan.Files)
	}
	pages := func(sh comicPrintSheet) [2]int { return [2]int{sh.Placements[0].Page, sh.Placements[1].Page} }
	f, b := plan.Files[0].Sheets, plan.Files[1].Sheets
	if len(f) != 2 || len(b) != 2 || pages(f[0]) != [2]int{4, 0} || pages(f[1]) != [2]int{-1, 2} || pages(b[0]) != [2]int{1, -1} || pages(b[1]) != [2]int{3, -1} {
		t.Fatalf("fronts/backs wrong")
	}
	test := plan.Files[2].Sheets
	if len(test) != 2 || test[0].TestMark != "FRONT" || test[1].TestMark != "BACK" || len(test[0].Placements) != 0 || test[0].W != 792 {
		t.Fatalf("test file %+v", test)
	}
	if plan.Blanks != 3 {
		t.Errorf("blanks %d", plan.Blanks)
	}

	s.ReverseBacks, s.RotateBacks = true, true
	plan, _ = planComicPrint(doc, s)
	b = plan.Files[1].Sheets
	if pages(b[0]) != [2]int{3, -1} || pages(b[1]) != [2]int{1, -1} {
		t.Errorf("reverse failed")
	}
	if !b[0].Rotate180 || !b[1].Rotate180 || !plan.Files[2].Sheets[1].Rotate180 || plan.Files[2].Sheets[0].Rotate180 || plan.Files[0].Sheets[0].Rotate180 {
		t.Errorf("rotate flags wrong")
	}

	plan, _ = planComicPrint(printTestDoc(5, false), printTestSettings(comicPrintLayoutSingle, comicPrintDuplexManual))
	f, b = plan.Files[0].Sheets, plan.Files[1].Sheets
	if len(f) != 3 || len(b) != 3 || f[0].Placements[0].Page != 0 || f[2].Placements[0].Page != 4 ||
		b[0].Placements[0].Page != 1 || b[1].Placements[0].Page != 3 || b[2].Placements[0].Page != -1 || plan.Blanks != 1 {
		t.Fatalf("single manual wrong: %+v", plan)
	}
}

func TestPlanComicPrintSingleAndTiny(t *testing.T) {
	doc := printTestDoc(3, false)
	plan, err := planComicPrint(doc, printTestSettings(comicPrintLayoutSingle, comicPrintDuplexAuto))
	if err != nil || len(plan.Files) != 1 || len(plan.Files[0].Sheets) != 3 {
		t.Fatalf("%v %+v", err, plan)
	}
	for _, sh := range plan.Files[0].Sheets {
		if sh.W != 612 || sh.H != 792 {
			t.Fatalf("sheet %vx%v", sh.W, sh.H)
		}
		p := sh.Placements[0]
		if !near(p.Target.X+p.Target.W/2, 306) || !near(p.Target.Y+p.Target.H/2, 396) {
			t.Errorf("not centered: %+v", p.Target)
		}
	}
	single, _ := planComicPrint(doc, printTestSettings(comicPrintLayoutSingle, comicPrintDuplexSingle))
	single.twoSided = plan.twoSided
	if !reflect.DeepEqual(single, plan) {
		t.Errorf("single-sided differs from auto")
	}
}

func TestPlanComicPrintBookletTinyBooks(t *testing.T) {
	for n, blanks := range map[int]int{1: 3, 2: 2, 3: 1} {
		plan, err := planComicPrint(printTestDoc(n, false), printTestSettings(comicPrintLayoutBooklet, comicPrintDuplexAuto))
		if err != nil || len(plan.Files[0].Sheets) != 2 || plan.Blanks != blanks {
			t.Fatalf("n=%d: %v plan=%+v", n, err, plan)
		}
		count := 0
		for _, sh := range plan.Files[0].Sheets {
			for _, p := range sh.Placements {
				if p.Page == -1 {
					count++
					if p.Target != (comicPrintRect{}) {
						t.Errorf("blank has a target")
					}
				}
			}
		}
		if count != blanks {
			t.Errorf("n=%d: %d blank placements", n, count)
		}
	}
	if _, err := planComicPrint(ComicDoc{}, printTestSettings(comicPrintLayoutBooklet, comicPrintDuplexAuto)); err == nil {
		t.Error("empty book should error")
	}
}

func TestPlanComicPrintSingleKeepsBackCoverOutside(t *testing.T) {
	doc := printTestDoc(5, true)
	pagesOf := func(f comicPrintFile) []int {
		var out []int
		for _, sh := range f.Sheets {
			out = append(out, sh.Placements[0].Page)
		}
		return out
	}
	plan, err := planComicPrint(doc, printTestSettings(comicPrintLayoutSingle, comicPrintDuplexAuto))
	if err != nil || len(plan.Files) != 1 || !reflect.DeepEqual(pagesOf(plan.Files[0]), []int{0, 1, 2, 3, -1, 4}) || plan.Blanks != 1 {
		t.Fatalf("auto: %v %v blanks=%d", err, plan.Files, plan.Blanks)
	}
	plan, err = planComicPrint(doc, printTestSettings(comicPrintLayoutSingle, comicPrintDuplexManual))
	if err != nil || len(plan.Files) != 3 ||
		!reflect.DeepEqual(pagesOf(plan.Files[0]), []int{0, 2, -1}) || !reflect.DeepEqual(pagesOf(plan.Files[1]), []int{1, 3, 4}) || plan.Blanks != 1 {
		t.Fatalf("manual: %v %+v", err, plan)
	}
	plan, err = planComicPrint(doc, printTestSettings(comicPrintLayoutSingle, comicPrintDuplexSingle))
	if err != nil || !reflect.DeepEqual(pagesOf(plan.Files[0]), []int{0, 1, 2, 3, 4}) || plan.Blanks != 0 {
		t.Fatalf("single-sided: %v %+v", err, plan)
	}
}

func shopTestSettings(bleed string, cropMarks bool) ComicPrintSettings {
	s, err := normalizeComicPrintSettings(ComicPrintSettings{Layout: comicPrintLayoutShop, Bleed: bleed, CropMarks: cropMarks}, "letter")
	if err != nil {
		panic(err)
	}
	return s
}

func sheetPages(f comicPrintFile) []int {
	var out []int
	for _, sh := range f.Sheets {
		out = append(out, sh.Placements[0].Page)
	}
	return out
}

func printFile(plan comicPrintPlan, suffix string) comicPrintFile {
	for _, f := range plan.Files {
		if f.Suffix == suffix {
			return f
		}
	}
	return comicPrintFile{}
}

func hasWarning(plan comicPrintPlan, want string) bool {
	for _, w := range plan.Warnings {
		if w == want {
			return true
		}
	}
	return false
}

func TestPlanComicPrintShop(t *testing.T) {
	doc := printTestDoc(7, false)
	doc.Pages[3].Aspect = "square"
	plan, err := planComicPrint(doc, shopTestSettings(comicPrintBleedEighth, true))
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Files) != 1 || plan.Files[0].Suffix != "-shop" || plan.Files[0].Bleed != 9 {
		t.Fatalf("files %+v", plan.Files)
	}
	f := plan.Files[0]
	if !reflect.DeepEqual(sheetPages(f), []int{0, 1, 2, 3, 4, 5, 6, -1}) || plan.Blanks != 1 {
		t.Fatalf("pages %v blanks %d", sheetPages(f), plan.Blanks)
	}
	sh := f.Sheets[0]
	if sh.W != 531 || sh.H != 792 || !sh.CropMarks {
		t.Fatalf("sheet %vx%v crop=%v", sh.W, sh.H, sh.CropMarks)
	}
	trim := comicPrintRect{27, 27, 477, 738}
	bleedBox := comicPrintRect{18, 18, 495, 756}
	if sh.TrimBox == nil || sh.BleedBox == nil || *sh.TrimBox != trim || *sh.BleedBox != bleedBox {
		t.Fatalf("boxes %+v %+v", sh.TrimBox, sh.BleedBox)
	}
	if p := sh.Placements[0]; p.Target != trim || p.Cell != bleedBox || p.Bleed != 9 {
		t.Errorf("placement %+v", p)
	}
	sq := f.Sheets[3].Placements[0]
	if sq.Cell != trim || sq.Bleed != 0 || !near(sq.Target.W, 477) || !near(sq.Target.H, 477) || !near(sq.Target.X, 27) || !near(sq.Target.Y, 27+(738-477)/2.0) {
		t.Errorf("square placement %+v", sq)
	}
	if !hasWarning(plan, "page 4 is a different shape from the trim; printed fitted on white") {
		t.Errorf("warnings %v", plan.Warnings)
	}

	doc.Pages[6].Role = comicRoleBackCover
	plan, _ = planComicPrint(doc, shopTestSettings(comicPrintBleedEighth, false))
	f = plan.Files[0]
	if !reflect.DeepEqual(sheetPages(f), []int{0, 1, 2, 3, 4, 5, -1, 6}) {
		t.Errorf("back cover pages %v", sheetPages(f))
	}
	sh = f.Sheets[0]
	if sh.W != 495 || sh.H != 756 || sh.CropMarks || *sh.TrimBox != (comicPrintRect{9, 9, 477, 738}) || *sh.BleedBox != (comicPrintRect{0, 0, 495, 756}) {
		t.Errorf("no-crop sheet %+v trim %+v bleed %+v", sh, sh.TrimBox, sh.BleedBox)
	}
}

func TestComicPrintTrimSizeTieGoesToEarliestPage(t *testing.T) {
	comicW, comicH := comicPDFPageSize(comicAspectPresets["comic"])
	squareW, squareH := comicPDFPageSize(1)
	for _, c := range []struct {
		aspects []string
		w, h    float64
	}{
		{[]string{"comic", "square", "square", "comic"}, comicW, comicH},
		{[]string{"square", "comic", "comic", "square"}, squareW, squareH},
	} {
		doc := printTestDoc(len(c.aspects), false)
		for i, a := range c.aspects {
			doc.Pages[i].Aspect = a
		}
		if w, h := comicPrintTrimSize(doc); !near(w, c.w) || !near(h, math.Round(c.h*100)/100) {
			t.Errorf("%v: trim %vx%v, want %vx%v", c.aspects, w, h, c.w, c.h)
		}
	}
}

func TestPlanComicPrintShopSeparateCover(t *testing.T) {
	doc := printTestDoc(8, true)
	doc.Pages[0].Role = comicRoleFrontCover
	s := shopTestSettings(comicPrintBleedEighth, true)
	s.SeparateCover = true
	plan, err := planComicPrint(doc, s)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Files) != 2 {
		t.Fatalf("files %+v", plan.Files)
	}
	if got := sheetPages(printFile(plan, "-shop-cover")); !reflect.DeepEqual(got, []int{0, -1, -1, 7}) {
		t.Errorf("cover %v", got)
	}
	if got := sheetPages(printFile(plan, "-shop")); !reflect.DeepEqual(got, []int{1, 2, 3, 4, 5, 6, -1, -1}) {
		t.Errorf("interior %v", got)
	}
	if plan.Blanks != 2 || !hasWarning(plan, "2 blank pages added at the end") {
		t.Errorf("blanks %d warnings %v", plan.Blanks, plan.Warnings)
	}
}

func TestPlanComicPrintShopSeparateCoverNeedsRoles(t *testing.T) {
	s := shopTestSettings(comicPrintBleedEighth, true)
	s.SeparateCover = true
	_, err := planComicPrint(printTestDoc(8, true), s)
	if err == nil || err.Error() != "covers as a separate file need pages marked as the front cover and the back cover" {
		t.Fatalf("err %v", err)
	}
}

func TestComicPrintWarnings(t *testing.T) {
	lettered := printTestDoc(4, false)
	lettered.Pages[1].Texts = []ComicText{{ID: "t", X: 0.02, Y: 0.4, Width: 0.3, Height: 0.1}}
	lettered.Pages[2].Texts = []ComicText{{ID: "t", X: 0.1, Y: 0.4, Width: 0.3, Height: 0.1}}
	art := func(index, width int) ComicDoc {
		doc := printTestDoc(4, false)
		doc.Pages[index].Panels = []ComicPanel{
			{ID: "a", Points: []ComicPoint{{0, 0}, {1, 0}, {1, 1}, {0, 1}}, Image: &ComicPanelImage{Ref: ComicMediaRef{Width: width, Height: 4000}, Fit: "cover", Zoom: 1}},
			{ID: "b", Points: []ComicPoint{{0, 0}, {1, 0}, {1, 1}}},
		}
		return doc
	}
	single := printTestSettings(comicPrintLayoutSingle, comicPrintDuplexAuto)
	manual := printTestSettings(comicPrintLayoutSingle, comicPrintDuplexManual)
	booklet := printTestSettings(comicPrintLayoutBooklet, comicPrintDuplexAuto)
	shopNoBleed := shopTestSettings(comicPrintBleedNone, false)
	cases := []struct {
		name string
		doc  ComicDoc
		s    ComicPrintSettings
		want string // "" = no warnings at all
	}{
		{"thick booklet", printTestDoc(52, false), booklet, "a 52-page booklet may not fold flat under one staple"},
		{"booklet at the limit", printTestDoc(48, false), booklet, ""},
		{"one blank before back cover", printTestDoc(7, true), booklet, "1 blank page added before the back cover"},
		{"blanks at the end", printTestDoc(6, false), booklet, "2 blank pages added at the end"},
		{"single manual blank", printTestDoc(5, false), manual, "1 blank page added at the end"},
		{"shop lettering near trim", lettered, shopNoBleed, "page 2: lettering sits within 0.25″ of the trim"},
		{"desk lettering no safe area", lettered, single, ""},
		{"shop low ppi", art(2, 1981), shopNoBleed, "page 3: art prints at 299 ppi (300 recommended)"},
		{"shop enough ppi", art(2, 1988), shopNoBleed, ""},
		{"desk low ppi", art(2, 1012), single, "page 3: art prints at 149 ppi (150 recommended)"},
		{"desk enough ppi", art(2, 1018), single, ""},
	}
	for _, c := range cases {
		plan, err := planComicPrint(c.doc, c.s)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if c.want == "" {
			if len(plan.Warnings) != 0 {
				t.Errorf("%s: want no warnings, got %v", c.name, plan.Warnings)
			}
			continue
		}
		if !hasWarning(plan, c.want) {
			t.Errorf("%s: want %q in %v", c.name, c.want, plan.Warnings)
		}
		seen := map[string]bool{}
		for _, w := range plan.Warnings {
			if seen[w] {
				t.Errorf("%s: duplicate warning %q", c.name, w)
			}
			seen[w] = true
		}
	}

	// Page-level warnings come in page order.
	doc := art(2, 1981)
	doc.Pages[1].Texts = lettered.Pages[1].Texts
	doc.Pages[3].Texts = lettered.Pages[1].Texts
	plan, _ := planComicPrint(doc, shopNoBleed)
	want := []string{
		"page 2: lettering sits within 0.25″ of the trim",
		"page 3: art prints at 299 ppi (300 recommended)",
		"page 4: lettering sits within 0.25″ of the trim",
	}
	if !reflect.DeepEqual(plan.Warnings, want) {
		t.Errorf("order: %q", plan.Warnings)
	}
}

func TestComicPrintPreview(t *testing.T) {
	preview := func(doc ComicDoc, s ComicPrintSettings) []string {
		plan, err := planComicPrint(doc, s)
		if err != nil {
			t.Fatal(err)
		}
		return comicPrintPreview(doc, plan)
	}
	booklet := []string{"Sheet 1 front: [8 | 1]", "Sheet 1 back: [2 | 7]", "Sheet 2 front: [6 | 3]", "Sheet 2 back: [4 | 5]"}
	if got := preview(printTestDoc(8, false), printTestSettings(comicPrintLayoutBooklet, comicPrintDuplexAuto)); !reflect.DeepEqual(got, booklet) {
		t.Errorf("booklet %q", got)
	}
	manual := printTestSettings(comicPrintLayoutBooklet, comicPrintDuplexManual)
	manual.ReverseBacks = true
	if got := preview(printTestDoc(8, false), manual); !reflect.DeepEqual(got, booklet) {
		t.Errorf("manual booklet %q", got)
	}
	if got := preview(printTestDoc(6, false), printTestSettings(comicPrintLayoutBooklet, comicPrintDuplexAuto)); got[0] != "Sheet 1 front: [blank | 1]" {
		t.Errorf("booklet blank %q", got)
	}

	doc := printTestDoc(3, false)
	doc.Pages[0].Role = comicRoleFrontCover
	if got := preview(doc, printTestSettings(comicPrintLayoutSingle, comicPrintDuplexAuto)); !reflect.DeepEqual(got, []string{"Sheet 1 front: Cover", "Sheet 1 back: Page 1", "Sheet 2 front: Page 2"}) {
		t.Errorf("single %q", got)
	}
	if got := preview(doc, printTestSettings(comicPrintLayoutSingle, comicPrintDuplexSingle)); !reflect.DeepEqual(got, []string{"Sheet 1: Cover", "Sheet 2: Page 1", "Sheet 3: Page 2"}) {
		t.Errorf("single-sided %q", got)
	}

	doc = printTestDoc(8, true)
	doc.Pages[0].Role = comicRoleFrontCover
	s := shopTestSettings(comicPrintBleedEighth, true)
	s.SeparateCover = true
	want := []string{
		"Sheet 1: Page 1", "Sheet 2: Page 2", "Sheet 3: Page 3", "Sheet 4: Page 4", "Sheet 5: Page 5", "Sheet 6: Page 6", "Sheet 7: blank", "Sheet 8: blank",
		"Cover sheet 1: Cover", "Cover sheet 2: blank", "Cover sheet 3: blank", "Cover sheet 4: Back cover",
	}
	if got := preview(doc, s); !reflect.DeepEqual(got, want) {
		t.Errorf("shop %q", got)
	}
}

func TestComicPrintOversizeWarningNamesTheCell(t *testing.T) {
	doc := printTestDoc(2, false)
	doc.Pages[0].Aspect, doc.Pages[0].CustomAspect = "custom", 0.25
	s := printTestSettings(comicPrintLayoutSingle, comicPrintDuplexSingle)
	s.Fit = comicPrintFitActual
	plan, err := planComicPrint(doc, s)
	if err != nil {
		t.Fatal(err)
	}
	want := "page 1 is larger than its sheet at actual size; printed scaled to fit"
	for _, w := range plan.Warnings {
		if w == want {
			return
		}
	}
	t.Errorf("warnings: %v", plan.Warnings)
}

func coveredTestDoc(n int, front, back bool) ComicDoc {
	doc := printTestDoc(n, back)
	if front {
		doc.Pages[0].Role = comicRoleFrontCover
	}
	return doc
}

// bookletReadingOrder unfolds an auto-duplex booklet's sheet sides back into
// reading order.
func bookletReadingOrder(plan comicPrintPlan) []int {
	sheets := plan.logical[0].Sheets
	total := len(sheets) * 2
	order := make([]int, total)
	for s, sh := range sheets {
		l, r := s, total-1-s
		if s%2 == 0 {
			l, r = total-1-s, s
		}
		order[l], order[r] = sh.Placements[0].Page, sh.Placements[1].Page
	}
	return order
}

func TestPlanComicPrintBlankInsideCovers(t *testing.T) {
	s := printTestSettings(comicPrintLayoutBooklet, comicPrintDuplexAuto)
	s.BlankInsideCovers = true

	plan, err := planComicPrint(coveredTestDoc(8, true, true), s)
	if err != nil {
		t.Fatal(err)
	}
	if want := []int{0, -1, 1, 2, 3, 4, 5, 6, -1, -1, -1, 7}; !reflect.DeepEqual(bookletReadingOrder(plan), want) {
		t.Errorf("booklet: got %v want %v", bookletReadingOrder(plan), want)
	}
	if plan.Blanks != 4 || !hasWarning(plan, "2 blank pages added inside the front and back covers") || !hasWarning(plan, "2 blank pages added before the back cover") {
		t.Errorf("booklet blanks=%d warnings=%v", plan.Blanks, plan.Warnings)
	}

	// Six pages plus the two inside blanks fill two sheets exactly.
	plan, _ = planComicPrint(coveredTestDoc(6, true, true), s)
	if want := []int{0, -1, 1, 2, 3, 4, -1, 5}; !reflect.DeepEqual(bookletReadingOrder(plan), want) || plan.Blanks != 2 {
		t.Errorf("six: got %v blanks=%d", bookletReadingOrder(plan), plan.Blanks)
	}

	s.Layout = comicPrintLayoutSingle
	plan, _ = planComicPrint(coveredTestDoc(5, true, true), s)
	// 5 pages + 2 inside blanks is odd, so one more blank keeps the back
	// cover on the back of the last sheet.
	if want := []int{0, -1, 1, 2, 3, -1, -1, 4}; !reflect.DeepEqual(sheetPages(plan.Files[0]), want) || plan.Blanks != 3 {
		t.Errorf("single odd: got %v want %v blanks=%d", sheetPages(plan.Files[0]), want, plan.Blanks)
	}
	plan, _ = planComicPrint(coveredTestDoc(4, true, true), s)
	if want := []int{0, -1, 1, 2, -1, 3}; !reflect.DeepEqual(sheetPages(plan.Files[0]), want) || plan.Blanks != 2 {
		t.Errorf("single even: got %v blanks=%d", sheetPages(plan.Files[0]), plan.Blanks)
	}

	shop := shopTestSettings(comicPrintBleedEighth, true)
	shop.BlankInsideCovers = true
	plan, _ = planComicPrint(coveredTestDoc(6, true, true), shop)
	if want := []int{0, -1, 1, 2, 3, 4, -1, 5}; !reflect.DeepEqual(sheetPages(printFile(plan, "-shop")), want) {
		t.Errorf("shop: got %v want %v", sheetPages(printFile(plan, "-shop")), want)
	}

	// No front cover: only the inside back is added, and the preflight says so.
	s.Layout = comicPrintLayoutBooklet
	plan, _ = planComicPrint(coveredTestDoc(7, false, true), s)
	if want := []int{0, 1, 2, 3, 4, 5, -1, 6}; !reflect.DeepEqual(bookletReadingOrder(plan), want) {
		t.Errorf("no front cover: got %v want %v", bookletReadingOrder(plan), want)
	}
	if !hasWarning(plan, "no page is marked as the front cover; inside front cover not left blank") ||
		!hasWarning(plan, "1 blank page added inside the back cover") {
		t.Errorf("missing-front warnings: %v", plan.Warnings)
	}

	// No back cover: the inside-front blank stays put and the padding goes
	// at the end.
	plan, _ = planComicPrint(coveredTestDoc(5, true, false), s)
	if want := []int{0, -1, 1, 2, 3, 4, -1, -1}; !reflect.DeepEqual(bookletReadingOrder(plan), want) ||
		!hasWarning(plan, "1 blank page added inside the front cover") || !hasWarning(plan, "2 blank pages added at the end") {
		t.Errorf("no back cover: got %v warnings=%v", bookletReadingOrder(plan), plan.Warnings)
	}

	// Manual duplex single pages: the covers' backs are blank and the back
	// cover lands on a back.
	s.Layout, s.Duplex = comicPrintLayoutSingle, comicPrintDuplexManual
	plan, _ = planComicPrint(coveredTestDoc(4, true, true), s)
	if !reflect.DeepEqual(sheetPages(printFile(plan, "-print-fronts")), []int{0, 1, -1}) ||
		!reflect.DeepEqual(sheetPages(printFile(plan, "-print-backs")), []int{-1, 2, 3}) {
		t.Errorf("manual: fronts %v backs %v", sheetPages(printFile(plan, "-print-fronts")), sheetPages(printFile(plan, "-print-backs")))
	}

	// A separate shop cover file is untouched by the setting.
	shop.SeparateCover = true
	plan, _ = planComicPrint(coveredTestDoc(6, true, true), shop)
	if !reflect.DeepEqual(sheetPages(printFile(plan, "-shop-cover")), []int{0, -1, -1, 5}) ||
		!reflect.DeepEqual(sheetPages(printFile(plan, "-shop")), []int{1, 2, 3, 4}) {
		t.Errorf("separate cover: %v / %v", sheetPages(printFile(plan, "-shop-cover")), sheetPages(printFile(plan, "-shop")))
	}
}

func TestNormalizeComicPrintSettingsBlankInsideCovers(t *testing.T) {
	cases := []struct {
		name string
		in   ComicPrintSettings
		want bool
	}{
		{"booklet keeps it", ComicPrintSettings{Layout: "booklet", BlankInsideCovers: true}, true},
		{"single double-sided keeps it", ComicPrintSettings{Layout: "single", Duplex: "manual", BlankInsideCovers: true}, true},
		{"single-sided clears it", ComicPrintSettings{Layout: "single", Duplex: "single-sided", BlankInsideCovers: true}, false},
		{"shop keeps it", ComicPrintSettings{Layout: "shop", BlankInsideCovers: true}, true},
		{"shop ignores a remembered single-sided", ComicPrintSettings{Layout: "shop", Duplex: "single-sided", BlankInsideCovers: true}, true},
		{"shop separate cover clears it", ComicPrintSettings{Layout: "shop", SeparateCover: true, BlankInsideCovers: true}, false},
	}
	for _, c := range cases {
		got, err := normalizeComicPrintSettings(c.in, "letter")
		if err != nil || got.BlankInsideCovers != c.want {
			t.Errorf("%s: got %v err %v", c.name, got.BlankInsideCovers, err)
		}
	}
}
