package epubfxl

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/csv"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"atelier/internal/zipraw"
)

// testBook is a three-page right-to-right comic: a cover and two numbered
// pages, with every optional metadata field set and two names in each credit
// — the shape CI's golden books hand to EPUBCheck.
func testBook(direction string) Book {
	return Book{
		Metadata: Metadata{
			Identifier:       "urn:uuid:6f1c9a2e-3b7d-4e5f-8a9b-0c1d2e3f4a5b",
			ISBN:             "978-0-306-40615-7",
			Title:            "No Escaping the Banana",
			Subtitle:         "A Slippery Tale",
			Language:         "en",
			Authors:          []string{"Ada Lovelace", "Grace Hopper"},
			Illustrators:     []string{"Quentin Blake", "Posy Simmonds"},
			Publisher:        "Analytical Press",
			Description:      "A banana escapes the bunch.\nNothing is ever simple again.",
			Copyright:        "Copyright © 2026 Analytical Press",
			PublicationDate:  "2026-12-03",
			Series:           "Fruit on the Run",
			SeriesNumber:     "2",
			Keywords:         []string{"comics", "fruit", "adventure"},
			Modified:         time.Date(2026, 12, 3, 9, 30, 0, 0, time.UTC),
			ReadingDirection: direction,
		},
		Cover: true,
		Pages: []Page{
			{Label: "Cover", Alt: "A banana in a trench coat slipping past a checkout.", Image: testImage("jpeg", 800, 1200)},
			{Label: "Page 1", Number: "1", Alt: "The checkout aisle; the banana leans away from a bunch of its kin.", Image: testImage("jpeg", 800, 1200)},
			{Label: "Page 2", Number: "2", Image: testImage("png", 800, 1200)},
		},
	}
}

// testImage encodes a small two-tone still in the requested format.
func testImage(format string, width, height int) Image {
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			if (x/8+y/8)%2 == 0 {
				img.Set(x, y, color.NRGBA{R: 250, G: 225, B: 60, A: 255})
			} else {
				img.Set(x, y, color.NRGBA{R: 40, G: 70, B: 140, A: 255})
			}
		}
	}
	var buf bytes.Buffer
	mediaType := mediaTypeJPEG
	if format == "png" {
		png.Encode(&buf, img)
		mediaType = mediaTypePNG
	} else {
		jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90})
	}
	return Image{Data: buf.Bytes(), MediaType: mediaType, Width: width, Height: height}
}

func TestWriteProducesAFixedLayoutContainer(t *testing.T) {
	data, err := Bytes(testBook("rtl"))
	if err != nil {
		t.Fatalf("Bytes returned error: %v", err)
	}
	report := Check(data)
	if !report.Valid() {
		t.Fatalf("Check rejected the writer's own output: %v", report.Errors)
	}
	if report.Pages != 3 || len(report.Warnings) != 0 {
		t.Fatalf("report = %+v, want 3 pages and no warnings", report)
	}

	// Entry order and storage: mimetype first and stored, the rest present.
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("the output is not a ZIP archive: %v", err)
	}
	var names []string
	for _, file := range reader.File {
		names = append(names, file.Name)
		if file.Name == MimeTypeEntry && (file.Method != zip.Store || len(file.Extra) != 0) {
			t.Fatalf("the mimetype entry is method %d with a %d-byte extra field", file.Method, len(file.Extra))
		}
		if file.Name != MimeTypeEntry && !strings.HasPrefix(file.Name, "OEBPS/images/") && file.Method != zip.Deflate {
			t.Fatalf("text entry %s is method %d; text deflates", file.Name, file.Method)
		}
	}
	want := []string{
		"mimetype", "META-INF/container.xml", "OEBPS/package.opf", "OEBPS/nav.xhtml", "OEBPS/page.css",
		"OEBPS/page-0001.xhtml", "OEBPS/images/page-0001.jpg",
		"OEBPS/page-0002.xhtml", "OEBPS/images/page-0002.jpg",
		"OEBPS/page-0003.xhtml", "OEBPS/images/page-0003.png",
	}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("entries = %v", names)
	}

	// The first local header, read raw: stored, sized up front, no extra
	// field, no data descriptor — the three rules a sniffing reader checks.
	header, err := parseLocalHeader(data)
	if err != nil {
		t.Fatalf("parseLocalHeader: %v", err)
	}
	if header.name != "mimetype" || header.method != zip.Store || header.extraLen != 0 || header.flags&0x8 != 0 {
		t.Fatalf("mimetype local header = %+v", header)
	}
	if header.size != 20 || header.uncompressed != 20 || header.crc != crc32.ChecksumIEEE([]byte(MimeType)) {
		t.Fatalf("mimetype local header declares %+v, want 20/20 bytes and the real checksum", header)
	}

	// The package document carries the fixed-layout and progression
	// declarations, the identifiers, and the cover exactly once.
	pkg := readEntry(t, reader, PackageEntry)
	for _, want := range []string{
		`version="3.0"`, `unique-identifier="pub-id"`, `xml:lang="en"`,
		`<dc:identifier id="pub-id">urn:uuid:6f1c9a2e-3b7d-4e5f-8a9b-0c1d2e3f4a5b</dc:identifier>`,
		`<dc:identifier>urn:isbn:9780306406157</dc:identifier>`,
		`<meta property="dcterms:modified">2026-12-03T09:30:00Z</meta>`,
		`<meta property="rendition:layout">pre-paginated</meta>`,
		// Kobo's: a stated spread, and the EPUB 2 cover tag naming the item
		// the cover-image property sits on.
		`<meta property="rendition:spread">auto</meta>`,
		`<meta name="cover" content="img-page-0001"/>`,
		// Kindle's fixed-layout metadata; this book reads right to left.
		`<meta name="book-type" content="comic"/>`,
		`<meta name="original-resolution" content="800x1200"/>`,
		`<meta name="primary-writing-mode" content="horizontal-rl"/>`,
		`<spine page-progression-direction="rtl">`,
		`<meta refines="#author" property="role" scheme="marc:relators">aut</meta>`,
		`<meta refines="#illustrator" property="role" scheme="marc:relators">ill</meta>`,
		`<meta property="belongs-to-collection" id="series">Fruit on the Run</meta>`,
		`<meta refines="#series" property="group-position">2</meta>`,
		`<meta refines="#subtitle" property="title-type">subtitle</meta>`,
		`prefix="belongs-to-collection: http://idpf.org/epub/vocab/package/#"`,
		`<dc:date>2026-12-03</dc:date>`,
		`<meta property="schema:accessMode">visual</meta>`,
	} {
		if !strings.Contains(pkg, want) {
			t.Fatalf("the package document misses %q\n%s", want, pkg)
		}
	}
	if strings.Count(pkg, `properties="cover-image"`) != 1 || !strings.Contains(pkg, `id="img-page-0001" href="images/page-0001.jpg" media-type="image/jpeg" properties="cover-image"`) {
		t.Fatalf("the cover image is not declared exactly once on page 1:\n%s", pkg)
	}
	// rendition and schema are reserved prefixes: declared nowhere.
	if strings.Contains(pkg, `prefix="rendition:`) || strings.Contains(pkg, "xmlns:rendition") {
		t.Fatalf("a reserved prefix was redeclared:\n%s", pkg)
	}
	// alternativeText is claimed only when EVERY page is described; the
	// last page here is not.
	if strings.Contains(pkg, "accessibilityFeature") {
		t.Fatalf("the package claims alternativeText although page 3 has no description:\n%s", pkg)
	}
	described := testBook("rtl")
	described.Pages[2].Alt = "A peel on the pavement, and nothing else."
	describedData, err := Bytes(described)
	if err != nil {
		t.Fatalf("Bytes: %v", err)
	}
	describedReader, _ := zip.NewReader(bytes.NewReader(describedData), int64(len(describedData)))
	if !strings.Contains(readEntry(t, describedReader, PackageEntry), `<meta property="schema:accessibilityFeature">alternativeText</meta>`) {
		t.Fatal("a book with every page described does not claim alternativeText")
	}

	// The navigation document lists every page, numbers the story pages,
	// and marks the cover.
	nav := readEntry(t, reader, NavEntry)
	for _, want := range []string{
		`<nav epub:type="toc" id="toc">`, `<li><a href="page-0001.xhtml">Cover</a></li>`,
		`<li><a href="page-0003.xhtml">Page 2</a></li>`,
		`<nav epub:type="page-list" id="page-list" hidden="hidden">`, `<li><a href="page-0002.xhtml">1</a></li>`,
		`<nav epub:type="landmarks" id="landmarks" hidden="hidden">`, `<a epub:type="cover" href="page-0001.xhtml">Cover</a>`,
	} {
		if !strings.Contains(nav, want) {
			t.Fatalf("the navigation document misses %q\n%s", want, nav)
		}
	}
	if strings.Contains(nav, `<li><a href="page-0001.xhtml">1</a></li>`) {
		t.Fatalf("the cover must not carry a page number:\n%s", nav)
	}

	// Each page declares its own viewport and points at its own image; an
	// undescribed page announces its label instead of nothing.
	page := readEntry(t, reader, "OEBPS/page-0003.xhtml")
	for _, want := range []string{`<meta name="viewport" content="width=800,height=1200"/>`, `<img src="images/page-0003.png" alt="Page 2"/>`} {
		if !strings.Contains(page, want) {
			t.Fatalf("page 3 misses %q\n%s", want, page)
		}
	}
	if page := readEntry(t, reader, "OEBPS/page-0001.xhtml"); !strings.Contains(page, `alt="A banana in a trench coat slipping past a checkout."`) {
		t.Fatalf("page 1's description did not ride the image:\n%s", page)
	}
}

