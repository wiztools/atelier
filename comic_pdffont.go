package main

// The comic PDF's lettering font: one bundled open-licence typeface,
// embedded into every export and shared with the editor, so a balloon reads
// the same in the app and on paper. Before this the PDF drew lettering with
// the standard-14 Helvetica under a Latin-1 encoding — a font no viewer is
// required to have, one print providers reject outright, and one that could
// not spell anything outside Latin-1 at all.
//
// The embedding is the PDF "identity" scheme: a Type0 font whose encoding is
// Identity-H, so a character's code in the content stream IS its glyph index
// in the font, and a CIDFontType2 descendant carrying the TrueType program
// as FontFile2. Any character the font has a glyph for can be drawn; a
// ToUnicode CMap maps each glyph back to its character so text stays
// selectable and searchable. Characters the font lacks (CJK lettering, for
// one) are reported by comicLetteringGaps rather than dropped in silence —
// the editor's own font stack falls back to a system face for them, which a
// single embedded font cannot do.

import (
	_ "embed"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"unicode/utf16"

	"golang.org/x/image/font"
	"golang.org/x/image/font/sfnt"
	"golang.org/x/image/math/fixed"
)

// comicLetteringFontTTF is Comic Neue Bold (Craig Rozynski; SIL Open Font
// License 1.1, frontend/src/assets/fonts/ComicNeue-OFL.txt). The same file
// is the editor's web font, so there is one source of lettering truth.
//
//go:embed frontend/src/assets/fonts/ComicNeue-Bold.ttf
var comicLetteringFontTTF []byte

// comicLetteringFontName is the font's PostScript name — the /BaseFont every
// PDF font dictionary names.
const comicLetteringFontName = "ComicNeue-Bold"

// comicLetteringFont is the parsed, embeddable typeface.
type comicLetteringFont struct {
	raw        []byte
	font       *sfnt.Font
	unitsPerEm sfnt.Units
	// ascender and descent are the font's vertical metrics in thousandths of
	// an em: how far the line rises above, and hangs below, the baseline.
	// Both are positive distances, the way the parser reports them; the PDF
	// descriptor's /Descent wants the below-baseline one negated.
	ascender  int
	descent   int
	capHeight int
	// widths is every glyph's advance in thousandths of an em, indexed by
	// glyph id — the /W array.
	widths []int
	// unicode is each glyph's character, for the ToUnicode CMap: the first
	// rune (lowest) that maps to the glyph.
	unicode map[sfnt.GlyphIndex]rune
	mu      sync.Mutex
	buf     sfnt.Buffer
}

var comicLetteringFontOnce = sync.OnceValues(loadComicLetteringFont)

func loadComicLetteringFont() (*comicLetteringFont, error) {
	parsed, err := sfnt.Parse(comicLetteringFontTTF)
	if err != nil {
		return nil, fmt.Errorf("the bundled lettering font could not be read: %w", err)
	}
	loaded := &comicLetteringFont{
		raw:        comicLetteringFontTTF,
		font:       parsed,
		unitsPerEm: parsed.UnitsPerEm(),
		unicode:    map[sfnt.GlyphIndex]rune{},
	}
	// Metrics and advances are taken at 1000 pixels per em, so every value
	// arrives already in thousandths of an em.
	const thousandthPEM = 1000
	metrics, err := parsed.Metrics(&loaded.buf, fixed.I(thousandthPEM), font.HintingNone)
	if err != nil {
		return nil, fmt.Errorf("the bundled lettering font has no metrics: %w", err)
	}
	loaded.ascender = emThousandths(metrics.Ascent)
	loaded.descent = emThousandths(metrics.Descent)
	if height := emThousandths(metrics.CapHeight); height > 0 {
		loaded.capHeight = height
	} else {
		loaded.capHeight = loaded.ascender
	}
	count := parsed.NumGlyphs()
	loaded.widths = make([]int, count)
	for glyph := 0; glyph < count; glyph++ {
		advance, err := parsed.GlyphAdvance(&loaded.buf, sfnt.GlyphIndex(glyph), fixed.I(thousandthPEM), font.HintingNone)
		if err != nil {
			return nil, fmt.Errorf("the bundled lettering font's glyph %d has no advance: %w", glyph, err)
		}
		loaded.widths[glyph] = emThousandths(advance)
	}
	// The reverse map covers the Basic Multilingual Plane — the plane the
	// bundled face is drawn from. Glyph 0 (.notdef) stays unmapped.
	for r := rune(0); r <= 0xFFFF; r++ {
		if r >= 0xD800 && r <= 0xDFFF {
			continue // surrogates are not characters
		}
		glyph, err := parsed.GlyphIndex(&loaded.buf, r)
		if err != nil || glyph == 0 {
			continue
		}
		if _, seen := loaded.unicode[glyph]; !seen {
			loaded.unicode[glyph] = r
		}
	}
	return loaded, nil
}

