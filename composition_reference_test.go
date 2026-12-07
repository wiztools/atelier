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

// compositionReferenceDoc is the outline fixture: a ten-second opening clip
// whose original audio sits detached on a muted lane, dissolving into a
// four-second still that wipes into a trimmed closing clip, plus a music lane
// carrying a fade, a fade-out, and a duck. The two overlaps take a second and
// a half off the 29.5s of ranges, so the clips sit at 0–10s, 9–13s, and
// 12.5–28s.
func compositionReferenceDoc() CompositionDoc {
	video := func(id string, seconds float64, width, height int, fps float64) CompositionMediaRef {
		return CompositionMediaRef{
			ArtifactID: id, Path: "/tmp/" + id + ".mp4", MimeType: "video/mp4", Kind: "video",
			DurationSeconds: seconds, Width: width, Height: height, FPS: fps, HasAudio: true,
		}
	}
	return CompositionDoc{
		SchemaVersion: compositionSchemaVersion,
		Name:          "Swim — BGM",
		Output:        CompositionOutput{Width: 1280, Height: 720, FPS: 30, Fit: compositionFitPad},
		Video: []CompositionClip{
			{
				ID: "clip-1", Ref: video("vid_1a2b3c4d5e6f", 10, 1920, 1080, 30), OutSeconds: 10,
				Transition: &CompositionTransition{Kind: "dissolve", Seconds: 1, AudioCrossfade: true},
				Audio:      CompositionOriginalAudio{Detached: true},
			},
			{
				ID: "clip-2",
				Ref: CompositionMediaRef{
					ArtifactID: "img_9f8e7d6c5b4a", Path: "/tmp/img_9f8e7d6c5b4a.png", MimeType: "image/png",
					Kind: "image", Width: 1024, Height: 768,
				},
				OutSeconds: 4,
				Transition: &CompositionTransition{Kind: "wipeleft", Seconds: 0.5},
			},
			{
				ID: "clip-3", Ref: video("vid_5e6f7a8b9c0d", 20, 1280, 720, 24), InSeconds: 2, OutSeconds: 17.5,
				Audio: CompositionOriginalAudio{Muted: true},
			},
		},
		AudioLanes: []CompositionLane{
			{
				ID: "lane-1", Name: "Music", GainDb: -6,
				Segments: []CompositionSegment{{
					ID: "seg-1",
					Ref: CompositionMediaRef{
						ArtifactID: "aud_0aa11bb2cc3d", Path: "/tmp/aud_0aa11bb2cc3d.mp3", MimeType: "audio/mpeg",
						Kind: "audio", DurationSeconds: 60,
					},
					OutSeconds: 30, FadeInSeconds: 1.5, FadeOutSeconds: 3,
					Ducks: []CompositionDuck{{StartSeconds: 10, EndSeconds: 18, GainDb: -12}},
				}},
			},
			{
				ID: "lane-2", Name: "Voice", Muted: true,
				Segments: []CompositionSegment{{
					ID: "seg-2", Ref: video("vid_1a2b3c4d5e6f", 10, 1920, 1080, 30), OutSeconds: 10, DetachedFromClipID: "clip-1",
				}},
			},
		},
	}
}

// compositionReferenceConversationFixture writes conv_refcomp with three
// composition artifacts — a valid edit, a file that is not JSON, and one
// whose file is gone. It returns the valid and the corrupt artifact ids.
func compositionReferenceConversationFixture(t *testing.T, storage ConfigStorage) (string, string) {
	t.Helper()
	artifacts := filepath.Join(storage.History, "conversations", "2026/12/conv_refcomp", "artifacts")
	if err := os.MkdirAll(artifacts, 0755); err != nil {
		t.Fatalf("MkdirAll artifacts: %v", err)
	}
	valid, err := writeCompositionArtifact(artifacts, compositionReferenceDoc())
	if err != nil {
		t.Fatalf("writeCompositionArtifact: %v", err)
	}
	if err := os.WriteFile(filepath.Join(artifacts, "cmp_corrupt.json"), []byte("not a composition at all"), 0644); err != nil {
		t.Fatalf("write corrupt composition: %v", err)
	}
	writeSearchConversation(t, storage, "2026/12/conv_refcomp",
		searchConversationFixture("conv_refcomp", "Compositions", "2026-12-01T10:00:00Z"),
		searchTurnFixture("turn_000001", "assistant", "2026-12-01T10:00:00Z",
			valid,
			HistoryContent{Type: "composition", ArtifactID: "cmp_corrupt", Path: "artifacts/cmp_corrupt.json", MimeType: "application/json"},
			HistoryContent{Type: "composition", ArtifactID: "cmp_gone", Path: "artifacts/cmp_gone.json", MimeType: "application/json"},
		),
		searchTurnFixture("turn_000002", "user", "2026-12-01T10:05:00Z",
			HistoryContent{Type: "text", Text: "hello"},
		),
	)
	return valid.ArtifactID, "cmp_corrupt"
}

