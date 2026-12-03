package cbz

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"
	"time"

	"atelier/internal/zipraw"
)

func testBook() Book {
	return Book{
		Modified: time.Date(2026, 12, 3, 9, 30, 0, 0, time.UTC),
		Metadata: &Metadata{
			Title: "No Escaping the Banana", Series: "Fruit on the Run", Number: "2",
			Summary: "A banana escapes the bunch. Nothing is ever simple again.",
			Writer:  "Ada Lovelace", Penciller: "Grace Hopper", Publisher: "Analytical Press",
			Year: "2026", Month: "12", Day: "3", LanguageISO: "en", ISBN: "9780306406157", AgeRating: "Everyone",
		},
		Pages: []Page{
			{Image: testJPEG(8, 12), Extension: ".jpg", Width: 8, Height: 12, Cover: CoverFront},
			{Image: testJPEG(8, 12), Extension: ".jpg", Width: 8, Height: 12},
			{Image: testPNG(8, 12), Extension: ".png", Width: 8, Height: 12, Cover: CoverBack},
		},
	}
}

func testJPEG(width, height int) []byte {
	var buf bytes.Buffer
	jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, width, height)), nil)
	return buf.Bytes()
}

func testPNG(width, height int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	img.Set(0, 0, color.White)
	var buf bytes.Buffer
	png.Encode(&buf, img)
	return buf.Bytes()
}

func TestWriteProducesAnOrderedArchive(t *testing.T) {
	book := testBook()
	data, err := Bytes(book)
	if err != nil {
		t.Fatalf("Bytes returned error: %v", err)
	}
	report := Check(data)
	if !report.Valid() {
		t.Fatalf("Check rejected the writer's own output: %v", report.Errors)
	}
	if report.Pages != 3 {
		t.Fatalf("pages = %d, want 3", report.Pages)
	}
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("zip: %v", err)
	}
	var names []string
	for _, file := range reader.File {
		names = append(names, file.Name)
		if file.Name != InfoEntry && file.Method != zip.Store {
			t.Fatalf("%s is deflated; already-compressed page images are stored", file.Name)
		}
		if strings.HasSuffix(file.Name, ".jpg") && !bytes.HasPrefix(firstBytes(t, file), []byte{0xff, 0xd8, 0xff}) {
			t.Fatalf("%s does not hold the JPEG bytes it was given", file.Name)
		}
	}
	if strings.Join(names, ",") != "0000.jpg,0001.jpg,0002.png,ComicInfo.xml" {
		t.Fatalf("entries = %v", names)
	}

	// The metadata file parses, carries the book, and marks the covers.
	for _, file := range reader.File {
		if file.Name != InfoEntry {
			continue
		}
		raw := firstBytes(t, file)
		if !bytes.HasPrefix(raw, []byte(xml.Header)) {
			t.Fatalf("ComicInfo.xml has no XML declaration:\n%s", raw)
		}
		var info comicInfoDocument
		if err := xml.Unmarshal(raw, &info); err != nil {
			t.Fatalf("ComicInfo.xml does not parse: %v", err)
		}
		if info.Title != "No Escaping the Banana" || info.Series != "Fruit on the Run" || info.Number != "2" || info.PageCount != 3 || info.ISBN != "9780306406157" {
			t.Fatalf("metadata = %+v", info)
		}
		if len(info.Pages) != 3 || info.Pages[0].Type != CoverFront || info.Pages[1].Type != "" || info.Pages[2].Type != CoverBack {
			t.Fatalf("page list = %+v", info.Pages)
		}
		if info.Pages[0].ImageWidth != 8 || info.Pages[0].ImageHeight != 12 || info.Pages[0].ImageSize != len(book.Pages[0].Image) {
			t.Fatalf("page 0 = %+v", info.Pages[0])
		}
	}
	// A second build is byte-identical.
	if again, _ := Bytes(book); !bytes.Equal(data, again) {
		t.Fatal("two builds of the same book differ")
	}
}

