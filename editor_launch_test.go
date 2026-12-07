package main

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"atelier/internal/mediasniff/mediasnifftest"
)

// newEditorLaunchTestConfig points the app at a temp HOME the same way the
// harness tests do, so loadReadyConfig reads the written config and every
// persistence path lands under t.TempDir().
func newEditorLaunchTestConfig(t *testing.T) AppConfig {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Tools.Filesystem.Root = filepath.Join(home, "tool-root")
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	if err := os.MkdirAll(config.Tools.Filesystem.Root, 0755); err != nil {
		t.Fatalf("MkdirAll returned error: %v", err)
	}
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}
	return config
}

var (
	// Minimal PNG header bytes — enough for decodeImagePayload's magic sniff.
	editorLaunchPNG = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x01}
	// Minimal MP4 "ftyp" box so isVideoBytes accepts the attachment.
	editorLaunchMP4 = []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42\x00\x00\x00\x00")
)

// launchTurnContent finds the persisted content entry for an artifact id on
// the launch conversation's single user turn.
func launchTurnContent(t *testing.T, config AppConfig, result EditorLaunchResult, artifactID string) HistoryContent {
	t.Helper()
	detail, err := getConversation(config.Storage, result.ConversationID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	if detail.Conversation.Kind != "chat" {
		t.Fatalf("conversation kind = %q, want chat", detail.Conversation.Kind)
	}
	if detail.Conversation.Stats.TurnCount != 1 {
		t.Fatalf("turn count = %d, want 1 (the launch turn only)", detail.Conversation.Stats.TurnCount)
	}
	if len(detail.Turns) != 1 || detail.Turns[0].Role != "user" {
		t.Fatalf("turns = %+v, want a single user turn", detail.Turns)
	}
	for _, content := range detail.Turns[0].Content {
		if content.ArtifactID == artifactID {
			return content
		}
	}
	t.Fatalf("artifact %q missing from the persisted turn", artifactID)
	return HistoryContent{}
}

func TestCreateEditorConversationPersistsLaunchTurn(t *testing.T) {
	config := newEditorLaunchTestConfig(t)
	app := NewApp()
	prompt := "Open this image in image editor"
	result, err := app.CreateEditorConversation(ChatRequest{
		Model: "chat-box-model",
		Messages: []ChatMessage{{
			Role:    "user",
			Content: prompt,
			Images:  []string{"data:image/png;base64," + base64.StdEncoding.EncodeToString(editorLaunchPNG)},
		}},
	})
	if err != nil {
		t.Fatalf("CreateEditorConversation returned error: %v", err)
	}
	if !strings.HasPrefix(result.ConversationID, "conv_") {
		t.Fatalf("conversation id = %q, want conv_ prefix", result.ConversationID)
	}
	if len(result.ImageArtifactIDs) != 1 || !strings.HasPrefix(result.ImageArtifactIDs[0], "img_") {
		t.Fatalf("image artifact ids = %v, want one img_ id", result.ImageArtifactIDs)
	}
	if len(result.VideoArtifactIDs) != 0 {
		t.Fatalf("video artifact ids = %v, want none", result.VideoArtifactIDs)
	}

	detail, err := getConversation(config.Storage, result.ConversationID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	if detail.Conversation.Title != prompt {
		t.Fatalf("conversation title = %q, want %q", detail.Conversation.Title, prompt)
	}
	if detail.Conversation.Workspace != config.Tools.Filesystem.Root {
		t.Fatalf("workspace = %q, want %q", detail.Conversation.Workspace, config.Tools.Filesystem.Root)
	}

	content := launchTurnContent(t, config, result, result.ImageArtifactIDs[0])
	if content.Type != "image" || !strings.HasPrefix(content.Path, "artifacts/") {
		t.Fatalf("artifact entry = %+v, want an image under artifacts/", content)
	}
	conversationPath, err := findConversationPath(config.Storage, result.ConversationID)
	if err != nil {
		t.Fatalf("findConversationPath returned error: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(conversationPath), filepath.FromSlash(content.Path)))
	if err != nil {
		t.Fatalf("read persisted artifact returned error: %v", err)
	}
	if string(data) != string(editorLaunchPNG) {
		t.Fatalf("persisted artifact bytes differ from the attachment")
	}
}

func TestCreateEditorConversationVideoLaunch(t *testing.T) {
	config := newEditorLaunchTestConfig(t)
	app := NewApp()
	result, err := app.CreateEditorConversation(ChatRequest{
		Messages: []ChatMessage{{
			Role:    "user",
			Content: "Open in video editor",
			Videos:  []string{"data:video/mp4;base64," + base64.StdEncoding.EncodeToString(editorLaunchMP4)},
		}},
	})
	if err != nil {
		t.Fatalf("CreateEditorConversation returned error: %v", err)
	}
	if len(result.VideoArtifactIDs) != 1 || !strings.HasPrefix(result.VideoArtifactIDs[0], "vid_") {
		t.Fatalf("video artifact ids = %v, want one vid_ id", result.VideoArtifactIDs)
	}
	if len(result.ImageArtifactIDs) != 0 {
		t.Fatalf("image artifact ids = %v, want none", result.ImageArtifactIDs)
	}
	content := launchTurnContent(t, config, result, result.VideoArtifactIDs[0])
	conversationPath, err := findConversationPath(config.Storage, result.ConversationID)
	if err != nil {
		t.Fatalf("findConversationPath returned error: %v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(conversationPath), filepath.FromSlash(content.Path))); err != nil {
		t.Fatalf("persisted video artifact missing: %v", err)
	}
}

func TestCreateEditorConversationSubtitleLaunch(t *testing.T) {
	config := newEditorLaunchTestConfig(t)
	app := NewApp()
	prompt := "Open this in the subtitle editor"
	subtitleVTT := "WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nHello\n"
	result, err := app.CreateEditorConversation(ChatRequest{
		Model: "chat-box-model",
		Messages: []ChatMessage{{
			Role:      "user",
			Content:   prompt,
			Subtitles: []string{"data:text/vtt;base64," + base64.StdEncoding.EncodeToString([]byte(subtitleVTT))},
		}},
	})
	if err != nil {
		t.Fatalf("CreateEditorConversation returned error: %v", err)
	}
	if len(result.SubtitleArtifactIDs) != 1 || !strings.HasPrefix(result.SubtitleArtifactIDs[0], "trc_") {
		t.Fatalf("subtitle artifact ids = %v, want one trc_ id", result.SubtitleArtifactIDs)
	}

	// The persisted entry is a transcript artifact with the content-sniffed
	// extension, and the byte content round-trips.
	content := launchTurnContent(t, config, result, result.SubtitleArtifactIDs[0])
	if content.Type != "transcript" || !strings.HasSuffix(content.Path, ".vtt") {
		t.Fatalf("artifact entry = %+v, want a .vtt transcript under artifacts/", content)
	}
	conversationPath, err := findConversationPath(config.Storage, result.ConversationID)
	if err != nil {
		t.Fatalf("findConversationPath returned error: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(conversationPath), filepath.FromSlash(content.Path)))
	if err != nil {
		t.Fatalf("read persisted artifact returned error: %v", err)
	}
	if string(data) != subtitleVTT {
		t.Fatalf("persisted subtitle bytes differ from the attachment")
	}
}

func TestCreateEditorConversationRequiresAttachment(t *testing.T) {
	config := newEditorLaunchTestConfig(t)
	app := NewApp()
	_, err := app.CreateEditorConversation(ChatRequest{
		Messages: []ChatMessage{{Role: "user", Content: "Open this image in image editor"}},
	})
	if err == nil {
		t.Fatalf("CreateEditorConversation without an attachment returned no error")
	}
	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations returned error: %v", err)
	}
	if len(conversations) != 0 {
		t.Fatalf("a refused launch persisted %d conversations, want 0", len(conversations))
	}
}

func TestCreateEditorConversationRefusesUnknownProject(t *testing.T) {
	config := newEditorLaunchTestConfig(t)
	app := NewApp()
	_, err := app.CreateEditorConversation(ChatRequest{
		ProjectID: "proj_missing",
		Messages: []ChatMessage{{
			Role:    "user",
			Content: "Open this image in image editor",
			Images:  []string{"data:image/png;base64," + base64.StdEncoding.EncodeToString(editorLaunchPNG)},
		}},
	})
	if err == nil {
		t.Fatalf("CreateEditorConversation with an unknown project returned no error")
	}
	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations returned error: %v", err)
	}
	if len(conversations) != 0 {
		t.Fatalf("a failed project validation persisted %d conversations, want 0", len(conversations))
	}
}

func TestCreateEditorConversationPinsModelOverrides(t *testing.T) {
	config := newEditorLaunchTestConfig(t)
	app := NewApp()
	result, err := app.CreateEditorConversation(ChatRequest{
		Model: "chat-box-model",
		ModelOverrides: &ConversationModelOverrides{
			PrimaryModel: "pinned-primary",
			ImageModel:   "pinned-image",
		},
		Messages: []ChatMessage{{
			Role:    "user",
			Content: "Open this image in image editor",
			Images:  []string{"data:image/png;base64," + base64.StdEncoding.EncodeToString(editorLaunchPNG)},
		}},
	})
	if err != nil {
		t.Fatalf("CreateEditorConversation returned error: %v", err)
	}
	detail, err := getConversation(config.Storage, result.ConversationID)
	if err != nil {
		t.Fatalf("getConversation returned error: %v", err)
	}
	if detail.Conversation.ModelOverrides == nil {
		t.Fatalf("model overrides not pinned onto the record")
	}
	if detail.Conversation.ModelOverrides.PrimaryModel != "pinned-primary" || detail.Conversation.ModelOverrides.ImageModel != "pinned-image" {
		t.Fatalf("model overrides = %+v, want the pinned selections", detail.Conversation.ModelOverrides)
	}
}

// openEditorLaunchConversation persists a one-image launch conversation and
// returns the tool execution context pointed at it, with the OpenEditor hook
// recording every fired (kind, conversationID, artifactID, seeds…) call.
func openEditorLaunchConversation(t *testing.T, config AppConfig, app *App) (HarnessToolExecutionContext, EditorLaunchResult, *[][]string) {
	t.Helper()
	result, err := app.CreateEditorConversation(ChatRequest{
		Model: "chat-box-model",
		Messages: []ChatMessage{{
			Role:    "user",
			Content: "Open this image in image editor",
			Images:  []string{"data:image/png;base64," + base64.StdEncoding.EncodeToString(editorLaunchPNG)},
		}},
	})
	if err != nil {
		t.Fatalf("CreateEditorConversation returned error: %v", err)
	}
	tools := newHarnessToolExecutionContext(config)
	tools.Storage = config.Storage
	tools.ConversationID = result.ConversationID
	fired := &[][]string{}
	tools.OpenEditor = func(kind, conversationID, artifactID string, seedArtifactIDs []string) error {
		*fired = append(*fired, append([]string{kind, conversationID, artifactID}, seedArtifactIDs...))
		return nil
	}
	return tools, result, fired
}

func openEditorDefinition(t *testing.T, config AppConfig) HarnessToolDefinition {
	t.Helper()
	definition, ok := defaultHarnessToolRegistry(context.Background(), config, nil).Get("open_editor")
	if !ok {
		t.Fatalf("open_editor missing from the default tool registry")
	}
	return definition
}

func TestOpenEditorToolResolvesAndEmits(t *testing.T) {
	config := newEditorLaunchTestConfig(t)
	app := NewApp()
	tools, result, fired := openEditorLaunchConversation(t, config, app)
	definition := openEditorDefinition(t, config)

	output, summary, err := definition.Execute(t.Context(), tools, HarnessToolCall{Name: "open_editor", Mode: "image"})
	if err != nil {
		t.Fatalf("open_editor returned error: %v", err)
	}
	typed, ok := output.(ToolOpenEditorResult)
	if !ok {
		t.Fatalf("open_editor output type = %T, want ToolOpenEditorResult", output)
	}
	if typed.Kind != "image" || typed.ConversationID != result.ConversationID || typed.ArtifactID != result.ImageArtifactIDs[0] {
		t.Fatalf("open_editor result = %+v, want the persisted image artifact", typed)
	}
	if len(*fired) != 1 || (*fired)[0][0] != "image" || (*fired)[0][1] != result.ConversationID || (*fired)[0][2] != result.ImageArtifactIDs[0] {
		t.Fatalf("launch hook fired %v, want one image launch for %s", *fired, result.ImageArtifactIDs[0])
	}
	if !strings.Contains(summary, result.ImageArtifactIDs[0]) || !strings.Contains(summary, "nothing was generated") {
		t.Fatalf("summary = %q, want the artifact id and the opened-as-is caveat", summary)
	}

	// An empty mode resolves the conversation's newest visual — the same image.
	if _, _, err := definition.Execute(t.Context(), tools, HarnessToolCall{Name: "open_editor"}); err != nil {
		t.Fatalf("open_editor with no mode returned error: %v", err)
	}
	if len(*fired) != 2 || (*fired)[1][0] != "image" {
		t.Fatalf("launch hook fired %v, want an image launch for the modeless call", *fired)
	}
}

// TestOpenEditorCompositionSeeds pins the seeded-only contract: mode
// "composition" opens the workspace with this turn's video, images (as
// stills), and audio in the kinds-then-attachment order, the artifact id
// stays empty, and a turn without video, image, or audio opens unseeded
// rather than failing.
func TestOpenEditorCompositionSeeds(t *testing.T) {
	config := newEditorLaunchTestConfig(t)
	app := NewApp()
	result, err := app.CreateEditorConversation(ChatRequest{
		Model: "chat-box-model",
		Messages: []ChatMessage{{
			Role:    "user",
			Content: "Open the video composer for these",
			Videos:  []string{"data:video/mp4;base64," + base64.StdEncoding.EncodeToString(compositionMP4Fixture(8, 1280, 720, true))},
			Audios:  []string{"data:audio/wav;base64," + base64.StdEncoding.EncodeToString(mediasnifftest.WAV(8000))},
			Images:  []string{"data:image/png;base64," + base64.StdEncoding.EncodeToString(editorLaunchPNG)},
		}},
	})
	if err != nil {
		t.Fatalf("CreateEditorConversation returned error: %v", err)
	}
	tools := newHarnessToolExecutionContext(config)
	tools.Storage = config.Storage
	tools.ConversationID = result.ConversationID
	fired := &[][]string{}
	tools.OpenEditor = func(kind, conversationID, artifactID string, seedArtifactIDs []string) error {
		*fired = append(*fired, append([]string{kind, conversationID, artifactID}, seedArtifactIDs...))
		return nil
	}
	definition := openEditorDefinition(t, config)
	if problems := definition.Validate("plan.tools[0].", HarnessToolCall{Name: "open_editor", Mode: "composition"}); problems != nil {
		t.Fatalf("mode composition must validate, got %v", problems)
	}

	output, summary, err := definition.Execute(t.Context(), tools, HarnessToolCall{Name: "open_editor", Mode: "composition"})
	if err != nil {
		t.Fatalf("open_editor composition returned error: %v", err)
	}
	typed, ok := output.(ToolOpenEditorResult)
	if !ok || typed.Kind != "composition" || typed.ArtifactID != "" || typed.ConversationID != result.ConversationID {
		t.Fatalf("composition result = %+v", typed)
	}
	// The video, the image (a still on the same lane), then the audio — the
	// kinds in that order, each kind in attachment order.
	wantSeeds := []string{result.VideoArtifactIDs[0], result.ImageArtifactIDs[0], result.AudioArtifactIDs[0]}
	if len(*fired) != 1 || (*fired)[0][0] != "composition" || (*fired)[0][2] != "" {
		t.Fatalf("launch hook fired %v, want a composition launch with no artifact", *fired)
	}
	gotSeeds := (*fired)[0][3:]
	if strings.Join(gotSeeds, ",") != strings.Join(wantSeeds, ",") {
		t.Fatalf("seeds = %v, want %v", gotSeeds, wantSeeds)
	}
	if !strings.Contains(summary, "seeded with 3") || !strings.Contains(summary, "stills") || !strings.Contains(summary, "unsaved draft") {
		t.Fatalf("summary = %q, want the seeding count, the stills note, and the draft caveat", summary)
	}

	// An image alone seeds the composer with that still.
	imageOnly, imageResult, imageFired := openEditorLaunchConversation(t, config, app)
	if _, _, err := definition.Execute(t.Context(), imageOnly, HarnessToolCall{Name: "open_editor", Mode: "composition"}); err != nil {
		t.Fatalf("open_editor composition (image only) returned error: %v", err)
	}
	if len(*imageFired) != 1 || strings.Join((*imageFired)[0][3:], ",") != imageResult.ImageArtifactIDs[0] {
		t.Fatalf("image-only launch = %v, want the image seeded", *imageFired)
	}

	// A turn with no video, image, or audio — a subtitle file alone — opens
	// the composer unseeded.
	subtitleOnly, err := app.CreateEditorConversation(ChatRequest{
		Model: "chat-box-model",
		Messages: []ChatMessage{{
			Role:      "user",
			Content:   "Open the video composer",
			Subtitles: []string{"data:text/vtt;base64," + base64.StdEncoding.EncodeToString([]byte("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nHello\n"))},
		}},
	})
	if err != nil {
		t.Fatalf("CreateEditorConversation (subtitle only) returned error: %v", err)
	}
	unseededTools := newHarnessToolExecutionContext(config)
	unseededTools.Storage = config.Storage
	unseededTools.ConversationID = subtitleOnly.ConversationID
	unseededFired := &[][]string{}
	unseededTools.OpenEditor = func(kind, conversationID, artifactID string, seedArtifactIDs []string) error {
		*unseededFired = append(*unseededFired, append([]string{kind, conversationID, artifactID}, seedArtifactIDs...))
		return nil
	}
	_, unseededSummary, err := definition.Execute(t.Context(), unseededTools, HarnessToolCall{Name: "open_editor", Mode: "composition"})
	if err != nil {
		t.Fatalf("open_editor composition (unseeded) returned error: %v", err)
	}
	if len(*unseededFired) != 1 || len((*unseededFired)[0]) != 3 {
		t.Fatalf("unseeded launch = %v, want no seeds", *unseededFired)
	}
	if !strings.Contains(unseededSummary, "unseeded") {
		t.Fatalf("unseeded summary = %q", unseededSummary)
	}
}

func TestOpenEditorToolErrorsWithoutAMatchingAsset(t *testing.T) {
	config := newEditorLaunchTestConfig(t)
	app := NewApp()
	tools, _, fired := openEditorLaunchConversation(t, config, app)
	definition := openEditorDefinition(t, config)

	_, _, err := definition.Execute(t.Context(), tools, HarnessToolCall{Name: "open_editor", Mode: "video"})
	if err == nil || !strings.Contains(err.Error(), "no video") {
		t.Fatalf("open_editor with mode video returned (%v), want a no-video error", err)
	}
	if len(*fired) != 0 {
		t.Fatalf("launch hook fired %v for a failed resolution, want none", *fired)
	}
}

func TestOpenEditorToolRequiresConversationAndHook(t *testing.T) {
	config := newEditorLaunchTestConfig(t)
	definition := openEditorDefinition(t, config)

	tools := newHarnessToolExecutionContext(config)
	if _, _, err := definition.Execute(t.Context(), tools, HarnessToolCall{Name: "open_editor", Mode: "image"}); err == nil || !strings.Contains(err.Error(), "no conversation") {
		t.Fatalf("open_editor without a conversation returned (%v), want a conversation error", err)
	}

	tools.Storage = config.Storage
	tools.ConversationID = "conv_missing"
	if _, _, err := definition.Execute(t.Context(), tools, HarnessToolCall{Name: "open_editor", Mode: "image"}); err == nil {
		t.Fatalf("open_editor on a missing conversation returned no error")
	}

	tools.OpenEditor = func(kind, conversationID, artifactID string, seedArtifactIDs []string) error {
		return errors.New("delivery failed")
	}
	app := NewApp()
	result, err := app.CreateEditorConversation(ChatRequest{
		Model: "chat-box-model",
		Messages: []ChatMessage{{
			Role:    "user",
			Content: "Open this image in image editor",
			Images:  []string{"data:image/png;base64," + base64.StdEncoding.EncodeToString(editorLaunchPNG)},
		}},
	})
	if err != nil {
		t.Fatalf("CreateEditorConversation returned error: %v", err)
	}
	tools.ConversationID = result.ConversationID
	if _, _, err := definition.Execute(t.Context(), tools, HarnessToolCall{Name: "open_editor", Mode: "image"}); err == nil || !strings.Contains(err.Error(), "delivery failed") {
		t.Fatalf("open_editor with a failing hook returned (%v), want the hook's error", err)
	}
}

func TestOpenEditorToolValidatesMode(t *testing.T) {
	config := newEditorLaunchTestConfig(t)
	definition := openEditorDefinition(t, config)
	if errs := definition.Validate("toolCalls[0]", HarnessToolCall{Name: "open_editor", Mode: "sheet"}); len(errs) == 0 {
		t.Fatalf("Validate accepted mode \"sheet\"")
	}
	for _, mode := range []string{"", "image", "video", "audio", "subtitle", "markdown"} {
		if errs := definition.Validate("toolCalls[0]", HarnessToolCall{Name: "open_editor", Mode: mode}); len(errs) != 0 {
			t.Fatalf("Validate rejected mode %q: %v", mode, errs)
		}
	}
	if definition.RequiresPermission() {
		t.Fatalf("open_editor must stay read-only (no permission gate)")
	}
}

// TestOpenEditorGatewayDeliveryFailsWithoutUI pins the fail-verbose delivery:
// the gateway's hook reports the undeliverable event instead of letting tool
// evidence claim an editor no UI ever showed (a.ctx is nil in tests).
func TestOpenEditorGatewayDeliveryFailsWithoutUI(t *testing.T) {
	config := newEditorLaunchTestConfig(t)
	app := NewApp()
	tools, result, _ := openEditorLaunchConversation(t, config, app)
	_ = tools
	gateway := newToolGateway(app, config, defaultHarnessToolRegistry(context.Background(), config, nil))
	gateway.tools.Storage = config.Storage
	gateway.tools.ConversationID = result.ConversationID
	outcome := gateway.Execute(t.Context(), ToolExecutionRequest{Name: "open_editor", Call: HarnessToolCall{Name: "open_editor", Mode: "image"}, ConversationID: result.ConversationID})
	if outcome.Status != "failed" || !strings.Contains(outcome.Error, "could not be delivered") {
		t.Fatalf("gateway open_editor outcome = %+v, want a delivery failure", outcome)
	}
}

// comicOpenFixture writes a conversation whose assistant turn saved two comics
// (Issue A, then Issue B) and one image, then a user turn built by
// userContents from the two comic entries — the record state while an open
// ask's tools run. A nil userContents leaves the assistant turn newest.
func comicOpenFixture(t *testing.T, config AppConfig, conversationID string, userContents func(comicA, comicB HistoryContent) []HistoryContent) (HistoryContent, HistoryContent) {
	t.Helper()
	artifacts := filepath.Join(config.Storage.History, "conversations", "2026/12", conversationID, "artifacts")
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
	if err := os.WriteFile(filepath.Join(artifacts, "img_att.png"), comicPNG(t), 0644); err != nil {
		t.Fatalf("write img_att: %v", err)
	}
	turns := []HistoryTurn{searchTurnFixture("turn_000001", "assistant", "2026-12-01T10:00:00Z",
		HistoryContent{Type: "text", Text: "Saved comic “Issue B”"},
		comicA,
		comicB,
		HistoryContent{Type: "image", ArtifactID: "img_att", Path: "artifacts/img_att.png", MimeType: "image/png"},
	)}
	if userContents != nil {
		turns = append(turns, searchTurnFixture("turn_000002", "user", "2026-12-01T10:05:00Z", userContents(comicA, comicB)...))
	}
	writeSearchConversation(t, config.Storage, "2026/12/"+conversationID,
		searchConversationFixture(conversationID, "Comic open", "2026-12-01T10:00:00Z"),
		turns...,
	)
	return comicA, comicB
}

// openRevisionTools is the execution context an open ask runs with, and a
// recorder of every launch the hook delivers: [kind, conversation, artifact,
// seeds...].
func openRevisionTools(t *testing.T, config AppConfig, conversationID string) (HarnessToolExecutionContext, *[][]string) {
	t.Helper()
	tools := newHarnessToolExecutionContext(config)
	tools.Storage = config.Storage
	tools.ConversationID = conversationID
	fired := &[][]string{}
	tools.OpenEditor = func(kind, conversationID, artifactID string, seedArtifactIDs []string) error {
		*fired = append(*fired, append([]string{kind, conversationID, artifactID}, seedArtifactIDs...))
		return nil
	}
	return tools, fired
}

// TestOpenEditorComicOpensMentionedRevision pins the @-mention contract: a
// turn that references a saved comic opens THAT revision in the comic editor
// — the mention is the point — never a new draft seeded from the images.
func TestOpenEditorComicOpensMentionedRevision(t *testing.T) {
	config := newEditorLaunchTestConfig(t)
	_, comicB := comicOpenFixture(t, config, "conv_comic_open", func(_, comicB HistoryContent) []HistoryContent {
		return []HistoryContent{
			{Type: "text", Text: "Open @" + assetMentionLabel(comicB.ArtifactID) + " in the comic editor"},
			// The mention persists as a reference to the existing artifact.
			comicB,
		}
	})
	definition := openEditorDefinition(t, config)
	if problems := definition.Validate("plan.tools[0].", HarnessToolCall{Name: "open_editor", Mode: "comic"}); problems != nil {
		t.Fatalf("mode comic must validate, got %v", problems)
	}

	tools, fired := openRevisionTools(t, config, "conv_comic_open")
	output, summary, err := definition.Execute(t.Context(), tools, HarnessToolCall{Name: "open_editor", Mode: "comic"})
	if err != nil {
		t.Fatalf("open_editor comic returned error: %v", err)
	}
	typed, ok := output.(ToolOpenEditorResult)
	if !ok || typed.Kind != "comic" || typed.ArtifactID != comicB.ArtifactID || typed.ConversationID != "conv_comic_open" {
		t.Fatalf("comic result = %+v, want the mentioned revision", typed)
	}
	if len(*fired) != 1 || (*fired)[0][0] != "comic" || (*fired)[0][2] != comicB.ArtifactID || len((*fired)[0]) != 3 {
		t.Fatalf("launch hook fired %v, want one comic launch on %s with no seeds", *fired, comicB.ArtifactID)
	}
	if !strings.Contains(summary, comicB.ArtifactID) || !strings.Contains(summary, "saved revision") || !strings.Contains(summary, "nothing was generated or modified") {
		t.Fatalf("summary = %q, want the revision id, the not-a-new-draft note, and the opened-as-is caveat", summary)
	}

	// A kindless call rides the same rule: the user turn's own reference is
	// the disambiguator, so "open it" resolves the mentioned comic.
	if _, _, err := definition.Execute(t.Context(), tools, HarnessToolCall{Name: "open_editor"}); err != nil {
		t.Fatalf("modeless open returned error: %v", err)
	}
	if len(*fired) != 2 || (*fired)[1][0] != "comic" || (*fired)[1][2] != comicB.ArtifactID {
		t.Fatalf("modeless launch = %v, want the mentioned comic revision", *fired)
	}
}

// A turn that references no saved comic keeps the seeded-only contract: the
// editor opens a draft seeded with the turn's images.
func TestOpenEditorComicSeedsWithoutAMention(t *testing.T) {
	config := newEditorLaunchTestConfig(t)
	comicOpenFixture(t, config, "conv_comic_seed", func(_, _ HistoryContent) []HistoryContent {
		return []HistoryContent{
			{Type: "text", Text: "Open the comic editor for these"},
			{Type: "image", ArtifactID: "img_turn", Path: "artifacts/img_turn.png", MimeType: "image/png"},
		}
	})
	if err := os.WriteFile(filepath.Join(config.Storage.History, "conversations", "2026/12", "conv_comic_seed", "artifacts", "img_turn.png"), comicPNG(t), 0644); err != nil {
		t.Fatalf("write img_turn: %v", err)
	}
	definition := openEditorDefinition(t, config)
	tools, fired := openRevisionTools(t, config, "conv_comic_seed")
	output, summary, err := definition.Execute(t.Context(), tools, HarnessToolCall{Name: "open_editor", Mode: "comic"})
	if err != nil {
		t.Fatalf("open_editor comic returned error: %v", err)
	}
	if typed := output.(ToolOpenEditorResult); typed.ArtifactID != "" {
		t.Fatalf("an unmentioned comic must open a seeded draft, got revision %q", typed.ArtifactID)
	}
	// This turn's image leads the tray, then the conversation's older art.
	if len(*fired) != 1 || (*fired)[0][2] != "" || strings.Join((*fired)[0][3:], ",") != "img_turn,img_att" {
		t.Fatalf("launch hook fired %v, want a seed-only launch carrying this turn's image then the older art", *fired)
	}
	if !strings.Contains(summary, "seeded with 2") || !strings.Contains(summary, "unplaced tray") {
		t.Fatalf("summary = %q, want the seeding wording", summary)
	}
}

func TestMentionedEditorRevision(t *testing.T) {
	config := newEditorLaunchTestConfig(t)

	// Two mentions resolve to the LAST — the most recently referenced.
	_, lastMentioned := comicOpenFixture(t, config, "conv_comic_two", func(comicA, comicB HistoryContent) []HistoryContent {
		return []HistoryContent{{Type: "text", Text: "Open either"}, comicA, comicB}
	})
	if got, err := mentionedEditorRevision(config.Storage, "conv_comic_two", "comic"); err != nil || got != lastMentioned.ArtifactID {
		t.Fatalf("mentionedEditorRevision = %q, %v, want the last mention %q", got, err, lastMentioned.ArtifactID)
	}

	// An entry whose file is gone on disk skips, so the live mention before
	// it is the one that names the book.
	liveA, _ := comicOpenFixture(t, config, "conv_comic_skips_missing", func(comicA, comicB HistoryContent) []HistoryContent {
		return []HistoryContent{
			{Type: "text", Text: "Open it"},
			comicA,
			{Type: "comic", ArtifactID: "cbc_gone", Path: "artifacts/cbc_gone.json", MimeType: "application/json"},
		}
	})
	if got, err := mentionedEditorRevision(config.Storage, "conv_comic_skips_missing", "comic"); err != nil || got != liveA.ArtifactID {
		t.Fatalf("mentionedEditorRevision = %q, %v, want the live mention %q before the missing one", got, err, liveA.ArtifactID)
	}

	// A user turn with no revision, and a conversation whose newest turn is
	// the assistant's, mention nothing.
	comicOpenFixture(t, config, "conv_comic_unmentioned", func(_, _ HistoryContent) []HistoryContent {
		return []HistoryContent{{Type: "text", Text: "Open the comic editor"}}
	})
	comicOpenFixture(t, config, "conv_comic_assistant_newest", nil)
	for _, conversationID := range []string{"conv_comic_unmentioned", "conv_comic_assistant_newest"} {
		for _, kind := range []string{"comic", "composition"} {
			if got, err := mentionedEditorRevision(config.Storage, conversationID, kind); err != nil || got != "" {
				t.Fatalf("mentionedEditorRevision(%s, %s) = %q, %v, want none", conversationID, kind, got, err)
			}
		}
	}

	// The kind is part of the lookup: a turn mentioning a comic and a
	// composition names each by its own kind.
	artifacts := filepath.Join(config.Storage.History, "conversations", "2026/12", "conv_mixed", "artifacts")
	if err := os.MkdirAll(artifacts, 0755); err != nil {
		t.Fatalf("MkdirAll artifacts: %v", err)
	}
	comic, err := writeComicArtifact(artifacts, comicReferenceDoc())
	if err != nil {
		t.Fatalf("writeComicArtifact: %v", err)
	}
	composition, err := writeCompositionArtifact(artifacts, compositionReferenceDoc())
	if err != nil {
		t.Fatalf("writeCompositionArtifact: %v", err)
	}
	writeSearchConversation(t, config.Storage, "2026/12/conv_mixed",
		searchConversationFixture("conv_mixed", "Mixed", "2026-12-01T10:00:00Z"),
		searchTurnFixture("turn_000001", "assistant", "2026-12-01T10:00:00Z", comic, composition),
		searchTurnFixture("turn_000002", "user", "2026-12-01T10:05:00Z",
			HistoryContent{Type: "text", Text: "Open both"},
			comic,
			composition,
		),
	)
	for _, tc := range []struct {
		kind       string
		artifactID string
	}{{"comic", comic.ArtifactID}, {"composition", composition.ArtifactID}} {
		if got, err := mentionedEditorRevision(config.Storage, "conv_mixed", tc.kind); err != nil || got != tc.artifactID {
			t.Fatalf("mentionedEditorRevision(conv_mixed, %s) = %q, %v, want the %s mention %q", tc.kind, got, err, tc.kind, tc.artifactID)
		}
	}
}

// compositionOpenFixture writes a conversation whose assistant turn saved two
// compositions ("Swim — BGM", then "Swim — BGM, v2") and a video, then a user
// turn built by userContents from the two composition entries — the record
// state while an open ask's tools run. A nil userContents leaves the
// assistant turn newest.
func compositionOpenFixture(t *testing.T, config AppConfig, conversationID string, userContents func(editA, editB HistoryContent) []HistoryContent) (HistoryContent, HistoryContent) {
	t.Helper()
	artifacts := filepath.Join(config.Storage.History, "conversations", "2026/12", conversationID, "artifacts")
	if err := os.MkdirAll(artifacts, 0755); err != nil {
		t.Fatalf("MkdirAll artifacts: %v", err)
	}
	secondDoc := compositionReferenceDoc()
	secondDoc.Name = "Swim — BGM, v2"
	editA, err := writeCompositionArtifact(artifacts, compositionReferenceDoc())
	if err != nil {
		t.Fatalf("writeCompositionArtifact (A): %v", err)
	}
	editB, err := writeCompositionArtifact(artifacts, secondDoc)
	if err != nil {
		t.Fatalf("writeCompositionArtifact (B): %v", err)
	}
	turns := []HistoryTurn{searchTurnFixture("turn_000001", "assistant", "2026-12-01T10:00:00Z",
		HistoryContent{Type: "text", Text: "Saved composition “Swim — BGM, v2”"},
		editA,
		editB,
		HistoryContent{Type: "video", ArtifactID: "vid_old", Path: "artifacts/vid_old.mp4", MimeType: "video/mp4"},
	)}
	if userContents != nil {
		turns = append(turns, searchTurnFixture("turn_000002", "user", "2026-12-01T10:05:00Z", userContents(editA, editB)...))
	}
	writeSearchConversation(t, config.Storage, "2026/12/"+conversationID,
		searchConversationFixture(conversationID, "Composition open", "2026-12-01T10:00:00Z"),
		turns...,
	)
	return editA, editB
}

// TestOpenEditorCompositionOpensMentionedRevision pins the @-mention contract
// for the composer: a turn that references a saved composition opens THAT
// revision — the mention is the point — never a new draft, even when the turn
// carries media a draft could be seeded with.
func TestOpenEditorCompositionOpensMentionedRevision(t *testing.T) {
	config := newEditorLaunchTestConfig(t)
	_, editB := compositionOpenFixture(t, config, "conv_comp_open", func(_, editB HistoryContent) []HistoryContent {
		return []HistoryContent{
			{Type: "text", Text: "Open @" + assetMentionLabel(editB.ArtifactID) + " in the composer"},
			// Media the composer would seed a draft with: the mention wins.
			{Type: "video", ArtifactID: "vid_turn", Path: "artifacts/vid_turn.mp4", MimeType: "video/mp4"},
			// The mention persists as a reference to the existing artifact.
			editB,
		}
	})
	definition := openEditorDefinition(t, config)
	if problems := definition.Validate("plan.tools[0].", HarnessToolCall{Name: "open_editor", Mode: "composition"}); problems != nil {
		t.Fatalf("mode composition must validate, got %v", problems)
	}

	tools, fired := openRevisionTools(t, config, "conv_comp_open")
	output, summary, err := definition.Execute(t.Context(), tools, HarnessToolCall{Name: "open_editor", Mode: "composition"})
	if err != nil {
		t.Fatalf("open_editor composition returned error: %v", err)
	}
	typed, ok := output.(ToolOpenEditorResult)
	if !ok || typed.Kind != "composition" || typed.ArtifactID != editB.ArtifactID || typed.ConversationID != "conv_comp_open" {
		t.Fatalf("composition result = %+v, want the mentioned revision", typed)
	}
	if len(*fired) != 1 || (*fired)[0][0] != "composition" || (*fired)[0][2] != editB.ArtifactID || len((*fired)[0]) != 3 {
		t.Fatalf("launch hook fired %v, want one composition launch on %s with no seeds", *fired, editB.ArtifactID)
	}
	for _, want := range []string{editB.ArtifactID, "saved revision itself, not a new draft", "nothing was arranged, rendered, or modified"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("summary = %q, want %q", summary, want)
		}
	}
	// Beside other media a kindless open cannot choose, as for every kind.
	if _, _, err := definition.Execute(t.Context(), tools, HarnessToolCall{Name: "open_editor"}); err == nil || !strings.Contains(err.Error(), "several editor kinds") {
		t.Fatalf("modeless open over media and a mention = %v, want the several-kinds refusal", err)
	}

	// A kindless call rides the same rule when the mention is the turn's
	// only artifact: the user turn's own reference is the disambiguator, so
	// "open it" resolves the mentioned composition.
	_, kindless := compositionOpenFixture(t, config, "conv_comp_kindless", func(_, editB HistoryContent) []HistoryContent {
		return []HistoryContent{{Type: "text", Text: "Open it in the composer"}, editB}
	})
	tools, fired = openRevisionTools(t, config, "conv_comp_kindless")
	if _, _, err := definition.Execute(t.Context(), tools, HarnessToolCall{Name: "open_editor"}); err != nil {
		t.Fatalf("modeless open returned error: %v", err)
	}
	if len(*fired) != 1 || (*fired)[0][0] != "composition" || (*fired)[0][2] != kindless.ArtifactID {
		t.Fatalf("modeless launch = %v, want the mentioned composition revision", *fired)
	}
}
