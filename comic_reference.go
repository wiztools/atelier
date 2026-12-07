package main

// comic_reference.go — what an @-mention of a saved comic book carries. A
// comic artifact (cbc_<hex>.json, comic.go) is a project document, not media:
// it fills no attachment slot, and no model in the loop can open a file. So
// the mention takes the subtitle/markdown shape — the reference persists on
// the user turn, where open_editor's record walk finds it (editor_launch.go)
// — and the document is read HERE into a bounded text outline that stands in
// for the file:
//
//   - triage and the planner get a one-line-per-page outline in a
//     "[Referenced comic: …]" note beside their attachment notes, so routing
//     knows what the user's @cbc_… names and an open ask can name mode
//     "comic";
//   - the primary model gets the full outline (every panel and every word of
//     lettering) in a trailing note in preparedResponseRequest — the channel
//     every code-authored note rides — with a statement of what it can and
//     cannot do with the comic, so a mention is never the dead end the assets
//     panel's old "not @-mentionable" exclusion guarded against.
//
// The notes ride ChatRequest the way ProjectNotes does (resolved once in
// RunChatStream, read by the three prompt builders); they are never sent by
// the frontend and never persisted.

import (
	"fmt"
	"math"
	"regexp"
	"strings"
)

// referencedComic is one mentioned comic: the persisted entry and the parsed
// document. parseErr is set when the bytes would not parse — the entry still
// persists (the file is readable, so the reference is not dangling), and the
// notes say the document could not be read instead of describing a comic
// nobody saw.
type referencedComic struct {
	content  HistoryContent
	doc      ComicDoc
	parseErr error
}

func newReferencedComic(content HistoryContent, data []byte) referencedComic {
	comic := referencedComic{content: content}
	comic.doc, comic.parseErr = parseComicDoc(data)
	return comic
}

// comicReference is the turn's @-mentioned comics rendered for the models:
// routing is the note triage and the planner read, evidence the note the
// primary model reads. Both are empty-free strings — a reference exists only
// when at least one mention resolved to a comic.
type comicReference struct {
	routing  string
	evidence string
}

// resolveComicReference reads the comics this turn's @-mentions name and
// renders the two notes. Nil when the turn mentions no comic (or none of them
// resolved), so every caller's "is there a note" check is a nil test.
func resolveComicReference(storage ConfigStorage, conversationID string, req ChatRequest) *comicReference {
	if len(req.ReferencedAssetIDs) == 0 {
		return nil
	}
	comics := resolveReferencedAssets(storage, conversationID, "", req.ReferencedAssetIDs).comics
	if len(comics) == 0 {
		return nil
	}
	aliases := loadAssetAliasRegistry(storage).Aliases
	userText := lastUserMessage(req.Messages).Content
	return &comicReference{
		routing:  renderComicRoutingNote(comics, aliases, userText),
		evidence: renderComicEvidenceNote(comics, aliases, userText),
	}
}

// comicMentionTokenPattern finds @-tokens in composer text: the bare form
// (@cbc_0aa11bb2) and the quoted multi-word alias form (@"banana issue") —
// the two shapes the composer inserts.
var comicMentionTokenPattern = regexp.MustCompile(`@("[^"\n]*"|[^\s]+)`)

// comicMentionLabel is the composer's @-token for an asset id — kind prefix
// plus enough hex to be unique in practice (the frontend's assetMentionLabel,
// composerMentions.ts). Repeated here so the notes can hand the model the
// exact token the user types.
func comicMentionLabel(artifactID string) string {
	if len(artifactID) > 12 {
		return artifactID[:12]
	}
	return artifactID
}