func TestWriteWithoutMetadataAndRefusals(t *testing.T) {
	book := testBook()
	book.Metadata = nil
	data, err := Bytes(book)
	if err != nil {
		t.Fatalf("Bytes: %v", err)
	}
	reader, _ := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	for _, file := range reader.File {
		if file.Name == InfoEntry {
			t.Fatal("a book without metadata must not carry a ComicInfo.xml")
		}
	}
	if report := Check(data); !report.Valid() {
		t.Fatalf("Check rejected a metadata-less archive: %v", report.Errors)
	}

	cases := []struct {
		name   string
		mutate func(*Book)
		want   string
	}{
		{"no pages", func(b *Book) { b.Pages = nil }, "at least one page"},
		{"webp page", func(b *Book) { b.Pages[0].Extension = ".webp" }, "JPEG or PNG"},
		{"empty page", func(b *Book) { b.Pages[1].Image = nil }, "no image"},
		{"odd age rating", func(b *Book) { b.Metadata.AgeRating = "PG-13" }, "not one comic readers know"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			book := testBook()
			tc.mutate(&book)
			if _, err := Bytes(book); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Bytes error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestCheckRejectsBrokenArchives(t *testing.T) {
	valid, err := Bytes(testBook())
	if err != nil {
		t.Fatalf("Bytes: %v", err)
	}
	rebuild := func(mutate func(name string, data []byte, index int) (string, []byte)) []byte {
		t.Helper()
		reader, _ := zip.NewReader(bytes.NewReader(valid), int64(len(valid)))
		entries := []entry{}
		for index, file := range reader.File {
			name, data := mutate(file.Name, firstBytes(t, file), index)
			entries = append(entries, entry{name: name, data: data})
		}
		return zipEntries(t, entries)
	}
	if report := Check(rebuild(func(name string, data []byte, index int) (string, []byte) {
		if index == 1 {
			return "0005.jpg", data // a gap in the numbering
		}
		return name, data
	})); !reports(report, "no gaps") {
		t.Fatalf("Check accepted a gap in the page numbers: %v", report.Errors)
	}
	if report := Check(rebuild(func(name string, data []byte, index int) (string, []byte) {
		if index == 1 {
			return "0002.jpg", data // a repeat
		}
		return name, data
	})); !reports(report, "no gaps") {
		t.Fatalf("Check accepted a repeated page number: %v", report.Errors)
	}
	if report := Check(rebuild(func(name string, data []byte, index int) (string, []byte) {
		if index == 0 {
			return "cover.jpg", data // an unnumbered name
		}
		return name, data
	})); !reports(report, "numbered page image") {
		t.Fatalf("Check accepted an unnumbered page: %v", report.Errors)
	}
	if report := Check(rebuild(func(name string, data []byte, index int) (string, []byte) {
		if index == 0 {
			return name, testPNG(8, 12) // PNG bytes under a .jpg name
		}
		return name, data
	})); !reports(report, "does not start like one") {
		t.Fatalf("Check accepted mislabelled image bytes: %v", report.Errors)
	}
	if report := Check(rebuild(func(name string, data []byte, index int) (string, []byte) {
		if name == InfoEntry {
			return name, []byte(strings.Replace(string(data), "<PageCount>3</PageCount>", "<PageCount>7</PageCount>", 1))
		}
		return name, data
	})); !reports(report, "records 7 pages") {
		t.Fatalf("Check accepted a metadata page count that disagrees: %v", report.Errors)
	}
	if report := Check(rebuild(func(name string, data []byte, index int) (string, []byte) {
		if name == InfoEntry {
			return name, []byte("<ComicInfo><PageCount>3</ComicInfo>")
		}
		return name, data
	})); !reports(report, "not well-formed") {
		t.Fatalf("Check accepted a malformed ComicInfo.xml: %v", report.Errors)
	}
	if report := Check([]byte("not a zip")); report.Valid() {
		t.Fatal("Check accepted garbage")
	}
}

type entry struct {
	name string
	data []byte
}

// zipEntries rebuilds an archive from (possibly edited) entries.
func zipEntries(t *testing.T, entries []entry) []byte {
	t.Helper()
	files := make([]zipraw.Entry, 0, len(entries))
	for _, e := range entries {
		files = append(files, zipraw.Entry{Name: e.name, Data: e.data, Deflate: e.name == InfoEntry})
	}
	data, err := zipraw.Bytes(files, time.Date(2026, 12, 3, 9, 30, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	return data
}

func firstBytes(t *testing.T, file *zip.File) []byte {
	t.Helper()
	rc, err := file.Open()
	if err != nil {
		t.Fatalf("open %s: %v", file.Name, err)
	}
	defer rc.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(rc); err != nil {
		t.Fatalf("read %s: %v", file.Name, err)
	}
	return buf.Bytes()
}

func reports(report Report, want string) bool {
	for _, problem := range report.Errors {
		if strings.Contains(problem, want) {
			return true
		}
	}
	return false
}