func TestWriteEscapesAndDefaults(t *testing.T) {
	book := testBook("")
	book.Metadata.Title = `Fish & Chips <the "Best"> 'n' Chips`
	book.Metadata.Series = ""
	book.Metadata.SeriesNumber = "not a number"
	book.Metadata.ISBN = ""
	book.Metadata.Description = "line one\x02line two" // a stray control character
	data, err := Bytes(book)
	if err != nil {
		t.Fatalf("Bytes returned error: %v", err)
	}
	if report := Check(data); !report.Valid() {
		t.Fatalf("Check rejected the output: %v", report.Errors)
	}
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("zip: %v", err)
	}
	pkg := readEntry(t, reader, PackageEntry)
	// In element content only &, <, and > need escaping; quotes ride as typed.
	if strings.Contains(pkg, "Fish & Chips") || !strings.Contains(pkg, `Fish &amp; Chips &lt;the "Best"&gt; 'n' Chips`) {
		t.Fatalf("the title was not escaped:\n%s", pkg)
	}
	if strings.Contains(pkg, "prefix=") || strings.Contains(pkg, "belongs-to-collection") || strings.Contains(pkg, "urn:isbn") {
		t.Fatalf("empty optional metadata must be omitted:\n%s", pkg)
	}
	// The escaped title round-trips through a real parser, and the control
	// character became a replacement character instead of breaking the parse.
	root, err := parseXML([]byte(pkg))
	if err != nil {
		t.Fatalf("the package document is not well-formed after escaping: %v", err)
	}
	var title string
	var description string
	for _, node := range root.descendants() {
		switch node.local {
		case "title":
			if title == "" {
				title = node.text
			}
		case "description":
			description = node.text
		}
	}
	if title != `Fish & Chips <the "Best"> 'n' Chips` {
		t.Fatalf("title round-tripped as %q", title)
	}
	if strings.ContainsRune(description, '\x02') || !strings.Contains(description, "line one\uFFFDline two") {
		t.Fatalf("description = %q", description)
	}
	// An empty reading direction reads left-to-right, which Kindle is told too.
	if !strings.Contains(pkg, `page-progression-direction="ltr"`) || !strings.Contains(pkg, `<meta name="primary-writing-mode" content="horizontal-lr"/>`) {
		t.Fatalf("the default direction is not ltr:\n%s", pkg)
	}
}

