package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

// comicReferenceDoc is the outline fixture: a front cover with a title, a
// manga-format story page whose first panel carries a balloon aimed at it by
// its tail, and one unplaced image.
func comicReferenceDoc() ComicDoc {
	image := func(id string, width, height int, fit string, zoom float64) *ComicPanelImage {
		return &ComicPanelImage{
			Ref:    ComicMediaRef{ArtifactID: id, Path: "/tmp/" + id + ".png", Kind: "image", Width: width, Height: height},
			Fit:    fit,
			FocusX: comicFocusDefault, FocusY: comicFocusDefault,
			Zoom: zoom,
		}
	}
	publication := ComicPublication{
		Author:           "Subhash & Venba",
		Series:           "Banana Comic",
		SeriesNumber:     "#2",
		ReadingDirection: comicReadingRTL,
		Language:         "en",
	}
	return ComicDoc{
		SchemaVersion: comicSchemaVersion,
		Name:          "No Escaping the Banana!",
		Publication:   &publication,
		Pages: []ComicPage{{
			ID: "p1", Aspect: "comic", Role: comicRoleFrontCover,
			Alt:    "A banana\n  running from a peel",
			Panels: []ComicPanel{{ID: "cover-panel", Points: comicRect(0.05, 0.05, 0.9, 0.4), Image: image("img_0aa11bb22cc3dd4", 1024, 1536, comicFitCover, 1)}},
			Texts:  []ComicText{{ID: "cover-title", Kind: comicTextKindPlain, Text: "No Escaping the Banana!", X: 0.1, Y: 0.6, Width: 0.8, Height: 0.2, Size: 1}},
		}, {
			ID: "p2", Aspect: "manga",
			Panels: []ComicPanel{
				{ID: "story-1", Points: comicRect(0.05, 0.05, 0.9, 0.4), Image: image("img_2", 800, 600, comicFitContain, 2)},
				{ID: "story-2", Points: comicRect(0.05, 0.5, 0.44, 0.45)},
				{ID: "story-3", Points: []ComicPoint{{X: 0.55, Y: 0.5}, {X: 0.95, Y: 0.5}, {X: 0.95, Y: 0.95}, {X: 0.75, Y: 0.8}, {X: 0.55, Y: 0.95}}},
			},
			Texts: []ComicText{
				{ID: "balloon-1", Kind: comicTextKindBalloon, Text: "It's getting away!", X: 0.2, Y: 0.1, Width: 0.3, Height: 0.2, Size: 1, Tail: &ComicTail{X: 0.5, Y: 0.2}},
				{ID: "caption-1", Kind: comicTextKindCaption, Text: "Where does it run?", X: 0.55, Y: 0.55, Width: 0.3, Height: 0.1, Size: 1},
				{ID: "sfx-1", Kind: comicTextKindSFX, Text: "WHAM", X: 0.1, Y: 0.6, Width: 0.2, Height: 0.1, Size: 1},
				{ID: "balloon-2", Kind: comicTextKindBalloon, Text: "Nobody's panel", X: 0.6, Y: 0.75, Width: 0.3, Height: 0.15, Size: 1, Tail: &ComicTail{X: 0.5, Y: 0.47}},
			},
		}, {
			ID: "p3", Aspect: "comic", Type: "dedication",
			Panels: []ComicPanel{},
			Texts:  []ComicText{},
		}},
		Unplaced: []ComicMediaRef{testImageRef("img_unplaced")},
		Style:    ComicStyle{Gutter: comicGutterDefault, Border: comicBorderDefault},
	}
}

