package main

// The comic exports: a saved cbc_ revision renders to a multi-page PDF — the
// hand-rolled PDF writer's second tenant, beside the screenplay — and the
// frontend's own SVG rasterization adopts single pages into the conversation
// as image artifacts (AdoptComicPagePNG; the preview IS the export, so the
// browser rasterizes what the editor shows and only the bytes come through).
// The PDF side is Go's because a shareable, printable book deserves vector
// output: panels are polygons as clip paths (`m/l/h W n`), images are
// XObjects (JPEG passthrough via DCTDecode; PNG/GIF decoded to RGB and
// FlateDecode; anything else rides convertImageBytesForModel's basic image
// backend to JPEG, fail-soft to a named refusal), lettering is standard-14
// Helvetica-Bold vector text. The geometry mirrors (placement, wrap, burst,
// tail) restate the frontend model's math in page points — the two must
// agree to the pixel, so each carries its own table tests.

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	_ "image/png"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/wailsapp/wails/v2/pkg/runtime"
	"golang.org/x/image/font/sfnt"
	"golang.org/x/image/webp"

	"atelier/internal/mediasniff"
)

// comicPDFPageWidthPt is the trim width: 6.625in — the standard US comic
// page — in points; each page's height follows its own aspect ratio.
const comicPDFPageWidthPt = 6.625 * 72

// comicPDFPageSize resolves a page's PDF dimensions from its aspect ratio.
func comicPDFPageSize(ratio float64) (float64, float64) {
	return comicPDFPageWidthPt, comicPDFPageWidthPt / ratio
}

// comicPlainOutlineEm is the outline's weight around plain lettering, as a
// share of the font size — the editor's stroke-width on the same text, so a
// title reads over art identically on paper and on the stage. The frontend's
// renderText mirrors the number.
const comicPlainOutlineEm = 0.16

// comicPlacementRect is a placement in page units.
type comicPlacementRect struct {
	x, y, w, h float64
}

// comicImagePlacementRect is the Go mirror of the frontend's
// comicImagePlacement — cover fills the panel's bounding box (× zoom) and
// slides so the focus fraction of the image shows; contain fits and centers.
// Each normalized axis scales by its own page dimension.
func comicImagePlacementRect(points []ComicPoint, imageWidth, imageHeight int, fit string, focusX, focusY, zoom float64, pageWidth, pageHeight float64) comicPlacementRect {
	minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	for _, point := range points {
		minX = math.Min(minX, point.X)
		minY = math.Min(minY, point.Y)
		maxX = math.Max(maxX, point.X)
		maxY = math.Max(maxY, point.Y)
	}
	bw := (maxX - minX) * pageWidth
	bh := (maxY - minY) * pageHeight
	if imageWidth <= 0 {
		imageWidth = 1
	}
	if imageHeight <= 0 {
		imageHeight = 1
	}
	if fit == "contain" {
		scale := math.Min(bw/float64(imageWidth), bh/float64(imageHeight))
		width := float64(imageWidth) * scale
		height := float64(imageHeight) * scale
		return comicPlacementRect{
			x: minX*pageWidth + (bw-width)/2,
			y: minY*pageHeight + (bh-height)/2,
			w: width,
			h: height,
		}
	}
	coverScale := math.Max(bw/float64(imageWidth), bh/float64(imageHeight))
	scale := coverScale * comicClampRange(zoom, comicZoomMin, comicZoomMax, 1)
	width := float64(imageWidth) * scale
	height := float64(imageHeight) * scale
	focus := comicClampRange(focusX, 0, 1, comicFocusDefault)
	focusYClamped := comicClampRange(focusY, 0, 1, comicFocusDefault)
	visibleLeft := focus * math.Max(0, width-bw)
	visibleTop := focusYClamped * math.Max(0, height-bh)
	return comicPlacementRect{x: minX*pageWidth - visibleLeft, y: minY*pageHeight - visibleTop, w: width, h: height}
}

// comicWrapLines mirrors the frontend's comicWrapText: greedy words, the
// 0.6em-per-character advance the wrap assumes, explicit newlines kept, a
// word longer than the box standing alone.
func comicWrapLines(content string, boxWidthPt, fontSizePt float64) []string {
	charWidth := math.Max(1, fontSizePt*0.6)
	maxChars := int(math.Max(4, math.Floor(boxWidthPt/charWidth)))
	lines := []string{}
	for _, paragraph := range strings.Split(content, "\n") {
		words := strings.Fields(paragraph)
		if len(words) == 0 {
			lines = append(lines, "")
			continue
		}
		current := words[0]
		for _, word := range words[1:] {
			if len([]rune(current))+1+len([]rune(word)) <= maxChars {
				current += " " + word
				continue
			}
			lines = append(lines, current)
			current = word
		}
		lines = append(lines, current)
	}
	if len(lines) == 0 {
		lines = append(lines, "")
	}
	return lines
}