// A book credited to several people carries one element per name, each with
// its own id so its role refinement names that person alone. dc:creator is
// repeatable for exactly this; one joined element would be a single author
// with a comma in the name, which is how reading systems would list the book.
func TestPackageWritesOneElementPerCreator(t *testing.T) {
	pkg := packageDocument(t, testBook("ltr"))
	want := `    <dc:creator id="author">Ada Lovelace</dc:creator>
    <meta refines="#author" property="role" scheme="marc:relators">aut</meta>
    <dc:creator id="author-2">Grace Hopper</dc:creator>
    <meta refines="#author-2" property="role" scheme="marc:relators">aut</meta>
    <dc:contributor id="illustrator">Quentin Blake</dc:contributor>
    <meta refines="#illustrator" property="role" scheme="marc:relators">ill</meta>
    <dc:contributor id="illustrator-2">Posy Simmonds</dc:contributor>
    <meta refines="#illustrator-2" property="role" scheme="marc:relators">ill</meta>
`
	if !strings.Contains(pkg, want) {
		t.Fatalf("the package does not list each name as its own element:\n%s", pkg)
	}

	// One name keeps the bare ids the package has always carried.
	single := testBook("ltr")
	single.Metadata.Authors = []string{"Ada Lovelace"}
	single.Metadata.Illustrators = []string{"Grace Hopper"}
	pkg = packageDocument(t, single)
	for _, want := range []string{
		`<dc:creator id="author">Ada Lovelace</dc:creator>`,
		`<meta refines="#author" property="role" scheme="marc:relators">aut</meta>`,
		`<dc:contributor id="illustrator">Grace Hopper</dc:contributor>`,
		`<meta refines="#illustrator" property="role" scheme="marc:relators">ill</meta>`,
	} {
		if !strings.Contains(pkg, want) {
			t.Fatalf("a single-credit package misses %q:\n%s", want, pkg)
		}
	}
	if strings.Contains(pkg, `id="author-`) || strings.Contains(pkg, `id="illustrator-`) {
		t.Fatalf("a single credit was numbered:\n%s", pkg)
	}

	// A blank entry — the trailing comma of a hand-typed credit — is dropped
	// rather than written as an empty element, a name is escaped like any
	// other text, and no credit at all is no element at all.
	messy := testBook("ltr")
	messy.Metadata.Authors = []string{"", "  ", "Studio <Beta> & Co"}
	messy.Metadata.Illustrators = nil
	pkg = packageDocument(t, messy)
	if strings.Count(pkg, "<dc:creator ") != 1 || !strings.Contains(pkg, `<dc:creator id="author">Studio &lt;Beta&gt; &amp; Co</dc:creator>`) {
		t.Fatalf("the blank entries were not dropped, or the name was not escaped:\n%s", pkg)
	}
	if strings.Contains(pkg, "dc:contributor") || strings.Contains(pkg, `>ill</meta>`) {
		t.Fatalf("an empty credit list wrote an element:\n%s", pkg)
	}
}

// packageDocument builds the book, holds it to Check, and reads back its
// package document.
func packageDocument(t *testing.T, book Book) string {
	t.Helper()
	data, err := Bytes(book)
	if err != nil {
		t.Fatalf("Bytes: %v", err)
	}
	if report := Check(data); !report.Valid() {
		t.Fatalf("Check rejected the output: %v", report.Errors)
	}
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("zip: %v", err)
	}
	return readEntry(t, reader, PackageEntry)
}

// Kindle Previewer infers original-resolution from the page viewports only
// while every page is one size, and book-type never — so the writer declares
// both, taking the resolution from the shape most pages share.
func TestWriteDeclaresKindleFixedLayoutMetadata(t *testing.T) {
	cases := []struct {
		name  string
		sizes [][2]int
		want  string
	}{
		{"a single page", [][2]int{{800, 1200}}, "800x1200"},
		{"uniform pages", [][2]int{{800, 1200}, {800, 1200}, {800, 1200}}, "800x1200"},
		{"a cover in another shape than the interior", [][2]int{{1000, 1600}, {800, 1200}, {800, 1200}}, "800x1200"},
		{"a landscape page among portrait ones", [][2]int{{800, 1200}, {1200, 800}, {800, 1200}}, "800x1200"},
		{"a tie keeps the earliest page", [][2]int{{900, 1200}, {800, 1200}, {900, 1200}, {800, 1200}}, "900x1200"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data, err := Bytes(sizedBook("ltr", tc.sizes))
			if err != nil {
				t.Fatalf("Bytes: %v", err)
			}
			if report := Check(data); !report.Valid() {
				t.Fatalf("Check rejected the output: %v", report.Errors)
			}
			reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
			if err != nil {
				t.Fatalf("zip: %v", err)
			}
			pkg := readEntry(t, reader, PackageEntry)
			if want := `<meta name="original-resolution" content="` + tc.want + `"/>`; !strings.Contains(pkg, want) {
				t.Fatalf("the package document misses %q\n%s", want, pkg)
			}
			if !strings.Contains(pkg, `<meta name="book-type" content="comic"/>`) {
				t.Fatalf("the package document does not name the book a comic:\n%s", pkg)
			}
		})
	}
	// The writing mode follows the reading direction, the spine's value included.
	for direction, want := range map[string]string{"ltr": "horizontal-lr", "rtl": "horizontal-rl", "": "horizontal-lr"} {
		data, err := Bytes(sizedBook(direction, [][2]int{{800, 1200}}))
		if err != nil {
			t.Fatalf("Bytes(%q): %v", direction, err)
		}
		reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.Fatalf("zip: %v", err)
		}
		if pkg := readEntry(t, reader, PackageEntry); !strings.Contains(pkg, `<meta name="primary-writing-mode" content="`+want+`"/>`) {
			t.Fatalf("a book reading %q does not declare %s:\n%s", direction, want, pkg)
		}
	}
}

// A book that declares no cover carries neither cover tag: EPUB 3's
// cover-image property and Kobo's cover tag are one declaration in two
// spellings, and both stand down together.
func TestWriteOmitsBothCoverTagsForABookWithNoCover(t *testing.T) {
	bare := testBook("ltr")
	bare.Cover = false
	data, err := Bytes(bare)
	if err != nil {
		t.Fatalf("Bytes: %v", err)
	}
	if report := Check(data); !report.Valid() {
		t.Fatalf("Check rejected a book with no cover: %v", report.Errors)
	}
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("zip: %v", err)
	}
	if pkg := readEntry(t, reader, PackageEntry); strings.Contains(pkg, "cover-image") || strings.Contains(pkg, `name="cover"`) {
		t.Fatalf("a book with no cover declares one:\n%s", pkg)
	}
	// Nothing to point at, no landmarks navigation.
	if nav := readEntry(t, reader, NavEntry); strings.Contains(nav, "landmarks") {
		t.Fatalf("a book with no cover and no marked pages carries a landmarks navigation:\n%s", nav)
	}
}

