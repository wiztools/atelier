package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAssetMentionToken(t *testing.T) {
	const id = "cbc_0aa11bb2cc33dd44"
	cases := []struct {
		name  string
		alias string
		text  string
		want  string
	}{
		{"short label, sentence punctuation after", "", "Open @cbc_0aa11bb2, please", "@cbc_0aa11bb2"},
		{"short label ending a sentence", "", "What is on page 2 of @cbc_0aa11bb2.", "@cbc_0aa11bb2"},
		{"full id", "", "open @" + id + " now", "@" + id},
		{"quoted alias", "banana issue", `What do you think of @"banana issue"?`, `@"banana issue"`},
		{"alias, case-insensitive", "banana issue", `@"Banana Issue" needs a page`, `@"Banana Issue"`},
		{"bare alias", "issue2", "continue @issue2 please", "@issue2"},
		{"another comic's token", "", "What about @cbc_ffff00001122?", "@" + assetMentionLabel(id)},
		{"no token at all", "", "What about the comic?", "@" + assetMentionLabel(id)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := assetMentionToken(id, tc.alias, tc.text); got != tc.want {
				t.Fatalf("assetMentionToken = %q, want %q", got, tc.want)
			}
		})
	}
	if assetMentionToken("", "", "@cbc_0aa11bb2") != "" {
		t.Fatal("an empty artifact id has no token")
	}
	// The lookup is the same for a composition's id.
	const compositionID = "cmp_456789abcdef0123"
	if got := assetMentionToken(compositionID, "", "Trim @cmp_456789abcdef, then @cbc_0aa11bb2"); got != "@cmp_456789abcdef" {
		t.Fatalf("assetMentionToken(composition) = %q, want the composition's own token", got)
	}
}

// editorReferenceConversationFixture writes conv_refeditor with two saved
// comics and one saved composition — the record a turn mentioning several
// revisions resolves against — plus any extra entries on the same turn. It
// returns the three contents in that order.
func editorReferenceConversationFixture(t *testing.T, storage ConfigStorage, extra ...HistoryContent) (HistoryContent, HistoryContent, HistoryContent) {
	t.Helper()
	artifacts := filepath.Join(storage.History, "conversations", "2026/12/conv_refeditor", "artifacts")
	if err := os.MkdirAll(artifacts, 0755); err != nil {
		t.Fatalf("MkdirAll artifacts: %v", err)
	}
	issueA := comicReferenceDoc()
	issueA.Name = "Issue A"
	issueB := comicReferenceDoc()
	issueB.Name = "Issue B"
	comicA, err := writeComicArtifact(artifacts, issueA)
	if err != nil {
		t.Fatalf("writeComicArtifact (A): %v", err)
	}
	comicB, err := writeComicArtifact(artifacts, issueB)
	if err != nil {
		t.Fatalf("writeComicArtifact (B): %v", err)
	}
	composition, err := writeCompositionArtifact(artifacts, compositionReferenceDoc())
	if err != nil {
		t.Fatalf("writeCompositionArtifact: %v", err)
	}
	writeSearchConversation(t, storage, "2026/12/conv_refeditor",
		searchConversationFixture("conv_refeditor", "Revisions", "2026-12-01T10:00:00Z"),
		searchTurnFixture("turn_000001", "assistant", "2026-12-01T10:00:00Z", append([]HistoryContent{comicA, comicB, composition}, extra...)...),
		searchTurnFixture("turn_000002", "user", "2026-12-01T10:05:00Z",
			HistoryContent{Type: "text", Text: "hello"},
		),
	)
	return comicA, comicB, composition
}

func TestResolveEditorReferenceIsNilWithoutAMention(t *testing.T) {
	storage := libraryTestStorage(t)
	comicA, _, composition := editorReferenceConversationFixture(t, storage)
	for name, req := range map[string]ChatRequest{
		"no referenced ids":     {ConversationID: "conv_refeditor"},
		"unresolvable id":       {ConversationID: "conv_refeditor", ReferencedAssetIDs: []string{"cbc_nope"}},
		"a missing comic":       {ConversationID: "conv_refeditor", ReferencedAssetIDs: []string{"cbc_gone"}},
		"a missing composition": {ConversationID: "conv_refeditor", ReferencedAssetIDs: []string{"cmp_gone"}},
		"another conversation":  {ConversationID: "conv_other", ReferencedAssetIDs: []string{comicA.ArtifactID, composition.ArtifactID}},
	} {
		if got := resolveEditorReference(storage, req.ConversationID, req); got != nil {
			t.Fatalf("%s: resolveEditorReference = %+v, want nil", name, got)
		}
	}
}