// comicSFXPolygon mirrors comicSFXPoints: 12 spikes' worth of alternating
// outer/inner ellipse points around the box.
func comicSFXPolygon(text ComicText) []ComicPoint {
	cx := text.X + text.Width/2
	cy := text.Y + text.Height/2
	rx := text.Width / 2
	ry := text.Height / 2
	const spikes = 12
	points := make([]ComicPoint, 0, spikes*2)
	for i := 0; i < spikes*2; i++ {
		angle := math.Pi*2*float64(i)/(spikes*2) - math.Pi/2
		scale := 1.0
		if i%2 == 1 {
			scale = 0.72
		}
		points = append(points, ComicPoint{X: cx + math.Cos(angle)*rx*scale, Y: cy + math.Sin(angle)*ry*scale})
	}
	return points
}

// comicBalloonTailTriangle mirrors comicBalloonTailBase: the tail's tip plus
// the two bubble-edge base points flanking the direction to it (a quarter
// radian apart).
func comicBalloonTailTriangle(text ComicText) (ComicPoint, ComicPoint, ComicPoint) {
	tip := ComicPoint{X: text.X + text.Width/2, Y: text.Y + text.Height}
	if text.Tail != nil {
		tip = ComicPoint{X: text.Tail.X, Y: text.Tail.Y}
	}
	cx := text.X + text.Width/2
	cy := text.Y + text.Height/2
	rx := text.Width / 2
	ry := text.Height / 2
	if rx <= 0 {
		rx = 1
	}
	if ry <= 0 {
		ry = 1
	}
	angle := math.Atan2((tip.Y-cy)/ry, (tip.X-cx)/rx)
	const spike = 0.125
	pointAt := func(theta float64) ComicPoint {
		return ComicPoint{X: cx + math.Cos(theta)*rx, Y: cy + math.Sin(theta)*ry}
	}
	return tip, pointAt(angle - spike), pointAt(angle + spike)
}

// --- images --------------------------------------------------------------

// comicPDFImage is one embedded page resource: the bytes and the dictionary
// fields the content stream's Do operator needs.
type comicPDFImage struct {
	data           []byte
	filter         string // "/DCTDecode" or "/FlateDecode"
	width, height  int
	colorSpace     string // FlateDecode only
	colorTransform int    // DCTDecode only
}

// comicImageTimeout bounds one image conversion through the basic image
// backend (an HEIC original riding sips) — fail, don't hang the dialog.
const comicImageTimeout = 120 * time.Second

// loadComicPDFImage resolves a ref's file into embeddable form: JPEG passes
// through untouched (DCTDecode), PNG, GIF, and WebP decode in pure Go to RGB
// rows (FlateDecode), and anything else — HEIC, AVIF — rides
// convertImageBytesForModel's basic image backend to JPEG; a ref that
// survives no rung refuses naming convert_image.
func loadComicPDFImage(ctx context.Context, config AppConfig, ref ComicMediaRef) (comicPDFImage, error) {
	data, err := os.ReadFile(ref.Path)
	if err != nil {
		return comicPDFImage{}, fmt.Errorf("reading %s failed: %w", ref.ArtifactID, err)
	}
	if len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 {
		return comicJPEGImage(data)
	}
	if decoded, err := comicDecodedImage(data); err == nil {
		return decoded, nil
	}
	converted, err := convertImageBytesForModel(ctx, config, data, strings.ToLower(filepathExtensionFor(ref)))
	if err == nil && len(converted) >= 3 && converted[0] == 0xff && converted[1] == 0xd8 {
		return comicJPEGImage(converted)
	}
	return comicPDFImage{}, fmt.Errorf("%s could not be embedded — convert it to PNG or JPEG (convert_image) first", ref.ArtifactID)
}

// filepathExtensionFor words a ref's extension for the converter's staging
// input (sips/IM dispatch on it).
func filepathExtensionFor(ref ComicMediaRef) string {
	refPath := ref.Path
	dot := strings.LastIndex(refPath, ".")
	if dot < 0 {
		return ".png"
	}
	return refPath[dot:]
}

// comicJPEGImage passes JPEG bytes through with the dictionary the decoder
// needs: dimensions from the sniffer, the component count off the SOF
// segment deciding the color transform (1-channel grayscale renders wrong
// with the YCbCr transform on).
func comicJPEGImage(data []byte) (comicPDFImage, error) {
	width, height, ok := mediasniff.ImagePixelDimensions(data)
	if !ok {
		return comicPDFImage{}, errors.New("the JPEG's dimensions could not be read")
	}
	colorSpace := "/DeviceRGB"
	transform := 1
	switch components := jpegColorComponents(data); components {
	case 1:
		colorSpace, transform = "/DeviceGray", 0
	case 3:
	default:
		// A CMYK or YCCK JPEG passed through as RGB would print in inverted
		// colors — refuse rather than ship it wrong.
		return comicPDFImage{}, fmt.Errorf("is a %d-component JPEG; convert it to RGB or grayscale (convert_image) first", components)
	}
	return comicPDFImage{data: data, filter: "/DCTDecode", width: int(width), height: int(height), colorSpace: colorSpace, colorTransform: transform}, nil
}