// comicReferenceConversationFixture writes conv_refcomic with three comic
// artifacts — a valid book, a file that is not JSON, and one whose file is
// gone — and a composition (the asset kind that is not @-mentionable). It
// returns the valid and the corrupt artifact ids.
func comicReferenceConversationFixture(t *testing.T, storage ConfigStorage) (string, string) {
	t.Helper()
	artifacts := filepath.Join(storage.History, "conversations", "2026/12/conv_refcomic", "artifacts")
	if err := os.MkdirAll(artifacts, 0755); err != nil {
		t.Fatalf("MkdirAll artifacts: %v", err)
	}
	valid, err := writeComicArtifact(artifacts, comicReferenceDoc())
	if err != nil {
		t.Fatalf("writeComicArtifact: %v", err)
	}
	if err := os.WriteFile(filepath.Join(artifacts, "cbc_corrupt.json"), []byte("not a comic at all"), 0644); err != nil {
		t.Fatalf("write corrupt comic: %v", err)
	}
	writeSearchConversation(t, storage, "2026/12/conv_refcomic",
		searchConversationFixture("conv_refcomic", "Comics", "2026-12-01T10:00:00Z"),
		searchTurnFixture("turn_000001", "assistant", "2026-12-01T10:00:00Z",
			valid,
			HistoryContent{Type: "comic", ArtifactID: "cbc_corrupt", Path: "artifacts/cbc_corrupt.json", MimeType: "application/json"},
			HistoryContent{Type: "comic", ArtifactID: "cbc_gone", Path: "artifacts/cbc_gone.json", MimeType: "application/json"},
			HistoryContent{Type: "composition", ArtifactID: "cmp_a", Path: "artifacts/cmp_a.json", MimeType: "application/json"},
		),
		searchTurnFixture("turn_000002", "user", "2026-12-01T10:05:00Z",
			HistoryContent{Type: "text", Text: "hello"},
		),
	)
	return valid.ArtifactID, "cbc_corrupt"
}

// The mention index resolves comic artifacts like subtitles and markdown, and
// still leaves composition projects out.
func TestAssetContentIndexIncludesComics(t *testing.T) {
	detail := ConversationDetail{
		Conversation: HistoryConversation{ID: "conv_idx"},
		Turns: []HistoryTurn{{ID: "turn_000001", Role: "assistant", Content: []HistoryContent{
			{Type: "comic", ArtifactID: "cbc_a", Path: "artifacts/cbc_a.json", MimeType: "application/json"},
			{Type: "composition", ArtifactID: "cmp_b", Path: "artifacts/cmp_b.json", MimeType: "application/json"},
			{Type: "comic", ArtifactID: "cbc_c", Path: "artifacts/cbc_c.txt", MimeType: "text/plain"},
		}}},
	}
	index := assetContentIndex(detail)
	for _, key := range []string{"cbc_a", "artifacts/cbc_a.json"} {
		if _, ok := index[key]; !ok {
			t.Fatalf("asset index must resolve the comic artifact by %q", key)
		}
	}
	if _, ok := index["cmp_b"]; ok {
		t.Fatal("asset index must not resolve composition projects")
	}
	if _, ok := index["cbc_c"]; ok {
		t.Fatal("asset index must not resolve a comic entry whose file is not .json")
	}
}

func TestResolveReferencedAssetsResolvesComics(t *testing.T) {
	storage := libraryTestStorage(t)
	validID, corruptID := comicReferenceConversationFixture(t, storage)

	referenced := resolveReferencedAssets(storage, "conv_refcomic", "", []string{validID, corruptID, "cbc_gone", "cmp_a"})
	// A comic mention fills no media slot; its entry persists (the open_editor
	// walk and the next turn's history read it) like a subtitle or document
	// mention. The missing file and the composition drop out entirely.
	if len(referenced.images) != 0 || len(referenced.audios) != 0 || len(referenced.videos) != 0 {
		t.Fatalf("slots = %+v, want empty for a comic mention", referenced)
	}
	if len(referenced.entries) != 2 || referenced.entries[0].ArtifactID != validID || referenced.entries[1].ArtifactID != corruptID {
		t.Fatalf("entries = %+v, want the valid and the corrupt comic in mention order", referenced.entries)
	}
	// The documents ride along parsed: a readable-but-unparseable file is a
	// reference whose outline must say so, not a dangling one.
	if len(referenced.comics) != 2 {
		t.Fatalf("comics = %+v, want two", referenced.comics)
	}
	if referenced.comics[0].parseErr != nil || referenced.comics[0].doc.Name != "No Escaping the Banana!" {
		t.Fatalf("valid comic = %+v, want the parsed document", referenced.comics[0])
	}
	if referenced.comics[1].parseErr == nil {
		t.Fatalf("corrupt comic = %+v, want a parse error", referenced.comics[1])
	}
}

