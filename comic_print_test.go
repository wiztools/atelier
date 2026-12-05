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
