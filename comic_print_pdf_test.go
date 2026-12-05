package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// printPDFDoc is the export fixture grown to four pages: the lettered comic
// page with art, the square page, and two plain comic pages.
func printPDFDoc(t *testing.T) ComicDoc {
	t.Helper()
	dir := t.TempDir()
	jpegRef := comicExportImageFixture(t, dir, "img_jpg", "jpeg")
	doc := comicExportDoc(comicExportImageFixture(t, dir, "img_png", "png"))
	doc.Pages[0].Panels = append(doc.Pages[0].Panels,
		ComicPanel{ID: "pnl2", Points: comicRect(0.05, 0.55, 0.9, 0.4), Image: &ComicPanelImage{Ref: doc.Pages[0].Panels[0].Image.Ref}},
	)
	doc.Pages[1].Aspect = "comic"
	doc.Pages = append(doc.Pages,
		ComicPage{ID: "p3", Aspect: "comic", Panels: []ComicPanel{{ID: "pnl3", Points: comicRect(0.1, 0.1, 0.8, 0.8), Image: &ComicPanelImage{Ref: jpegRef}}}, Texts: []ComicText{}},
		ComicPage{ID: "p4", Aspect: "comic", Panels: []ComicPanel{}, Texts: []ComicText{}},
	)
	return doc
}

// renderPrintFile plans the doc and writes the file with the given suffix.
func renderPrintFile(t *testing.T, config AppConfig, doc ComicDoc, s ComicPrintSettings, suffix string) (comicPrintFile, []byte) {
	t.Helper()
	plan, err := planComicPrint(doc, s)
	if err != nil {
		t.Fatalf("planComicPrint: %v", err)
	}
	file := printFile(plan, suffix)
	if len(file.Sheets) == 0 {
		t.Fatalf("no %s file in %+v", suffix, plan.Files)
	}
	var buf bytes.Buffer
	if err := writeComicPrintPDF(context.Background(), config, doc, file, &buf, ComicPDFRenderOptions{}); err != nil {
		t.Fatalf("writeComicPrintPDF: %v", err)
	}
	comicAssertPDFStructure(t, buf.Bytes(), len(file.Sheets))
	return file, buf.Bytes()
}

func printPDFRect(r comicPrintRect) string {
	return fmt.Sprintf("%.2f %.2f %.2f %.2f", r.X, r.Y, r.W, r.H)
}

var printPDFPlacementOp = regexp.MustCompile(`q (-?[\d.]+ -?[\d.]+ -?[\d.]+ -?[\d.]+) re W n [^\n]*? cm /Pg(\d+) Do Q`)

func TestWriteComicPrintPDFBooklet(t *testing.T) {
	config := editTestHome(t)
	doc := printPDFDoc(t)
	_, rendered := renderPrintFile(t, config, doc, printTestSettings(comicPrintLayoutBooklet, comicPrintDuplexAuto), "-print")
	data := string(rendered)

	if got := strings.Count(data, "<< /Type /Page "); got != 2 {
		t.Fatalf("pages = %d, want 2", got)
	}
	if got := strings.Count(data, "/MediaBox [0 0 792.00 612.00]"); got != 2 {
		t.Fatalf("landscape Letter media boxes = %d, want 2", got)
	}
	if got := strings.Count(data, "/Subtype /Form"); got != 4 {
		t.Fatalf("forms = %d, want 4", got)
	}
	uses := map[string]int{}
	for _, match := range regexp.MustCompile(`/Pg(\d+) Do`).FindAllStringSubmatch(data, -1) {
		uses[match[1]]++
	}
	if len(uses) != 4 {
		t.Fatalf("forms drawn = %v, want 4 distinct", uses)
	}
	for name, count := range uses {
		if count != 1 {
			t.Fatalf("form Pg%s drawn %d times, want once", name, count)
		}
	}
	if !strings.Contains(data, "/F1 ") || !strings.Contains(data, "/BaseFont /ComicNeue-Bold") {
		t.Fatal("the lettering font is not a resource")
	}
	if got, want := strings.Count(data, "/Subtype /Image"), len(comicUniqueImageRefs(doc)); got != want {
		t.Fatalf("images = %d, want %d", got, want)
	}
	shown := strings.Join(comicPDFShownText(t, rendered), "\n")
	if !strings.Contains(shown, "Look out!") {
		t.Fatalf("the lettering %q misses its words", shown)
	}
}

func TestWriteComicPrintPDFClipsFillToCell(t *testing.T) {
	config := editTestHome(t)
	doc := printPDFDoc(t)
	doc.Pages[1].Aspect = "square"
	s := printTestSettings(comicPrintLayoutBooklet, comicPrintDuplexAuto)
	s.Fit = comicPrintFitFill
	file, rendered := renderPrintFile(t, config, doc, s, "-print")

	var cells []string
	for _, sheet := range file.Sheets {
		for _, p := range sheet.Placements {
			if p.Page >= 0 {
				cells = append(cells, printPDFRect(p.Cell))
			}
		}
	}
	matches := printPDFPlacementOp.FindAllStringSubmatch(string(rendered), -1)
	if len(matches) != len(cells) {
		t.Fatalf("placement groups = %d, want %d", len(matches), len(cells))
	}
	for i, match := range matches {
		if match[1] != cells[i] {
			t.Errorf("placement %d clips to %q, want its cell %q", i, match[1], cells[i])
		}
	}
	// The square page fills its half: its target overflows the cell, which
	// the clip is there to hold.
	overflow := false
	for _, sheet := range file.Sheets {
		for _, p := range sheet.Placements {
			if p.Page == 1 && (p.Target.W > p.Cell.W+0.01 || p.Target.H > p.Cell.H+0.01) {
				overflow = true
			}
		}
	}
	if !overflow {
		t.Fatal("the fill fixture does not overflow its cell")
	}
}

