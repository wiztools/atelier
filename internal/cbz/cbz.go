// Package cbz writes and checks CBZ comic-book archives: a ZIP of ordered
// page images under zero-padded, sequential names, with an optional
// ComicInfo.xml carrying the book's metadata in the vocabulary comic readers
// share. It depends on nothing in main, like the EPUB package beside it.
//
// A CBZ has no official specification — it is "a ZIP a comic reader will
// open" — so the writer follows the conventions every reader relies on:
// pages named so that alphabetical order IS reading order, images stored
// uncompressed, and metadata in ComicRack's ComicInfo.xml dialect (the one
// readers actually parse). Check verifies those conventions.
package cbz

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"atelier/internal/zipraw"
)

// InfoEntry is the metadata file's name at the archive root.
const InfoEntry = "ComicInfo.xml"

// Page type vocabulary — ComicRack's, which readers use to pick the cover.
const (
	CoverNone  = ""
	CoverFront = "FrontCover"
	CoverBack  = "BackCover"
)

// ageRatings is ComicRack's closed vocabulary for AgeRating.
var ageRatings = map[string]bool{"Everyone": true, "Teen": true, "Mature": true, "Adult": true, "X18": true, "Pending": true, "Unknown": true}

// Metadata is what ComicInfo.xml carries. Every field is optional; an empty
// one is omitted from the file.
type Metadata struct {
	Title       string
	Series      string
	Number      string
	Summary     string
	Writer      string
	Penciller   string
	Publisher   string
	Year        string
	Month       string
	Day         string
	LanguageISO string
	ISBN        string
	AgeRating   string // one of ComicRack's values, or ""
	Notes       string
}

// Page is one archive image.
type Page struct {
	Image     []byte
	Extension string // ".jpg" or ".png"
	Width     int
	Height    int
	Cover     string // "", CoverFront, or CoverBack
}

// Book is a whole archive: its pages in reading order and, when Metadata is
// set, the metadata file beside them.
type Book struct {
	Metadata *Metadata
	Pages    []Page
	Modified time.Time
}

