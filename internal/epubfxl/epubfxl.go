// Package epubfxl writes and checks fixed-layout EPUB 3 publications in the
// digital-comic shape: one pre-paginated XHTML page per spine item, each a
// single full-page image. It depends on nothing in main — the caller brings
// the metadata, the page images, and the reading direction, and receives a
// container that follows EPUB 3.3's fixed-layout and Open Container rules.
// The package document also carries the fixed-layout tags Amazon's Kindle
// guidelines require of a graphic novel — book-type, original-resolution, and
// primary-writing-mode — which no EPUB rule produces and Amazon's converter
// infers only in part. It also states two things Kobo's guidelines read: a
// rendition:spread value, and the EPUB 2 cover tag naming the cover image.
//
// A page is not only an image. Each carries its semantics — where it sits in
// the book (front matter, the body, back matter), read by reading systems off
// the body's epub:type and the landmarks navigation — and, when the caller
// brings it, the lettering the page shows as a transcript appended to the
// image's text alternative, so a screen reader voices the words a reader who
// cannot see the page would otherwise miss.
//
// The writer is deliberately hand-rolled, like the app's PDF writers: an
// EPUB is a ZIP of a handful of small XML documents, and the format's whole
// difficulty is conformance detail, not machinery. Check verifies everything
// about the container that can be verified without EPUBCheck (entry order
// and storage, manifest and spine closure, required metadata, per-page
// viewports, the navigation document's links and semantics); EPUBCheck
// remains the conformance oracle.
package epubfxl

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"atelier/internal/zipraw"
)

// MimeType is the EPUB container's media type — and the whole content of the
// mimetype file, which must be the container's first, uncompressed entry.
const MimeType = "application/epub+zip"

// The container's fixed entries. Everything lives under OEBPS/ except the
// mimetype file and META-INF/, the two the container format reserves.
const (
	MimeTypeEntry  = "mimetype"
	ContainerEntry = "META-INF/container.xml"
	PackageEntry   = "OEBPS/package.opf"
	NavEntry       = "OEBPS/nav.xhtml"
	CSSEntry       = "OEBPS/page.css"

	mediaTypePackage = "application/oebps-package+xml"
	mediaTypeXHTML   = "application/xhtml+xml"
	mediaTypeCSS     = "text/css"
	mediaTypeJPEG    = "image/jpeg"
	mediaTypePNG     = "image/png"
)

// Metadata is the publication metadata the package document carries. The
// book's title is Title; Identifier is the dc:identifier the package's
// unique-identifier attribute points at (a URN such as "urn:uuid:…").
// Everything optional is simply omitted from the package when empty.
//
// Authors and Illustrators carry one name each: EPUB credits several people
// as several elements, so a book written by two people is two entries, never
// one joined string ("Ada Lovelace, Grace Hopper" would be a single author
// with a comma in the name — the way every reading system would list the
// book). The caller splits whatever combined credit it holds.
type Metadata struct {
	Identifier       string
	ISBN             string // written as a second identifier, urn:isbn:<digits>
	Title            string
	Subtitle         string
	Language         string   // BCP 47 language tag
	Authors          []string // one dc:creator each, role "aut"
	Illustrators     []string // one dc:contributor each, role "ill"
	Publisher        string
	Description      string
	Copyright        string // dc:rights
	PublicationDate  string // a year, a year and month, or a full date
	Series           string
	SeriesNumber     string    // an integer position within the series
	Keywords         []string  // dc:subject
	Modified         time.Time // dcterms:modified, and every entry's timestamp
	ReadingDirection string    // "ltr" or "rtl"; empty reads ltr
}

// Image is one page's raster, already encoded — the writer never re-encodes.
type Image struct {
	Data      []byte
	MediaType string // image/jpeg or image/png
	Width     int
	Height    int
}