// publishingTestBook is testBook with a comic's publishing pages around its
// story: a typed title and copyright page, a transcript on every story page,
// and an about-the-creator page — the shape the golden books hand to
// EPUBCheck, so the landmarks, the body semantics, and the transcript-bearing
// text alternatives are checked by the oracle and not only by Check.
func publishingTestBook() Book {
	book := testBook("ltr")
	book.Pages = []Page{
		{Label: "Cover", Alt: "A banana in a trench coat.", Image: testImage("jpeg", 800, 1200)},
		{Label: "Title & copyright", Alt: "The title and the copyright line.", Image: testImage("jpeg", 800, 1200),
			Semantics: "frontmatter titlepage", Landmark: "titlepage"},
		{Label: "Page 1", Number: "1", Alt: "The checkout aisle. \"Punch it!\" someone says.", Image: testImage("jpeg", 800, 1200),
			Semantics: "bodymatter", Landmark: "bodymatter", LandmarkText: "Start of content",
			Transcript: []TranscriptPart{
				{Label: "Speech", Lines: []string{"Punch   it!", "Look\nout!"}},
				{Label: "Caption", Lines: []string{"Later that day…"}},
				{Label: "Sound effect", Lines: []string{"  "}},
			}},
		{Label: "Page 2", Number: "2", Image: testImage("png", 800, 1200),
			Semantics: "bodymatter", Landmark: "bodymatter",
			Transcript: []TranscriptPart{{Label: "Speech", Lines: []string{`She said "run."`}}}},
		{Label: "About the creator", Alt: "A portrait of the author.", Image: testImage("jpeg", 800, 1200),
			Semantics: "backmatter", Landmark: "backmatter"},
	}
	return book
}

// A page carries more than its image. The lettering a page shows is voiced
// after its description — grouped and labelled, a line the description
// already quotes left out — and never passes for a description itself; and
// the book's parts are named for reading systems, on each body and in the
// landmarks navigation, one landmark per type.
func TestWriteVoicesLetteringAndNamesTheParts(t *testing.T) {
	book := publishingTestBook()
	data, err := Bytes(book)
	if err != nil {
		t.Fatalf("Bytes returned error: %v", err)
	}
	if report := Check(data); !report.Valid() || len(report.Warnings) != 0 {
		t.Fatalf("Check on the writer's own output = %+v", report)
	}
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("zip: %v", err)
	}

	// The description leads; the lettering follows by group. "Punch it!" is
	// already quoted in the description and is not repeated; "Look out!" had
	// a line break of its own and reads as one line; the blank sound effect
	// names no group at all.
	if page := readEntry(t, reader, "OEBPS/page-0003.xhtml"); !strings.Contains(page,
		`alt="The checkout aisle. &quot;Punch it!&quot; someone says. Speech: &quot;Look out!&quot;. Caption: &quot;Later that day…&quot;."`) {
		t.Fatalf("page 3's text alternative is not the description plus its lettering:\n%s", page)
	}
	// With no description the label stands in, and a quote inside a line
	// turns typographic so the wrapping quotes stay the only straight ones.
	if page := readEntry(t, reader, "OEBPS/page-0004.xhtml"); !strings.Contains(page,
		`alt="Page 2. Speech: &quot;She said “run.”&quot;."`) {
		t.Fatalf("page 4's text alternative is not its label plus its lettering:\n%s", page)
	}
	// The transcript is not a description: page 4 is still undescribed, so
	// the package makes no alternative-text claim.
	if pkg := readEntry(t, reader, PackageEntry); strings.Contains(pkg, "accessibilityFeature") {
		t.Fatalf("a transcript alone earned an accessibility claim:\n%s", pkg)
	}

	// Each body says where it sits; the cover's says nothing it was not told.
	for entry, want := range map[string]string{
		"OEBPS/page-0001.xhtml": "<body>",
		"OEBPS/page-0002.xhtml": `<body epub:type="frontmatter titlepage">`,
		"OEBPS/page-0003.xhtml": `<body epub:type="bodymatter">`,
		"OEBPS/page-0005.xhtml": `<body epub:type="backmatter">`,
	} {
		if page := readEntry(t, reader, entry); !strings.Contains(page, want) {
			t.Fatalf("%s misses %q:\n%s", entry, want, page)
		}
	}

	// One landmark per type in reading order: the second page to claim
	// bodymatter is not a landmark, and a landmark with no text of its own
	// takes its page's label.
	nav := readEntry(t, reader, NavEntry)
	want := `  <nav epub:type="landmarks" id="landmarks" hidden="hidden">
    <h1>Landmarks</h1>
    <ol>
      <li><a epub:type="cover" href="page-0001.xhtml">Cover</a></li>
      <li><a epub:type="titlepage" href="page-0002.xhtml">Title &amp; copyright</a></li>
      <li><a epub:type="bodymatter" href="page-0003.xhtml">Start of content</a></li>
      <li><a epub:type="backmatter" href="page-0005.xhtml">About the creator</a></li>
    </ol>
  </nav>
`
	if !strings.Contains(nav, want) {
		t.Fatalf("the landmarks navigation is not one entry per type in reading order:\n%s", nav)
	}
}

// sizedBook is testBook with its pages redrawn at the given sizes.
func sizedBook(direction string, sizes [][2]int) Book {
	book := testBook(direction)
	book.Pages = nil
	for index, size := range sizes {
		book.Pages = append(book.Pages, Page{Label: fmt.Sprintf("Page %d", index+1), Image: testImage("jpeg", size[0], size[1])})
	}
	return book
}