// A composition mention fills no media slot; its entry persists and the
// document rides along parsed, a readable-but-unparseable file with its
// parse error. The missing file drops out entirely.
func TestResolveReferencedAssetsResolvesCompositions(t *testing.T) {
	storage := libraryTestStorage(t)
	validID, corruptID := compositionReferenceConversationFixture(t, storage)

	referenced := resolveReferencedAssets(storage, "conv_refcomp", "", []string{validID, corruptID, "cmp_gone"})
	if len(referenced.images) != 0 || len(referenced.audios) != 0 || len(referenced.videos) != 0 {
		t.Fatalf("slots = %+v, want empty for a composition mention", referenced)
	}
	if len(referenced.entries) != 2 || referenced.entries[0].ArtifactID != validID || referenced.entries[1].ArtifactID != corruptID {
		t.Fatalf("entries = %+v, want the valid and the corrupt composition in mention order", referenced.entries)
	}
	if len(referenced.revisions) != 2 {
		t.Fatalf("revisions = %+v, want two", referenced.revisions)
	}
	if valid := referenced.revisions[0]; valid.parseErr != nil || valid.kind != "composition" || valid.name != "Swim — BGM" {
		t.Fatalf("valid composition = %+v, want the parsed document", valid)
	}
	if referenced.revisions[1].parseErr == nil {
		t.Fatalf("corrupt composition = %+v, want a parse error", referenced.revisions[1])
	}
}

// A composition mentioned from a sibling chat keeps its cmp_ id on the
// persisted absolute-path entry — the id the composer opens by.
func TestResolveReferencedCompositionAcrossLibraryKeepsID(t *testing.T) {
	storage := libraryTestStorage(t)
	libraryID := mustCreateLibrary(t, storage)
	project, err := createProject(storage, libraryID, "Flow")
	if err != nil {
		t.Fatalf("createProject returned error: %v", err)
	}
	artifacts := filepath.Join(storage.History, "conversations", "2026/12/conv_comp_src", "artifacts")
	if err := os.MkdirAll(artifacts, 0755); err != nil {
		t.Fatalf("MkdirAll artifacts: %v", err)
	}
	content, err := writeCompositionArtifact(artifacts, compositionReferenceDoc())
	if err != nil {
		t.Fatalf("writeCompositionArtifact: %v", err)
	}
	writeSearchConversation(t, storage, "2026/12/conv_comp_src",
		libraryConversationFixture("conv_comp_src", "Source", "2026-12-01T10:00:00Z", project.ID),
		searchTurnFixture("turn_000001", "assistant", "2026-12-01T10:00:00Z", content),
	)

	referenced := resolveReferencedAssets(storage, "conv_comp_citer", project.ID, []string{content.ArtifactID})
	if len(referenced.entries) != 1 || len(referenced.revisions) != 1 {
		t.Fatalf("cross-library composition mention resolved entries:%d revisions:%d, want 1/1", len(referenced.entries), len(referenced.revisions))
	}
	entry := referenced.entries[0]
	if entry.ArtifactID != content.ArtifactID {
		t.Fatalf("entry ArtifactID = %q, want the composition's own id kept (libraryArtifactID)", entry.ArtifactID)
	}
	if !filepath.IsAbs(filepath.FromSlash(entry.Path)) || !strings.Contains(filepath.ToSlash(entry.Path), "conv_comp_src/artifacts/") {
		t.Fatalf("entry Path = %q, want the owning conversation's absolute artifact path", entry.Path)
	}
	if referenced.revisions[0].parseErr != nil || referenced.revisions[0].name != "Swim — BGM" {
		t.Fatalf("parsed composition = %+v, want the source document", referenced.revisions[0])
	}
}

