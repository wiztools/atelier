package main

// editor_reference.go — what an @-mention of a SAVED EDITOR REVISION carries.
//
// Two artifact kinds are documents an editor arranges rather than media: a
// comic book (cbc_<hex>.json, comic.go) and a video composition (cmp_<hex>.json,
// composition.go). Neither fills an attachment slot, and no model in the loop
// can open a file — which is why both were kept out of the mention pool as a
// dead end. An @-mention of either now takes the subtitle/markdown shape: the
// reference persists on the user turn, where open_editor's record walk finds
// it (editor_launch.go), and the document is READ into a bounded text outline
// that stands in for the file. This file holds the plumbing the two kinds
// share — the revision record, the token lookup, the budgets, the two notes —
// and each kind supplies its own outline and wording: comicOutline in
// comic_reference.go, compositionOutline in composition_reference.go.
//
// The notes reach three model roles:
//
//   - triage and the planner get a compact outline in a
//     "[Referenced comic: …]" / "[Referenced composition: …]" note beside
//     their attachment notes, so routing knows what the user's @cbc_… or
//     @cmp_… names and an open ask can name the editor's mode;
//   - the primary model gets the full outline in a trailing note in
//     preparedResponseRequest — the channel every code-authored note rides —
//     with a statement of what it can and cannot do with the document, so a
//     mention is never the dead end the assets panel's old exclusion guarded
//     against.
//
// The notes ride ChatRequest the way ProjectNotes does (resolved once in
// RunChatStream, read by the three prompt builders); they are never sent by
// the frontend and never persisted.

import (
	"fmt"
	"regexp"
	"strings"
)

// editorRevision is one mentioned saved revision, read for the models. The
// text fields and the outline function carry what each kind says about
// itself (newComicRevision, newCompositionRevision). parseErr is set when the
// bytes would not parse — the entry still persists (the file is readable, so
// the reference is not dangling), and the notes say the document could not be
// read instead of describing one nobody saw.
type editorRevision struct {
	content HistoryContent
	// kind is the HistoryContent type — "comic" or "composition" — and the
	// word the notes name the document by.
	kind string
	// noun is the document in prose ("comic book", "video composition").
	noun string
	// editor names where the document is edited ("the comic editor").
	editor string
	// notMedia says what a mention of it is not ("not an image") — a token
	// that looks like media must not be routed as media.
	notMedia string
	// name is the saved document's title.
	name string
	// describe says what the outline covers and what it never shows.
	describe string
	// unreadable finishes "the <kind> could not be read …, so <unreadable>".
	unreadable string
	// unreadSummary words the routing outline of a document that will not
	// parse ("its pages cannot be summarized").
	unreadSummary string
	// limits is the closing paragraph telling the primary model what it can
	// and cannot do with the document.
	limits string
	// outline renders the document: compact for routing, else in full.
	outline  func(compact bool, maxChars int) string
	parseErr error
}

// editorReference is the turn's @-mentioned revisions rendered for the
// models: routing is the note triage and the planner read, evidence the note
// the primary model reads.
type editorReference struct {
	routing  string
	evidence string
}

// resolveEditorReference reads the saved revisions this turn's @-mentions
// name and renders the two notes. Nil when the turn mentions none (or none of
// them resolved), so every caller's "is there a note" check is a nil test.
func resolveEditorReference(storage ConfigStorage, conversationID string, req ChatRequest) *editorReference {
	if len(req.ReferencedAssetIDs) == 0 {
		return nil
	}
	revisions := resolveReferencedAssets(storage, conversationID, "", req.ReferencedAssetIDs).revisions
	if len(revisions) == 0 {
		return nil
	}
	aliases := loadAssetAliasRegistry(storage).Aliases
	userText := lastUserMessage(req.Messages).Content
	return &editorReference{
		routing:  renderEditorRoutingNote(revisions, aliases, userText),
		evidence: renderEditorEvidenceNote(revisions, aliases, userText),
	}
}

// assetMentionTokenPattern finds @-tokens in composer text: the bare form
// (@cbc_0aa11bb2) and the quoted multi-word alias form (@"banana issue") —
// the two shapes the composer inserts.
var assetMentionTokenPattern = regexp.MustCompile(`@("[^"\n]*"|[^\s]+)`)

// assetMentionLabel is the composer's @-token for an asset id — kind prefix
// plus enough hex to be unique in practice (the frontend's assetMentionLabel,
// composerMentions.ts). Repeated here so the notes can hand the model the
// exact token the user types.
func assetMentionLabel(artifactID string) string {
	if len(artifactID) > 12 {
		return artifactID[:12]
	}
	return artifactID
}

