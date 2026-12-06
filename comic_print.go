package main

import (
	"fmt"
	"math"
	"strings"
)

// Print PDF layouts.
const (
	comicPrintLayoutBooklet = "booklet"
	comicPrintLayoutSingle  = "single"
	comicPrintLayoutShop    = "shop"
)

// Duplex modes.
const (
	comicPrintDuplexAuto   = "auto"
	comicPrintDuplexManual = "manual"
	comicPrintDuplexSingle = "single-sided"
)

// Paper names.
const (
	comicPrintPaperLetter  = "letter"
	comicPrintPaperA4      = "a4"
	comicPrintPaperTabloid = "tabloid"
	comicPrintPaperA3      = "a3"
)

// Fit modes.
const (
	comicPrintFitFit    = "fit"
	comicPrintFitFill   = "fill"
	comicPrintFitActual = "actual"
)

// Bleed choices.
const (
	comicPrintBleedNone     = "none"
	comicPrintBleedEighth   = "eighth-inch"
	comicPrintBleedThreeMM  = "3mm"
	comicPrintDefaultMargin = 0.25
	comicPrintMaxMargin     = 0.5
	comicPrintEighthInchPts = 9.0
	comicPrintThreeMMPoints = 8.504
)

// ComicPrintSettings is the user's choice of print layout and printer setup.
type ComicPrintSettings struct {
	Layout        string  `json:"layout"` // "booklet" | "single" | "shop"
	Duplex        string  `json:"duplex"` // "auto" | "manual" | "single-sided"
	Paper         string  `json:"paper"`  // "letter" | "a4" | "tabloid" | "a3"; "" = region default
	Fit           string  `json:"fit"`    // "fit" | "fill" | "actual"
	MarginInches  float64 `json:"marginInches"`
	ReverseBacks  bool    `json:"reverseBacks,omitempty"`
	RotateBacks   bool    `json:"rotateBacks,omitempty"`
	Bleed         string  `json:"bleed"` // "none" | "eighth-inch" | "3mm"
	CropMarks     bool    `json:"cropMarks"`
	SeparateCover bool    `json:"separateCover,omitempty"`
	// BlankInsideCovers keeps the backs of the covers empty: a blank follows
	// the front cover and precedes the back cover.
	BlankInsideCovers bool `json:"blankInsideCovers,omitempty"`
}

// comicPrintPaperSize returns a paper's portrait size in points.
func comicPrintPaperSize(name string) (w, h float64, ok bool) {
	switch name {
	case comicPrintPaperLetter:
		return 612, 792, true
	case comicPrintPaperA4:
		return 595.28, 841.89, true
	case comicPrintPaperTabloid:
		return 792, 1224, true
	case comicPrintPaperA3:
		return 841.89, 1190.55, true
	}
	return 0, 0, false
}

// comicPrintBleedPoints returns the bleed in points; unknown names are no bleed.
func comicPrintBleedPoints(name string) float64 {
	switch name {
	case comicPrintBleedEighth:
		return comicPrintEighthInchPts
	case comicPrintBleedThreeMM:
		return comicPrintThreeMMPoints
	}
	return 0
}

// comicBleedEdgeTolerance is how close (in normalized page units) a panel
// vertex must sit to the page edge to count as touching it.
const comicBleedEdgeTolerance = 0.005

// comicBleedPage returns a copy of the page whose edge-touching panel
// vertices are pushed out past the trim by the bleed, so art that runs to the
// edge runs past it. Interior vertices and lettering never move.
func comicBleedPage(page ComicPage, pageW, pageH, bleed float64) ComicPage {
	if bleed <= 0 || pageW <= 0 || pageH <= 0 {
		return page
	}
	push := func(v, out float64) float64 {
		switch {
		case math.Abs(v) <= comicBleedEdgeTolerance:
			return -out
		case math.Abs(v-1) <= comicBleedEdgeTolerance:
			return 1 + out
		}
		return v
	}
	panels := make([]ComicPanel, len(page.Panels))
	for i, panel := range page.Panels {
		points := make([]ComicPoint, len(panel.Points))
		for j, p := range panel.Points {
			points[j] = ComicPoint{X: push(p.X, bleed/pageW), Y: push(p.Y, bleed/pageH)}
		}
		panel.Points = points
		panels[i] = panel
	}
	page.Panels = panels
	return page
}