// The user turn persists a composition mention as a reference to the
// existing artifact — same id, no copy.
func TestBuildChatUserTurnPersistsCompositionMention(t *testing.T) {
	storage := libraryTestStorage(t)
	validID, _ := compositionReferenceConversationFixture(t, storage)
	req := ChatRequest{
		Model:              "chat-model",
		ConversationID:     "conv_refcomp",
		ReferencedAssetIDs: []string{validID, "cmp_gone"},
		Messages: []ChatMessage{
			{Role: "user", Content: "Make a cut"},
			{Role: "assistant", Content: "Done."},
			{Role: "user", Content: "How long is the still in @" + assetMentionLabel(validID) + "?"},
		},
	}
	artifactsDir := filepath.Join(storage.History, "conversations", "2026/12/conv_refcomp", "artifacts")
	turn, _, _, _, err := buildChatUserTurn("conv_refcomp", 3, "2026-12-01T10:10:00Z", req, artifactsDir, storage, defaultAppConfig(), "")
	if err != nil {
		t.Fatalf("buildChatUserTurn returned error: %v", err)
	}
	if len(turn.Content) != 2 || turn.Content[0].Type != "text" {
		t.Fatalf("turn content = %+v, want the prompt text then the composition reference", turn.Content)
	}
	reference := turn.Content[1]
	if reference.Type != "composition" || reference.ArtifactID != validID || reference.Path != "artifacts/"+validID+".json" {
		t.Fatalf("composition reference = %+v, want the existing artifact by id and relative path", reference)
	}
}

func TestCompositionOutlineFull(t *testing.T) {
	outline := compositionOutline(compositionReferenceDoc(), false, revisionOutlineEvidenceMaxChars)
	want := strings.Join([]string{
		`Title: "Swim — BGM"`,
		"Output: 1280×720 at 30 fps · clips of another shape are padded",
		"Duration: 28s on the timeline",
		"Video — 3 clips (1 still):",
		"Audio — 2 lanes, 2 segments:",
		"  clip 1: @vid_1a2b3c4d (video, 10s long, 1920×1080, 30 fps, with audio) · source 0–10s · timeline 0–10s · original audio detached (it plays from an audio lane)",
		"    → dissolve 1s into clip 2 (the original audio crossfades)",
		"  clip 2: @img_9f8e7d6c (still, 1024×768) · held 4s · timeline 9–13s",
		"    → wipeleft 0.5s into clip 3 (the original audio cuts hard)",
		"  clip 3: @vid_5e6f7a8b (video, 20s long, 1280×720, 24 fps, with audio) · source 2–17.5s · timeline 12.5–28s · original audio muted",
		`lane 1 "Music" (gain -6 dB):`,
		"  @aud_0aa11bb2 (audio, 60s long) · source 0–30s · timeline 0–30s · fade in 1.5s · fade out 3s · ducked -12 dB over 10–18s of the segment",
		`lane 2 "Voice" (muted):`,
		"  @vid_1a2b3c4d (video, 10s long — its audio) · source 0–10s · timeline 0–10s · detached from clip 1",
	}, "\n")
	if outline != want {
		t.Fatalf("outline =\n%s\nwant\n%s", outline, want)
	}
}

func TestCompositionOutlineCompact(t *testing.T) {
	outline := compositionOutline(compositionReferenceDoc(), true, revisionOutlineRoutingMaxChars)
	want := strings.Join([]string{
		`Title: "Swim — BGM"`,
		"Output: 1280×720 at 30 fps · clips of another shape are padded",
		"Duration: 28s on the timeline",
		"Video — 3 clips (1 still):",
		"Audio — 2 lanes, 2 segments:",
		"  clip 1: @vid_1a2b3c4d (video, 10s) · 0–10s on the timeline → dissolve 1s into clip 2 (the original audio crossfades)",
		"  clip 2: @img_9f8e7d6c (still) · 9–13s on the timeline → wipeleft 0.5s into clip 3 (the original audio cuts hard)",
		"  clip 3: @vid_5e6f7a8b (video, 20s) · 12.5–28s on the timeline",
		`lane 1 "Music" (gain -6 dB): @aud_0aa11bb2 (audio, 60s) · 0–30s on the timeline`,
		`lane 2 "Voice" (muted): @vid_1a2b3c4d (its audio) · 0–10s on the timeline`,
	}, "\n")
	if outline != want {
		t.Fatalf("compact outline =\n%s\nwant\n%s", outline, want)
	}
}