// A comic mentioned from a sibling chat keeps its cbc_ id on the persisted
// absolute-path entry — the id open_editor and the editor open by.
func TestResolveReferencedComicAcrossLibraryKeepsID(t *testing.T) {
	storage := libraryTestStorage(t)
	libraryID := mustCreateLibrary(t, storage)
	project, err := createProject(storage, libraryID, "Flow")
	if err != nil {
		t.Fatalf("createProject returned error: %v", err)
	}
	artifacts := filepath.Join(storage.History, "conversations", "2026/12/conv_comic_src", "artifacts")
	if err := os.MkdirAll(artifacts, 0755); err != nil {
		t.Fatalf("MkdirAll artifacts: %v", err)
	}
	content, err := writeComicArtifact(artifacts, comicReferenceDoc())
	if err != nil {
		t.Fatalf("writeComicArtifact: %v", err)
	}
	writeSearchConversation(t, storage, "2026/12/conv_comic_src",
		libraryConversationFixture("conv_comic_src", "Source", "2026-12-01T10:00:00Z", project.ID),
		searchTurnFixture("turn_000001", "assistant", "2026-12-01T10:00:00Z", content),
	)

	referenced := resolveReferencedAssets(storage, "conv_comic_citer", project.ID, []string{content.ArtifactID})
	if len(referenced.entries) != 1 || len(referenced.comics) != 1 {
		t.Fatalf("cross-library comic mention resolved entries:%d comics:%d, want 1/1", len(referenced.entries), len(referenced.comics))
	}
	entry := referenced.entries[0]
	if entry.ArtifactID != content.ArtifactID {
		t.Fatalf("entry ArtifactID = %q, want the comic's own id kept (libraryArtifactID)", entry.ArtifactID)
	}
	if !filepath.IsAbs(filepath.FromSlash(entry.Path)) || !strings.Contains(filepath.ToSlash(entry.Path), "conv_comic_src/artifacts/") {
		t.Fatalf("entry Path = %q, want the owning conversation's absolute artifact path", entry.Path)
	}
	if referenced.comics[0].parseErr != nil || len(referenced.comics[0].doc.Pages) != 3 {
		t.Fatalf("parsed comic = %+v, want the source document", referenced.comics[0])
	}
}

// The user turn persists a comic mention as a reference to the existing
// artifact — same id, no copy — the way a subtitle or document mention does.
func TestBuildChatUserTurnPersistsComicMention(t *testing.T) {
	storage := libraryTestStorage(t)
	validID, _ := comicReferenceConversationFixture(t, storage)
	req := ChatRequest{
		Model:              "chat-model",
		ConversationID:     "conv_refcomic",
		ReferencedAssetIDs: []string{validID, "cbc_gone"},
		Messages: []ChatMessage{
			{Role: "user", Content: "Make me a page"},
			{Role: "assistant", Content: "Done."},
			{Role: "user", Content: "What is on page 2 of @" + comicMentionLabel(validID) + "?"},
		},
	}
	artifactsDir := filepath.Join(storage.History, "conversations", "2026/12/conv_refcomic", "artifacts")
	turn, _, _, _, err := buildChatUserTurn("conv_refcomic", 3, "2026-12-01T10:10:00Z", req, artifactsDir, storage, defaultAppConfig(), "")
	if err != nil {
		t.Fatalf("buildChatUserTurn returned error: %v", err)
	}
	if len(turn.Content) != 2 || turn.Content[0].Type != "text" {
		t.Fatalf("turn content = %+v, want the prompt text then the comic reference", turn.Content)
	}
	reference := turn.Content[1]
	if reference.Type != "comic" || reference.ArtifactID != validID || reference.Path != "artifacts/"+validID+".json" {
		t.Fatalf("comic reference = %+v, want the existing artifact by id and relative path", reference)
	}
}

func TestComicOutlineFull(t *testing.T) {
	outline := comicOutline(comicReferenceDoc(), false, comicOutlineEvidenceMaxChars)
	for _, want := range []string{
		`Title: "No Escaping the Banana!"`,
		"by Subhash & Venba · series: Banana Comic #2 · reads right-to-left",
		"3 pages · 4 panels · 5 lettering elements · 1 unplaced image",
		"Page 1 — front cover · comic format",
		`  alt: "A banana running from a peel"`,
		"  panel 1: @img_0aa11bb2 (1024×1536) · cover crop · x 5–95%, y 5–45%",
		`  plain: "No Escaping the Banana!"`,
		"Page 2 — story page · manga format",
		"  panel 1: @img_2 (800×600) · contain crop · zoom 2 · x 5–95%, y 5–45%",
		"  panel 2: no image · x 5–49%, y 50–95%",
		"  panel 3: no image · x 55–95%, y 50–95% · 5-sided",
		// A tail inside a panel names the speaker's panel; one outside none
		// adds nothing.
		`  balloon: "It's getting away!" → panel 1`,
		`  caption: "Where does it run?"`,
		`  sfx: "WHAM"`,
		`  balloon: "Nobody's panel"`,
		"Page 3 — dedication · comic format",
		"  (an empty page)",
		"Unplaced images (picked for the book, not on any page): @img_unplaced",
	} {
		if !strings.Contains(outline, want) {
			t.Fatalf("outline misses %q:\n%s", want, outline)
		}
	}
}

