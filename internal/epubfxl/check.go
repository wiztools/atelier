package epubfxl

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// Report is what Check found about a container. Errors are conformance
// violations an export must not ship with; Warnings are legal but worth a
// look. Pages is the spine's length.
type Report struct {
	Errors   []string
	Warnings []string
	Pages    int
}

// Valid reports whether the container passed: no errors.
func (report Report) Valid() bool {
	return len(report.Errors) == 0
}

func (report *Report) errorf(format string, args ...any) {
	report.Errors = append(report.Errors, fmt.Sprintf(format, args...))
}

func (report *Report) warnf(format string, args ...any) {
	report.Warnings = append(report.Warnings, fmt.Sprintf(format, args...))
}

// Check inspects an EPUB container byte for byte against the rules a program
// can verify on its own — the OCF storage rules, the package document's
// required metadata (EPUB's, the fixed-layout tags Amazon's Kindle
// guidelines require of a graphic novel, and the spread and cover tags
// Kobo's guidelines read), the manifest and spine's closure,
// the navigation document, and every fixed-layout page's viewport. It is the
// floor under an export, not a replacement for EPUBCheck: it cannot judge
// everything the full specification does.
func Check(data []byte) Report {
	report := Report{Errors: []string{}, Warnings: []string{}}
	if len(data) == 0 {
		report.errorf("the file is empty")
		return report
	}
	// The mimetype rule is about the FIRST LOCAL HEADER, before any reader
	// reaches the central directory — a reader sniffing the file never gets
	// that far.
	header, err := parseLocalHeader(data)
	switch {
	case err != nil:
		report.errorf("%v", err)
	case header.name != MimeTypeEntry:
		report.errorf("the container's first entry is %q; it must be %q", header.name, MimeTypeEntry)
	case header.method != zip.Store:
		report.errorf("the mimetype entry is compressed; it must be stored")
	case header.extraLen != 0:
		report.errorf("the mimetype entry carries a %d-byte extra field; its header must have none", header.extraLen)
	case header.size != uint32(len(MimeType)) || header.uncompressed != uint32(len(MimeType)):
		report.errorf("the mimetype entry's header declares %d/%d bytes; it must declare %d/%d up front", header.size, header.uncompressed, len(MimeType), len(MimeType))
	case header.crc != crc32.ChecksumIEEE([]byte(MimeType)):
		report.errorf("the mimetype entry's checksum does not match %q", MimeType)
	case !bytes.HasPrefix(data[30+int(header.nameLen)+int(header.extraLen):], []byte(MimeType)):
		report.errorf("the mimetype file does not contain exactly %q", MimeType)
	}

	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		report.errorf("the container is not a readable ZIP archive: %v", err)
		return report
	}
	files := map[string]*zip.File{}
	for _, file := range reader.File {
		if problem := entryNameProblem(file.Name); problem != "" {
			report.errorf("entry %q %s", file.Name, problem)
		}
		if file.Method != zip.Store && file.Method != zip.Deflate {
			report.errorf("entry %q uses compression method %d; an EPUB container holds only stored and Deflate entries", file.Name, file.Method)
		}
		if _, duplicate := files[file.Name]; duplicate {
			report.errorf("entry %q appears twice", file.Name)
		}
		files[file.Name] = file
	}
	read := func(name string) ([]byte, bool) {
		file, ok := files[name]
		if !ok {
			report.errorf("%s is missing from the container", name)
			return nil, false
		}
		rc, err := file.Open()
		if err != nil {
			report.errorf("%s could not be opened: %v", name, err)
			return nil, false
		}
		defer rc.Close()
		data, err := io.ReadAll(rc)
		if err != nil {
			report.errorf("%s could not be read: %v", name, err)
			return nil, false
		}
		return data, true
	}

	// container.xml names the package document.
	containerData, ok := read(ContainerEntry)
	if !ok {
		return report
	}
	container, err := parseXML(containerData)
	if err != nil {
		report.errorf("%s is not well-formed XML: %v", ContainerEntry, err)
		return report
	}
	var rootfiles []*xmlNode
	for _, child := range container.descendants() {
		if child.local == "rootfile" {
			rootfiles = append(rootfiles, child)
		}
	}
	if len(rootfiles) == 0 || rootfiles[0].attrs["full-path"] == "" {
		report.errorf("%s names no package document", ContainerEntry)
		return report
	}
	packagePath := rootfiles[0].attrs["full-path"]
	if mediaType := rootfiles[0].attrs["media-type"]; mediaType != mediaTypePackage {
		report.errorf("the package document's media type is %q; it must be %q", mediaType, mediaTypePackage)
	}
	packageData, ok := read(packagePath)
	if !ok {
		return report
	}
	pkg, err := parseXML(packageData)
	if err != nil {
		report.errorf("the package document is not well-formed XML: %v", err)
		return report
	}
	if pkg.local != "package" {
		report.errorf("the package document's root is <%s>; it must be <package>", pkg.local)
		return report
	}
	if version := pkg.attrs["version"]; version != "3.0" {
		report.errorf("the package version is %q; a fixed-layout comic is EPUB 3 (version \"3.0\")", version)
	}
	baseDir := ""
	if slash := strings.LastIndexByte(packagePath, '/'); slash >= 0 {
		baseDir = packagePath[:slash+1]
	}
	resolve := func(href string) string {
		if unescaped, err := url.PathUnescape(href); err == nil {
			href = unescaped
		}
		return baseDir + href
	}

	// --- metadata ---
	metadata := pkg.child("metadata")
	if metadata == nil {
		report.errorf("the package document has no <metadata>")
		return report
	}
	identifiers := metadata.childrenNamed("identifier")
	titles := metadata.childrenNamed("title")
	languages := metadata.childrenNamed("language")
	if len(identifiers) == 0 {
		report.errorf("the package metadata has no dc:identifier")
	}
	if len(titles) == 0 {
		report.errorf("the package metadata has no dc:title")
	}
	if len(languages) == 0 {
		report.errorf("the package metadata has no dc:language")
	}
	if unique := pkg.attrs["unique-identifier"]; unique != "" {
		found := false
		for _, identifier := range identifiers {
			if identifier.attrs["id"] == unique && strings.TrimSpace(identifier.text) != "" {
				found = true
			}
		}
		if !found {
			report.errorf("the package's unique-identifier %q names no dc:identifier", unique)
		}
	} else {
		report.errorf("the package element has no unique-identifier attribute")
	}
	modified, layouts, spreads := 0, 0, 0
	for _, meta := range metadata.childrenNamed("meta") {
		switch meta.attrs["property"] {
		case "dcterms:modified":
			modified++
			if !modifiedPattern.MatchString(strings.TrimSpace(meta.text)) {
				report.errorf("dcterms:modified is %q; it must be a UTC timestamp like 2026-12-03T09:30:00Z", strings.TrimSpace(meta.text))
			}
		case "rendition:layout":
			layouts++
			if value := strings.TrimSpace(meta.text); value != "pre-paginated" {
				report.errorf("rendition:layout is %q; a fixed-layout publication must declare pre-paginated", value)
			}
		case "rendition:spread":
			spreads++
			if value := strings.TrimSpace(meta.text); !slices.Contains(renditionSpreadValues, value) {
				report.errorf("rendition:spread is %q; EPUB 3.3 defines none, landscape, portrait, both, or auto", value)
			} else if value == "both" {
				// Kobo's one warning on the subject: detailed content paired
				// on a portrait screen — graphic novels are its example —
				// may fail its QA and be removed from sale.
				report.errorf("rendition:spread is %q; it pairs single pages on a portrait screen, which Kobo's QA removes a detailed book for — declare auto or landscape", value)
			}
		}
	}
	if modified != 1 {
		report.errorf("the metadata carries %d dcterms:modified properties; it needs exactly one", modified)
	}
	if layouts != 1 {
		report.errorf("the metadata carries %d rendition:layout properties; a fixed-layout publication needs exactly one", layouts)
	}
	if spreads != 1 {
		report.errorf("the metadata carries %d rendition:spread properties; the writer declares exactly one, and Kobo's guidelines ask fixed-layout content to state a value", spreads)
	}

	// --- Kindle's fixed-layout metadata ---
	// Amazon's Publishing Guidelines require the book type and the original
	// resolution of every graphic novel and the writing mode of manga that
	// reads right to left; this writer declares all three, which is what the
	// counts hold it to. Kindle Previewer infers only some of them from the
	// rest of the package: the writing mode from the spine, the original
	// resolution only while every page is one size, and the book type never.
	resolutions, bookTypes, writingModes := 0, 0, 0
	var resolution [2]int
	var resolutionOK bool
	var writing string
	for _, meta := range metadata.childrenNamed("meta") {
		switch meta.attrs["name"] {
		case "original-resolution":
			resolutions++
			width, height, ok := pixelPair(meta.attrs["content"])
			resolution, resolutionOK = [2]int{width, height}, ok
			if !ok {
				report.errorf("original-resolution is %q; it is spelled widthxheight, like 1655x2560", meta.attrs["content"])
			}
		case "book-type":
			bookTypes++
			if value := strings.TrimSpace(meta.attrs["content"]); value != "comic" {
				report.errorf("book-type is %q; a graphic novel declares comic", value)
			}
		case "primary-writing-mode":
			writingModes++
			writing = strings.TrimSpace(meta.attrs["content"])
			if writing != "horizontal-lr" && writing != "horizontal-rl" {
				report.errorf("primary-writing-mode is %q; a comic turns pages left-to-right or right-to-left, horizontal-lr or horizontal-rl", writing)
			}
		}
	}
	if resolutions != 1 {
		report.errorf("the metadata carries %d original-resolution tags; Amazon's Kindle guidelines require exactly one", resolutions)
	}
	if bookTypes != 1 {
		report.errorf("the metadata carries %d book-type tags; Amazon's Kindle guidelines require comic, exactly once", bookTypes)
	}
	if writingModes != 1 {
		report.errorf("the metadata carries %d primary-writing-mode tags; the writer declares exactly one, and Amazon's Kindle guidelines require it of a book that reads right to left", writingModes)
	}
	if pkg.attrs["page-progression-direction"] != "" {
		report.errorf("page-progression-direction belongs on the spine, not the package element")
	}

	// --- Kobo's cover tag ---
	// Kobo's guidelines cite the EPUB 2 spelling — a meta whose content is the
	// cover image's manifest id — as the tag they read for the library
	// thumbnail, so the writer declares it beside EPUB 3's cover-image
	// property. The manifest loop below holds the two to one item.
	legacyCovers, legacyCover := 0, ""
	for _, meta := range metadata.childrenNamed("meta") {
		if meta.attrs["name"] == "cover" {
			legacyCovers++
			legacyCover = strings.TrimSpace(meta.attrs["content"])
		}
	}

	// --- manifest ---
	manifest := pkg.child("manifest")
	spine := pkg.child("spine")
	if manifest == nil || spine == nil {
		report.errorf("the package document needs a <manifest> and a <spine>")
		return report
	}
	type item struct{ id, href, mediaType string }
	items := map[string]item{}  // by id
	byPath := map[string]item{} // by container path
	navCount, coverCount := 0, 0
	coverItem := "" // the manifest id carrying cover-image
	for _, node := range manifest.childrenNamed("item") {
		id, href, mediaType := node.attrs["id"], node.attrs["href"], node.attrs["media-type"]
		path := resolve(href)
		switch {
		case id == "":
			report.errorf("a manifest item (href %q) has no id", href)
		case mediaType == "":
			report.errorf("manifest item %q has no media type", id)
		}
		if _, taken := items[id]; taken && id != "" {
			report.errorf("manifest id %q is used twice", id)
		}
		if _, taken := byPath[path]; taken && href != "" {
			report.errorf("manifest href %q is listed twice", href)
		}
		items[id], byPath[path] = item{id, path, mediaType}, item{id, path, mediaType}
		if _, present := files[path]; !present && href != "" {
			report.errorf("manifest item %q points at %q, which is not in the container", id, path)
		}
		for _, property := range strings.Fields(node.attrs["properties"]) {
			switch property {
			case "nav":
				navCount++
			case "cover-image":
				coverCount++
				coverItem = id
			}
		}
	}
	if navCount != 1 {
		report.errorf("%d manifest items carry the nav property; there must be exactly one", navCount)
	}
	if coverCount > 1 {
		report.errorf("%d manifest items carry the cover-image property; at most one may", coverCount)
	}
	// The property and Kobo's cover tag are one declaration in two spellings.
	switch {
	case legacyCovers > 1:
		report.errorf("the metadata carries %d meta name=\"cover\" tags; at most one may", legacyCovers)
	case coverCount == 1 && legacyCovers == 0:
		report.errorf("manifest item %q carries cover-image but no meta name=\"cover\" names it; Kobo's guidelines read that tag for the library thumbnail", coverItem)
	case legacyCovers == 1 && coverCount == 0:
		report.errorf("the cover tag names %q, but no manifest item carries the cover-image property", legacyCover)
	case legacyCovers == 1 && legacyCover != coverItem:
		report.errorf("the cover tag names %q, but the cover-image property is on %q; the two must name one item", legacyCover, coverItem)
	}
	// Every publication resource is declared: a file the manifest never
	// names is one no reading system can use.
	for name := range files {
		if name == MimeTypeEntry || strings.HasPrefix(name, "META-INF/") {
			continue
		}
		if name == ContainerEntry || name == packagePath {
			continue
		}
		if _, declared := byPath[name]; !declared {
			report.errorf("%s is in the container but not in the manifest", name)
		}
	}
	if _, ok := byPath[ContainerEntry]; ok {
		report.errorf("META-INF/container.xml must not be listed in the manifest")
	}

	// --- spine ---
	itemrefs := spine.childrenNamed("itemref")
	report.Pages = len(itemrefs)
	if len(itemrefs) == 0 {
		report.errorf("the spine is empty")
	}
	if direction := spine.attrs["page-progression-direction"]; direction != "" && direction != "ltr" && direction != "rtl" && direction != "default" {
		report.errorf("the spine's page-progression-direction is %q; it must be ltr, rtl, or default", direction)
	}
	// The writing mode and the progression direction are two spellings of one
	// fact — a book where they disagree has no reading order to follow.
	if direction := spine.attrs["page-progression-direction"]; writingModes == 1 && (direction == "ltr" || direction == "rtl") && writing != writingMode(direction) {
		report.errorf("primary-writing-mode is %q but the spine's page-progression-direction is %q; the two must agree", writing, direction)
	}
	var navPath string
	for _, node := range manifest.childrenNamed("item") {
		if strings.Contains(" "+node.attrs["properties"]+" ", " nav ") {
			navPath = resolve(node.attrs["href"])
		}
	}
	spinePaths := map[string]bool{}
	for _, ref := range spine.childrenNamed("itemref") {
		target, ok := items[ref.attrs["idref"]]
		switch {
		case ref.attrs["idref"] == "":
			report.errorf("an itemref has no idref")
		case !ok:
			report.errorf("the spine's idref %q names no manifest item", ref.attrs["idref"])
		case target.mediaType != mediaTypeXHTML:
			report.errorf("spine item %q is a %s document; a fixed-layout comic page is XHTML", target.id, target.mediaType)
		default:
			spinePaths[target.href] = true
		}
	}
	if report.Pages > 0 && len(spinePaths) == 0 {
		return report
	}

	// --- every page ---
	viewports := map[[2]int]bool{}
	orderedSpine := make([]string, 0, len(itemrefs))
	for _, ref := range itemrefs {
		if target, ok := items[ref.attrs["idref"]]; ok {
			orderedSpine = append(orderedSpine, target.href)
		}
	}
	for index, path := range orderedSpine {
		data, ok := read(path)
		if !ok {
			continue
		}
		page, err := parseXML(data)
		if err != nil {
			report.errorf("page %d (%s) is not well-formed XML: %v", index+1, path, err)
			continue
		}
		if page.local != "html" {
			report.errorf("page %d (%s) is rooted at <%s>; a content document is an XHTML <html>", index+1, path, page.local)
			continue
		}
		head := page.child("head")
		viewportsSeen := 0
		if head != nil {
			for _, meta := range head.childrenNamed("meta") {
				if meta.attrs["name"] != "viewport" {
					continue
				}
				viewportsSeen++
				width, height, ok := viewportSize(meta.attrs["content"])
				if !ok {
					report.errorf("page %d's viewport is %q; a fixed-layout page needs one width and one height in pixels", index+1, meta.attrs["content"])
					continue
				}
				viewports[[2]int{width, height}] = true
			}
		}
		if viewportsSeen != 1 {
			report.errorf("page %d carries %d viewport meta tags in its head; a fixed-layout page needs exactly one", index+1, viewportsSeen)
		}
		// The body's semantics say where the page sits in the book; a term
		// the vocabulary does not define would tell a reading system nothing.
		if body := page.child("body"); body != nil {
			for _, token := range strings.Fields(body.attrs["epub:type"]) {
				if !slices.Contains(semantics, token) {
					report.errorf("page %d's body has epub:type %q, a term outside the structural semantics this writer knows: %s", index+1, token, strings.Join(semantics, ", "))
				}
			}
		}
		for _, image := range page.descendants() {
			if image.local != "img" {
				continue
			}
			src := resolve(image.attrs["src"])
			target, ok := byPath[src]
			if !ok {
				report.errorf("page %d's image %q is not a manifest resource", index+1, image.attrs["src"])
			} else if !strings.HasPrefix(target.mediaType, "image/") {
				report.errorf("page %d's image %q is a %s resource", index+1, image.attrs["src"], target.mediaType)
			}
			if _, hasAlt := image.attrs["alt"]; !hasAlt {
				report.errorf("page %d's image has no alt attribute", index+1)
			}
		}
	}
	if len(viewports) > 1 {
		report.warnf("the pages have %d different viewport sizes; reading systems will letterbox those that do not match the screen", len(viewports))
	}
	if resolutionOK && len(viewports) > 0 && !inProportion(resolution[0], resolution[1], viewports) {
		report.errorf("original-resolution is %dx%d; no page is in that proportion — it must match the book's overall aspect ratio", resolution[0], resolution[1])
	}

	// --- the navigation document ---
	if navPath == "" {
		return report
	}
	navData, ok := read(navPath)
	if !ok {
		return report
	}
	nav, err := parseXML(navData)
	if err != nil {
		report.errorf("the navigation document is not well-formed XML: %v", err)
		return report
	}
	tocs := 0
	for _, node := range nav.descendants() {
		if node.local != "nav" {
			continue
		}
		if !hasType(node, "toc") {
			continue
		}
		tocs++
		if node.child("ol") == nil {
			report.errorf("the toc nav has no ordered list")
		}
		for _, anchor := range node.descendants() {
			if anchor.local != "a" {
				continue
			}
			target := resolve(strings.SplitN(anchor.attrs["href"], "#", 2)[0])
			if _, inSpine := spinePaths[target]; !inSpine {
				report.errorf("the table of contents links to %q, which is not a page in the reading order", anchor.attrs["href"])
			}
		}
	}
	if tocs != 1 {
		report.errorf("the navigation document carries %d toc nav elements; it needs exactly one", tocs)
	}
	// The landmarks nav names the book's fundamental parts. Every link
	// carries its epub:type — the type is what names the landmark — points
	// at a page in the reading order, and no two links of one type name the
	// same page (EPUB 3.3's one rule for the list).
	landmarksNavs := 0
	for _, node := range nav.descendants() {
		if node.local != "nav" || !hasType(node, "landmarks") {
			continue
		}
		landmarksNavs++
		seen := map[[2]string]bool{}
		for _, anchor := range node.descendants() {
			if anchor.local != "a" {
				continue
			}
			kind := strings.TrimSpace(anchor.attrs["epub:type"])
			target := resolve(strings.SplitN(anchor.attrs["href"], "#", 2)[0])
			switch {
			case kind == "":
				report.errorf("a landmarks link (href %q) has no epub:type", anchor.attrs["href"])
			case !slices.Contains(semantics, kind):
				report.errorf("a landmarks link has epub:type %q, a term outside the structural semantics this writer knows: %s", kind, strings.Join(semantics, ", "))
			}
			if _, inSpine := spinePaths[target]; !inSpine {
				report.errorf("the landmarks navigation links to %q, which is not a page in the reading order", anchor.attrs["href"])
			}
			key := [2]string{kind, target}
			if seen[key] {
				report.errorf("the landmarks navigation has two %q entries pointing at %s; one type may name a page once", kind, anchor.attrs["href"])
			}
			seen[key] = true
		}
	}
	if landmarksNavs > 1 {
		report.errorf("the navigation document carries %d landmarks nav elements; it needs at most one", landmarksNavs)
	}
	for name := range files {
		if strings.Contains(name, " ") {
			report.warnf("entry %q contains a space; container paths should avoid them", name)
		}
	}
	return report
}