func TestWriteIsDeterministic(t *testing.T) {
	first, err := Bytes(testBook("ltr"))
	if err != nil {
		t.Fatalf("Bytes: %v", err)
	}
	second, err := Bytes(testBook("ltr"))
	if err != nil {
		t.Fatalf("Bytes: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("two builds of the same book differ")
	}
	// The same book reading the other way is a different file.
	if mirrored, _ := Bytes(testBook("rtl")); bytes.Equal(first, mirrored) {
		t.Fatal("the reading direction did not change the package")
	}
}

func TestWriteRefusesWhatItCannotBuild(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Book)
		want   string
	}{
		{"no identifier", func(b *Book) { b.Metadata.Identifier = "" }, "identifier"},
		{"bare identifier", func(b *Book) { b.Metadata.Identifier = "abc123" }, "URN"},
		{"no title", func(b *Book) { b.Metadata.Title = " " }, "title"},
		{"no language", func(b *Book) { b.Metadata.Language = "" }, "language"},
		{"no modified", func(b *Book) { b.Metadata.Modified = time.Time{} }, "modification time"},
		{"no pages", func(b *Book) { b.Pages = nil }, "at least one page"},
		{"webp page", func(b *Book) { b.Pages[0].Image.MediaType = "image/webp" }, "JPEG or PNG"},
		{"unmeasured page", func(b *Book) { b.Pages[1].Image.Width = 0 }, "unmeasured"},
		{"bad direction", func(b *Book) { b.Metadata.ReadingDirection = "vertical" }, "ltr or rtl"},
		{"unknown landmark", func(b *Book) { b.Pages[1].Landmark = "introduction" }, "landmark \"introduction\""},
		{"unknown semantic", func(b *Book) { b.Pages[1].Semantics = "bodymatter colophon" }, `semantics "bodymatter colophon"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			book := testBook("ltr")
			tc.mutate(&book)
			_, err := Bytes(book)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Bytes error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestCheckRejectsBrokenContainers(t *testing.T) {
	valid, err := Bytes(testBook("ltr"))
	if err != nil {
		t.Fatalf("Bytes: %v", err)
	}

	// A container whose mimetype entry is not the clean first entry: written
	// the streaming way, it deflates the mimetype and defers sizes.
	var streamed bytes.Buffer
	zw := zip.NewWriter(&streamed)
	w, _ := zw.Create(MimeTypeEntry)
	w.Write([]byte(MimeType))
	zw.Close()
	if report := Check(streamed.Bytes()); len(report.Errors) == 0 {
		t.Fatal("Check accepted a compressed mimetype entry with a data descriptor")
	}

	// mimetype not first: rebuild with the entries in the wrong order.
	swapped := rebuild(t, valid, passthrough, func(entries []rawEntry) []rawEntry {
		entries[0], entries[1] = entries[1], entries[0]
		return entries
	})
	if report := Check(swapped); !reports(report, "first entry") {
		t.Fatalf("Check accepted a container whose first entry is not mimetype: %v", report.Errors)
	}

	// Package-level violations, rebuilt with one edit each.
	cases := []struct {
		name string
		edit func(string) string
		want string
	}{
		{"reflowable", func(s string) string { return strings.Replace(s, ">pre-paginated<", ">reflowable<", 1) }, "pre-paginated"},
		{"layout twice", func(s string) string {
			return strings.Replace(s, `<meta property="rendition:layout">pre-paginated</meta>`, `<meta property="rendition:layout">pre-paginated</meta><meta property="rendition:layout">pre-paginated</meta>`, 1)
		}, "exactly one"},
		{"no modified", func(s string) string {
			return strings.Replace(s, `<meta property="dcterms:modified">2026-12-03T09:30:00Z</meta>`, "", 1)
		}, "exactly one"},
		{"bad modified", func(s string) string { return strings.Replace(s, "2026-12-03T09:30:00Z", "2026-12-03", 1) }, "timestamp"},
		{"two covers", func(s string) string {
			return strings.Replace(s, `id="img-page-0002" href="images/page-0002.jpg"`, `id="img-page-0002" href="images/page-0002.jpg" properties="cover-image"`, 1)
		}, "at most one"},
		{"dangling idref", func(s string) string {
			return strings.Replace(s, `<itemref idref="page-0003"/>`, `<itemref idref="page-9999"/>`, 1)
		}, "names no manifest item"},
		{"no nav", func(s string) string { return strings.Replace(s, ` properties="nav"`, "", 1) }, "nav property"},
		{"undeclared resource", func(s string) string {
			return strings.Replace(s, `<item id="css" href="page.css" media-type="text/css"/>`, "", 1)
		}, "not in the manifest"},
		{"bad direction", func(s string) string {
			return strings.Replace(s, `page-progression-direction="ltr"`, `page-progression-direction="up"`, 1)
		}, "ltr, rtl, or default"},
		// Kindle's fixed-layout metadata, without which Amazon's converter
		// carries no book type, and no original resolution on a mixed book.
		{"no original-resolution", func(s string) string {
			return strings.Replace(s, `<meta name="original-resolution" content="800x1200"/>`, "", 1)
		}, "original-resolution tags"},
		{"original-resolution not a size", func(s string) string {
			return strings.Replace(s, `<meta name="original-resolution" content="800x1200"/>`, `<meta name="original-resolution" content="auto"/>`, 1)
		}, "widthxheight"},
		{"original-resolution in no page's shape", func(s string) string {
			return strings.Replace(s, `<meta name="original-resolution" content="800x1200"/>`, `<meta name="original-resolution" content="1200x800"/>`, 1)
		}, "no page is in that proportion"},
		{"no book-type", func(s string) string {
			return strings.Replace(s, `<meta name="book-type" content="comic"/>`, "", 1)
		}, "book-type tags"},
		{"a children's book-type", func(s string) string {
			return strings.Replace(s, `<meta name="book-type" content="comic"/>`, `<meta name="book-type" content="children"/>`, 1)
		}, `book-type is "children"`},
		{"no writing mode", func(s string) string {
			return strings.Replace(s, `<meta name="primary-writing-mode" content="horizontal-lr"/>`, "", 1)
		}, "primary-writing-mode tags"},
		{"a writing mode against the spine", func(s string) string {
			return strings.Replace(s, `<meta name="primary-writing-mode" content="horizontal-lr"/>`, `<meta name="primary-writing-mode" content="horizontal-rl"/>`, 1)
		}, "must agree"},
		// Kobo's spread and cover tags: stated once, in vocabulary, and naming
		// the item cover-image sits on.
		{"no spread", func(s string) string {
			return strings.Replace(s, `<meta property="rendition:spread">auto</meta>`, "", 1)
		}, "rendition:spread properties"},
		{"spread twice", func(s string) string {
			return strings.Replace(s, `<meta property="rendition:spread">auto</meta>`, `<meta property="rendition:spread">auto</meta><meta property="rendition:spread">auto</meta>`, 1)
		}, "2 rendition:spread properties"},
		{"a spread outside the vocabulary", func(s string) string {
			return strings.Replace(s, `<meta property="rendition:spread">auto</meta>`, `<meta property="rendition:spread">together</meta>`, 1)
		}, `rendition:spread is "together"`},
		{"a spread pairing pages in portrait", func(s string) string {
			return strings.Replace(s, `<meta property="rendition:spread">auto</meta>`, `<meta property="rendition:spread">both</meta>`, 1)
		}, `rendition:spread is "both"`},
		{"no cover tag", func(s string) string {
			return strings.Replace(s, `<meta name="cover" content="img-page-0001"/>`, "", 1)
		}, `carries cover-image but no meta name="cover" names it`},
		{"a cover tag naming another item", func(s string) string {
			return strings.Replace(s, `<meta name="cover" content="img-page-0001"/>`, `<meta name="cover" content="img-page-0002"/>`, 1)
		}, "must name one item"},
		{"a cover tag with no cover-image property", func(s string) string {
			return strings.Replace(s, ` properties="cover-image"`, "", 1)
		}, "no manifest item carries the cover-image property"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mutated := rebuild(t, valid, func(name string, data []byte) (string, []byte, bool) {
				if name == PackageEntry {
					return name, []byte(tc.edit(string(data))), false
				}
				return name, data, false
			}, nil)
			if report := Check(mutated); !reports(report, tc.want) {
				t.Fatalf("Check errors = %v, want one containing %q", report.Errors, tc.want)
			}
		})
	}
	// The landmarks navigation and the bodies' semantics are held to the same
	// rules the writer follows: every landmark link typed, pointing at a
	// page, one type naming a page once, and no term the vocabulary lacks.
	coverLink := `<a epub:type="cover" href="page-0001.xhtml">Cover</a>`
	for _, tc := range []struct {
		name, entry, from, to, want string
	}{
		{"untyped landmark link", NavEntry, coverLink, `<a href="page-0001.xhtml">Cover</a>`, "has no epub:type"},
		{"landmark link outside the spine", NavEntry, coverLink, `<a epub:type="cover" href="nav.xhtml">Cover</a>`, "not a page in the reading order"},
		{"one type naming a page twice", NavEntry, coverLink, coverLink + coverLink, "may name a page once"},
		{"a term outside the vocabulary", NavEntry, coverLink, `<a epub:type="introduction" href="page-0001.xhtml">Cover</a>`, "outside the structural semantics"},
		{"a second landmarks nav", NavEntry, `</body>`, `  <nav epub:type="landmarks" hidden="hidden"><ol><li>` + coverLink + `</li></ol></nav>` + "\n</body>", "at most one"},
		{"an unknown body semantic", "OEBPS/page-0002.xhtml", `<body>`, `<body epub:type="chapter">`, `body has epub:type "chapter"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mutated := rebuild(t, valid, func(name string, data []byte) (string, []byte, bool) {
				if name == tc.entry {
					if !strings.Contains(string(data), tc.from) {
						t.Fatalf("%s no longer contains %q", name, tc.from)
					}
					return name, []byte(strings.Replace(string(data), tc.from, tc.to, 1)), false
				}
				return name, data, false
			}, nil)
			if report := Check(mutated); !reports(report, tc.want) {
				t.Fatalf("Check errors = %v, want one containing %q", report.Errors, tc.want)
			}
		})
	}
	// EPUB's other spread values stay legal: only both is refused, on Kobo's word.
	for _, value := range []string{"none", "landscape", "portrait"} {
		legal := rebuild(t, valid, func(name string, data []byte) (string, []byte, bool) {
			if name == PackageEntry {
				return name, []byte(strings.Replace(string(data), `<meta property="rendition:spread">auto</meta>`, `<meta property="rendition:spread">`+value+`</meta>`, 1)), false
			}
			return name, data, false
		}, nil)
		if report := Check(legal); !report.Valid() {
			t.Fatalf("Check refused rendition:spread %q: %v", value, report.Errors)
		}
	}

	// A page whose viewport is missing, and an image that is not declared.
	noViewport := rebuild(t, valid, func(name string, data []byte) (string, []byte, bool) {
		if name == "OEBPS/page-0002.xhtml" {
			return name, []byte(strings.Replace(string(data), `<meta name="viewport" content="width=800,height=1200"/>`, "", 1)), false
		}
		return name, data, false
	}, nil)
	if report := Check(noViewport); !reports(report, "viewport") {
		t.Fatalf("Check accepted a page with no viewport: %v", report.Errors)
	}
	dangling := rebuild(t, valid, func(name string, data []byte) (string, []byte, bool) {
		if name == "OEBPS/page-0002.xhtml" {
			return name, []byte(strings.Replace(string(data), "images/page-0002.jpg", "images/elsewhere.jpg", 1)), false
		}
		return name, data, false
	}, nil)
	if report := Check(dangling); !reports(report, "not a manifest resource") {
		t.Fatalf("Check accepted a page pointing at an undeclared image: %v", report.Errors)
	}
	// Not a ZIP at all.
	if report := Check([]byte("PK\x03\x04 nope")); report.Valid() || len(report.Errors) == 0 {
		t.Fatalf("Check accepted garbage: %+v", report)
	}
}