// TranscriptPart is one labelled group of a page's lettering as the book
// wrote it — its speech, its captions, its sound effects — for a reader who
// cannot see the page. It is the caller's own content, read off what was
// lettered, never a description of the art: Label names the group in a
// screen reader's ear ("Speech") and Lines are its elements in reading
// order.
type TranscriptPart struct {
	Label string
	Lines []string
}

// Page is one spine item: the image and the navigation text around it.
type Page struct {
	// Label is the table-of-contents entry ("Cover", "Page 3").
	Label string
	// Number is the page-list entry — the printed page number a reading
	// system shows in its page navigator. Empty leaves the page out of the
	// page list (covers carry no page number).
	Number string
	// Alt is the image's text alternative: what the page shows, for a
	// reader who cannot see it. Empty falls back to the label, so the image
	// always announces something.
	Alt string
	// Transcript is the page's lettering as written, voiced after Alt (see
	// altText). It never stands in for a description: pagesDescribed reads
	// Alt alone, so a book whose pages carry only transcripts makes no
	// accessibility claim.
	Transcript []TranscriptPart
	// Semantics is the page's place in the book as EPUB structural
	// semantics — the epub:type tokens of its body, like "frontmatter
	// titlepage" or "bodymatter". Empty declares none. Every token must be
	// one of semantics.
	Semantics string
	// Landmark is the epub:type of the landmarks navigation's entry pointing
	// at the page — "titlepage", "bodymatter", "backmatter". Empty lists
	// none. The navigation carries at most one entry per type: a page naming
	// a type an earlier page already took is left out.
	Landmark string
	// LandmarkText is that entry's human-readable text; empty falls back to
	// the page's label.
	LandmarkText string
	Image        Image
}

// semantics is the EPUB Structural Semantics Vocabulary this writer draws
// on: the three partitions of a book, the cover, and the front-matter pages a
// comic's publishing pages are. The terms are spelled as the vocabulary
// defines them (titlepage and copyright-page are its own spellings). The
// writer refuses any other token up front and Check holds a container's
// epub:type attributes to the same list, so a term the vocabulary does not
// define fails here rather than at a reading system.
var semantics = []string{"frontmatter", "bodymatter", "backmatter", "cover", "titlepage", "copyright-page", "dedication"}

// isSemantics reports whether every whitespace-separated token of value is a
// known term (an empty value is vacuously known).
func isSemantics(value string) bool {
	for _, token := range strings.Fields(value) {
		if !slices.Contains(semantics, token) {
			return false
		}
	}
	return true
}

// Book is a whole publication: its metadata, its pages in reading order, and
// whether the first page is the cover (the manifest's cover-image property,
// the legacy cover tag Kobo reads, and the landmarks' cover).
type Book struct {
	Metadata Metadata
	Pages    []Page
	Cover    bool
}