// A document that says less is worded for what it does say: an unnamed edit
// carries the validator's default name, an unset output frame and rate come
// from the first clip, an empty sequence says so, and the fit modes, the
// gains, a hard cut, a source with no id, and a detached link to a clip that
// is not there each read plainly.
func TestCompositionOutlineDefaults(t *testing.T) {
	outline := compositionOutline(CompositionDoc{}, false, revisionOutlineEvidenceMaxChars)
	want := strings.Join([]string{
		`Title: "Untitled composition"`,
		"Output: the first clip's frame size at the first clip's frame rate (else 30) · clips of another shape are padded",
		"Duration: 0s on the timeline",
		"Video — no clips",
		"Audio — no lanes",
	}, "\n")
	if outline != want {
		t.Fatalf("empty outline =\n%s\nwant\n%s", outline, want)
	}

	still := CompositionMediaRef{ArtifactID: "img_still0000001", Kind: "image", Width: 800, Height: 600}
	video := CompositionMediaRef{Kind: "video", DurationSeconds: 12, Width: 640, Height: 480, FPS: 25}
	doc := CompositionDoc{
		Output: CompositionOutput{Width: 1920, Height: 1080, FPS: 24, Fit: compositionFitCrop},
		Video: []CompositionClip{
			{ID: "c1", Ref: still, OutSeconds: 3},
			{ID: "c2", Ref: video, InSeconds: 1, OutSeconds: 11, Audio: CompositionOriginalAudio{GainDb: 3.5}},
			{ID: "c3", Ref: still, OutSeconds: 2},
		},
		AudioLanes: []CompositionLane{{
			ID: "l1", Name: " Voice-over ",
			Segments: []CompositionSegment{{
				ID: "s1", Ref: video, InSeconds: 0, OutSeconds: 5, StartSeconds: 4, GainDb: -2.5, DetachedFromClipID: "c-gone",
			}},
		}, {
			ID: "l2", Name: "Empty",
		}},
	}
	outline = compositionOutline(doc, true, revisionOutlineRoutingMaxChars)
	for _, want := range []string{
		"Output: 1920×1080 at 24 fps · clips of another shape are center-cropped",
		"Video — 3 clips (2 stills):",
		"Audio — 2 lanes, 1 segment:",
		"  clip 1: @img_still000 (still) · 0–3s on the timeline → hard cut into clip 2",
		"  clip 2: (no source) (video, 12s) · 3–13s on the timeline → hard cut into clip 3",
		"  clip 3: @img_still000 (still) · 13–15s on the timeline",
		`lane 1 "Voice-over": (no source) (its audio) · 4–9s on the timeline`,
		`lane 2 "Empty": `,
	} {
		if !strings.Contains(outline, want) {
			t.Fatalf("compact outline misses %q:\n%s", want, outline)
		}
	}
	outline = compositionOutline(doc, false, revisionOutlineEvidenceMaxChars)
	for _, want := range []string{
		"  clip 2: (no source) (video, 12s long, 640×480, 25 fps, silent) · source 1–11s · timeline 3–13s · original audio at 3.5 dB",
		"    → hard cut into clip 3",
		`lane 1 "Voice-over":`,
		"  (no source) (video, 12s long — its audio) · source 0–5s · timeline 4–9s · gain -2.5 dB · detached from clip ?",
		`lane 2 "Empty":`,
	} {
		if !strings.Contains(outline, want) {
			t.Fatalf("full outline misses %q:\n%s", want, outline)
		}
	}
	outline = compositionOutline(CompositionDoc{Output: CompositionOutput{Fit: compositionFitBlur}}, false, revisionOutlineEvidenceMaxChars)
	if !strings.Contains(outline, "are filled with a blurred copy") {
		t.Fatalf("blur fit outline = %q, want the blur wording", outline)
	}
}

// longCompositionReferenceDoc overflows every outline budget many times
// over: a composition's full fifty clips, joined by dissolves, and four
// audio lanes.
func longCompositionReferenceDoc() CompositionDoc {
	doc := CompositionDoc{Name: "Long"}
	for i := 1; i <= compositionMaxClips; i++ {
		doc.Video = append(doc.Video, CompositionClip{
			ID:         fmt.Sprintf("clip-%d", i),
			Ref:        CompositionMediaRef{ArtifactID: fmt.Sprintf("vid_clip%02d0000000", i), Kind: "video", DurationSeconds: 8},
			OutSeconds: 8,
			Transition: &CompositionTransition{Kind: "dissolve", Seconds: 1},
		})
	}
	for i := 1; i <= compositionMaxAudioLanes; i++ {
		doc.AudioLanes = append(doc.AudioLanes, CompositionLane{ID: fmt.Sprintf("lane-%d", i), Name: fmt.Sprintf("Lane %d", i)})
	}
	return doc
}