// rawEntry is a container entry for the test zip builder.
type rawEntry struct {
	name string
	data []byte
}

// rebuild rewrites a valid container entry by entry — every entry comes back
// from mutate, which may edit or drop it — and then lets reorder permute the
// entries, the way a broken container's order would differ.
func rebuild(t *testing.T, data []byte, mutate func(name string, data []byte) (string, []byte, bool), reorder func([]rawEntry) []rawEntry) []byte {
	t.Helper()
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("zip: %v", err)
	}
	entries := []rawEntry{}
	for _, file := range reader.File {
		name, content, drop := mutate(file.Name, []byte(readEntry(t, reader, file.Name)))
		if !drop {
			entries = append(entries, rawEntry{name, content})
		}
	}
	if reorder != nil {
		entries = reorder(entries)
	}
	files := []zipraw.Entry{}
	for _, entry := range entries {
		deflate := strings.HasSuffix(entry.name, ".xhtml") || strings.HasSuffix(entry.name, ".opf") || strings.HasSuffix(entry.name, ".css") || strings.HasSuffix(entry.name, ".xml")
		files = append(files, zipraw.Entry{Name: entry.name, Data: entry.data, Deflate: deflate})
	}
	b, err := zipraw.Bytes(files, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	return b
}

func passthrough(name string, data []byte) (string, []byte, bool) {
	return name, data, false
}