// comicMentionToken reports how the user's message spelled a comic's mention —
// the token itself, as typed. A token names the comic when it is the id, a
// prefix of it (the composer's short label), or its alias. An unmentioned
// comic (an id that rode the request without a token in the text) falls back
// to the canonical label, so a note never fails to name its subject.
func comicMentionToken(artifactID, alias, userText string) string {
	if artifactID == "" {
		return ""
	}
	for _, match := range comicMentionTokenPattern.FindAllStringSubmatch(userText, -1) {
		quoted := strings.HasPrefix(match[1], `"`)
		body := strings.Trim(strings.TrimSpace(match[1]), `"`)
		// Punctuation after a bare token ("@cbc_0aa11bb2,") is sentence
		// grammar, not part of the reference.
		bare := strings.TrimRight(body, ",.;:!?)")
		if bare == "" {
			continue
		}
		if bare == artifactID || strings.HasPrefix(artifactID, bare) || (alias != "" && strings.EqualFold(bare, alias)) {
			if quoted {
				return `@"` + body + `"`
			}
			return "@" + bare
		}
	}
	return "@" + comicMentionLabel(artifactID)
}

// The outline's budgets. Routing (triage and the planner) only needs to know
// what the user is pointing at, so its outline stays one line per page and
// small enough never to crowd a short context; the primary model answers from
// its outline, so that one carries every panel and every word of lettering up
// to a cap a long book cannot blow past.
const (
	comicOutlineRoutingMaxChars  = 1500
	comicOutlineEvidenceMaxChars = 6000
	// comicOutlineRoutingFloorChars keeps a turn that mentions several comics
	// from splitting the routing budget into uselessly thin slices.
	comicOutlineRoutingFloorChars = 400
	// comicOutlineEvidenceFloorChars is the evidence budget's own floor.
	comicOutlineEvidenceFloorChars = 1500
	// comicOutlineTextMaxRunes caps one lettering element in the full outline.
	comicOutlineTextMaxRunes = 240
	// comicOutlineCompactTextMaxRunes caps one lettering element in the
	// routing outline's one-liners.
	comicOutlineCompactTextMaxRunes = 80
	// comicOutlineAltMaxRunes caps a page's alt text.
	comicOutlineAltMaxRunes = 200
)

// comicRoutingNote is the turn's "[Referenced comic: …]" note for the triage
// and planner prompts; empty when the turn mentions no comic.
func comicRoutingNote(req ChatRequest) string {
	if req.comicReference == nil {
		return ""
	}
	return req.comicReference.routing
}

// comicEvidenceNote is the turn's comic note for the primary model; empty
// when the turn mentions no comic.
func comicEvidenceNote(req ChatRequest) string {
	if req.comicReference == nil {
		return ""
	}
	return req.comicReference.evidence
}

// renderComicRoutingNote renders one "[Referenced comic: …]" note per comic, for
// the latest user message's note block in triage and the planner. The budget
// is split across the comics mentioned; a document that will not parse is
// said so rather than skipped.
func renderComicRoutingNote(comics []referencedComic, aliases map[string]string, userText string) string {
	budget := comicOutlineRoutingMaxChars / len(comics)
	if budget < comicOutlineRoutingFloorChars {
		budget = comicOutlineRoutingFloorChars
	}
	notes := make([]string, 0, len(comics))
	for _, comic := range comics {
		id := comic.content.ArtifactID
		token := comicMentionToken(id, aliases[id], userText)
		outline := comicOutline(comic.doc, true, budget)
		if comic.parseErr != nil {
			outline = comicUnreadOutline(comic.parseErr)
		}
		notes = append(notes, fmt.Sprintf("[Referenced comic: %s in the user's message names the saved comic book %s — a revision saved from the comic editor, not an image. Outline as saved:\n%s]", token, id, outline))
	}
	return strings.Join(notes, "\n")
}