// jpegColorComponents scans the marker segments for the SOFn and returns its
// component count (0 when the scan fails — the caller defaults the
// transform).
func jpegColorComponents(data []byte) int {
	for offset := 2; offset+4 <= len(data); {
		if data[offset] != 0xff {
			offset++
			continue
		}
		marker := data[offset+1]
		if marker == 0xd8 || (0xd0 <= marker && marker <= 0xd7) || marker == 0x01 {
			offset += 2
			continue
		}
		if offset+5 > len(data) {
			return 0
		}
		segmentLen := int(data[offset+2])<<8 | int(data[offset+3])
		if segmentLen < 2 {
			return 0
		}
		if marker >= 0xc0 && marker <= 0xcf && marker != 0xc4 && marker != 0xc8 && marker != 0xcc {
			if offset+10 <= len(data) {
				return int(data[offset+9])
			}
			return 0
		}
		offset += 2 + segmentLen
	}
	return 0
}

// comicDecodedImage decodes a still Go can read in pure Go — PNG and GIF
// (the stdlib decoders, registered via the blank imports) and WebP (the
// x/image decoder) — to top-down RGB rows with alpha composited over white. TOP-DOWN, not flipped: unlike the page's
// y-up coordinate space, a PDF image's sample matrix stores its FIRST row as
// the displayed TOP (the same orientation as PNG/GIF and DCTDecode's JPEG —
// which is exactly why passthrough needs no flip), so flipping here stands
// every decoded panel on its head.
func comicDecodedImage(data []byte) (comicPDFImage, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return comicPDFImage{}, err
	}
	frame, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		if frame, err = webp.Decode(bytes.NewReader(data)); err != nil {
			return comicPDFImage{}, err
		}
	}
	bounds := frame.Bounds()
	rows := make([]byte, bounds.Dy()*bounds.Dx()*3)
	for y := 0; y < bounds.Dy(); y++ {
		destRow := y * bounds.Dx() * 3
		for x := 0; x < bounds.Dx(); x++ {
			c := color.NRGBAModel.Convert(frame.At(bounds.Min.X+x, bounds.Min.Y+y)).(color.NRGBA)
			// Alpha composited over the page's white paper, for real — the
			// raw RGB of a transparent pixel is arbitrary and would smear.
			alpha := uint32(c.A)
			base := destRow + x*3
			rows[base] = uint8((uint32(c.R)*alpha + 255*(255-alpha)) / 255)
			rows[base+1] = uint8((uint32(c.G)*alpha + 255*(255-alpha)) / 255)
			rows[base+2] = uint8((uint32(c.B)*alpha + 255*(255-alpha)) / 255)
		}
	}
	var z bytes.Buffer
	writer := zlib.NewWriter(&z)
	if _, err := writer.Write(rows); err != nil {
		return comicPDFImage{}, err
	}
	if err := writer.Close(); err != nil {
		return comicPDFImage{}, err
	}
	return comicPDFImage{data: z.Bytes(), filter: "/FlateDecode", width: cfg.Width, height: cfg.Height, colorSpace: "/DeviceRGB"}, nil
}

// --- PDF assembly --------------------------------------------------------

// comicPDFBuilder streams objects to a writer as they are produced and
// records each one's byte offset for the xref table — pdfWrite's shape,
// parameterized because a comic's object count varies with its image and
// lettering count. Streaming is what lets a long book render into a file on
// disk with one decoded image in memory at a time. Object numbers can be
// reserved before they are written, so a dictionary can name an object that
// is emitted later (the Pages tree names its pages; the font objects name
// each other).
type comicPDFBuilder struct {
	w       io.Writer
	count   int64
	offsets []int
}

// newComicPDFBuilder writes the file header.
func newComicPDFBuilder(w io.Writer) *comicPDFBuilder {
	b := &comicPDFBuilder{w: w}
	b.write("%PDF-1.4\n")
	return b
}

func (b *comicPDFBuilder) write(data string) {
	n, _ := io.WriteString(b.w, data)
	b.count += int64(n)
}

func (b *comicPDFBuilder) writeBytes(data []byte) {
	n, _ := b.w.Write(data)
	b.count += int64(n)
}

// reserve claims the next object number without writing it.
func (b *comicPDFBuilder) reserve() int {
	b.offsets = append(b.offsets, 0)
	return len(b.offsets)
}

// put writes an object at a reserved number, claiming one when id is 0.
func (b *comicPDFBuilder) put(id int, body string) int {
	if id == 0 {
		id = b.reserve()
	}
	b.offsets[id-1] = int(b.count)
	b.write(fmt.Sprintf("%d 0 obj\n%s\nendobj\n", id, body))
	return id
}

// raw writes a dictionary object, claiming the next number.
func (b *comicPDFBuilder) raw(format string, args ...any) int {
	return b.put(0, fmt.Sprintf(format, args...))
}

// rawAt writes a dictionary object at a reserved number.
func (b *comicPDFBuilder) rawAt(id int, format string, args ...any) {
	b.put(id, fmt.Sprintf(format, args...))
}