func TestWriteComicPrintPDFShopBoxes(t *testing.T) {
	config := editTestHome(t)
	doc := printPDFDoc(t)
	segment := regexp.MustCompile(`(-?[\d.]+) (-?[\d.]+) m (-?[\d.]+) (-?[\d.]+) l S`)

	file, rendered := renderPrintFile(t, config, doc, shopTestSettings(comicPrintBleedEighth, true), "-shop")
	data := string(rendered)
	for _, want := range []string{"/TrimBox [27.00 27.00 504.00 765.00]", "/BleedBox [18.00 18.00 513.00 774.00]", "/BBox [-9.00 -9.00 486.00 747.00]", "0.25 w"} {
		if !strings.Contains(data, want) {
			t.Fatalf("the shop file misses %q", want)
		}
	}
	segments := segment.FindAllStringSubmatch(data, -1)
	if want := 8 * len(file.Sheets); len(segments) != want {
		t.Fatalf("crop-mark segments = %d, want %d", len(segments), want)
	}
	outside := func(lo, hi float64) bool { return (lo <= 15.001 && hi <= 15.001) || (lo >= 515.999 && hi >= 515.999) }
	outsideY := func(lo, hi float64) bool { return (lo <= 15.001 && hi <= 15.001) || (lo >= 776.999 && hi >= 776.999) }
	for _, s := range segments[:8] {
		v := make([]float64, 4)
		for i := range v {
			v[i], _ = strconv.ParseFloat(s[i+1], 64)
		}
		if !outside(v[0], v[2]) && !outsideY(v[1], v[3]) {
			t.Errorf("segment %q reaches inside the bleed box", s[0])
		}
	}

	_, rendered = renderPrintFile(t, config, doc, shopTestSettings(comicPrintBleedEighth, false), "-shop")
	data = string(rendered)
	if len(segment.FindAllString(data, -1)) != 0 || strings.Contains(data, "0.25 w") {
		t.Fatal("a shop file without crop marks drew them")
	}
	if !strings.Contains(data, "/TrimBox [9.00 9.00 486.00 747.00]") {
		t.Fatal("the uncropped trim box is wrong")
	}
}

func TestWriteComicPrintPDFRotateAndTestSheet(t *testing.T) {
	config := editTestHome(t)
	doc := printPDFDoc(t)
	s := printTestSettings(comicPrintLayoutSingle, comicPrintDuplexManual)
	s.RotateBacks = true

	backs, rendered := renderPrintFile(t, config, doc, s, "-print-backs")
	if got := strings.Count(string(rendered), "stream\n-1 0 0 -1 612.00 792.00 cm\n"); got != len(backs.Sheets) {
		t.Fatalf("rotated sheet streams = %d, want %d", got, len(backs.Sheets))
	}
	_, fronts := renderPrintFile(t, config, doc, s, "-print-fronts")
	if strings.Contains(string(fronts), "-1 0 0 -1 ") {
		t.Fatal("a front sheet is rotated")
	}

	_, test := renderPrintFile(t, config, doc, s, "-print-test")
	data := string(test)
	for _, want := range []string{"(FRONT) Tj", "(BACK) Tj", "(Top of the sheet) Tj", "/Subtype /Type1 /BaseFont /Helvetica-Bold /Encoding /WinAnsiEncoding", " h f"} {
		if !strings.Contains(data, want) {
			t.Fatalf("the test sheet misses %q", want)
		}
	}
	if got := strings.Count(data, "stream\n-1 0 0 -1 612.00 792.00 cm\n"); got != 1 {
		t.Fatalf("rotated test sheets = %d, want the BACK one", got)
	}
	for _, absent := range []string{"/Subtype /Image", "ComicNeue", "/Subtype /Form"} {
		if strings.Contains(data, absent) {
			t.Fatalf("the test file carries %q", absent)
		}
	}
}

func TestWriteComicPrintPDFHonoursCancellation(t *testing.T) {
	config := editTestHome(t)
	doc := printPDFDoc(t)
	plan, err := planComicPrint(doc, printTestSettings(comicPrintLayoutBooklet, comicPrintDuplexAuto))
	if err != nil {
		t.Fatal(err)
	}
	file := plan.Files[0]
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := writeComicPrintPDF(ctx, config, doc, file, io.Discard, ComicPDFRenderOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled context returned %v", err)
	}
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	err = writeComicPrintPDF(ctx, config, doc, file, io.Discard, ComicPDFRenderOptions{Progress: func(stage string, done, total int) {
		if stage == "images" && done == 1 {
			cancel()
		}
	}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelling after the first image returned %v", err)
	}
	var stages []string
	err = writeComicPrintPDF(context.Background(), config, doc, file, io.Discard, ComicPDFRenderOptions{Progress: func(stage string, done, total int) {
		stages = append(stages, fmt.Sprintf("%s %d/%d", stage, done, total))
	}})
	if err != nil {
		t.Fatal(err)
	}
	if want := "images 1/2,images 2/2,sheets 1/2,sheets 2/2"; strings.Join(stages, ",") != want {
		t.Fatalf("progress = %v, want %s", stages, want)
	}
}