func readEntry(t *testing.T, reader *zip.Reader, name string) string {
	t.Helper()
	for _, file := range reader.File {
		if file.Name != name {
			continue
		}
		rc, err := file.Open()
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		defer rc.Close()
		var buf bytes.Buffer
		if _, err := buf.ReadFrom(rc); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return buf.String()
	}
	t.Fatalf("%s is not in the archive", name)
	return ""
}

func reports(report Report, want string) bool {
	for _, problem := range report.Errors {
		if strings.Contains(problem, want) {
			return true
		}
	}
	return false
}

func TestViewportSizeAndNames(t *testing.T) {
	cases := []struct {
		content string
		width   int
		height  int
		ok      bool
	}{
		{"width=800, height=1200", 800, 1200, true},
		{"height=1200,width=800", 800, 1200, true},
		{"width=device-width, height=1200", 0, 0, false},
		{"width=800", 0, 0, false},
		{"width=800, width=900, height=1200", 0, 0, false},
		{"width=0, height=1200", 0, 0, false},
	}
	for _, tc := range cases {
		width, height, ok := viewportSize(tc.content)
		if ok != tc.ok || (ok && (width != tc.width || height != tc.height)) {
			t.Fatalf("viewportSize(%q) = %d, %d, %v", tc.content, width, height, ok)
		}
	}
	for name, want := range map[string]string{
		"OEBPS/page.xhtml":    "",
		"/etc/passwd":         "absolute",
		"OEBPS/../secret":     "climbs out",
		"OEBPS/a\"b":          "must not use",
		"OEBPS/\\page":        "backslash",
		"OEBPS/page.":         "period",
		"OEBPS/my page.xhtml": "",
	} {
		if got := entryNameProblem(name); (got == "") != (want == "") || (want != "" && !strings.Contains(got, want)) {
			t.Fatalf("entryNameProblem(%q) = %q, want it to contain %q", name, got, want)
		}
	}
	// Amazon's widthxheight spelling, and its proportion rule.
	for content, want := range map[string]bool{"800x1200": true, " 1655x2560 ": true, "800": false, "800x": false, "0x1200": false, "800 X 1200": false, "auto": false, "800x1200x1": false} {
		if _, _, ok := pixelPair(content); ok != want {
			t.Fatalf("pixelPair(%q) parses = %v, want %v", content, ok, want)
		}
	}
	viewports := map[[2]int]bool{{800, 1200}: true, {2560, 1655}: true}
	for _, tc := range []struct {
		width, height int
		want          bool
	}{
		{800, 1200, true},   // a page's own size
		{1655, 2482, true},  // the same shape restated at another scale
		{1200, 800, false},  // transposed
		{1000, 1000, false}, // a shape no page has
		{0, 100, false},
	} {
		if got := inProportion(tc.width, tc.height, viewports); got != tc.want {
			t.Fatalf("inProportion(%d, %d) = %v, want %v", tc.width, tc.height, got, tc.want)
		}
	}
	if inProportion(800, 1200, nil) {
		t.Fatal("inProportion matched a book with no viewports")
	}
}