// The budget is spent on whole items — a clip with its junction, a lane with
// all its segments — and the closing line counts what was left out.
func TestCompositionOutlineBudgetCutsWholeItems(t *testing.T) {
	doc := longCompositionReferenceDoc()
	const budget = 1500
	outline := compositionOutline(doc, false, budget)
	if utf8.RuneCountInString(outline) > budget+3 {
		t.Fatalf("outline is %d runes, want at most %d", utf8.RuneCountInString(outline), budget)
	}
	shownClips := strings.Count(outline, "  clip ")
	shownLanes := strings.Count(outline, "\nlane ")
	if shownClips == 0 || shownClips >= compositionMaxClips || shownLanes != 0 {
		t.Fatalf("outlined %d clips and %d lanes under a %d-char budget, want some clips and no lanes:\n%s", shownClips, shownLanes, budget, outline)
	}
	// Every clip that made it is whole — its line and the junction out of it,
	// which every one but the final clip carries.
	if junctions := strings.Count(outline, "\n    → dissolve 1s into clip "); junctions != shownClips {
		t.Fatalf("outline carries %d junctions for %d shown clips, want one per clip:\n%s", junctions, shownClips, outline)
	}
	if !strings.HasSuffix(outline, fmt.Sprintf("[… %d more item(s) not detailed — the outline was cut to fit; narrow the ask to a clip or a lane.]", compositionMaxClips+compositionMaxAudioLanes-shownClips)) {
		t.Fatalf("outline must count the items it left out:\n%s", outline)
	}

	// A wide enough budget outlines every lane and reports nothing left out.
	wide := compositionOutline(doc, false, 30000)
	if !strings.Contains(wide, "lane 4 \"Lane 4\":") || strings.Contains(wide, "[… ") || len(wide) > 30000 {
		t.Fatalf("a fitting outline must outline its lanes and report nothing left out:\n%s", wide)
	}

	// A document that fits is never marked partial.
	if whole := compositionOutline(compositionReferenceDoc(), false, revisionOutlineEvidenceMaxChars); strings.Contains(whole, "not detailed") {
		t.Fatalf("a fitting outline must not report items left out:\n%s", whole)
	}
}