// hasType reports whether a nav element's epub:type token list contains the
// given value.
func hasType(node *xmlNode, value string) bool {
	for _, token := range strings.Fields(node.attrs["epub:type"]) {
		if token == value {
			return true
		}
	}
	return false
}

// localHeader is a ZIP local file header's fields, read straight from the
// bytes at the start of the file.
type localHeader struct {
	flags, method uint16
	crc, size     uint32
	uncompressed  uint32
	nameLen       uint16
	extraLen      uint16
	name          string
}

func parseLocalHeader(data []byte) (localHeader, error) {
	if len(data) < 30 {
		return localHeader{}, errors.New("the file is too short to be a ZIP archive")
	}
	if !bytes.Equal(data[:4], []byte("PK\x03\x04")) {
		return localHeader{}, errors.New("the file does not start with a ZIP local file header")
	}
	le := binary.LittleEndian
	header := localHeader{
		flags:        le.Uint16(data[6:]),
		method:       le.Uint16(data[8:]),
		crc:          le.Uint32(data[14:]),
		size:         le.Uint32(data[18:]),
		uncompressed: le.Uint32(data[22:]),
		nameLen:      le.Uint16(data[26:]),
		extraLen:     le.Uint16(data[28:]),
	}
	if end := 30 + int(header.nameLen) + int(header.extraLen); len(data) < end {
		return localHeader{}, errors.New("the first entry's header runs past the end of the file")
	}
	header.name = string(data[30 : 30+int(header.nameLen)])
	return header, nil
}