// Bytes assembles the publication in memory — Write for callers that want a
// buffer.
func Bytes(book Book) ([]byte, error) {
	var buf bytes.Buffer
	if err := Write(&buf, book); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Write assembles the publication and streams it to w. The mimetype entry
// goes first, stored, with no extra field — the three rules a reading system
// checks before it opens anything else.
func Write(w io.Writer, book Book) error {
	entries, err := book.entries()
	if err != nil {
		return err
	}
	files := make([]zipraw.Entry, len(entries))
	for index, entry := range entries {
		files[index] = zipraw.Entry{Name: entry.name, Data: entry.data, Deflate: entry.compress}
	}
	return zipraw.Write(w, files, book.Metadata.Modified)
}

// entry is one container file before encoding.
type entry struct {
	name     string
	data     []byte
	compress bool // text entries deflate; images are already compressed
}

// entries builds every file of the container in writing order.
func (book Book) entries() ([]entry, error) {
	metadata, err := book.normalized()
	if err != nil {
		return nil, err
	}
	book.Metadata = metadata
	entries := []entry{
		{name: MimeTypeEntry, data: []byte(MimeType)},
		{name: ContainerEntry, data: containerXML(), compress: true},
		{name: PackageEntry, data: book.packageOPF(), compress: true},
		{name: NavEntry, data: book.navXHTML(), compress: true},
		{name: CSSEntry, data: []byte(pageCSS), compress: true},
	}
	for index, page := range book.Pages {
		entries = append(entries,
			entry{name: pageFile(index), data: book.pageXHTML(index, page), compress: true},
			entry{name: imageFile(index, page.Image.MediaType), data: page.Image.Data},
		)
	}
	return entries, nil
}

// normalized trims the metadata and fills the one default — reading
// direction reads left-to-right unless the book says otherwise — and refuses
// what an EPUB cannot be built without.
func (book Book) normalized() (Metadata, error) {
	metadata := book.Metadata
	for _, field := range []*string{
		&metadata.Identifier, &metadata.ISBN, &metadata.Title, &metadata.Subtitle, &metadata.Language,
		&metadata.Publisher, &metadata.Description,
		&metadata.Copyright, &metadata.PublicationDate, &metadata.Series, &metadata.SeriesNumber,
		&metadata.ReadingDirection,
	} {
		*field = strings.TrimSpace(*field)
	}
	metadata.Authors = trimmedNames(metadata.Authors)
	metadata.Illustrators = trimmedNames(metadata.Illustrators)
	switch {
	case metadata.Identifier == "":
		return metadata, errors.New("the EPUB needs an identifier (a urn:uuid: or urn:isbn: value)")
	case metadata.Title == "":
		return metadata, errors.New("the EPUB needs a title")
	case metadata.Language == "":
		return metadata, errors.New("the EPUB needs a language")
	case !strings.Contains(metadata.Identifier, ":"):
		return metadata, fmt.Errorf("identifier %q is not a URN", metadata.Identifier)
	case metadata.ReadingDirection == "":
		metadata.ReadingDirection = "ltr"
	case metadata.ReadingDirection != "ltr" && metadata.ReadingDirection != "rtl":
		return metadata, fmt.Errorf("reading direction must be ltr or rtl, got %q", metadata.ReadingDirection)
	}
	if metadata.Modified.IsZero() {
		return metadata, errors.New("the EPUB needs a modification time")
	}
	if len(book.Pages) == 0 {
		return metadata, errors.New("the EPUB needs at least one page")
	}
	for index, page := range book.Pages {
		switch page.Image.MediaType {
		case mediaTypeJPEG, mediaTypePNG:
		default:
			return metadata, fmt.Errorf("page %d's image is %q; an EPUB page image is a JPEG or PNG", index+1, page.Image.MediaType)
		}
		if len(page.Image.Data) == 0 || page.Image.Width <= 0 || page.Image.Height <= 0 {
			return metadata, fmt.Errorf("page %d's image is empty or unmeasured", index+1)
		}
		if page.Landmark != "" && !slices.Contains(semantics, page.Landmark) {
			return metadata, fmt.Errorf("page %d's landmark %q is not one of the structural semantics this writer knows: %s", index+1, page.Landmark, strings.Join(semantics, ", "))
		}
		if !isSemantics(page.Semantics) {
			return metadata, fmt.Errorf("page %d's semantics %q use a term outside the structural semantics this writer knows: %s", index+1, page.Semantics, strings.Join(semantics, ", "))
		}
	}
	return metadata, nil
}

// trimmedNames trims each name and drops the empty ones: a blank entry — the
// trailing comma of a hand-typed credit — must not reach the package as an
// empty element.
func trimmedNames(names []string) []string {
	result := make([]string, 0, len(names))
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			result = append(result, name)
		}
	}
	return result
}

// pageFile and imageFile name a page's two container files. Four digits hold
// the app's page cap with room to spare.
func pageFile(index int) string {
	return fmt.Sprintf("OEBPS/page-%04d.xhtml", index+1)
}

func imageFile(index int, mediaType string) string {
	extension := ".jpg"
	if mediaType == mediaTypePNG {
		extension = ".png"
	}
	return fmt.Sprintf("OEBPS/images/page-%04d%s", index+1, extension)
}