// renderComicEvidenceNote is the primary model's note: what each mention
// names, the full outline, and the statement of what the model can and cannot
// do with it.
func renderComicEvidenceNote(comics []referencedComic, aliases map[string]string, userText string) string {
	var b strings.Builder
	b.WriteString("[Referenced comic]\n")
	for _, comic := range comics {
		id := comic.content.ArtifactID
		token := comicMentionToken(id, aliases[id], userText)
		b.WriteString(fmt.Sprintf("The user @-mentioned a saved comic book in this message: %s names the revision %s", token, id))
		if comic.parseErr == nil {
			b.WriteString(fmt.Sprintf(" of %q.\n", comic.doc.Name))
			b.WriteString("You cannot open files, so Atelier read the comic for you. Its outline, exactly as last saved in the comic editor, is below. It describes the book's STRUCTURE and LETTERING — which image each panel uses, where the panels and lettering sit on the page, and every word of lettering. It does not show you the art: you know what a page's alt text says it depicts, and nothing more about the pictures.\n\n")
			b.WriteString(comicOutline(comic.doc, false, comicEvidenceBudget(len(comics))))
		} else {
			b.WriteString(".\n")
			b.WriteString(fmt.Sprintf("Atelier could NOT read this comic's document: %s. Tell the user plainly that the comic could not be read (the file is damaged, or was saved by a newer version of Atelier), so you cannot describe its pages — do not guess its contents.\n", comic.parseErr.Error()))
		}
		b.WriteString("\n\n")
	}
	b.WriteString("What this means for your reply. You CAN read, summarize, and critique this comic from the outline — its page structure, panel layout, pacing, and lettering — and you CAN write lettering, captions, alt text, or page descriptions for the user to place in the editor. You CANNOT change the comic: no tool edits, arranges, letters, exports, or publishes it — that is the comic editor's job (the comic card in the assets panel opens it). If the user asked for such a change, say plainly that it was not made and where it is done; never describe an edit, export, or publish as if it happened. If the user asks what a page LOOKS like, say that you have not seen the art — they can @-mention the panel's image for that.")
	return b.String()
}

// comicEvidenceBudget splits the evidence outline's budget across the comics
// mentioned, floored so several mentions cannot thin each outline to nothing.
func comicEvidenceBudget(count int) int {
	budget := comicOutlineEvidenceMaxChars / count
	if budget < comicOutlineEvidenceFloorChars {
		return comicOutlineEvidenceFloorChars
	}
	return budget
}

// comicUnreadOutline words a document that will not parse.
func comicUnreadOutline(parseErr error) string {
	return "Atelier could not read this comic's document (" + parseErr.Error() + ") — its pages cannot be summarized."
}

// comicOutline renders a document as text. compact keeps one line per page
// (kind, panel and lettering counts, the alt text, then the lettering in
// order); the full form details every panel (image token, pixel size, crop,
// position on the page) and every lettering element on its own line. Pages are
// added whole until maxChars is spent — an element is never cut mid-line —
// and the rest are counted in a closing line, so the reader knows the outline
// is partial rather than mistaking a long book for a short one.
func comicOutline(doc ComicDoc, compact bool, maxChars int) string {
	lines := comicOutlineFacts(doc)
	pages := make([][]string, 0, len(doc.Pages))
	for index, page := range doc.Pages {
		pages = append(pages, comicOutlinePage(index+1, page, compact))
	}
	shown := 0
	used := 0
	for _, line := range lines {
		used += len(line) + 1
	}
	for _, page := range pages {
		size := 0
		for _, line := range page {
			size += len(line) + 1
		}
		if used+size > maxChars {
			break
		}
		lines = append(lines, page...)
		used += size
		shown++
	}
	if unplaced := comicOutlineUnplaced(doc); unplaced != "" && used+len(unplaced)+1 <= maxChars {
		lines = append(lines, unplaced)
		used += len(unplaced) + 1
	}
	if shown < len(pages) {
		lines = append(lines, fmt.Sprintf("[… %d more page(s) not detailed — the outline was cut to fit; narrow the ask to a page.]", len(pages)-shown))
	}
	return compactString(strings.Join(lines, "\n"), maxChars)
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
	description := "@" + comicMentionLabel(image.Ref.ArtifactID)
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
			tokens = append(tokens, "@"+comicMentionLabel(id))
		}
	}
	if len(tokens) == 0 {
		return ""
	}
	return "Unplaced images (picked for the book, not on any page): " + strings.Join(tokens, ", ")
}