// entryNameProblem names what is wrong with a container path, or "".
func entryNameProblem(name string) string {
	switch {
	case strings.HasPrefix(name, "/"):
		return "is absolute; container paths are relative to the root"
	case strings.Contains(name, "\\"):
		return "contains a backslash"
	case strings.HasSuffix(name, "."):
		return "ends with a period"
	case strings.ContainsAny(name, "\"*:<>?|"):
		return "contains a character container paths must not use"
	}
	for _, segment := range strings.Split(name, "/") {
		if segment == ".." {
			return "climbs out of the container with .."
		}
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return "contains a control character"
		}
	}
	if base := name[strings.LastIndexByte(name, '/')+1:]; len(base) > 255 {
		return "has a name longer than 255 bytes"
	}
	return ""
}

// viewportSize reads the width and height out of a viewport meta tag's
// content. A fixed-layout page must give both as pixel counts.
func viewportSize(content string) (int, int, bool) {
	var width, height int
	var widthOK, heightOK bool
	for _, directive := range strings.Split(content, ",") {
		key, value, found := strings.Cut(strings.TrimSpace(directive), "=")
		if !found {
			continue
		}
		number, err := strconv.Atoi(strings.TrimSpace(value))
		switch strings.TrimSpace(strings.ToLower(key)) {
		case "width":
			if widthOK {
				return 0, 0, false
			}
			width, widthOK = number, err == nil && number > 0
		case "height":
			if heightOK {
				return 0, 0, false
			}
			height, heightOK = number, err == nil && number > 0
		}
	}
	return width, height, widthOK && heightOK
}