// emThousandths converts a 26.6 fixed value taken at 1000 ppem to thousandths
// of an em.
func emThousandths(value fixed.Int26_6) int {
	return int(math.Round(float64(value) / 64))
}

// comicLetteringGlyph is one character's place in the font.
type comicLetteringGlyph struct {
	id      sfnt.GlyphIndex
	advance int // thousandths of an em
}

// glyph resolves a character. ok is false when the font has no glyph for it.
func (f *comicLetteringFont) glyph(r rune) (comicLetteringGlyph, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	index, err := f.font.GlyphIndex(&f.buf, r)
	if err != nil || index == 0 || int(index) >= len(f.widths) {
		return comicLetteringGlyph{}, false
	}
	return comicLetteringGlyph{id: index, advance: f.widths[index]}, true
}

// line is a string resolved to glyph ids, with the line's full advance in
// thousandths of an em.
type comicLetteringLine struct {
	glyphs  []sfnt.GlyphIndex
	advance int
	missing map[rune]int
}

// layout resolves one line of lettering: glyph ids in order, the line's
// advance, and the characters the font could not draw (empty when all fit).
func (f *comicLetteringFont) layout(text string) comicLetteringLine {
	line := comicLetteringLine{glyphs: make([]sfnt.GlyphIndex, 0, len(text))}
	for _, r := range text {
		glyph, ok := f.glyph(r)
		if !ok {
			if line.missing == nil {
				line.missing = map[rune]int{}
			}
			line.missing[r]++
			continue
		}
		line.glyphs = append(line.glyphs, glyph.id)
		line.advance += glyph.advance
	}
	return line
}

// comicLetteringGaps lists the characters in the book's lettering that the
// bundled font cannot draw, each with how often it occurs — the export's
// warning that they print blank in the PDF. nil when every character fits.
func comicLetteringGaps(doc ComicDoc) map[rune]int {
	loaded, err := comicLetteringFontOnce()
	if err != nil {
		return nil
	}
	gaps := map[rune]int{}
	for _, page := range doc.Pages {
		for _, text := range page.Texts {
			for _, r := range text.Text {
				if _, ok := loaded.glyph(r); !ok && r != '\n' {
					gaps[r]++
				}
			}
		}
	}
	if len(gaps) == 0 {
		return nil
	}
	return gaps
}

// comicLetteringGapWarning words the gap report for the export's notices.
func comicLetteringGapWarning(gaps map[rune]int) string {
	runes := make([]rune, 0, len(gaps))
	for r := range gaps {
		runes = append(runes, r)
	}
	sort.Slice(runes, func(i, j int) bool { return runes[i] < runes[j] })
	total := 0
	for _, count := range gaps {
		total += count
	}
	shown := []string{}
	for index, r := range runes {
		if index == 12 {
			shown = append(shown, "…")
			break
		}
		shown = append(shown, fmt.Sprintf("%q", string(r)))
	}
	return fmt.Sprintf("The lettering has %d characters the bundled font cannot draw (%s); they print blank in the PDF", total, strings.Join(shown, ", "))
}

// --- PDF objects ----------------------------------------------------------

// objects holds the object numbers of one document's embedded font.
type comicPDFLetteringObjects struct {
	type0, descendant, descriptor, file, toUnicode int
}