// Bytes assembles the archive in memory.
func Bytes(book Book) ([]byte, error) {
	var buf bytes.Buffer
	if err := Write(&buf, book); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Write assembles the archive and streams it to w: each page under its
// zero-padded number, the metadata file last.
func Write(w io.Writer, book Book) error {
	entries, err := book.entries()
	if err != nil {
		return err
	}
	return zipraw.Write(w, entries, book.Modified)
}

func (book Book) entries() ([]zipraw.Entry, error) {
	if len(book.Pages) == 0 {
		return nil, errors.New("a CBZ needs at least one page")
	}
	if book.Metadata != nil && book.Metadata.AgeRating != "" && !ageRatings[book.Metadata.AgeRating] {
		return nil, fmt.Errorf("age rating %q is not one comic readers know (%s)", book.Metadata.AgeRating, "Everyone, Teen, Mature, Adult, X18, Pending, Unknown")
	}
	entries := make([]zipraw.Entry, 0, len(book.Pages)+1)
	for index, page := range book.Pages {
		if page.Extension != ".jpg" && page.Extension != ".png" {
			return nil, fmt.Errorf("page %d is a %s image; a CBZ page is a JPEG or PNG", index+1, page.Extension)
		}
		if len(page.Image) == 0 {
			return nil, fmt.Errorf("page %d has no image", index+1)
		}
		entries = append(entries, zipraw.Entry{Name: PageName(index, page.Extension), Data: page.Image})
	}
	if book.Metadata != nil {
		info, err := book.comicInfo()
		if err != nil {
			return nil, err
		}
		entries = append(entries, zipraw.Entry{Name: InfoEntry, Data: info, Deflate: true})
	}
	return entries, nil
}

// PageName is a page's archive name: four digits, so alphabetical order is
// reading order up to 9,999 pages.
func PageName(index int, extension string) string {
	return fmt.Sprintf("%04d%s", index, extension)
}

// --- ComicInfo.xml --------------------------------------------------------

// comicInfoDocument mirrors the elements of ComicRack's ComicInfo.xml this
// writer fills. Elements are ordered the way ComicRack wrote them; an empty
// element is omitted.
type comicInfoDocument struct {
	XMLName     xml.Name        `xml:"ComicInfo"`
	XSD         string          `xml:"xmlns:xsd,attr"`
	XSI         string          `xml:"xmlns:xsi,attr"`
	Title       string          `xml:"Title,omitempty"`
	Series      string          `xml:"Series,omitempty"`
	Number      string          `xml:"Number,omitempty"`
	Summary     string          `xml:"Summary,omitempty"`
	Writer      string          `xml:"Writer,omitempty"`
	Penciller   string          `xml:"Penciller,omitempty"`
	Publisher   string          `xml:"Publisher,omitempty"`
	Year        string          `xml:"Year,omitempty"`
	Month       string          `xml:"Month,omitempty"`
	Day         string          `xml:"Day,omitempty"`
	LanguageISO string          `xml:"LanguageISO,omitempty"`
	ISBN        string          `xml:"ISBN,omitempty"`
	AgeRating   string          `xml:"AgeRating,omitempty"`
	Notes       string          `xml:"Notes,omitempty"`
	PageCount   int             `xml:"PageCount"`
	Pages       []comicInfoPage `xml:"Pages>Page"`
}

type comicInfoPage struct {
	Image       int    `xml:"Image,attr"`
	Type        string `xml:"Type,attr,omitempty"`
	ImageSize   int    `xml:"ImageSize,attr,omitempty"`
	ImageWidth  int    `xml:"ImageWidth,attr,omitempty"`
	ImageHeight int    `xml:"ImageHeight,attr,omitempty"`
}

// comicInfo renders ComicInfo.xml. The page list records every page's
// dimensions and file size, and marks the covers.
func (book Book) comicInfo() ([]byte, error) {
	metadata := book.Metadata
	document := comicInfoDocument{
		XSD:         "http://www.w3.org/2001/XMLSchema",
		XSI:         "http://www.w3.org/2001/XMLSchema-instance",
		Title:       metadata.Title,
		Series:      metadata.Series,
		Number:      metadata.Number,
		Summary:     metadata.Summary,
		Writer:      metadata.Writer,
		Penciller:   metadata.Penciller,
		Publisher:   metadata.Publisher,
		Year:        metadata.Year,
		Month:       metadata.Month,
		Day:         metadata.Day,
		LanguageISO: metadata.LanguageISO,
		ISBN:        metadata.ISBN,
		AgeRating:   metadata.AgeRating,
		Notes:       metadata.Notes,
		PageCount:   len(book.Pages),
		Pages:       make([]comicInfoPage, len(book.Pages)),
	}
	for index, page := range book.Pages {
		document.Pages[index] = comicInfoPage{
			Image:       index,
			Type:        page.Cover,
			ImageSize:   len(page.Image),
			ImageWidth:  page.Width,
			ImageHeight: page.Height,
		}
	}
	data, err := xml.MarshalIndent(document, "", "  ")
	if err != nil {
		return nil, err
	}
	return append([]byte(xml.Header), append(data, '\n')...), nil
}

// --- the checker ----------------------------------------------------------

// Report is what Check found about an archive.
type Report struct {
	Errors   []string
	Warnings []string
	Pages    int
}

// Valid reports whether the archive passed: no errors.
func (report Report) Valid() bool {
	return len(report.Errors) == 0
}

var pageNamePattern = regexp.MustCompile(`^(\d{4})(\.jpg|\.jpeg|\.png|\.webp|\.gif)$`)

// Check inspects a CBZ: that it opens, that its pages are named in reading
// order with no gaps or repeats, that each image's bytes match its
// extension, and that ComicInfo.xml is well-formed and agrees with the pages
// it sits beside.
func Check(data []byte) Report {
	report := Report{Errors: []string{}, Warnings: []string{}}
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		report.errorf("the archive is not a readable ZIP archive: %v", err)
		return report
	}
	type page struct {
		name   string
		number int
	}
	pages := []page{}
	seen := map[string]bool{}
	for _, file := range reader.File {
		if seen[file.Name] {
			report.errorf("%s appears twice", file.Name)
		}
		seen[file.Name] = true
		if file.Name == InfoEntry {
			continue
		}
		match := pageNamePattern.MatchString(strings.ToLower(file.Name))
		if !match {
			report.errorf("%q is not a numbered page image (0000.jpg, 0001.png, …)", file.Name)
			continue
		}
		number, _ := strconv.Atoi(file.Name[:4])
		pages = append(pages, page{name: file.Name, number: number})
		if file.Method != zip.Store && file.Method != zip.Deflate {
			report.errorf("%s uses compression method %d", file.Name, file.Method)
		}
	}
	sort.Slice(pages, func(i, j int) bool { return pages[i].number < pages[j].number })
	report.Pages = len(pages)
	if len(pages) == 0 {
		report.errorf("the archive has no pages")
	}
	for index, entry := range pages {
		if entry.number != index {
			report.errorf("page %d is named %s; pages must run 0000, 0001, 0002… with no gaps", index, entry.name)
		}
	}
	// Each image's bytes match its extension.
	for _, entry := range pages {
		for _, file := range reader.File {
			if file.Name != entry.name {
				continue
			}
			rc, err := file.Open()
			if err != nil {
				report.errorf("%s could not be opened: %v", file.Name, err)
				break
			}
			head := make([]byte, 12)
			n, _ := io.ReadFull(rc, head)
			rc.Close()
			if problem := imageMismatches(strings.ToLower(file.Name), head[:n]); problem != "" {
				report.errorf("%s %s", file.Name, problem)
			}
		}
	}
	for _, file := range reader.File {
		if file.Name == InfoEntry {
			report.checkInfo(file)
		}
	}
	return report
}