// pixelPair reads Amazon's widthxheight spelling, as original-resolution
// carries it: two positive pixel counts and nothing else.
func pixelPair(content string) (int, int, bool) {
	widthText, heightText, found := strings.Cut(strings.TrimSpace(content), "x")
	if !found {
		return 0, 0, false
	}
	width, widthErr := strconv.Atoi(widthText)
	height, heightErr := strconv.Atoi(heightText)
	return width, height, widthErr == nil && heightErr == nil && width > 0 && height > 0
}

// inProportion reports whether a declared resolution has one of the page
// viewports' shape. Amazon's rule for original-resolution is proportion, not
// pixel equality; a percent absorbs a size restated at another scale, and
// every wrong shape — a transposed pair, a square among portrait pages —
// misses by far more.
func inProportion(width, height int, viewports map[[2]int]bool) bool {
	if width <= 0 || height <= 0 {
		return false
	}
	ratio := float64(width) / float64(height)
	for viewport := range viewports {
		pageRatio := float64(viewport[0]) / float64(viewport[1])
		if math.Abs(ratio-pageRatio) <= 0.01*pageRatio {
			return true
		}
	}
	return false
}

// attrKey names an attribute the way it is written: "href", "epub:type",
// "xml:lang", "xmlns:epub". The decoder resolves a prefixed attribute's
// prefix to its namespace URI, so the EPUB documents' two prefixed
// vocabularies are mapped back to their prefixes; a namespace this checker
// does not know is keyed by its local name alone.
func attrKey(name xml.Name) string {
	if name.Space == "" {
		return name.Local
	}
	if strings.Contains(name.Space, ":/") {
		switch name.Space {
		case "http://www.idpf.org/2007/ops":
			return "epub:" + name.Local
		case "http://www.w3.org/XML/1998/namespace":
			return "xml:" + name.Local
		}
		return name.Local
	}
	return name.Space + ":" + name.Local
}