// streamAt writes a stream object at a reserved number (claiming one when
// id is 0) and returns its number. extra carries the dictionary entries the
// stream needs beyond /Length, each starting with its own space.
func (b *comicPDFBuilder) streamAt(id int, extra string, payload []byte) int {
	if id == 0 {
		id = b.reserve()
	}
	b.offsets[id-1] = int(b.count)
	b.write(fmt.Sprintf("%d 0 obj\n<< /Length %d%s >>\nstream\n", id, len(payload), extra))
	b.writeBytes(payload)
	b.write("\nendstream\nendobj\n")
	return id
}

// finish writes the cross-reference table and trailer. Every reserved number
// must have been written by then — an unwritten one would hand every parser
// a dangling reference. infoID is the information dictionary's number (0 for
// none).
func (b *comicPDFBuilder) finish(infoID int) error {
	for index, offset := range b.offsets {
		if offset == 0 {
			return fmt.Errorf("the comic's PDF assembly left object %d unwritten", index+1)
		}
	}
	xrefHead := b.count
	b.write(fmt.Sprintf("xref\n0 %d\n", len(b.offsets)+1))
	b.write("0000000000 65535 f \n")
	for _, head := range b.offsets {
		b.write(fmt.Sprintf("%010d 00000 n \n", head))
	}
	info := ""
	if infoID > 0 {
		info = fmt.Sprintf(" /Info %d 0 R", infoID)
	}
	b.write(fmt.Sprintf("trailer\n<< /Size %d /Root 1 0 R%s >>\nstartxref\n%d\n%%%%EOF\n", len(b.offsets)+1, info, xrefHead))
	return nil
}

// comicFlate zlib-compresses bytes for a FlateDecode stream. Writing into a
// bytes.Buffer cannot fail, so neither can this.
func comicFlate(data []byte) []byte {
	var z bytes.Buffer
	writer := zlib.NewWriter(&z)
	_, _ = writer.Write(data)
	_ = writer.Close()
	return z.Bytes()
}

// comicPDFTextString writes a PDF text string: a literal string while the
// text is printable ASCII, UTF-16 with a byte-order mark otherwise — the two
// forms every reader understands.
func comicPDFTextString(value string) string {
	plain := true
	for index := 0; index < len(value); index++ {
		if value[index] < 0x20 || value[index] > 0x7e {
			plain = false
			break
		}
	}
	var b strings.Builder
	if plain {
		b.WriteByte('(')
		for index := 0; index < len(value); index++ {
			if value[index] == '(' || value[index] == ')' || value[index] == '\\' {
				b.WriteByte('\\')
			}
			b.WriteByte(value[index])
		}
		b.WriteByte(')')
		return b.String()
	}
	b.WriteString("<FEFF")
	for _, unit := range utf16.Encode([]rune(value)) {
		fmt.Fprintf(&b, "%04X", unit)
	}
	b.WriteByte('>')
	return b.String()
}

// comicPDFInfoFields is the document information dictionary's body — what a
// reader's title bar, a desktop search, and a bookstore's ingest read.
func comicPDFInfoFields(doc ComicDoc, now time.Time) string {
	publication := comicPublicationFor(doc)
	subject := publication.Subtitle
	if subject == "" {
		subject = publication.Description
	}
	stamp := now.UTC().Format("D:20060102150405Z")
	fields := []string{
		"/Title " + comicPDFTextString(doc.Name),
		"/Author " + comicPDFTextString(publication.Author),
		"/Subject " + comicPDFTextString(subject),
		"/Keywords " + comicPDFTextString(strings.Join(comicCommaList(publication.Keywords), ", ")),
		"/Creator (Atelier)",
		"/Producer " + comicPDFTextString("Atelier "+version),
		"/CreationDate (" + stamp + ")",
		"/ModDate (" + stamp + ")",
	}
	return strings.Join(fields, " ")
}

// comicTextStrokeUnits is the lettering outline's weight, the editor's
// 3-unit stroke at the 1000-unit page scale.
const comicTextStrokeUnits = 3.0

// ComicPDFRenderOptions shapes one render.
type ComicPDFRenderOptions struct {
	// Progress, when set, hears the render advance: "images" once per
	// embedded image, then "pages" once per page.
	Progress func(stage string, done, total int)
}