// TestWriteGoldenForEPUBCheck writes the sample books CI hands to EPUBCheck.
// It needs a directory to write into, so it only runs when
// ATELIER_EPUB_GOLDEN_DIR is set; otherwise there is nothing to assert
// beyond the tests above.
func TestWriteGoldenForEPUBCheck(t *testing.T) {
	dir := os.Getenv("ATELIER_EPUB_GOLDEN_DIR")
	if dir == "" {
		t.Skip("ATELIER_EPUB_GOLDEN_DIR is not set; set it to write the sample books for EPUBCheck")
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	for _, direction := range []string{"ltr", "rtl"} {
		data, err := Bytes(testBook(direction))
		if err != nil {
			t.Fatalf("Bytes(%s): %v", direction, err)
		}
		if report := Check(data); !report.Valid() {
			t.Fatalf("Check rejected the golden %s book: %v", direction, report.Errors)
		}
		if err := os.WriteFile(filepath.Join(dir, "golden-comic-"+direction+".epub"), data, 0644); err != nil {
			t.Fatalf("write golden book: %v", err)
		}
	}
	// The third book carries the publishing pages — typed front and back
	// matter, their landmarks and body semantics, and transcripts — so
	// EPUBCheck judges those constructs too.
	data, err := Bytes(publishingTestBook())
	if err != nil {
		t.Fatalf("Bytes(publishing): %v", err)
	}
	if report := Check(data); !report.Valid() {
		t.Fatalf("Check rejected the golden publishing book: %v", report.Errors)
	}
	if err := os.WriteFile(filepath.Join(dir, "golden-comic-publishing.epub"), data, 0644); err != nil {
		t.Fatalf("write golden publishing book: %v", err)
	}
}

// TestLiveKindlePreviewerAcceptsTheSampleBooks hands the sample books to
// Amazon's own converter — the tool its guidelines tell publishers to test an
// EPUB with. Every book must convert with no errors and no quality issues,
// and the Mobi it writes must carry the metadata Kindle reads — the book
// type, and an original resolution even on a book of mixed shapes, which the
// converter cannot infer. The check spends nothing. Set the variable to
// Kindle Previewer's command line (Homebrew's cask links it as
// kindlepreviewer4):
//
//	ATELIER_LIVE_KINDLE_PREVIEWER=kindlepreviewer4 go test -run TestLiveKindlePreviewer -v ./internal/epubfxl
func TestLiveKindlePreviewerAcceptsTheSampleBooks(t *testing.T) {
	command := os.Getenv("ATELIER_LIVE_KINDLE_PREVIEWER")
	if command == "" {
		t.Skip("set ATELIER_LIVE_KINDLE_PREVIEWER to the kindlepreviewer4 command to run Amazon's converter on the sample books")
	}
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	for _, sample := range []struct {
		name       string
		book       Book
		resolution string
	}{
		{"left-to-right", testBook("ltr"), "800x1200"},
		{"right-to-left", testBook("rtl"), "800x1200"},
		// The case the converter cannot infer: no one page size describes the book.
		{"mixed shapes", sizedBook("ltr", [][2]int{{800, 1200}, {827, 1280}, {827, 1280}, {1280, 827}, {827, 1280}}), "827x1280"},
	} {
		t.Run(sample.name, func(t *testing.T) {
			data, err := Bytes(sample.book)
			if err != nil {
				t.Fatalf("Bytes: %v", err)
			}
			epub := filepath.Join(dir, sample.name+".epub")
			if err := os.WriteFile(epub, data, 0644); err != nil {
				t.Fatalf("write the book: %v", err)
			}
			// The converter insists on an output folder that already exists.
			output := filepath.Join(dir, sample.name+"-out")
			if err := os.MkdirAll(output, 0755); err != nil {
				t.Fatalf("make the output folder: %v", err)
			}
			log, err := exec.CommandContext(ctx, command, epub, "--convert", "--output", output+"/").CombinedOutput()
			if err != nil {
				t.Fatalf("Kindle Previewer: %v\n%s", err, log)
			}

			// The summary is one row: what converted, and how cleanly.
			summary := kindleSummary(t, filepath.Join(output, "Summary_Log.csv"))
			for column, want := range map[string]string{"Conversion Status": "Success", "Error Count": "0", "Quality Issue Count": "0"} {
				if got := summary[column]; got != want {
					t.Fatalf("%s = %q, want %q\n%s", column, got, want, log)
				}
			}

			// What Kindle is handed: the book-level records of the converted file.
			mobis, err := filepath.Glob(filepath.Join(output, "Mobi", "*.mobi"))
			if err != nil || len(mobis) != 1 {
				t.Fatalf("Kindle Previewer wrote %d Mobi files (err %v), want one\n%s", len(mobis), err, log)
			}
			mobi, err := os.ReadFile(mobis[0])
			if err != nil {
				t.Fatalf("read the Mobi: %v", err)
			}
			carried := kindleEXTH(mobi)
			for _, want := range []string{"comic", sample.resolution} {
				if !slices.Contains(carried, want) {
					t.Fatalf("Kindle's file does not carry %q; its records are %q", want, carried)
				}
			}
		})
	}
}

// kindleSummary reads the converter's Summary_Log.csv, keyed by column name.
// The file opens with a byte-order mark, which the CSV reader would otherwise
// take for part of the first column's name.
func kindleSummary(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("Kindle Previewer wrote no summary: %v", err)
	}
	records, err := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(data, []byte("\ufeff")))).ReadAll()
	if err != nil || len(records) != 2 {
		t.Fatalf("Kindle Previewer's summary = %q (err %v), want a header and one row", records, err)
	}
	summary := map[string]string{}
	for index, column := range records[0] {
		summary[column] = records[1][index]
	}
	return summary
}

// kindleEXTH returns the payloads of the EXTH records on a Mobi file's KF8
// header — the book-level metadata Amazon's converter writes for Kindle. A
// Mobi is a Palm database of records; a header record is the 16-byte PalmDOC
// header followed by MOBI, and the EXTH follows the MOBI header.
func kindleEXTH(mobi []byte) []string {
	if len(mobi) < 78 {
		return nil
	}
	u16 := func(at int) int { return int(binary.BigEndian.Uint16(mobi[at : at+2])) }
	u32 := func(at int) int { return int(binary.BigEndian.Uint32(mobi[at : at+4])) }
	count := u16(76)
	var payloads []string
	for index := 0; index < count; index++ {
		entry := 78 + 8*index
		start, end := u32(entry), len(mobi)
		if index+1 < count {
			end = u32(entry + 8)
		}
		if start > end || end > len(mobi) {
			continue
		}
		record := mobi[start:end]
		if len(record) < 0x94 || string(record[16:20]) != "MOBI" {
			continue
		}
		position := 16 + int(binary.BigEndian.Uint32(record[20:24]))
		if binary.BigEndian.Uint32(record[0x80:0x84])&0x40 == 0 || position+12 > len(record) || string(record[position:position+4]) != "EXTH" {
			continue
		}
		position += 12
		payloads = nil // the last header carrying records is the KF8 one
		for n, total := 0, int(binary.BigEndian.Uint32(record[position-4:position])); n < total; n++ {
			if position+8 > len(record) {
				break
			}
			length := int(binary.BigEndian.Uint32(record[position+4 : position+8]))
			if length < 8 || position+length > len(record) {
				break
			}
			payloads = append(payloads, string(record[position+8:position+length]))
			position += length
		}
	}
	return payloads
}

// The tree reader the checker uses resolves a default namespace and keeps
// prefixed attributes addressable — the two shapes the EPUB documents have.
func TestParseXMLNamespaces(t *testing.T) {
	root, err := parseXML([]byte(`<?xml version="1.0"?><!DOCTYPE html><html xmlns="http://www.w3.org/1999/xhtml" xmlns:epub="http://www.idpf.org/2007/ops" xml:lang="en"><body><nav epub:type="toc" hidden="hidden"><ol><li><a href="p.xhtml">P</a></li></ol></nav></body></html>`))
	if err != nil {
		t.Fatalf("parseXML: %v", err)
	}
	nav := root.child("body").child("nav")
	if nav == nil || nav.attrs["epub:type"] != "toc" || nav.attrs["hidden"] != "hidden" || root.attrs["xml:lang"] != "en" {
		t.Fatalf("nav = %+v, root attrs = %v", nav, root.attrs)
	}
	if anchor := nav.child("ol").child("li").child("a"); anchor == nil || anchor.text != "P" {
		t.Fatalf("the tree lost the anchor: %+v", nav)
	}
	if _, err := parseXML([]byte("<a><b></a>")); err == nil {
		t.Fatal("parseXML accepted a mismatched end tag")
	}
}