func pageID(index int) string {
	return fmt.Sprintf("page-%04d", index+1)
}

// containerXML points the reading system at the package document.
func containerXML() []byte {
	return []byte(`<?xml version="1.0" encoding="utf-8"?>
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
  <rootfiles>
    <rootfile full-path="OEBPS/package.opf" media-type="` + mediaTypePackage + `"/>
  </rootfiles>
</container>
`)
}

// pageCSS is the one stylesheet every page shares: the image fills the
// viewport exactly, with nothing else on the page. Reading systems scale
// the viewport to the screen, so one rule serves every page size.
const pageCSS = `html, body { margin: 0; padding: 0; border: 0; background: #fff; }
body { width: 100%; height: 100%; overflow: hidden; }
.page { position: absolute; top: 0; left: 0; width: 100%; height: 100%; }
.page img { display: block; width: 100%; height: 100%; }
`

// directionAttribute renders the spine's page-progression-direction — the
// one place a right-to-left book (manga) says so.
func directionAttribute(direction string) string {
	if direction != "rtl" {
		return ` page-progression-direction="ltr"`
	}
	return ` page-progression-direction="rtl"`
}

// writingMode is Amazon's spelling of the reading direction. Kindle takes its
// page order, its reading mode, and its panel-to-panel navigation from
// primary-writing-mode, which its converter otherwise infers from the spine.
// Amazon's guidelines call it required of manga that reads right to left, so
// both directions are declared rather than leave one of them to inference.
func writingMode(direction string) string {
	if direction == "rtl" {
		return "horizontal-rl"
	}
	return "horizontal-lr"
}

// renditionSpread is the spread the writer states for every book: EPUB 3.3's
// own default, written out. Kobo's guidelines ask fixed-layout content to say
// it rather than leave it to the reading system — with auto, a synthetic
// spread appears in landscape alone on Kobo's platforms, so each single-page
// item keeps the whole screen in portrait. landscape behaves the same there;
// both pairs pages in portrait too, the value Kobo's QA removes detailed
// books for, which Check refuses.
const renditionSpread = "auto"

// renditionSpreadValues is rendition:spread's vocabulary, the five values
// EPUB 3.3 defines; Check holds a stated spread to them.
var renditionSpreadValues = []string{"none", "landscape", "portrait", "both", "auto"}

// metadataID is the id of the index-th element in a repeatable credit: the
// bare name for the first, "base-2", "base-3"… from the second on. A
// single-creator package therefore keeps the ids it has always carried.
func metadataID(base string, index int) string {
	if index == 0 {
		return base
	}
	return base + "-" + strconv.Itoa(index+1)
}

