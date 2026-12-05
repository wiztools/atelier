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