// A turn that mentions revisions of both kinds carries one note per revision,
// in mention order, and splits the outline budget across them; the evidence
// note states each kind's limits once, after every block.
func TestResolveEditorReferenceCoversBothKinds(t *testing.T) {
	storage := libraryTestStorage(t)
	_, comicB, composition := editorReferenceConversationFixture(t, storage)

	req := ChatRequest{
		ConversationID:     "conv_refeditor",
		ReferencedAssetIDs: []string{comicB.ArtifactID, composition.ArtifactID},
		Messages: []ChatMessage{{
			Role:    "user",
			Content: "Does @" + assetMentionLabel(comicB.ArtifactID) + " cut well against @" + assetMentionLabel(composition.ArtifactID) + "?",
		}},
	}
	req.editorReference = resolveEditorReference(storage, "conv_refeditor", req)
	if req.editorReference == nil {
		t.Fatal("a turn mentioning a comic and a composition must resolve both")
	}
	routing := editorRoutingNote(req)
	comicHead := "[Referenced comic: @" + assetMentionLabel(comicB.ArtifactID) + " in the user's message names the saved comic book " + comicB.ArtifactID
	compositionHead := "[Referenced composition: @" + assetMentionLabel(composition.ArtifactID) + " in the user's message names the saved video composition " + composition.ArtifactID
	if !strings.HasPrefix(routing, comicHead) || !strings.Contains(routing, "]\n"+compositionHead) {
		t.Fatalf("routing notes = %q, want the comic's then the composition's, in mention order", routing)
	}

	evidence := editorEvidenceNote(req)
	if strings.Count(evidence, "What this means for your reply.") != 2 {
		t.Fatalf("evidence note must state the limits once per kind:\n%s", evidence)
	}
	if strings.Count(evidence, comicLimitsNote) != 1 || strings.Count(evidence, compositionLimitsNote) != 1 {
		t.Fatalf("evidence note must carry each kind's limits exactly once:\n%s", evidence)
	}
	if !strings.HasSuffix(evidence, comicLimitsNote+"\n\n"+compositionLimitsNote) {
		t.Fatalf("evidence note must end with the limits, after every block:\n%s", evidence)
	}
	if strings.Index(evidence, comicLimitsNote) < strings.Index(evidence, "[Referenced composition]") {
		t.Fatalf("evidence note must place the limits after the last revision's block:\n%s", evidence)
	}
	for _, want := range []string{
		"names the revision " + comicB.ArtifactID + ` of "Issue B"`,
		"names the revision " + composition.ArtifactID + ` of "Swim — BGM"`,
		`balloon: "It's getting away!" → panel 1`,
		"  clip 1: @vid_1a2b3c4d (video, 10s long, 1920×1080, 30 fps, with audio)",
	} {
		if !strings.Contains(evidence, want) {
			t.Fatalf("evidence note misses %q:\n%s", want, evidence)
		}
	}
}

