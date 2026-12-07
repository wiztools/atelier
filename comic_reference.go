package main

// comic_reference.go — the comic's half of an @-mentioned saved revision: how
// a comic document is read into the outline the models see, and what the
// notes say a comic is. The plumbing both revision kinds share — resolution,
// the token lookup, the budgets, the two notes — lives in editor_reference.go;
// the video composition's half is composition_reference.go.

import (
	"fmt"
	"math"
	"strings"
)

// newComicRevision reads a mentioned comic document for the models.
func newComicRevision(content HistoryContent, data []byte) editorRevision {
	doc, err := parseComicDoc(data)
	return editorRevision{
		content:       content,
		kind:          "comic",
		noun:          "comic book",
		editor:        "the comic editor",
		notMedia:      "not an image",
		name:          strings.TrimSpace(doc.Name),
		describe:      "It describes the book's STRUCTURE and LETTERING — which image each panel uses, where the panels and lettering sit on the page, and every word of lettering. It does not show you the art: you know what a page's alt text says it depicts, and nothing more about the pictures.",
		unreadable:    "you cannot describe its pages",
		unreadSummary: "its pages cannot be summarized",
		limits:        comicLimitsNote,
		outline:       func(compact bool, maxChars int) string { return comicOutline(doc, compact, maxChars) },
		parseErr:      err,
	}
}

// comicLimitsNote tells the primary model what a comic's outline lets it do.
const comicLimitsNote = "What this means for your reply. You CAN read, summarize, and critique this comic from the outline — its page structure, panel layout, pacing, and lettering — and you CAN write lettering, captions, alt text, or page descriptions for the user to place in the editor. You CANNOT change the comic: no tool edits, arranges, letters, exports, or publishes it — that is the comic editor's job (the comic card in the assets panel opens it). If the user asked for such a change, say plainly that it was not made and where it is done; never describe an edit, export, or publish as if it happened. If the user asks what a page LOOKS like, say that you have not seen the art — they can @-mention the panel's image for that."

// The comic outline's own caps: one lettering element in the full and in the
// compact form, and a page's alt text. The outline budgets themselves are the
// shared revisionOutline* constants (editor_reference.go).
const (
	comicOutlineTextMaxRunes        = 240
	comicOutlineCompactTextMaxRunes = 80
	comicOutlineAltMaxRunes         = 200
)

// comicOutline renders a document as text. compact keeps one line per page
// (kind, panel and lettering counts, the alt text, then the lettering in
// order); the full form details every panel (image token, pixel size, crop,
// position on the page) and every lettering element on its own line. Pages
// are added whole until maxChars is spent (fitOutline) and the rest are
// counted in a closing line.
func comicOutline(doc ComicDoc, compact bool, maxChars int) string {
	pages := make([][]string, 0, len(doc.Pages))
	for index, page := range doc.Pages {
		pages = append(pages, comicOutlinePage(index+1, page, compact))
	}
	return fitOutline(comicOutlineFacts(doc), pages, comicOutlineUnplaced(doc), maxChars, func(omitted int) string {
		return fmt.Sprintf("[… %d more page(s) not detailed — the outline was cut to fit; narrow the ask to a page.]", omitted)
	})
}