// packageOPF is the package document: metadata, manifest, and spine.
func (book Book) packageOPF() []byte {
	metadata := book.Metadata
	var b strings.Builder
	prefix := ""
	if strings.TrimSpace(metadata.Series) != "" {
		// belongs-to-collection is not one of EPUB 3.3's reserved prefixes
		// (rendition and schema are, so they are deliberately not declared —
		// the spec says creators should not redeclare reserved prefixes).
		prefix = ` prefix="belongs-to-collection: http://idpf.org/epub/vocab/package/#"`
	}
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?>
<package xmlns="http://www.idpf.org/2007/opf" version="3.0" unique-identifier="pub-id" xml:lang="` + escapeAttr(metadata.Language) + `"` + prefix + `>
  <metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
    <dc:identifier id="pub-id">` + escapeText(metadata.Identifier) + `</dc:identifier>
`)
	if isbn := digitsOnly(metadata.ISBN); isbn != "" {
		b.WriteString(`    <dc:identifier>urn:isbn:` + escapeText(isbn) + `</dc:identifier>
`)
	}
	b.WriteString(`    <dc:title id="title">` + escapeText(metadata.Title) + `</dc:title>
    <meta refines="#title" property="title-type">main</meta>
`)
	if metadata.Subtitle = strings.TrimSpace(metadata.Subtitle); metadata.Subtitle != "" {
		b.WriteString(`    <dc:title id="subtitle">` + escapeText(metadata.Subtitle) + `</dc:title>
    <meta refines="#subtitle" property="title-type">subtitle</meta>
`)
	}
	b.WriteString(`    <dc:language>` + escapeAttr(metadata.Language) + `</dc:language>
`)
	// One element per name, each carrying its own id so its role refinement
	// names that person alone — a refinement of the second author cannot point
	// at the first one's element.
	for _, credit := range []struct {
		tag, role, base string
		names           []string
	}{
		{"dc:creator", "aut", "author", metadata.Authors},
		{"dc:contributor", "ill", "illustrator", metadata.Illustrators},
	} {
		for index, name := range credit.names {
			id := metadataID(credit.base, index)
			b.WriteString(`    <` + credit.tag + ` id="` + id + `">` + escapeText(name) + `</` + credit.tag + `>
    <meta refines="#` + id + `" property="role" scheme="marc:relators">` + credit.role + `</meta>
`)
		}
	}
	for _, field := range []struct{ tag, value string }{
		{"dc:publisher", metadata.Publisher},
		{"dc:date", metadata.PublicationDate},
		{"dc:description", metadata.Description},
		{"dc:rights", metadata.Copyright},
	} {
		if value := strings.TrimSpace(field.value); value != "" {
			b.WriteString(`    <` + field.tag + `>` + escapeText(value) + `</` + field.tag + `>
`)
		}
	}
	for _, keyword := range metadata.Keywords {
		if keyword = strings.TrimSpace(keyword); keyword != "" {
			b.WriteString(`    <dc:subject>` + escapeText(keyword) + `</dc:subject>
`)
		}
	}
	if series := strings.TrimSpace(metadata.Series); series != "" {
		b.WriteString(`    <meta property="belongs-to-collection" id="series">` + escapeText(series) + `</meta>
    <meta refines="#series" property="collection-type">series</meta>
`)
		if position, err := strconv.Atoi(strings.TrimSpace(metadata.SeriesNumber)); err == nil && position > 0 {
			b.WriteString(`    <meta refines="#series" property="group-position">` + strconv.Itoa(position) + `</meta>
`)
		}
	}
	width, height := book.originalResolution()
	// Kindle's fixed-layout metadata. Amazon's Publishing Guidelines (section
	// 13, graphic novels) require the first two of every graphic novel and the
	// third of manga that reads right to left, and rendition:layout says none
	// of them: what the book is, the size it was drawn at, or which way it
	// turns. The legacy fixed-layout spelling is left out — Amazon lists it as
	// an alternative to rendition:layout, and its converter reads that one.
	//
	// Kobo's guidelines read two more tags that no EPUB rule requires. The
	// spread is stated (renditionSpread); and the EPUB 2 cover tag names the
	// cover image's manifest id, the spelling Kobo's guidelines cite as the
	// one it reads for the library thumbnail — beside the cover-image
	// property the manifest gives the same item below.
	coverID := ""
	if book.Cover {
		coverID = "img-" + pageID(0)
	}
	b.WriteString(`    <meta property="dcterms:modified">` + metadata.Modified.UTC().Format("2006-01-02T15:04:05Z") + `</meta>
    <meta property="rendition:layout">pre-paginated</meta>
    <meta property="rendition:spread">` + renditionSpread + `</meta>
    <meta name="book-type" content="comic"/>
    <meta name="original-resolution" content="` + strconv.Itoa(width) + `x` + strconv.Itoa(height) + `"/>
    <meta name="primary-writing-mode" content="` + writingMode(metadata.ReadingDirection) + `"/>
`)
	if coverID != "" {
		b.WriteString(`    <meta name="cover" content="` + coverID + `"/>
`)
	}
	b.WriteString(`    <meta property="schema:accessMode">visual</meta>
`)
	if book.pagesDescribed() {
		b.WriteString(`    <meta property="schema:accessibilityFeature">alternativeText</meta>
`)
	}
	b.WriteString(`  </metadata>
  <manifest>
    <item id="nav" href="nav.xhtml" properties="nav" media-type="` + mediaTypeXHTML + `"/>
    <item id="css" href="page.css" media-type="` + mediaTypeCSS + `"/>
`)
	for index := range book.Pages {
		properties := ""
		// The cover image is the one resource every bookstore lists the
		// publication by; the property may appear at most once, on the item
		// the cover tag above names.
		if index == 0 && coverID != "" {
			properties = ` properties="cover-image"`
		}
		b.WriteString(`    <item id="img-` + pageID(index) + `" href="images/` + baseName(imageFile(index, book.Pages[index].Image.MediaType)) + `" media-type="` + book.Pages[index].Image.MediaType + `"` + properties + `/>
`)
		b.WriteString(`    <item id="` + pageID(index) + `" href="` + baseName(pageFile(index)) + `" media-type="` + mediaTypeXHTML + `"/>
`)
	}
	b.WriteString(`  </manifest>
  <spine` + directionAttribute(metadata.ReadingDirection) + `>
`)
	for index := range book.Pages {
		b.WriteString(`    <itemref idref="` + pageID(index) + `"/>
`)
	}
	b.WriteString(`  </spine>
</package>
`)
	return []byte(b.String())
}

// pagesDescribed reports whether every page carries its own accessibility
// description — the condition under which the package may claim
// alternativeText.
func (book Book) pagesDescribed() bool {
	for _, page := range book.Pages {
		if strings.TrimSpace(page.Alt) == "" {
			return false
		}
	}
	return true
}

// originalResolution is the book's original design resolution: the size most
// pages share, the earliest page breaking a tie, so a cover drawn to another
// shape than the interior never decides it. Amazon requires the value to be
// "in proportion to the overall aspect ratio of the original content", and
// its converter infers one from the page viewports only while every page is
// the same size — a book of mixed shapes reaches Kindle with none.
func (book Book) originalResolution() (width, height int) {
	type size struct{ width, height int }
	counts := map[size]int{}
	var firsts []size
	for _, page := range book.Pages {
		dimensions := size{page.Image.Width, page.Image.Height}
		if counts[dimensions] == 0 {
			firsts = append(firsts, dimensions)
		}
		counts[dimensions]++
	}
	var modal size
	for _, dimensions := range firsts {
		if counts[dimensions] > counts[modal] {
			modal = dimensions
		}
	}
	return modal.width, modal.height
}

// navXHTML is the EPUB navigation document: a table of contents listing
// every page, a page list of the numbered ones, and a cover landmark.
func (book Book) navXHTML() []byte {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?>
<!DOCTYPE html>
<html xmlns="http://www.w3.org/1999/xhtml" xmlns:epub="http://www.idpf.org/2007/ops" xml:lang="` + escapeAttr(book.Metadata.Language) + `" lang="` + escapeAttr(book.Metadata.Language) + `">
<head>
  <title>Contents</title>
</head>
<body>
  <nav epub:type="toc" id="toc">
    <h1>Contents</h1>
    <ol>
`)
	for index, page := range book.Pages {
		b.WriteString(`      <li><a href="` + baseName(pageFile(index)) + `">` + escapeText(book.label(index, page)) + `</a></li>
`)
	}
	b.WriteString(`    </ol>
  </nav>
`)
	numbered := false
	for _, page := range book.Pages {
		if strings.TrimSpace(page.Number) != "" {
			numbered = true
			break
		}
	}
	if numbered {
		b.WriteString(`  <nav epub:type="page-list" id="page-list" hidden="hidden">
    <h1>Pages</h1>
    <ol>
`)
		for index, page := range book.Pages {
			if number := strings.TrimSpace(page.Number); number != "" {
				b.WriteString(`      <li><a href="` + baseName(pageFile(index)) + `">` + escapeText(number) + `</a></li>
`)
			}
		}
		b.WriteString(`    </ol>
  </nav>
`)
	}
	// Landmarks name the book's fundamental parts for a reading system's own
	// navigation — the cover, the title page, where the body and the back
	// matter begin — one entry per type, in reading order.
	landmarks := book.landmarks()
	if len(landmarks) > 0 {
		b.WriteString(`  <nav epub:type="landmarks" id="landmarks" hidden="hidden">
    <h1>Landmarks</h1>
    <ol>
`)
		for _, mark := range landmarks {
			b.WriteString(`      <li><a epub:type="` + escapeAttr(mark.kind) + `" href="` + baseName(pageFile(mark.index)) + `">` + escapeText(mark.text) + `</a></li>` + "\n")
		}
		b.WriteString(`    </ol>
  </nav>
`)
	}
	b.WriteString(`</body>
</html>
`)
	return []byte(b.String())
}