// renderComicPDF renders the whole book in memory — the convenience for
// callers that want bytes.
func renderComicPDF(ctx context.Context, config AppConfig, doc ComicDoc) ([]byte, error) {
	var buf bytes.Buffer
	if err := writeComicPDF(ctx, config, doc, &buf, ComicPDFRenderOptions{}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// comicUniqueImageRefs walks the pages in order and lists every image ref
// once — the same art in N panels embeds once.
func comicUniqueImageRefs(doc ComicDoc) []ComicMediaRef {
	seen := map[string]bool{}
	refs := []ComicMediaRef{}
	for _, page := range doc.Pages {
		for _, panel := range page.Panels {
			if panel.Image == nil || seen[panel.Image.Ref.ArtifactID] {
				continue
			}
			seen[panel.Image.Ref.ArtifactID] = true
			refs = append(refs, panel.Image.Ref)
		}
	}
	return refs
}

// writeComicPDF lays the whole book out and streams it to w: white pages at
// their own aspect, panels clipped and border-stroked, images cover/contain-
// placed under the clip, lettering in the embedded font. Refuses while any
// referenced file is missing on disk (the composer's render rule) — an
// export that silently dropped art would lie. Images are embedded as they
// are loaded and released at once, so a long book never holds more than one
// decoded image in memory. Between images and between pages the context is
// consulted, so a cancelled export stops where it stands.
func writeComicPDF(ctx context.Context, config AppConfig, doc ComicDoc, w io.Writer, options ComicPDFRenderOptions) error {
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

	builder := newComicPDFBuilder(w)
	// The three header objects are reserved now so the pages can name the
	// Pages tree; each is written once its contents are known.
	const catalogID, pagesID = 1, 2
	builder.reserve()
	builder.reserve()
	infoID := builder.reserve()

	resources, imageIndex, err := comicPDFWriteResources(ctx, config, doc, builder, report)
	if err != nil {
		return err
	}

	// Each page writes its content stream first, then the page dictionary
	// that names it; the Pages tree, written last, lists those numbers.
	kids := make([]int, 0, len(doc.Pages))
	for range doc.Pages {
		kids = append(kids, builder.reserve())
	}
	for pageIndex, page := range doc.Pages {
		if err := ctx.Err(); err != nil {
			return err
		}
		ratio, _ := comicPageAspect(page)
		pageW, pageH := comicPDFPageSize(ratio)
		content := comicPageContent(page, doc.Style, lettering, imageIndex, pageW, pageH, 0)
		contentID := builder.streamAt(0, "", content)
		builder.rawAt(kids[pageIndex], "<< /Type /Page /Parent %d 0 R /MediaBox [0 0 %.2f %.2f] /Resources %s /Contents %d 0 R >>", pagesID, pageW, pageH, resources, contentID)
		report("pages", pageIndex+1, len(doc.Pages))
	}

	kidRefs := make([]string, len(kids))
	for index, kid := range kids {
		kidRefs[index] = fmt.Sprintf("%d 0 R", kid)
	}
	builder.rawAt(pagesID, "<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kidRefs, " "), len(kids))
	builder.rawAt(catalogID, "<< /Type /Catalog /Pages %d 0 R >>", pagesID)
	builder.put(infoID, "<< "+comicPDFInfoFields(doc, time.Now())+" >>")
	return builder.finish(infoID)
}

// comicPDFWriteResources writes what the book's pages draw with — one image
// XObject per unique artifact (the same art in N panels embeds once), then
// the lettering font when any page carries lettering — and returns the
// /Resources dictionary naming them plus each artifact's /ImN position. The
// digital PDF and the print files share it. Images are embedded as they are
// loaded and released at once; the context is consulted between images.
func comicPDFWriteResources(ctx context.Context, config AppConfig, doc ComicDoc, builder *comicPDFBuilder, report func(stage string, done, total int)) (string, map[string]int, error) {
	lettering, err := comicLetteringFontOnce()
	if err != nil {
		return "", nil, err
	}
	images := map[string]int{}     // artifact id → object number
	imageIndex := map[string]int{} // artifact id → resource position (/ImN)
	refs := comicUniqueImageRefs(doc)
	for index, ref := range refs {
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
		loaded, err := loadComicPDFImage(ctx, config, ref)
		if err != nil {
			return "", nil, err
		}
		dict := fmt.Sprintf(" /Type /XObject /Subtype /Image /Width %d /Height %d /BitsPerComponent 8 /Filter %s /ColorSpace %s", loaded.width, loaded.height, loaded.filter, loaded.colorSpace)
		if loaded.filter == "/DCTDecode" {
			dict += fmt.Sprintf(" /ColorTransform %d", loaded.colorTransform)
		}
		images[ref.ArtifactID] = builder.streamAt(0, dict, loaded.data)
		imageIndex[ref.ArtifactID] = index
		report("images", index+1, len(refs))
	}

	hasLettering := false
	for _, page := range doc.Pages {
		if len(page.Texts) > 0 {
			hasLettering = true
			break
		}
	}
	entries := []string{}
	if hasLettering {
		entries = append(entries, fmt.Sprintf("/Font << /F1 %d 0 R >>", lettering.write(builder).type0))
	}
	if len(images) > 0 {
		xobjects := make([]string, 0, len(refs))
		for index, ref := range refs {
			xobjects = append(xobjects, fmt.Sprintf("/Im%d %d 0 R", index, images[ref.ArtifactID]))
		}
		entries = append(entries, fmt.Sprintf("/XObject << %s >>", strings.Join(xobjects, " ")))
	}
	// The enclosing dict is the whole point — /Resources is a DICTIONARY;
	// its entries bare would read /Font as the value and break every parser.
	return "<< " + strings.Join(entries, " ") + " >>", imageIndex, nil
}

// comicPageContent writes one page's drawing (background, panels, lettering)
// with the trim box at (0,0)-(pageW,pageH). With bleed > 0 (print-shop
// files) the background and the panels touching the page edge extend to
// [-bleed, pageW+bleed] × [-bleed, pageH+bleed] (comicBleedPage), each image
// placed from its moved panel; lettering never moves. bleed 0 is the digital
// PDF, byte for byte.
func comicPageContent(page ComicPage, style ComicStyle, lettering *comicLetteringFont, imageIndex map[string]int, pageW, pageH, bleed float64) []byte {
	pageRect := fmt.Sprintf("0 0 %.2f %.2f", pageW, pageH)
	if bleed > 0 {
		page = comicBleedPage(page, pageW, pageH, bleed)
		pageRect = fmt.Sprintf("%.2f %.2f %.2f %.2f", -bleed, -bleed, pageW+2*bleed, pageH+2*bleed)
	}
	var stream bytes.Buffer
	fmt.Fprintf(&stream, "1 1 1 rg %s re f 0 0 0 rg\n", pageRect)

	// Panels: fill, clipped image, then the border stroke OUTSIDE the
	// clip (the editor's stroke centers on the polygon — clipping it
	// would shave half).
	for _, panel := range page.Panels {
		path := comicPolygonPath(panel.Points, pageW, pageH)
		fmt.Fprintf(&stream, "q %s h W n 0.957 0.957 0.941 rg %s re f Q\n", path, pageRect)
		if panel.Image != nil {
			placement := comicImagePlacementRect(panel.Points, panel.Image.Ref.Width, panel.Image.Ref.Height, panel.Image.Fit, panel.Image.FocusX, panel.Image.FocusY, panel.Image.Zoom, pageW, pageH)
			fmt.Fprintf(&stream, "q %s h W n q %.2f 0 0 %.2f %.2f %.2f cm /Im%d Do Q Q\n",
				path, placement.w, placement.h, placement.x, pageH-placement.y-placement.h, imageIndex[panel.Image.Ref.ArtifactID])
		}
		strokeWidth := style.Border * pageW
		fmt.Fprintf(&stream, "%.3f w %s h S\n", strokeWidth, path)
	}

	// Lettering: tail (under), shape, wrapped centered text in the
	// embedded font.
	textStroke := comicTextStrokeUnits * pageW / 1000
	fmt.Fprintf(&stream, "1 j 1 J\n")
	for _, text := range page.Texts {
		bx := text.X * pageW
		byTop := text.Y * pageH
		bw := text.Width * pageW
		bh := text.Height * pageH
		// PDF y-up: the box's TOP edge in pdf space is H - topY; the box
		// spans [H - topY - bh, H - topY].
		byPDF := pageH - byTop - bh
		fontSize := text.Size * pageW * 0.022
		lineHeight := fontSize * 1.15
		lines := comicWrapLines(text.Text, bw*0.82, fontSize)
		if text.Kind == comicTextKindBalloon && text.Tail != nil {
			tip, baseA, baseB := comicBalloonTailTriangle(text)
			fmt.Fprintf(&stream, "1 1 1 rg 0 0 0 RG %.3f w %s B\n", textStroke, comicTrianglePath(tip, baseA, baseB, pageW, pageH))
		}
		switch text.Kind {
		case comicTextKindBalloon:
			fmt.Fprintf(&stream, "0 0 0 RG 1 1 1 rg %.3f w %s B\n", textStroke, comicEllipsePath(bx+bw/2, byPDF+bh/2, bw/2, bh/2))
		case comicTextKindCaption:
			fmt.Fprintf(&stream, "0 0 0 RG 1 1 1 rg %.3f w %.2f %.2f %.2f %.2f re B\n", textStroke, bx, byPDF, bw, bh)
		case comicTextKindSFX:
			var path strings.Builder
			for i, point := range comicSFXPolygon(text) {
				if i == 0 {
					fmt.Fprintf(&path, "%.2f %.2f m ", point.X*pageW, pageH-point.Y*pageH)
				} else {
					fmt.Fprintf(&path, "%.2f %.2f l ", point.X*pageW, pageH-point.Y*pageH)
				}
			}
			fmt.Fprintf(&stream, "0 0 0 RG 1 1 1 rg %.3f w %sh B\n", textStroke, path.String())
		case comicTextKindPlain:
			// No shape: plain lettering is the text alone, its outline
			// drawn under the fill below.
		}
		cx := bx + bw/2
		cyPDF := byPDF + bh/2
		total := float64(len(lines)) * lineHeight
		// The editor centers each line on the em box (SVG's central
		// baseline): the PDF baseline sits half of (ascent plus descent)
		// above that point.
		central := float64(lettering.ascender+lettering.descent) / 2000 * fontSize
		for i, lineText := range lines {
			line := lettering.layout(lineText)
			if len(line.glyphs) == 0 {
				continue
			}
			baseline := cyPDF + total/2 - (float64(i)+0.5)*lineHeight + central
			x := cx - float64(line.advance)*fontSize/2000
			glyphs := comicGlyphString(line.glyphs)
			if text.Kind == comicTextKindPlain {
				// The outline goes down first, wider than the glyph's
				// stems, and the fill drawn after it leaves a white edge
				// standing out — PDF's spelling of the editor's
				// paint-order: stroke. Stroke-only text (render mode 1)
				// inside its own graphics state, so the fill that follows
				// is a plain fill again.
				fmt.Fprintf(&stream, "q 1 1 1 RG %.2f w 1 Tr BT /F1 %.2f Tf 1 0 0 1 %.2f %.2f Tm %s Tj ET Q\n",
					fontSize*comicPlainOutlineEm, fontSize, x, baseline, glyphs)
			}
			fmt.Fprintf(&stream, "BT /F1 %.2f Tf 1 0 0 1 %.2f %.2f Tm %s Tj ET\n", fontSize, x, baseline, glyphs)
		}
	}
	return stream.Bytes()
}

// comicGlyphString renders a line's glyph ids as the Identity-H hex string a
// Tj operator shows: two bytes per glyph, in order.
func comicGlyphString(glyphs []sfnt.GlyphIndex) string {
	var b strings.Builder
	b.WriteByte('<')
	for _, glyph := range glyphs {
		fmt.Fprintf(&b, "%04X", glyph)
	}
	b.WriteByte('>')
	return b.String()
}

// comicPolygonPath renders the polygon path operators in PDF space (y-up).
func comicPolygonPath(points []ComicPoint, pageW, pageH float64) string {
	var b strings.Builder
	for i, point := range points {
		operator := "l"
		if i == 0 {
			operator = "m"
		}
		fmt.Fprintf(&b, "%.2f %.2f %s ", point.X*pageW, pageH-point.Y*pageH, operator)
	}
	return b.String()
}

// comicTrianglePath renders the closed tail triangle.
func comicTrianglePath(a, b, c ComicPoint, pageW, pageH float64) string {
	return fmt.Sprintf("%.2f %.2f m %.2f %.2f l %.2f %.2f l h ", a.X*pageW, pageH-a.Y*pageH, b.X*pageW, pageH-b.Y*pageH, c.X*pageW, pageH-c.Y*pageH)
}

// comicEllipsePath renders an axis-aligned ellipse as four Bézier arcs with
// the circle's kappa handle ratio.
func comicEllipsePath(cx, cy, rx, ry float64) string {
	const kappa = 0.5522847498
	kx := rx * kappa
	ky := ry * kappa
	return fmt.Sprintf(
		"%.2f %.2f m %.2f %.2f %.2f %.2f %.2f %.2f c %.2f %.2f %.2f %.2f %.2f %.2f c %.2f %.2f %.2f %.2f %.2f %.2f c %.2f %.2f %.2f %.2f %.2f %.2f c ",
		cx+rx, cy,
		cx+rx, cy+ky, cx+kx, cy+ry, cx, cy+ry,
		cx-kx, cy+ry, cx-rx, cy+ky, cx-rx, cy,
		cx-rx, cy-ky, cx-kx, cy-ry, cx, cy-ry,
		cx+kx, cy-ry, cx+rx, cy-ky, cx+rx, cy,
	)
}

// --- bindings ------------------------------------------------------------

// AdoptComicPagePNGRequest carries one frontend-rasterized page: the PNG
// bytes (base64 — the Wails IPC bridge carries strings), the exporting
// conversation, and the revision the export pinned (provenance for the turn).
type AdoptComicPagePNGRequest struct {
	ConversationID     string `json:"conversationId"`
	Name               string `json:"name,omitempty"`
	RevisionArtifactID string `json:"revisionArtifactId,omitempty"`
	PageLabel          string `json:"pageLabel"`
	PNGBase64          string `json:"pngBase64"`
}

// AdoptComicPagePNGResult names what the adoption produced: the artifact's
// identity (the reply chip and the assets panel read it) and its hydrated
// URL — the Edits panel's Download rides it.
type AdoptComicPagePNGResult struct {
	ArtifactID string `json:"artifactId"`
	URL        string `json:"url"`
}

// AdoptComicPagePNG writes the rasterized page into the conversation as a
// fresh img_ artifact plus an assistant turn linking the export to its
// revision — the composition-export adoption shape (this copy generated
// nothing, so no model attribution rides the artifact). Refused while the
// conversation streams, like every sanctioned write.
func (a *App) AdoptComicPagePNG(req AdoptComicPagePNGRequest) (AdoptComicPagePNGResult, error) {
	conversationID := strings.TrimSpace(req.ConversationID)
	if conversationID == "" {
		return AdoptComicPagePNGResult{}, errors.New("adopting a comic page requires a conversation id")
	}
	pngBytes, err := base64.StdEncoding.DecodeString(req.PNGBase64)
	if err != nil || len(pngBytes) == 0 {
		return AdoptComicPagePNGResult{}, errors.New("the page's PNG bytes could not be decoded")
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(pngBytes))
	if err != nil {
		return AdoptComicPagePNGResult{}, fmt.Errorf("the page's PNG could not be read: %w", err)
	}
	a.streamsMu.Lock()
	for _, active := range a.streamConversations {
		if active == conversationID {
			a.streamsMu.Unlock()
			return AdoptComicPagePNGResult{}, errors.New("the conversation is still streaming — wait for the turn to finish before exporting")
		}
	}
	a.streamsMu.Unlock()

	config, err := loadReadyConfig()
	if err != nil {
		return AdoptComicPagePNGResult{}, err
	}
	store := newHistoryStore(config.Storage)
	loaded, err := store.loadForAppend(conversationID, "chat", "a chat", config.Tools.Filesystem.Root)
	if err != nil {
		return AdoptComicPagePNGResult{}, err
	}
	contents, err := writeChatImageArtifacts(loaded.ArtifactsDir, ImageGenerateRequest{Width: cfg.Width, Height: cfg.Height}, []string{"data:image/png;base64," + req.PNGBase64})
	if err != nil || len(contents) == 0 {
		if err == nil {
			err = errors.New("the page could not be copied into the conversation")
		}
		return AdoptComicPagePNGResult{}, err
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = comicDefaultName
	}
	summary := fmt.Sprintf("Exported comic “%s” · page %s as an image artifact", name, strings.TrimSpace(req.PageLabel))
	nowText := time.Now().Format(time.RFC3339)
	turn := HistoryTurn{
		SchemaVersion:  1,
		ID:             fmt.Sprintf("turn_%06d", loaded.NextTurnNumber),
		ConversationID: conversationID,
		CreatedAt:      nowText,
		Kind:           "chat",
		Role:           "assistant",
		Content:        append([]HistoryContent{{Type: "text", Text: summary}}, contents...),
		ProviderResponse: map[string]any{
			"comicExport": map[string]any{
				"artifactId":         contents[0].ArtifactID,
				"revisionArtifactId": strings.TrimSpace(req.RevisionArtifactID),
				"kind":               "png",
				"backend":            "svg",
				"page":               strings.TrimSpace(req.PageLabel),
			},
		},
	}
	loaded.Conversation.UpdatedAt = nowText
	loaded.Conversation.Stats.TurnCount++
	loaded.Conversation.Stats.ArtifactCount += len(contents)
	if err := store.writeConversation(loaded.Path, loaded.Conversation); err != nil {
		return AdoptComicPagePNGResult{}, err
	}
	if err := store.writeTurn(loaded.TurnsDir, turn); err != nil {
		return AdoptComicPagePNGResult{}, err
	}
	absArtifactsDir, err := filepath.Abs(loaded.ArtifactsDir)
	if err != nil {
		absArtifactsDir = loaded.ArtifactsDir
	}
	return AdoptComicPagePNGResult{
		ArtifactID: contents[0].ArtifactID,
		URL:        artifactPrefix + filepath.Join(absArtifactsDir, filepath.Base(contents[0].Path)),
	}, nil
}

// SaveComicPDF copies an exported comic PDF to a user-chosen location — the
// Edits panel's Download for an export whose save dialog already filed it
// once (re-file it without re-rendering). The bytes must be a PDF.
func (a *App) SaveComicPDF(req SaveTranscriptRequest) (string, error) {
	sourcePath := strings.TrimSpace(req.Path)
	sourcePath = strings.TrimPrefix(sourcePath, artifactPrefix)
	if sourcePath == "" {
		return "", errors.New("pdf path is empty")
	}
	data, err := os.ReadFile(sourcePath)
	if err != nil {
		return "", err
	}
	if !bytes.HasPrefix(data, []byte("%PDF")) {
		return "", errors.New("the file is not a PDF")
	}
	return a.saveArtifactDialog(data, req.SuggestedName, "atelier-comic", ".pdf", "Save comic PDF", []runtime.FileFilter{
		{DisplayName: "PDF Files", Pattern: "*.pdf"},
		{DisplayName: "All Files", Pattern: "*.*"},
	})
}

// loadComicRevision reads and validates a saved comic artifact from a
// conversation. Shared by the quick PDF export and the publishing export job.
func loadComicRevision(config AppConfig, conversationID, artifactID string) (ComicDoc, error) {
	content, _, err := resolveComicContent(config.Storage, strings.TrimSpace(conversationID), strings.TrimSpace(artifactID))
	if err != nil {
		return ComicDoc{}, err
	}
	path, err := contentArtifactPath(config.Storage, strings.TrimSpace(conversationID), *content)
	if err != nil {
		return ComicDoc{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ComicDoc{}, fmt.Errorf("reading the comic artifact failed: %w", err)
	}
	return parseComicDoc(data)
}

// ExportComicPDF renders a SAVED comic revision to PDF and opens the save
// dialog — the composer's pinned-revision rule: the editor's Save & export
// writes the revision first, so what the user approved is what renders.
func (a *App) ExportComicPDF(conversationID, artifactID string) (string, error) {
	config, err := loadReadyConfig()
	if err != nil {
		return "", err
	}
	doc, err := loadComicRevision(config, conversationID, artifactID)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), comicImageTimeout)
	defer cancel()
	rendered, err := renderComicPDF(ctx, config, doc)
	if err != nil {
		return "", err
	}
	suggested := strings.TrimSpace(doc.Name)
	if suggested == "" {
		suggested = "comic"
	}
	return a.saveArtifactDialog(rendered, suggested+".pdf", "atelier-comic", ".pdf", "Export comic", []runtime.FileFilter{
		{DisplayName: "PDF Files", Pattern: "*.pdf"},
		{DisplayName: "All Files", Pattern: "*.*"},
	})
}