func TestResolveCompositionReferenceRendersBothNotes(t *testing.T) {
	storage := libraryTestStorage(t)
	validID, _ := compositionReferenceConversationFixture(t, storage)
	req := ChatRequest{
		ConversationID:     "conv_refcomp",
		ReferencedAssetIDs: []string{validID},
		Messages: []ChatMessage{
			{Role: "user", Content: "How long is the still in @" + assetMentionLabel(validID) + "?"},
		},
	}

	if got := editorRoutingNote(req); got != "" {
		t.Fatalf("an unresolved request carries no revision note, got %q", got)
	}
	req.editorReference = resolveEditorReference(storage, "conv_refcomp", req)
	if req.editorReference == nil {
		t.Fatal("a composition mention must resolve to an editor reference")
	}
	routing := editorRoutingNote(req)
	head := "[Referenced composition: @" + assetMentionLabel(validID) + " in the user's message names the saved video composition " + validID + " — a revision saved from the video composer, not a video. Outline as saved:\n"
	if !strings.HasPrefix(routing, head) {
		t.Fatalf("routing note = %q, want it to open with %q", routing, head)
	}
	for _, want := range []string{`Title: "Swim — BGM"`, "clip 2: @img_9f8e7d6c (still) · 9–13s on the timeline"} {
		if !strings.Contains(routing, want) {
			t.Fatalf("routing note misses %q:\n%s", want, routing)
		}
	}
	if strings.Contains(routing, "original audio detached") {
		t.Fatalf("routing note must stay compact:\n%s", routing)
	}
	annotated := messagesWithAttachmentNotes(req.Messages, turnMediaSlots{}, routing)
	if !strings.HasPrefix(annotated[0].Content, "[Referenced composition: ") || !strings.HasSuffix(annotated[0].Content, req.Messages[0].Content) {
		t.Fatalf("annotated message = %q, want the composition note before the user's text", annotated[0].Content)
	}

	// The evidence note is the primary model's trailing message, naming the
	// token, the revision, the outline, and the limits of what it can do.
	evidence := editorEvidenceNote(req)
	for _, want := range []string{
		"[Referenced composition]",
		"@" + assetMentionLabel(validID) + " names the revision " + validID + ` of "Swim — BGM"`,
		"  clip 3: @vid_5e6f7a8b (video, 20s long, 1280×720, 24 fps, with audio) · source 2–17.5s · timeline 12.5–28s · original audio muted",
		`lane 2 "Voice" (muted):`,
		"It does not play anything",
		"You CANNOT change the composition",
	} {
		if !strings.Contains(evidence, want) {
			t.Fatalf("evidence note misses %q:\n%s", want, evidence)
		}
	}
	engine := newHarnessEngine(defaultAppConfig(), nil)
	result, _ := engine.preparedResponseRequest(context.Background(), req, "primary-model", "openrouter", HarnessPreparedTurn{}, nil)
	last := result.Messages[len(result.Messages)-1]
	if last.Role != "user" || last.Content != evidence {
		t.Fatalf("final request's last message = %+v, want the composition evidence note", last)
	}
	plain := req
	plain.editorReference = nil
	result, _ = engine.preparedResponseRequest(context.Background(), plain, "primary-model", "openrouter", HarnessPreparedTurn{}, nil)
	for _, message := range result.Messages {
		if strings.Contains(message.Content, "[Referenced composition]") {
			t.Fatalf("a turn with no composition reference must not carry the note: %q", message.Content)
		}
	}
}

// A composition whose document will not parse still resolves — the file is
// there — and both notes say it could not be read instead of describing it.
func TestCompositionReferenceUnreadableDocument(t *testing.T) {
	storage := libraryTestStorage(t)
	_, corruptID := compositionReferenceConversationFixture(t, storage)
	req := ChatRequest{
		ConversationID:     "conv_refcomp",
		ReferencedAssetIDs: []string{corruptID},
		Messages:           []ChatMessage{{Role: "user", Content: "Summarize @" + corruptID}},
	}
	req.editorReference = resolveEditorReference(storage, "conv_refcomp", req)
	if req.editorReference == nil {
		t.Fatal("a corrupt-but-present composition is a reference, not a dangling id")
	}
	if routing := editorRoutingNote(req); !strings.Contains(routing, "could not read this composition's document") || !strings.Contains(routing, "its timeline cannot be summarized") {
		t.Fatalf("routing note = %q, want the unreadable wording", routing)
	}
	if evidence := editorEvidenceNote(req); !strings.Contains(evidence, "Atelier could NOT read this composition's document") || !strings.Contains(evidence, "you cannot describe its timeline") || strings.Contains(evidence, `Title:`) {
		t.Fatalf("evidence note = %q, want the failure named and no invented outline", evidence)
	}
}