// write emits the five objects a Type0 TrueType font needs and returns their
// numbers. A document with no lettering never calls it.
func (f *comicLetteringFont) write(b *comicPDFBuilder) comicPDFLetteringObjects {
	objects := comicPDFLetteringObjects{
		type0:      b.reserve(),
		descendant: b.reserve(),
		descriptor: b.reserve(),
		file:       b.reserve(),
		toUnicode:  b.reserve(),
	}
	b.streamAt(objects.file, fmt.Sprintf("/Filter /FlateDecode /Length1 %d", len(f.raw)), comicFlate(f.raw))
	boxMinX, boxMinY, boxMaxX, boxMaxY := f.boundingBox()
	b.rawAt(objects.descriptor, "<< /Type /FontDescriptor /FontName /%s /Flags 4 /FontBBox [%d %d %d %d] /ItalicAngle 0 /Ascent %d /Descent -%d /CapHeight %d /StemV 80 /MissingWidth 0 /FontFile2 %d 0 R >>",
		comicLetteringFontName, boxMinX, boxMinY, boxMaxX, boxMaxY, f.ascender, f.descent, f.capHeight, objects.file)
	b.rawAt(objects.descendant, "<< /Type /Font /Subtype /CIDFontType2 /BaseFont /%s /CIDSystemInfo << /Registry (Adobe) /Ordering (Identity) /Supplement 0 >> /FontDescriptor %d 0 R /DW 1000 /W [ 0 [%s] ] /CIDToGIDMap /Identity >>",
		comicLetteringFontName, objects.descriptor, f.widthArray())
	b.streamAt(objects.toUnicode, "", f.toUnicodeCMap())
	b.rawAt(objects.type0, "<< /Type /Font /Subtype /Type0 /BaseFont /%s /Encoding /Identity-H /DescendantFonts [%d 0 R] /ToUnicode %d 0 R >>",
		comicLetteringFontName, objects.descendant, objects.toUnicode)
	return objects
}

// boundingBox is the font's /FontBBox: the outline bounds scaled to
// thousandths of an em.
func (f *comicLetteringFont) boundingBox() (int, int, int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	bounds, err := f.font.Bounds(&f.buf, fixed.I(1000), font.HintingNone)
	if err != nil {
		return -200, -f.descent, 1100, f.ascender
	}
	return emThousandths(bounds.Min.X), emThousandths(bounds.Min.Y), emThousandths(bounds.Max.X), emThousandths(bounds.Max.Y)
}

// widthArray is the /W array's body: every glyph's advance, in glyph order
// from CID 0.
func (f *comicLetteringFont) widthArray() string {
	parts := make([]string, len(f.widths))
	for glyph, width := range f.widths {
		parts[glyph] = fmt.Sprint(width)
	}
	return strings.Join(parts, " ")
}

// toUnicodeCMap maps every glyph back to its character, so the lettering
// stays selectable and searchable in a PDF reader.
func (f *comicLetteringFont) toUnicodeCMap() []byte {
	glyphs := make([]int, 0, len(f.unicode))
	for glyph := range f.unicode {
		glyphs = append(glyphs, int(glyph))
	}
	sort.Ints(glyphs)
	var b strings.Builder
	b.WriteString("/CIDInit /ProcSet findresource begin\n12 dict begin\nbegincmap\n")
	b.WriteString("/CIDSystemInfo << /Registry (Adobe) /Ordering (UCS) /Supplement 0 >> def\n")
	b.WriteString("/CMapName /Adobe-Identity-UCS def\n/CMapType 2 def\n")
	b.WriteString("1 begincodespacerange\n<0000> <FFFF>\nendcodespacerange\n")
	// bfchar blocks hold at most 100 entries apiece.
	const blockSize = 100
	for start := 0; start < len(glyphs); start += blockSize {
		end := min(start+blockSize, len(glyphs))
		fmt.Fprintf(&b, "%d beginbfchar\n", end-start)
		for _, glyph := range glyphs[start:end] {
			units := utf16.Encode([]rune{f.unicode[sfnt.GlyphIndex(glyph)]})
			hex := make([]string, len(units))
			for index, unit := range units {
				hex[index] = fmt.Sprintf("%04X", unit)
			}
			fmt.Fprintf(&b, "<%04X> <%s>\n", glyph, strings.Join(hex, ""))
		}
		b.WriteString("endbfchar\n")
	}
	b.WriteString("endcmap\nCMapName currentdict /CMap defineresource pop\nend\nend\n")
	return []byte(b.String())
}
