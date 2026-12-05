package main

import (
	"math"
	"strings"
	"testing"
)

func TestNormalizeComicPrintSettings(t *testing.T) {
	tests := []struct {
		name    string
		in      ComicPrintSettings
		region  string
		want    ComicPrintSettings
		wantErr string
	}{
		{
			name:   "zero value a4",
			region: "a4",
			want: ComicPrintSettings{Layout: "booklet", Duplex: "auto", Paper: "a4", Fit: "fit",
				MarginInches: 0.25, Bleed: "eighth-inch"},
		},
		{
			name:   "zero value letter region",
			region: "letter",
			want: ComicPrintSettings{Layout: "booklet", Duplex: "auto", Paper: "letter", Fit: "fit",
				MarginInches: 0.25, Bleed: "eighth-inch"},
		},
		{
			name:   "crop marks preserved",
			in:     ComicPrintSettings{CropMarks: true},
			region: "letter",
			want: ComicPrintSettings{Layout: "booklet", Duplex: "auto", Paper: "letter", Fit: "fit",
				MarginInches: 0.25, Bleed: "eighth-inch", CropMarks: true},
		},
		{
			name:    "unknown paper",
			in:      ComicPrintSettings{Paper: "LEGAL"},
			region:  "letter",
			wantErr: "letter, a4, tabloid, a3",
		},
		{
			name:   "negative margin clamps to 0",
			in:     ComicPrintSettings{Layout: "single", MarginInches: -1},
			region: "letter",
			want: ComicPrintSettings{Layout: "single", Duplex: "auto", Paper: "letter", Fit: "fit",
				MarginInches: 0, Bleed: "eighth-inch"},
		},
		{
			name:   "large margin clamps to 0.5",
			in:     ComicPrintSettings{Layout: "single", MarginInches: 2},
			region: "letter",
			want: ComicPrintSettings{Layout: "single", Duplex: "auto", Paper: "letter", Fit: "fit",
				MarginInches: 0.5, Bleed: "eighth-inch"},
		},
		{
			name:    "booklet single-sided",
			in:      ComicPrintSettings{Layout: "booklet", Duplex: "single-sided"},
			region:  "letter",
			wantErr: "a booklet prints on both sides — choose a double-sided printer setting",
		},
		{
			name:   "shop ignores duplex margin fit",
			in:     ComicPrintSettings{Layout: "shop", Duplex: "manual", Fit: "fill", MarginInches: 0.4, Bleed: "3mm"},
			region: "a4",
			want: ComicPrintSettings{Layout: "shop", Duplex: "auto", Paper: "a4", Fit: "fit",
				MarginInches: 0, Bleed: "3mm"},
		},
		{name: "unknown layout", in: ComicPrintSettings{Layout: "poster"}, region: "letter", wantErr: "layout"},
		{name: "unknown fit", in: ComicPrintSettings{Layout: "single", Fit: "stretch"}, region: "letter", wantErr: "fit"},
		{name: "unknown bleed", in: ComicPrintSettings{Bleed: "1in"}, region: "letter", wantErr: "bleed"},
		{name: "unknown duplex", in: ComicPrintSettings{Duplex: "sideways"}, region: "letter", wantErr: "duplex"},
		{
			name:   "mixed case and whitespace",
			in:     ComicPrintSettings{Layout: "  Single ", Duplex: " MANUAL", Paper: " A3 ", Fit: "Fill", Bleed: " 3MM ", MarginInches: 0.1},
			region: "letter",
			want: ComicPrintSettings{Layout: "single", Duplex: "manual", Paper: "a3", Fit: "fill",
				MarginInches: 0.1, Bleed: "3mm"},
		},
		{
			name:   "explicit zero margin kept when layout set",
			in:     ComicPrintSettings{Layout: "single", MarginInches: 0},
			region: "letter",
			want: ComicPrintSettings{Layout: "single", Duplex: "auto", Paper: "letter", Fit: "fit",
				MarginInches: 0, Bleed: "eighth-inch"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := normalizeComicPrintSettings(tt.in, tt.region)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestComicPrintPaperSize(t *testing.T) {
	tests := []struct {
		name string
		w, h float64
	}{
		{"letter", 612, 792}, {"a4", 595.28, 841.89}, {"tabloid", 792, 1224}, {"a3", 841.89, 1190.55},
	}
	for _, tt := range tests {
		w, h, ok := comicPrintPaperSize(tt.name)
		if !ok || math.Abs(w-tt.w) > 0.01 || math.Abs(h-tt.h) > 0.01 {
			t.Errorf("%s = %v x %v ok=%v", tt.name, w, h, ok)
		}
	}
	if _, _, ok := comicPrintPaperSize("legal"); ok {
		t.Error("legal should not be ok")
	}
}

func TestComicPrintBleedPoints(t *testing.T) {
	for name, want := range map[string]float64{"none": 0, "eighth-inch": 9, "3mm": 8.504, "": 0, "bogus": 0} {
		if got := comicPrintBleedPoints(name); math.Abs(got-want) > 0.001 {
			t.Errorf("%q = %v, want %v", name, got, want)
		}
	}
}

func TestComicBleedEdgeVertices(t *testing.T) {
	const pageW, pageH, bleed = 477.0, 738.0, 9.0
	page := ComicPage{Panels: []ComicPanel{
		{ID: "full", Points: []ComicPoint{{0, 0}, {1, 0}, {1, 1}, {0, 1}}},
		{ID: "inner", Points: []ComicPoint{{0.2, 0.2}, {0.8, 0.2}, {0.8, 0.8}, {0.2, 0.8}}},
		{ID: "near", Points: []ComicPoint{{0.004, 0.5}, {0.006, 0.5}, {0.5, 0.996}}},
	}, Texts: []ComicText{{ID: "t", X: 0, Y: 0, Width: 1, Height: 0.1}}}
	got := comicBleedPage(page, pageW, pageH, bleed)
	dx, dy := bleed/pageW, bleed/pageH
	want := []ComicPoint{{-dx, -dy}, {1 + dx, -dy}, {1 + dx, 1 + dy}, {-dx, 1 + dy}}
	for i, p := range got.Panels[0].Points {
		if !near(p.X, want[i].X) || !near(p.Y, want[i].Y) {
			t.Errorf("full vertex %d = %+v, want %+v", i, p, want[i])
		}
	}
	for i, p := range got.Panels[1].Points {
		if p != page.Panels[1].Points[i] {
			t.Errorf("interior vertex %d moved: %+v", i, p)
		}
	}
	pts := got.Panels[2].Points
	if !near(pts[0].X, -dx) || pts[0].Y != 0.5 || pts[1].X != 0.006 || !near(pts[2].Y, 1+dy) {
		t.Errorf("near-edge vertices: %+v", pts)
	}
	if page.Panels[0].Points[0] != (ComicPoint{0, 0}) {
		t.Error("comicBleedPage mutated its input")
	}
	if got.Texts[0] != page.Texts[0] {
		t.Error("lettering moved")
	}

	content := string(comicPageContent(ComicPage{}, ComicStyle{}, &comicLetteringFont{}, nil, pageW, pageH, bleed))
	if !strings.HasPrefix(content, "1 1 1 rg -9.00 -9.00 495.00 756.00 re f") {
		t.Errorf("background does not cover the bleed: %q", content)
	}
}