// checkInfo reads ComicInfo.xml and holds it to the pages beside it.
func (report *Report) checkInfo(file *zip.File) {
	rc, err := file.Open()
	if err != nil {
		report.errorf("%s could not be opened: %v", file.Name, err)
		return
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		report.errorf("%s could not be read: %v", file.Name, err)
		return
	}
	var info comicInfoDocument
	if err := xml.Unmarshal(data, &info); err != nil {
		report.errorf("%s is not well-formed: %v", file.Name, err)
		return
	}
	if info.PageCount != report.Pages {
		report.errorf("ComicInfo.xml records %d pages; the archive holds %d", info.PageCount, report.Pages)
	}
	front := 0
	for _, page := range info.Pages {
		if page.Image < 0 || page.Image >= report.Pages {
			report.errorf("ComicInfo.xml lists a page image %d, which the archive does not have", page.Image)
		}
		switch page.Type {
		case CoverFront:
			front++
			if page.Image != 0 {
				report.errorf("ComicInfo.xml marks page %d as the front cover; the front cover is the first page", page.Image)
			}
		case CoverBack:
			if page.Image != report.Pages-1 {
				report.errorf("ComicInfo.xml marks page %d as the back cover; the back cover is the last page", page.Image)
			}
		case "", "InnerPage":
		default:
			report.warnf("ComicInfo.xml gives page %d the type %q, which some readers do not know", page.Image, page.Type)
		}
	}
	if front > 1 {
		report.errorf("ComicInfo.xml marks %d pages as the front cover; at most one may be", front)
	}
}

func (report *Report) errorf(format string, args ...any) {
	report.Errors = append(report.Errors, fmt.Sprintf(format, args...))
}

func (report *Report) warnf(format string, args ...any) {
	report.Warnings = append(report.Warnings, fmt.Sprintf(format, args...))
}

// imageMismatches names what is wrong with an image's first bytes for the
// extension it carries, or "".
func imageMismatches(name string, head []byte) string {
	isJPEG := len(head) >= 3 && head[0] == 0xff && head[1] == 0xd8 && head[2] == 0xff
	isPNG := len(head) >= 8 && bytes.Equal(head[:8], []byte("\x89PNG\r\n\x1a\n"))
	switch {
	case strings.HasSuffix(name, ".jpg") || strings.HasSuffix(name, ".jpeg"):
		if !isJPEG {
			return "is named as a JPEG but does not start like one"
		}
	case strings.HasSuffix(name, ".png"):
		if !isPNG {
			return "is named as a PNG but does not start like one"
		}
	}
	return ""
}