// comicOutlineFacts is the outline's head: the title with the publication
// details that describe the book, then its counts.
func comicOutlineFacts(doc ComicDoc) []string {
	details := []string{}
	publication := comicPublicationFor(doc)
	for _, field := range []struct{ label, value string }{
		{"subtitle", publication.Subtitle},
		{"by", publication.Author},
		{"art by", publication.Illustrator},
		{"published by", publication.Publisher},
		{"age range", publication.AgeRange},
	} {
		if value := strings.Join(strings.Fields(field.value), " "); value != "" {
			details = append(details, field.label+" "+compactString(value, comicOutlineAltMaxRunes))
		}
	}
	if series := strings.Join(strings.Fields(publication.Series), " "); series != "" {
		if number := strings.TrimSpace(publication.SeriesNumber); number != "" {
			series += " #" + strings.TrimLeft(number, "#")
		}
		details = append(details, "series: "+compactString(series, comicOutlineAltMaxRunes))
	}
	if publication.ReadingDirection == comicReadingRTL {
		details = append(details, "reads right-to-left")
	}
	if description := strings.Join(strings.Fields(publication.Description), " "); description != "" {
		details = append(details, "description: "+compactString(description, comicOutlineAltMaxRunes))
	}

	panels := 0
	lettering := 0
	for _, page := range doc.Pages {
		panels += len(page.Panels)
		lettering += len(page.Texts)
	}
	counts := []string{comicPlural(len(doc.Pages), "page"), comicPlural(panels, "panel"), comicPlural(lettering, "lettering element")}
	if len(doc.Unplaced) > 0 {
		counts = append(counts, comicPlural(len(doc.Unplaced), "unplaced image"))
	}
	facts := []string{fmt.Sprintf("Title: %q", strings.TrimSpace(doc.Name))}
	if len(details) > 0 {
		facts = append(facts, strings.Join(details, " · "))
	}
	return append(facts, strings.Join(counts, " · "))
}

// comicOutlinePage renders one page: its heading, then (full form) each panel
// and each lettering element on its own line, or (compact form) the same facts
// folded into the heading.
func comicOutlinePage(number int, page ComicPage, compact bool) []string {
	_, aspect := comicPageAspect(page)
	alt := strings.Join(strings.Fields(page.Alt), " ")
	if compact {
		counts := []string{comicPlural(len(page.Panels), "panel")}
		byKind := map[string]int{}
		order := []string{}
		for _, text := range page.Texts {
			kind := comicOutlineTextKind(text)
			if _, seen := byKind[kind]; !seen {
				order = append(order, kind)
			}
			byKind[kind]++
		}
		for _, kind := range order {
			counts = append(counts, comicPlural(byKind[kind], kind))
		}
		line := fmt.Sprintf("Page %d (%s, %s)", number, comicOutlinePageKind(page), strings.Join(counts, ", "))
		if alt != "" {
			line += fmt.Sprintf(" — alt: %q", compactString(alt, comicOutlineAltMaxRunes))
		}
		lettering := make([]string, 0, len(page.Texts))
		for _, text := range page.Texts {
			lettering = append(lettering, fmt.Sprintf("%s %q", comicOutlineTextKind(text), comicOutlineTextBody(text, comicOutlineCompactTextMaxRunes)))
		}
		if len(lettering) > 0 {
			line += " — lettering: " + strings.Join(lettering, " / ")
		}
		return []string{compactString(line, 360)}
	}
	lines := []string{fmt.Sprintf("Page %d — %s · %s format", number, comicOutlinePageKind(page), aspect)}
	if alt != "" {
		lines = append(lines, fmt.Sprintf("  alt: %q", compactString(alt, comicOutlineAltMaxRunes)))
	}
	for index, panel := range page.Panels {
		lines = append(lines, "  "+comicOutlinePanel(index+1, panel))
	}
	for _, text := range page.Texts {
		lines = append(lines, "  "+comicOutlineLettering(text, page))
	}
	if len(page.Panels) == 0 && len(page.Texts) == 0 {
		lines = append(lines, "  (an empty page)")
	}
	return lines
}

// comicOutlinePageKind names what a page is: a cover by its role, anything
// else by its type's label.
func comicOutlinePageKind(page ComicPage) string {
	switch page.Role {
	case comicRoleFrontCover:
		return "front cover"
	case comicRoleBackCover:
		return "back cover"
	}
	return strings.ToLower(comicPageTypeOf(page).Label)
}