// landmark is one entry of the landmarks navigation: the page it points at,
// its epub:type, and the text a reading system may show.
type landmark struct {
	index int
	kind  string
	text  string
}

// landmarks lists the book's landmarks in reading order: the cover when the
// first page is one, then every page that names a type no earlier page took.
// EPUB 3.3 asks creators to keep the list to what a reading system is likely
// to use, so a second page of a type already marked is not a landmark.
func (book Book) landmarks() []landmark {
	marks := []landmark{}
	taken := map[string]bool{}
	add := func(index int, kind, text string) {
		if taken[kind] {
			return
		}
		taken[kind] = true
		marks = append(marks, landmark{index: index, kind: kind, text: text})
	}
	if book.Cover {
		add(0, "cover", "Cover")
	}
	for index, page := range book.Pages {
		kind := strings.TrimSpace(page.Landmark)
		if kind == "" {
			continue
		}
		text := strings.TrimSpace(page.LandmarkText)
		if text == "" {
			text = book.label(index, page)
		}
		add(index, kind, text)
	}
	return marks
}

// label is the table-of-contents text for a page that names none.
func (book Book) label(index int, page Page) string {
	if label := strings.TrimSpace(page.Label); label != "" {
		return label
	}
	if index == 0 && book.Cover {
		return "Cover"
	}
	return fmt.Sprintf("Page %d", index+1)
}