func TestComicOutlineCompact(t *testing.T) {
	outline := comicOutline(comicReferenceDoc(), true, comicOutlineRoutingMaxChars)
	for _, want := range []string{
		`Title: "No Escaping the Banana!"`,
		`Page 1 (front cover, 1 panel, 1 plain) — alt: "A banana running from a peel" — lettering: plain "No Escaping the Banana!"`,
		`Page 2 (story page, 3 panels, 2 balloons, 1 caption, 1 sfx) — lettering: balloon "It's getting away!" / caption "Where does it run?" / sfx "WHAM" / balloon "Nobody's panel"`,
		"Page 3 (dedication, 0 panels)",
	} {
		if !strings.Contains(outline, want) {
			t.Fatalf("compact outline misses %q:\n%s", want, outline)
		}
	}
	if strings.Contains(outline, "panel 1:") || strings.Contains(outline, "  alt:") {
		t.Fatalf("compact outline must stay one line per page:\n%s", outline)
	}
	if utf8.RuneCountInString(outline) > comicOutlineRoutingMaxChars+3 {
		t.Fatalf("compact outline is %d runes, want at most %d", utf8.RuneCountInString(outline), comicOutlineRoutingMaxChars)
	}
}

// The budget is spent on whole pages: nothing is cut mid-element, and the
// closing line counts what the outline left out.
func TestComicOutlineBudgetCutsWholePages(t *testing.T) {
	pages := make([]ComicPage, 0, 40)
	for i := 1; i <= 40; i++ {
		pages = append(pages, ComicPage{
			ID:     fmt.Sprintf("p%d", i),
			Aspect: "comic",
			Panels: []ComicPanel{{ID: fmt.Sprintf("panel-%d", i), Points: comicRect(0.05, 0.05, 0.9, 0.9), Image: &ComicPanelImage{Ref: testImageRef(fmt.Sprintf("img_page_%02d", i)), Fit: comicFitCover, Zoom: 1}}},
			Texts:  []ComicText{{ID: fmt.Sprintf("caption-%d", i), Kind: comicTextKindCaption, Text: fmt.Sprintf("page %d caption", i), X: 0.05, Y: 0.03, Width: 0.5, Height: 0.04, Size: 1}},
		})
	}
	doc := ComicDoc{SchemaVersion: comicSchemaVersion, Name: "Long", Pages: pages}
	const budget = 900
	outline := comicOutline(doc, false, budget)
	if utf8.RuneCountInString(outline) > budget+3 {
		t.Fatalf("outline is %d runes, want at most %d", utf8.RuneCountInString(outline), budget)
	}
	shown := strings.Count(outline, "Page ")
	if shown == 0 || shown >= 40 {
		t.Fatalf("outlined %d pages under a %d-char budget, want some but not all:\n%s", shown, budget, outline)
	}
	if !strings.Contains(outline, fmt.Sprintf("[… %d more page(s) not detailed", 40-shown)) {
		t.Fatalf("outline must count the pages it left out:\n%s", outline)
	}
	// Every page that made it is whole: its heading and its caption both.
	for i := 1; i <= shown; i++ {
		for _, want := range []string{fmt.Sprintf("Page %d — story page", i), fmt.Sprintf(`caption: "page %d caption"`, i)} {
			if !strings.Contains(outline, want) {
				t.Fatalf("page %d is incomplete in the outline (missing %q):\n%s", i, want, outline)
			}
		}
	}
	if strings.Contains(outline, fmt.Sprintf("Page %d —", shown+1)) {
		t.Fatalf("outline holds a page past its budget:\n%s", outline)
	}

	// A document that fits is never marked partial.
	if whole := comicOutline(comicReferenceDoc(), false, comicOutlineEvidenceMaxChars); strings.Contains(whole, "not detailed") {
		t.Fatalf("a fitting outline must not report pages left out:\n%s", whole)
	}
}