// assetMentionToken reports how the user's message spelled an asset's mention
// — the token itself, as typed. A token names the asset when it is the id, a
// prefix of it (the composer's short label), or its alias. An unmentioned one
// (an id that rode the request without a token in the text) falls back to the
// canonical label, so a note never fails to name its subject.
func assetMentionToken(artifactID, alias, userText string) string {
	if artifactID == "" {
		return ""
	}
	for _, match := range assetMentionTokenPattern.FindAllStringSubmatch(userText, -1) {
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
	return "@" + assetMentionLabel(artifactID)
}

// The outlines' budgets, shared by every revision kind. Routing (triage and
// the planner) only needs to know what the user is pointing at, so its
// outline stays compact and small enough never to crowd a short context; the
// primary model answers from its outline, so that one carries every element
// up to a cap a long document cannot blow past.
const (
	revisionOutlineRoutingMaxChars  = 1500
	revisionOutlineEvidenceMaxChars = 6000
	// revisionOutlineRoutingFloorChars keeps a turn that mentions several
	// revisions from splitting the routing budget into uselessly thin slices.
	revisionOutlineRoutingFloorChars = 400
	// revisionOutlineEvidenceFloorChars is the evidence budget's own floor.
	revisionOutlineEvidenceFloorChars = 1500
)

func revisionRoutingBudget(count int) int {
	budget := revisionOutlineRoutingMaxChars / count
	if budget < revisionOutlineRoutingFloorChars {
		return revisionOutlineRoutingFloorChars
	}
	return budget
}

func revisionEvidenceBudget(count int) int {
	budget := revisionOutlineEvidenceMaxChars / count
	if budget < revisionOutlineEvidenceFloorChars {
		return revisionOutlineEvidenceFloorChars
	}
	return budget
}

// editorRoutingNote is the turn's "[Referenced comic: …]" /
// "[Referenced composition: …]" note for the triage and planner prompts;
// empty when the turn mentions no saved revision.
func editorRoutingNote(req ChatRequest) string {
	if req.editorReference == nil {
		return ""
	}
	return req.editorReference.routing
}

// editorEvidenceNote is the turn's revision note for the primary model;
// empty when the turn mentions no saved revision.
func editorEvidenceNote(req ChatRequest) string {
	if req.editorReference == nil {
		return ""
	}
	return req.editorReference.evidence
}

// renderEditorRoutingNote renders one "[Referenced <kind>: …]" note per
// revision, for the latest user message's note block in triage and the
// planner. The budget is split across the revisions mentioned; a document
// that will not parse is said so rather than skipped.
func renderEditorRoutingNote(revisions []editorRevision, aliases map[string]string, userText string) string {
	budget := revisionRoutingBudget(len(revisions))
	notes := make([]string, 0, len(revisions))
	for i := range revisions {
		revision := &revisions[i]
		id := revision.content.ArtifactID
		token := assetMentionToken(id, aliases[id], userText)
		outline := revision.outline(true, budget)
		if revision.parseErr != nil {
			outline = "Atelier could not read this " + revision.kind + "'s document (" + revision.parseErr.Error() + ") — " + revision.unreadSummary + "."
		}
		notes = append(notes, fmt.Sprintf("[Referenced %s: %s in the user's message names the saved %s %s — a revision saved from %s, %s. Outline as saved:\n%s]", revision.kind, token, revision.noun, id, revision.editor, revision.notMedia, outline))
	}
	return strings.Join(notes, "\n")
}

// renderEditorEvidenceNote is the primary model's note: what each mention
// names, the full outline, and — once per kind — the statement of what the
// model can and cannot do with it.
func renderEditorEvidenceNote(revisions []editorRevision, aliases map[string]string, userText string) string {
	budget := revisionEvidenceBudget(len(revisions))
	var blocks, limits []string
	limited := map[string]bool{}
	for i := range revisions {
		revision := &revisions[i]
		id := revision.content.ArtifactID
		token := assetMentionToken(id, aliases[id], userText)
		var b strings.Builder
		fmt.Fprintf(&b, "[Referenced %s]\n", revision.kind)
		fmt.Fprintf(&b, "The user @-mentioned a saved %s in this message: %s names the revision %s", revision.noun, token, id)
		if revision.parseErr == nil {
			fmt.Fprintf(&b, " of %q.\n", revision.name)
			fmt.Fprintf(&b, "You cannot open files, so Atelier read the %s for you. Its outline, exactly as last saved in %s, is below. %s\n\n", revision.kind, revision.editor, revision.describe)
			b.WriteString(revision.outline(false, budget))
		} else {
			b.WriteString(".\n")
			fmt.Fprintf(&b, "Atelier could NOT read this %s's document: %s. Tell the user plainly that the %s could not be read (the file is damaged, or was saved by a newer version of Atelier), so %s — do not guess its contents.", revision.kind, revision.parseErr.Error(), revision.kind, revision.unreadable)
		}
		blocks = append(blocks, b.String())
		if !limited[revision.kind] {
			limited[revision.kind] = true
			limits = append(limits, revision.limits)
		}
	}
	return strings.Join(append(blocks, limits...), "\n\n")
}

// fitOutline assembles an outline under a character budget. The head lines
// always ride; then the groups — a page, a clip, an audio lane — whole and in
// order until the next would overflow, so an element is never cut mid-line;
// then the tail line if every group fit and it still fits. omitted words the
// closing line that counts what was left out, so a reader knows the outline
// is partial rather than mistaking a long document for a short one. That
// line rides WHOLE: it is added after the groups have spent the budget, so
// whole groups are given back until it fits — a count cut off mid-sentence
// by the budget it reports reads as a complete outline. Only a document
// whose head alone fills the budget still falls to the hard cut.
func fitOutline(head []string, groups [][]string, tail string, maxChars int, omitted func(omitted int) string) string {
	lines := append([]string{}, head...)
	used := outlineSize(head)
	shown := 0
	for _, group := range groups {
		if used+outlineSize(group) > maxChars {
			break
		}
		lines = append(lines, group...)
		used += outlineSize(group)
		shown++
	}
	if shown == len(groups) {
		if tail != "" && used+outlineSize([]string{tail}) <= maxChars {
			lines = append(lines, tail)
		}
		return strings.Join(lines, "\n")
	}
	for {
		closing := omitted(len(groups) - shown)
		if shown == 0 || used+outlineSize([]string{closing}) <= maxChars {
			lines = append(lines, closing)
			break
		}
		used -= outlineSize(groups[shown-1])
		lines = lines[:len(lines)-len(groups[shown-1])]
		shown--
	}
	return compactString(strings.Join(lines, "\n"), maxChars)
}

// outlineSize is a line block's length in the outline — every line plus the
// newline that follows it.
func outlineSize(block []string) int {
	size := 0
	for _, line := range block {
		size += len(line) + 1
	}
	return size
}