// pageXHTML is one fixed-layout content document: the viewport meta tag that
// fixes the page's size in CSS pixels, the image filling it, the page's
// semantics on the body, and the image's text alternative.
func (book Book) pageXHTML(index int, page Page) []byte {
	label := book.label(index, page)
	language := escapeAttr(book.Metadata.Language)
	body := ""
	if tokens := strings.Join(strings.Fields(page.Semantics), " "); tokens != "" {
		body = ` epub:type="` + escapeAttr(tokens) + `"`
	}
	var b strings.Builder
	fmt.Fprintf(&b, `<?xml version="1.0" encoding="utf-8"?>
<!DOCTYPE html>
<html xmlns="http://www.w3.org/1999/xhtml" xmlns:epub="http://www.idpf.org/2007/ops" xml:lang="%s" lang="%s">
<head>
  <title>%s</title>
  <meta name="viewport" content="width=%d,height=%d"/>
  <link rel="stylesheet" type="text/css" href="page.css"/>
</head>
<body%s>
  <div class="page"><img src="images/%s" alt="%s"/></div>
</body>
</html>
`, language, language, escapeText(label), page.Image.Width, page.Image.Height,
		body, escapeAttr(baseName(imageFile(index, page.Image.MediaType))), escapeAttr(book.altText(index, page)))
	return []byte(b.String())
}