func TestComicMentionToken(t *testing.T) {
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
		{"another comic's token", "", "What about @cbc_ffff00001122?", "@" + comicMentionLabel(id)},
		{"no token at all", "", "What about the comic?", "@" + comicMentionLabel(id)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := comicMentionToken(id, tc.alias, tc.text); got != tc.want {
				t.Fatalf("comicMentionToken = %q, want %q", got, tc.want)
			}
		})
	}
	if comicMentionToken("", "", "@cbc_0aa11bb2") != "" {
		t.Fatal("an empty artifact id has no token")
	}
}

func TestResolveComicReferenceRendersBothNotes(t *testing.T) {
	storage := libraryTestStorage(t)
	validID, _ := comicReferenceConversationFixture(t, storage)
	req := ChatRequest{
		ConversationID:     "conv_refcomic",
		ReferencedAssetIDs: []string{validID},
		Messages: []ChatMessage{
			{Role: "user", Content: "What is on page 2 of @" + comicMentionLabel(validID) + "?"},
		},
	}

	// The routing note joins triage's and the planner's note block on the
	// latest user message, after the media notes.
	if got := comicRoutingNote(req); got != "" {
		t.Fatalf("an unresolved request carries no comic note, got %q", got)
	}
	req.comicReference = resolveComicReference(storage, "conv_refcomic", req)
	if req.comicReference == nil {
		t.Fatal("a comic mention must resolve to a comic reference")
	}
	routing := comicRoutingNote(req)
	head := "[Referenced comic: @" + comicMentionLabel(validID) + " in the user's message names the saved comic book " + validID
	if !strings.HasPrefix(routing, head) {
		t.Fatalf("routing note = %q, want it to open with %q", routing, head)
	}
	for _, want := range []string{`Title: "No Escaping the Banana!"`, "Page 2 (story page, 3 panels"} {
		if !strings.Contains(routing, want) {
			t.Fatalf("routing note misses %q:\n%s", want, routing)
		}
	}
	annotated := messagesWithAttachmentNotes(req.Messages, turnMediaSlots{}, routing)
	if !strings.HasPrefix(annotated[0].Content, "[Referenced comic: ") || !strings.HasSuffix(annotated[0].Content, req.Messages[0].Content) {
		t.Fatalf("annotated message = %q, want the comic note before the user's text", annotated[0].Content)
	}

	// The evidence note is the primary model's trailing message, naming the
	// token, the revision, the outline, and the limits of what it can do.
	evidence := comicEvidenceNote(req)
	for _, want := range []string{
		"[Referenced comic]",
		"@" + comicMentionLabel(validID) + " names the revision " + validID + ` of "No Escaping the Banana!"`,
		`balloon: "It's getting away!" → panel 1`,
		"It does not show you the art",
		"You CANNOT change the comic",
	} {
		if !strings.Contains(evidence, want) {
			t.Fatalf("evidence note misses %q:\n%s", want, evidence)
		}
	}
	engine := newHarnessEngine(defaultAppConfig(), nil)
	result, _ := engine.preparedResponseRequest(context.Background(), req, "primary-model", "openrouter", HarnessPreparedTurn{}, nil)
	last := result.Messages[len(result.Messages)-1]
	if last.Role != "user" || last.Content != evidence {
		t.Fatalf("final request's last message = %+v, want the comic evidence note", last)
	}
	// Without the reference the same request carries no such note.
	plain := req
	plain.comicReference = nil
	result, _ = engine.preparedResponseRequest(context.Background(), plain, "primary-model", "openrouter", HarnessPreparedTurn{}, nil)
	for _, message := range result.Messages {
		if strings.Contains(message.Content, "[Referenced comic]") {
			t.Fatalf("a turn with no comic reference must not carry the comic note: %q", message.Content)
		}
	}
}