// The budgets are per turn, not per revision: each mentioned revision gets an
// equal share, so one long document cannot crowd the others out of the notes.
func TestRevisionOutlineBudgetsSplitAcrossMentions(t *testing.T) {
	storage := libraryTestStorage(t)

	// A long comic: forty pages, each with a panel and a caption.
	pages := make([]ComicPage, 0, 40)
	for i := 1; i <= 40; i++ {
		pages = append(pages, ComicPage{
			ID:     fmt.Sprintf("p%d", i),
			Aspect: "comic",
			Panels: []ComicPanel{{ID: fmt.Sprintf("panel-%d", i), Points: comicRect(0.05, 0.05, 0.9, 0.9), Image: &ComicPanelImage{Ref: testImageRef(fmt.Sprintf("img_page_%02d", i)), Fit: comicFitCover, Zoom: 1}}},
			Texts:  []ComicText{{ID: fmt.Sprintf("caption-%d", i), Kind: comicTextKindCaption, Text: fmt.Sprintf("page %d caption", i), X: 0.05, Y: 0.03, Width: 0.5, Height: 0.04, Size: 1}},
		})
	}
	artifacts := filepath.Join(storage.History, "conversations", "2026/12/conv_refeditor", "artifacts")
	if err := os.MkdirAll(artifacts, 0755); err != nil {
		t.Fatalf("MkdirAll artifacts: %v", err)
	}
	longComic, err := writeComicArtifact(artifacts, ComicDoc{SchemaVersion: comicSchemaVersion, Name: "Long", Pages: pages})
	if err != nil {
		t.Fatalf("writeComicArtifact (long): %v", err)
	}
	longComposition, err := writeCompositionArtifact(artifacts, longCompositionReferenceDoc())
	if err != nil {
		t.Fatalf("writeCompositionArtifact (long): %v", err)
	}
	editorReferenceConversationFixture(t, storage, longComic, longComposition)

	// Alone, each document has the whole routing budget and still overflows
	// it; together each gets half.
	for _, tc := range []struct {
		name       string
		artifactID string
		cut        string
	}{
		{"long comic", longComic.ArtifactID, "more page(s) not detailed"},
		{"long composition", longComposition.ArtifactID, "more item(s) not detailed"},
	} {
		req := ChatRequest{
			ConversationID:     "conv_refeditor",
			ReferencedAssetIDs: []string{tc.artifactID},
			Messages:           []ChatMessage{{Role: "user", Content: "Summarize @" + assetMentionLabel(tc.artifactID)}},
		}
		req.editorReference = resolveEditorReference(storage, "conv_refeditor", req)
		if !strings.Contains(editorRoutingNote(req), tc.cut) {
			t.Fatalf("%s: alone, its routing outline still must report what it leaves out", tc.name)
		}
	}

	req := ChatRequest{
		ConversationID:     "conv_refeditor",
		ReferencedAssetIDs: []string{longComic.ArtifactID, longComposition.ArtifactID},
		Messages:           []ChatMessage{{Role: "user", Content: "Compare @" + assetMentionLabel(longComic.ArtifactID) + " with @" + assetMentionLabel(longComposition.ArtifactID)}},
	}
	req.editorReference = resolveEditorReference(storage, "conv_refeditor", req)
	if req.editorReference == nil {
		t.Fatal("a turn mentioning a long comic and a long composition must resolve both")
	}
	routing := editorRoutingNote(req)
	notes := strings.Split(routing, "\n[Referenced ")
	if len(notes) != 2 {
		t.Fatalf("routing notes = %q, want two", routing)
	}
	// Each note is its share plus the sentence naming the revision, and the
	// line that counts what was left out rides whole inside the share.
	const naming = 240
	for _, note := range notes {
		if !strings.HasSuffix(note, "]") || !strings.Contains(note, "not detailed — the outline was cut to fit; narrow the ask to a ") {
			t.Fatalf("each routing outline must be cut to its share, with its closing line whole:\n%s", routing)
		}
		if len(note) > revisionRoutingBudget(2)+naming {
			t.Fatalf("a routing note is %d chars, want at most its %d-char share plus the naming:\n%s", len(note), revisionRoutingBudget(2), note)
		}
	}
	evidence := editorEvidenceNote(req)
	if strings.Count(evidence, "more page(s) not detailed") != 1 || strings.Count(evidence, "more item(s) not detailed") != 1 ||
		!strings.Contains(evidence, "more item(s) not detailed — the outline was cut to fit; narrow the ask to a clip or a lane.]") ||
		!strings.Contains(evidence, "more page(s) not detailed — the outline was cut to fit; narrow the ask to a page.]") {
		t.Fatalf("both evidence outlines must report what they left out, each closing line whole:\n%s", evidence)
	}
	// Each full outline is rendered at its share.
	revisions := resolveReferencedAssets(storage, "conv_refeditor", "", []string{longComic.ArtifactID, longComposition.ArtifactID}).revisions
	if len(revisions) != 2 {
		t.Fatalf("revisions = %d, want the comic and the composition", len(revisions))
	}
	for _, revision := range revisions {
		if size := len(revision.outline(false, revisionEvidenceBudget(2))); size > revisionEvidenceBudget(2) {
			t.Fatalf("a %s outline is %d chars, want at most its %d-char share", revision.kind, size, revisionEvidenceBudget(2))
		}
	}
}