// altText is the image's text alternative: the page's own description (or,
// without one, its label), then the lettering the page shows, each group
// after its label — `The launch bay opens. Speech: "Punch it!". Caption:
// "Later…".`. A line the description already quotes is left out, so a
// hand-written description that includes the dialogue is not made to repeat
// it. The transcript is the words as lettered and nothing here describes the
// art: pagesDescribed counts a page as described on Alt alone.
func (book Book) altText(index int, page Page) string {
	alt := strings.TrimSpace(page.Alt)
	if alt == "" {
		alt = book.label(index, page)
	}
	for _, part := range page.Transcript {
		quoted := []string{}
		for _, line := range part.Lines {
			// A line of lettering is one spoken line: its own line breaks
			// collapse, so a balloon lettered over two lines reads as one.
			line = strings.Join(strings.Fields(line), " ")
			if line == "" || strings.Contains(strings.ToLower(alt), strings.ToLower(line)) {
				continue
			}
			quoted = append(quoted, quoteLine(line))
		}
		if len(quoted) == 0 {
			continue
		}
		alt = endSentence(alt) + " "
		if label := strings.TrimSpace(part.Label); label != "" {
			alt += label + ": "
		}
		alt += strings.Join(quoted, " ") + "."
	}
	return alt
}

// endSentence closes a sentence so the transcript that follows is heard as
// its own: a description or a label with no terminal punctuation gets a
// period ("Page 2." rather than "Page 2 Speech:").
func endSentence(text string) string {
	if text == "" {
		return text
	}
	last, _ := utf8.DecodeLastRuneInString(text)
	if strings.ContainsRune(".!?…\"”’)", last) {
		return text
	}
	return text + "."
}

// quoteLine wraps one spoken line in quotes. A quote inside the line becomes
// a typographic one, opening and closing in turn, so the wrapping quotes stay
// the only straight ones and a screen reader never meets a backslash.
func quoteLine(line string) string {
	var b strings.Builder
	b.WriteByte('"')
	open := true
	for _, r := range line {
		if r == '"' {
			if open {
				b.WriteRune('“')
			} else {
				b.WriteRune('”')
			}
			open = !open
			continue
		}
		b.WriteRune(r)
	}
	b.WriteByte('"')
	return b.String()
}

// baseName is the path's last element — container hrefs are relative to
// the package document, which sits beside the pages.
func baseName(path string) string {
	if slash := strings.LastIndexByte(path, '/'); slash >= 0 {
		return path[slash+1:]
	}
	return path
}

// digitsOnly strips the hyphens and spaces an ISBN is written with.
func digitsOnly(isbn string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= '0' && r <= '9', r == 'X', r == 'x':
			return r
		}
		return -1
	}, isbn)
}

// escapeText escapes element content and drops characters XML 1.0 cannot
// carry (a control character from a pasted description would otherwise make
// the whole package document unparseable).
func escapeText(value string) string {
	var b strings.Builder
	for _, r := range value {
		if !xmlChar(r) {
			b.WriteRune('\uFFFD')
			continue
		}
		switch r {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '\r':
			// A parser normalizes CRLF to LF; write LF so both sides agree.
			b.WriteString("&#13;")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// escapeAttr escapes a double-quoted attribute value. Attribute-value
// normalization turns raw tabs and newlines into spaces, so those are
// written as character references when they matter.
func escapeAttr(value string) string {
	var b strings.Builder
	for _, r := range value {
		if !xmlChar(r) {
			b.WriteRune('\uFFFD')
			continue
		}
		switch r {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '"':
			b.WriteString("&quot;")
		case '\'':
			b.WriteString("&apos;")
		case '\t':
			b.WriteString("&#9;")
		case '\n':
			b.WriteString("&#10;")
		case '\r':
			b.WriteString("&#13;")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// xmlChar reports whether r is a legal XML 1.0 character.
func xmlChar(r rune) bool {
	switch {
	case r == 0x9, r == 0xA, r == 0xD:
		return true
	case r >= 0x20 && r <= 0xD7FF:
		return true
	case r >= 0xE000 && r <= 0xFFFD:
		return true
	case r >= 0x10000 && r <= 0x10FFFF:
		return true
	}
	return false
}

// modifiedPattern is the format dcterms:modified requires: a complete UTC
// timestamp to the second.
var modifiedPattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$`)