func TestResolveComicReferenceIsNilWithoutAMention(t *testing.T) {
	storage := libraryTestStorage(t)
	validID, _ := comicReferenceConversationFixture(t, storage)
	for name, req := range map[string]ChatRequest{
		"no referenced ids":    {ConversationID: "conv_refcomic"},
		"unresolvable id":      {ConversationID: "conv_refcomic", ReferencedAssetIDs: []string{"cbc_nope"}},
		"a missing comic":      {ConversationID: "conv_refcomic", ReferencedAssetIDs: []string{"cbc_gone"}},
		"a composition":        {ConversationID: "conv_refcomic", ReferencedAssetIDs: []string{"cmp_a"}},
		"another conversation": {ConversationID: "conv_other", ReferencedAssetIDs: []string{validID}},
	} {
		if got := resolveComicReference(storage, req.ConversationID, req); got != nil {
			t.Fatalf("%s: resolveComicReference = %+v, want nil", name, got)
		}
	}
}

// A comic whose document will not parse still resolves — the file is there —
// and both notes say it could not be read instead of describing it.
func TestComicReferenceUnreadableDocument(t *testing.T) {
	storage := libraryTestStorage(t)
	_, corruptID := comicReferenceConversationFixture(t, storage)
	req := ChatRequest{
		ConversationID:     "conv_refcomic",
		ReferencedAssetIDs: []string{corruptID},
		Messages:           []ChatMessage{{Role: "user", Content: "Summarize @" + corruptID}},
	}
	req.comicReference = resolveComicReference(storage, "conv_refcomic", req)
	if req.comicReference == nil {
		t.Fatal("a corrupt-but-present comic is a reference, not a dangling id")
	}
	if routing := comicRoutingNote(req); !strings.Contains(routing, "could not read this comic's document") {
		t.Fatalf("routing note = %q, want the unreadable wording", routing)
	}
	if evidence := comicEvidenceNote(req); !strings.Contains(evidence, "Atelier could NOT read this comic's document") || strings.Contains(evidence, `Title:`) {
		t.Fatalf("evidence note = %q, want the failure named and no invented outline", evidence)
	}
}

// The alias a user gave a comic is the token the notes name it by.
func TestComicReferenceUsesAliasToken(t *testing.T) {
	storage := libraryTestStorage(t)
	validID, _ := comicReferenceConversationFixture(t, storage)
	if err := setAssetAlias(storage, validID, "banana issue"); err != nil {
		t.Fatalf("setAssetAlias returned error: %v", err)
	}
	req := ChatRequest{
		ConversationID:     "conv_refcomic",
		ReferencedAssetIDs: []string{validID},
		Messages:           []ChatMessage{{Role: "user", Content: `Critique @"banana issue"`}},
	}
	req.comicReference = resolveComicReference(storage, "conv_refcomic", req)
	if got := comicRoutingNote(req); !strings.HasPrefix(got, `[Referenced comic: @"banana issue" in the user's message names the saved comic book `+validID) {
		t.Fatalf("routing note = %q, want the alias token", got)
	}
}