// xmlNode is one element of a parsed XML document.
type xmlNode struct {
	space, local string
	attrs        map[string]string
	text         string
	children     []*xmlNode
}

// parseXML reads a document into a tree, refusing anything not well-formed.
func parseXML(data []byte) (*xmlNode, error) {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	var root *xmlNode
	stack := []*xmlNode{}
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		switch token := token.(type) {
		case xml.StartElement:
			node := &xmlNode{space: token.Name.Space, local: token.Name.Local, attrs: map[string]string{}}
			for _, attr := range token.Attr {
				node.attrs[attrKey(attr.Name)] = attr.Value
			}
			if depth := len(stack); depth > 0 {
				stack[depth-1].children = append(stack[depth-1].children, node)
			} else if root == nil {
				root = node
			}
			stack = append(stack, node)
		case xml.EndElement:
			if depth := len(stack); depth > 0 {
				stack = stack[:depth-1]
			}
		case xml.CharData:
			if depth := len(stack); depth > 0 {
				stack[depth-1].text += string(token)
			}
		}
	}
	if root == nil {
		return nil, errors.New("the document has no root element")
	}
	return root, nil
}

// child returns the first direct child with the local name, or nil.
func (node *xmlNode) child(local string) *xmlNode {
	for _, candidate := range node.children {
		if candidate.local == local {
			return candidate
		}
	}
	return nil
}

// childrenNamed returns the direct children with the local name.
func (node *xmlNode) childrenNamed(local string) []*xmlNode {
	result := []*xmlNode{}
	for _, candidate := range node.children {
		if candidate.local == local {
			result = append(result, candidate)
		}
	}
	return result
}

// descendants walks the whole subtree in document order, the node first.
func (node *xmlNode) descendants() []*xmlNode {
	result := []*xmlNode{node}
	for _, child := range node.children {
		result = append(result, child.descendants()...)
	}
	return result
}