// normalizeComicPrintSettings lowercases, trims and defaults every field and
// refuses unknown values. regionPaper is the caller's regional default paper.
//
// MarginInches: Go cannot tell an explicit 0 from an unset field, so the 0.25"
// default applies only to a fully zero-value struct (empty Layout); once a
// layout is named, 0 is a deliberate zero margin. Out-of-range values clamp to
// [0, 0.5]. Shop ignores duplex, margin, and fit.
func normalizeComicPrintSettings(s ComicPrintSettings, regionPaper string) (ComicPrintSettings, error) {
	clean := func(v string) string { return strings.ToLower(strings.TrimSpace(v)) }
	zeroValue := clean(s.Layout) == ""

	s.Layout = clean(s.Layout)
	if s.Layout == "" {
		s.Layout = comicPrintLayoutBooklet
	}
	switch s.Layout {
	case comicPrintLayoutBooklet, comicPrintLayoutSingle, comicPrintLayoutShop:
	default:
		return s, fmt.Errorf("unknown print layout %q — choose booklet, single, or shop", s.Layout)
	}

	s.Duplex = clean(s.Duplex)
	if s.Duplex == "" {
		s.Duplex = comicPrintDuplexAuto
	}
	switch s.Duplex {
	case comicPrintDuplexAuto, comicPrintDuplexManual, comicPrintDuplexSingle:
	default:
		return s, fmt.Errorf("unknown duplex mode %q — choose auto, manual, or single-sided", s.Duplex)
	}

	s.Paper = clean(s.Paper)
	if s.Paper == "" {
		s.Paper = clean(regionPaper)
		if _, _, ok := comicPrintPaperSize(s.Paper); !ok {
			s.Paper = comicPrintPaperLetter
		}
	}
	if _, _, ok := comicPrintPaperSize(s.Paper); !ok {
		return s, fmt.Errorf("unknown paper %q — choose letter, a4, tabloid, a3", s.Paper)
	}

	s.Fit = clean(s.Fit)
	if s.Fit == "" {
		s.Fit = comicPrintFitFit
	}
	switch s.Fit {
	case comicPrintFitFit, comicPrintFitFill, comicPrintFitActual:
	default:
		return s, fmt.Errorf("unknown fit %q — choose fit, fill, or actual", s.Fit)
	}

	s.Bleed = clean(s.Bleed)
	if s.Bleed == "" {
		s.Bleed = comicPrintBleedEighth
	}
	switch s.Bleed {
	case comicPrintBleedNone, comicPrintBleedEighth, comicPrintBleedThreeMM:
	default:
		return s, fmt.Errorf("unknown bleed %q — choose none, eighth-inch, or 3mm", s.Bleed)
	}

	switch {
	case zeroValue && s.MarginInches == 0:
		s.MarginInches = comicPrintDefaultMargin
	case s.MarginInches < 0:
		s.MarginInches = 0
	case s.MarginInches > comicPrintMaxMargin:
		s.MarginInches = comicPrintMaxMargin
	}

	if s.Layout == comicPrintLayoutBooklet && s.Duplex == comicPrintDuplexSingle {
		return s, fmt.Errorf("a booklet prints on both sides — choose a double-sided printer setting")
	}
	if s.Layout == comicPrintLayoutShop {
		s.Duplex = comicPrintDuplexAuto
		s.MarginInches = 0
		s.Fit = comicPrintFitFit
	}
	// The covers' backs print nothing anyway on one side of the paper, and a
	// separate cover file already leaves its insides blank.
	if s.Duplex == comicPrintDuplexSingle || (s.Layout == comicPrintLayoutShop && s.SeparateCover) {
		s.BlankInsideCovers = false
	}
	return s, nil
}