// comicOutlinePanel describes one panel: the image it clips (as the @-token
// the user can mention it by) with its pixel size and crop, and the panel's
// place on the page as percentages of the page's width and height. A
// four-point panel is the regular case and goes unremarked; any other vertex
// count is the irregular comic grammar, so it is named.
func comicOutlinePanel(number int, panel ComicPanel) string {
	x0, y0, x1, y1 := comicPanelBounds(panel.Points)
	shape := ""
	if len(panel.Points) != 4 {
		shape = fmt.Sprintf(" · %d-sided", len(panel.Points))
	}
	position := fmt.Sprintf("x %.0f–%.0f%%, y %.0f–%.0f%%%s", x0*100, x1*100, y0*100, y1*100, shape)
	image := panel.Image
	if image == nil || strings.TrimSpace(image.Ref.ArtifactID) == "" {
		return fmt.Sprintf("panel %d: no image · %s", number, position)
	}
	description := "@" + assetMentionLabel(image.Ref.ArtifactID)
	if image.Ref.Width > 0 && image.Ref.Height > 0 {
		description += fmt.Sprintf(" (%d×%d)", image.Ref.Width, image.Ref.Height)
	}
	fit := strings.TrimSpace(image.Fit)
	if fit == "" {
		fit = comicFitCover
	}
	description += " · " + fit + " crop"
	if image.Zoom > 1 {
		description += fmt.Sprintf(" · zoom %.3g", image.Zoom)
	}
	return fmt.Sprintf("panel %d: %s · %s", number, description, position)
}

// comicOutlineLettering describes one lettering element on its own line: its
// kind, its text, and — for a balloon with a tail — the panel the tail aims
// at, which is how the outline says who is speaking.
func comicOutlineLettering(text ComicText, page ComicPage) string {
	line := fmt.Sprintf("%s: %q", comicOutlineTextKind(text), comicOutlineTextBody(text, comicOutlineTextMaxRunes))
	if text.Tail != nil {
		if panel := comicTailPanel(page, *text.Tail); panel > 0 {
			line += fmt.Sprintf(" → panel %d", panel)
		}
	}
	return line
}

// comicOutlineTextKind names a lettering element's kind, defaulting an
// unkinded one to a balloon (the validation's reading).
func comicOutlineTextKind(text ComicText) string {
	if kind := strings.TrimSpace(text.Kind); kind != "" {
		return kind
	}
	return comicTextKindBalloon
}

// comicOutlineTextBody folds an element's text onto one line and caps it.
func comicOutlineTextBody(text ComicText, maxRunes int) string {
	return compactString(strings.Join(strings.Fields(text.Text), " "), maxRunes)
}

// comicPanelBounds returns a polygon's bounding box in page coordinates.
func comicPanelBounds(points []ComicPoint) (x0, y0, x1, y1 float64) {
	x0, y0, x1, y1 = 1, 1, 0, 0
	for _, point := range points {
		x0 = math.Min(x0, point.X)
		y0 = math.Min(y0, point.Y)
		x1 = math.Max(x1, point.X)
		y1 = math.Max(y1, point.Y)
	}
	return x0, y0, x1, y1
}

// comicTailPanel reports the 1-based panel a balloon's tail aims at: the
// last-painted panel whose bounding box holds the tail's tip (later panels
// paint on top, so they own the point). Zero when the tip lands on none.
func comicTailPanel(page ComicPage, tail ComicTail) int {
	for index := len(page.Panels) - 1; index >= 0; index-- {
		x0, y0, x1, y1 := comicPanelBounds(page.Panels[index].Points)
		if tail.X >= x0 && tail.X <= x1 && tail.Y >= y0 && tail.Y <= y1 {
			return index + 1
		}
	}
	return 0
}

// comicOutlineUnplaced lists the images picked into the book but not yet on
// any page — empty when there are none.
func comicOutlineUnplaced(doc ComicDoc) string {
	if len(doc.Unplaced) == 0 {
		return ""
	}
	tokens := make([]string, 0, len(doc.Unplaced))
	for _, ref := range doc.Unplaced {
		if id := strings.TrimSpace(ref.ArtifactID); id != "" {
			tokens = append(tokens, "@"+assetMentionLabel(id))
		}
	}
	if len(tokens) == 0 {
		return ""
	}
	return "Unplaced images (picked for the book, not on any page): " + strings.Join(tokens, ", ")
}