// TestComicReferenceRidesTheHarnessRequests runs the real pipeline — a saved
// comic, then RunChatStream on the same conversation — against a stubbed
// Ollama and reads the provider requests themselves: the mention persists on
// the user turn, the triage request carries the "[Referenced comic: …]"
// note on the latest user message, and the final request ends with the
// evidence note. A turn that mentions no comic carries neither.
func TestComicReferenceRidesTheHarnessRequests(t *testing.T) {
	config := telemetryTestConfig(t)
	app := NewApp()
	type providerCall struct {
		stream   bool
		messages []ChatMessage
	}
	var mu sync.Mutex
	calls := []providerCall{}
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/chat" {
			return notFoundResponse(), nil
		}
		data, _ := io.ReadAll(req.Body)
		var payload struct {
			Stream   bool          `json:"stream"`
			Messages []ChatMessage `json:"messages"`
		}
		if err := json.Unmarshal(data, &payload); err != nil {
			t.Fatalf("provider request body is not JSON: %v", err)
		}
		mu.Lock()
		calls = append(calls, providerCall{stream: payload.Stream, messages: payload.Messages})
		mu.Unlock()
		if !payload.Stream {
			// The harness model routes the turn as a plain text answer.
			decision := `{"needsTools":false,"responseMode":"text","toolTask":"","reason":"A question about the comic."}`
			return jsonResponse(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(decision) + `},"done":true,"done_reason":"stop","prompt_eval_count":11,"eval_count":2}`), nil
		}
		return jsonResponse(`{"model":"chat-box-model","message":{"role":"assistant","content":"Page 2 has three panels."},"done":false}` + "\n" +
			`{"model":"chat-box-model","done":true,"done_reason":"stop","prompt_eval_count":22,"eval_count":4}`), nil
	})

	// Turn 1 creates the conversation through the app's own machinery.
	app.runChatStream(context.Background(), "request-plain", ChatRequest{
		BaseURL:  "http://ollama.test",
		Model:    "chat-box-model",
		Messages: []ChatMessage{{Role: "user", Content: "Say hello"}},
	})
	conversations, err := listConversations(config.Storage)
	if err != nil || len(conversations) != 1 {
		t.Fatalf("conversations = %v, %v, want exactly one", conversations, err)
	}
	conversationID := conversations[0].ID

	// The comic editor's own save puts a revision on the conversation.
	saved, err := app.SaveComicEdit(SaveComicEditRequest{ConversationID: conversationID, Doc: comicReferenceDoc()})
	if err != nil {
		t.Fatalf("SaveComicEdit returned error: %v", err)
	}
	prompt := "What is on page 2 of @" + comicMentionLabel(saved.ArtifactID) + "?"
	app.runChatStream(context.Background(), "request-comic", ChatRequest{
		BaseURL:            "http://ollama.test",
		Model:              "chat-box-model",
		ConversationID:     conversationID,
		ReferencedAssetIDs: []string{saved.ArtifactID},
		Messages:           []ChatMessage{{Role: "user", Content: prompt}},
	})

	mu.Lock()
	defer mu.Unlock()
	var triage, final, plainTriage, plainFinal *providerCall
	for i := range calls {
		// The mentioning turn's requests are the ones carrying its prompt —
		// anywhere, since the final request's LAST message is the note.
		asksAboutComic := false
		for _, message := range calls[i].messages {
			if strings.HasSuffix(message.Content, prompt) {
				asksAboutComic = true
			}
		}
		switch {
		case asksAboutComic && calls[i].stream:
			final = &calls[i]
		case asksAboutComic && !calls[i].stream:
			triage = &calls[i]
		case !calls[i].stream:
			plainTriage = &calls[i]
		default:
			plainFinal = &calls[i]
		}
	}
	if triage == nil || final == nil || plainTriage == nil || plainFinal == nil {
		t.Fatalf("provider calls = %+v, want a triage and a final request for each turn", calls)
	}
	triageNote := triage.messages[len(triage.messages)-1].Content
	if want := "[Referenced comic: @" + comicMentionLabel(saved.ArtifactID) + " in the user's message names the saved comic book " + saved.ArtifactID; !strings.HasPrefix(triageNote, want) || !strings.Contains(triageNote, "Page 2 (story page, 3 panels") {
		t.Fatalf("triage request's latest user message = %q, want the comic routing note before the prompt", triageNote)
	}
	evidence := final.messages[len(final.messages)-1]
	if evidence.Role != "user" || !strings.HasPrefix(evidence.Content, "[Referenced comic]") || !strings.Contains(evidence.Content, `balloon: "It's getting away!" → panel 1`) || !strings.Contains(evidence.Content, "You CANNOT change the comic") {
		t.Fatalf("final request's last message = %+v, want the comic evidence note", evidence)
	}
	// The unmentioned turn's requests carry neither note. (The needles are the
	// notes' own openings: the triage SYSTEM prompt names the
	// "[Referenced comic: ...]" note in its routing rules, so the bare bracket
	// text is no test.)
	for _, plain := range []*providerCall{plainTriage, plainFinal} {
		for _, message := range plain.messages {
			if strings.Contains(message.Content, "[Referenced comic: @") || strings.Contains(message.Content, "[Referenced comic]\n") {
				t.Fatalf("a turn with no comic mention must not carry a comic note: %q", message.Content)
			}
		}
	}

	// The reference persisted on the user turn, for open_editor's walk and
	// the next turn's history.
	detail, err := getConversation(config.Storage, conversationID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	referenced := false
	for _, content := range detail.Turns[len(detail.Turns)-2].Content {
		if content.Type == "comic" && content.ArtifactID == saved.ArtifactID {
			referenced = true
		}
	}
	if !referenced || detail.Turns[len(detail.Turns)-2].Role != "user" {
		t.Fatalf("the mentioning user turn = %+v, want the comic reference persisted", detail.Turns[len(detail.Turns)-2].Content)
	}
}