// TestCompositionReferenceRidesTheHarnessRequests runs the real pipeline —
// the composer's own save, then RunChatStream on the same conversation —
// against a stubbed Ollama and reads the provider requests themselves: the
// mention persists on the user turn, the triage request carries the
// "[Referenced composition: …]" note on the latest user message, and the
// final request ends with the evidence note. A turn that mentions no
// composition carries neither.
func TestCompositionReferenceRidesTheHarnessRequests(t *testing.T) {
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
			decision := `{"needsTools":false,"responseMode":"text","toolTask":"","reason":"A question about the composition."}`
			return jsonResponse(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(decision) + `},"done":true,"done_reason":"stop","prompt_eval_count":11,"eval_count":2}`), nil
		}
		return jsonResponse(`{"model":"chat-box-model","message":{"role":"assistant","content":"The still holds for four seconds."},"done":false}` + "\n" +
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

	// The composer's own save puts a revision on the conversation.
	saved, err := app.SaveCompositionEdit(SaveCompositionEditRequest{ConversationID: conversationID, Doc: compositionReferenceDoc()})
	if err != nil {
		t.Fatalf("SaveCompositionEdit returned error: %v", err)
	}
	prompt := "How long is the still in @" + assetMentionLabel(saved.ArtifactID) + "?"
	app.runChatStream(context.Background(), "request-composition", ChatRequest{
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
		asksAboutComposition := false
		for _, message := range calls[i].messages {
			if strings.HasSuffix(message.Content, prompt) {
				asksAboutComposition = true
			}
		}
		switch {
		case asksAboutComposition && calls[i].stream:
			final = &calls[i]
		case asksAboutComposition && !calls[i].stream:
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
	if want := "[Referenced composition: @" + assetMentionLabel(saved.ArtifactID) + " in the user's message names the saved video composition " + saved.ArtifactID; !strings.HasPrefix(triageNote, want) || !strings.Contains(triageNote, "clip 2: @img_9f8e7d6c (still)") {
		t.Fatalf("triage request's latest user message = %q, want the composition routing note before the prompt", triageNote)
	}
	evidence := final.messages[len(final.messages)-1]
	if evidence.Role != "user" || !strings.HasPrefix(evidence.Content, "[Referenced composition]") || !strings.Contains(evidence.Content, `lane 1 "Music" (gain -6 dB):`) || !strings.Contains(evidence.Content, "You CANNOT change the composition") {
		t.Fatalf("final request's last message = %+v, want the composition evidence note", evidence)
	}
	// The unmentioned turn's requests carry neither note. (The needles are the
	// notes' own openings: the triage SYSTEM prompt names the
	// "[Referenced composition: ...]" note in its routing rules, so the bare
	// bracket text is no test.)
	for _, plain := range []*providerCall{plainTriage, plainFinal} {
		for _, message := range plain.messages {
			if strings.Contains(message.Content, "[Referenced composition: @") || strings.Contains(message.Content, "[Referenced composition]\n") {
				t.Fatalf("a turn with no composition mention must not carry a composition note: %q", message.Content)
			}
		}
	}

	// The reference persisted on the user turn, for open_editor's walk and
	// the next turn's history.
	detail, err := getConversation(config.Storage, conversationID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	userTurn := detail.Turns[len(detail.Turns)-2]
	referenced := false
	for _, content := range userTurn.Content {
		if content.Type == "composition" && content.ArtifactID == saved.ArtifactID {
			referenced = true
		}
	}
	if !referenced || userTurn.Role != "user" {
		t.Fatalf("the mentioning user turn = %+v, want the composition reference persisted", userTurn.Content)
	}
}

// A kindless open resolves a mentioned composition the way it resolves a
// mentioned comic: the user turn's own reference is the disambiguator, so
// "open it" opens that revision. An explicit kind walks the record.
func TestNewestEditorArtifactCompositionKind(t *testing.T) {
	storage := libraryTestStorage(t)
	validID, _ := compositionReferenceConversationFixture(t, storage)

	kind, artifactID, err := newestEditorArtifact(storage, "conv_refcomp", "composition")
	if err != nil {
		t.Fatalf("newestEditorArtifact(composition) returned error: %v", err)
	}
	if kind != "composition" || artifactID != validID {
		t.Fatalf("got %s/%s, want composition/%s", kind, artifactID, validID)
	}
	// The fixture's newest turn is a bare user turn: nothing to open.
	if _, _, err := newestEditorArtifact(storage, "conv_refcomp", ""); err == nil {
		t.Fatal("a bare user turn must leave a kindless open with nothing to open")
	}

	writeSearchConversation(t, storage, "2026/12/conv_refcomp",
		searchConversationFixture("conv_refcomp", "Compositions", "2026-12-01T10:00:00Z"),
		searchTurnFixture("turn_000001", "assistant", "2026-12-01T10:00:00Z",
			HistoryContent{Type: "composition", ArtifactID: validID, Path: "artifacts/" + validID + ".json", MimeType: "application/json"},
		),
		searchTurnFixture("turn_000002", "user", "2026-12-01T10:05:00Z",
			HistoryContent{Type: "text", Text: "Open it in the composer"},
			HistoryContent{Type: "composition", ArtifactID: validID, Path: "artifacts/" + validID + ".json", MimeType: "application/json"},
		),
	)
	kind, artifactID, err = newestEditorArtifact(storage, "conv_refcomp", "")
	if err != nil {
		t.Fatalf("kindless open returned error: %v", err)
	}
	if kind != "composition" || artifactID != validID {
		t.Fatalf("kindless got %s/%s, want the mentioned composition %s", kind, artifactID, validID)
	}
}
