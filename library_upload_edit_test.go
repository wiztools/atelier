package main

// Tests for Model A direct editing of uploaded library assets (ast_* records):
// resolving uploads from an active chat or detached on a brand-new chat,
// creating child edit sessions under an active chat or a newly-born host chat
// (birthEditHostConversation), saving subtitle/markdown uploads via
// openEditorSaveTarget, adoption, and zero-orphan rollback on refusals.

import (
	"context"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"atelier/internal/mediasniff/mediasnifftest"
)

func installFakeMediaCLIs(t *testing.T, config *AppConfig) {
	t.Helper()
	withRealLocalLookup(t)
	bin := t.TempDir()
	ffmpegScript := `#!/bin/sh
out=""
render=0
for arg in "$@"; do
  out="$arg"
  if [ "$arg" = "-progress" ]; then render=1; fi
done
if [ "$render" = 1 ]; then
  printf 'out_time_ms=1000000\nprogress=continue\n'
  printf RENDERED > "$out"
else
  printf THUMB > "$out"
fi
`
	ffprobeScript := `#!/bin/sh
last=""
for arg in "$@"; do last="$arg"; done
if [ "$(cat "$last")" = "RENDERED" ]; then
  cat <<JSON
{"format":{"duration":"2.0","format_name":"mov,mp4"},"streams":[{"codec_type":"video","codec_name":"h264","width":160,"height":96,"start_time":"0.0","sample_aspect_ratio":"1:1","avg_frame_rate":"20/1"},{"codec_type":"audio","codec_name":"aac"}]}
JSON
else
  cat <<JSON
{"format":{"duration":"6.0","format_name":"mov,mp4"},"streams":[{"codec_type":"video","codec_name":"h264","width":160,"height":96,"start_time":"0.0","sample_aspect_ratio":"1:1","avg_frame_rate":"20/1"},{"codec_type":"audio","codec_name":"aac"}]}
JSON
fi
`
	config.Providers.Local.FFmpeg.Binary = writeFakeWhisper(t, bin, "ffmpeg", ffmpegScript)
	config.Providers.Local.FFprobe.Binary = writeFakeWhisper(t, bin, "ffprobe", ffprobeScript)
	if err := writeAppConfig(*config); err != nil {
		t.Fatalf("writeAppConfig: %v", err)
	}
}

func setupUploadEditLibrary(t *testing.T, config AppConfig, convID string) (libraryID, projectID string) {
	t.Helper()
	if err := ensureStorageDirs(config.Storage); err != nil {
		t.Fatalf("ensureStorageDirs: %v", err)
	}
	lib, err := createLibrary(config.Storage, "Studio")
	if err != nil {
		t.Fatalf("createLibrary: %v", err)
	}
	proj, err := createProject(config.Storage, lib.ID, "Trailer")
	if err != nil {
		t.Fatalf("createProject: %v", err)
	}
	writeSearchConversation(t, config.Storage, "2026/11/"+convID,
		libraryConversationFixture(convID, "Active Chat", "2026-11-01T10:00:00Z", proj.ID),
		searchTurnFixture("turn_000001", "user", "2026-11-01T10:00:00Z", HistoryContent{Type: "text", Text: "Hello"}),
	)
	return lib.ID, proj.ID
}

func TestResolveLibraryUploadSources(t *testing.T) {
	config := editTestHome(t)
	installFakeMediaCLIs(t, &config)
	libA, _ := setupUploadEditLibrary(t, config, "conv_up_res_a")

	libB, err := createLibrary(config.Storage, "Other")
	if err != nil {
		t.Fatal(err)
	}
	projB, err := createProject(config.Storage, libB.ID, "OtherProj")
	if err != nil {
		t.Fatal(err)
	}
	writeSearchConversation(t, config.Storage, "2026/11/conv_up_res_b",
		libraryConversationFixture("conv_up_res_b", "Other Chat", "2026-11-01T10:00:00Z", projB.ID),
		searchTurnFixture("turn_000001", "user", "2026-11-01T10:00:00Z", HistoryContent{Type: "text", Text: "Hi"}),
	)
	writeSearchConversation(t, config.Storage, "2026/11/conv_up_res_solo",
		searchConversationFixture("conv_up_res_solo", "Standalone", "2026-11-01T10:00:00Z"),
		searchTurnFixture("turn_000001", "user", "2026-11-01T10:00:00Z", HistoryContent{Type: "text", Text: "Hi"}),
	)

	img := mustUploadLibraryAsset(t, config, libA, "", "hero.png", "image", dataURLFor("image/png", editTestFixturePNG(t, 16, 12, color.RGBA{R: 120, G: 80, B: 200, A: 255})))
	vid := mustUploadLibraryAsset(t, config, libA, "", "clip.mp4", "video", dataURLFor("video/mp4", mediasnifftest.MP4WithDuration(0, 1000, 6000)))
	aud := mustUploadLibraryAsset(t, config, libA, "", "voice.wav", "audio", dataURLFor("audio/wav", mediasnifftest.WAV(8000)))
	sub := mustUploadLibraryAsset(t, config, libA, "", "caps.srt", "subtitle", dataURLFor("text/vtt", []byte("1\n00:00:00,000 --> 00:00:02,000\nHello world\n")))
	doc := mustUploadLibraryAsset(t, config, libA, "", "scene.fountain", "markdown", dataURLFor("text/x-fountain", []byte("INT. ROOM - DAY\n\nAction.\n")))

	app := editTestOfflineApp()
	t.Cleanup(func() { app.shutdown(context.Background()) })

	// 1. Active chat in the same library resolves all 5 kinds.
	if info, err := app.ResolveEditSource("conv_up_res_a", img.ID, ""); err != nil || info.ConversationID != "conv_up_res_a" || info.ConversationTitle != "Active Chat" || info.ArtifactID != img.ID || info.Width != 16 || info.Height != 12 {
		t.Fatalf("ResolveEditSource active = %+v, err %v", info, err)
	}
	vidInfo, err := app.ResolveVideoEditSource("conv_up_res_a", vid.ID, "")
	if err != nil || vidInfo.ConversationID != "conv_up_res_a" || vidInfo.ArtifactID != vid.ID {
		t.Fatalf("ResolveVideoEditSource active = %+v, err %v", vidInfo, err)
	}
	_ = app.ReleaseVideoEditSourcePreview(vidInfo.URL)
	for _, thumb := range vidInfo.Thumbnails {
		_ = app.ReleaseVideoEditSourcePreview(thumb)
	}
	if info, err := app.ResolveAudioEditSource("conv_up_res_a", aud.ID, ""); err != nil || info.ConversationID != "conv_up_res_a" || info.ArtifactID != aud.ID {
		t.Fatalf("ResolveAudioEditSource active = %+v, err %v", info, err)
	}
	if info, err := app.ResolveSubtitleEditSource("conv_up_res_a", sub.ID, ""); err != nil || info.ConversationID != "conv_up_res_a" || info.Format != subtitleFormatSRT || len(info.Cues) != 1 {
		t.Fatalf("ResolveSubtitleEditSource active = %+v, err %v", info, err)
	}
	if info, err := app.ResolveMarkdownEditSource("conv_up_res_a", doc.ID, ""); err != nil || info.ConversationID != "conv_up_res_a" || info.Format != "fountain" {
		t.Fatalf("ResolveMarkdownEditSource active = %+v, err %v", info, err)
	}

	// 2. Detached (brand-new chat, conversationID == "", libraryID == libA) resolves all 5 kinds.
	if info, err := app.ResolveEditSource("", img.ID, libA); err != nil || info.ConversationID != "" || info.ConversationTitle != "hero.png" || info.ArtifactID != img.ID {
		t.Fatalf("ResolveEditSource detached = %+v, err %v", info, err)
	}
	vidDet, err := app.ResolveVideoEditSource("", vid.ID, libA)
	if err != nil || vidDet.ConversationID != "" || vidDet.ConversationTitle != "clip.mp4" || vidDet.ArtifactID != vid.ID {
		t.Fatalf("ResolveVideoEditSource detached = %+v, err %v", vidDet, err)
	}
	_ = app.ReleaseVideoEditSourcePreview(vidDet.URL)
	for _, thumb := range vidDet.Thumbnails {
		_ = app.ReleaseVideoEditSourcePreview(thumb)
	}
	if info, err := app.ResolveAudioEditSource("", aud.ID, libA); err != nil || info.ConversationID != "" || info.ConversationTitle != "voice.wav" {
		t.Fatalf("ResolveAudioEditSource detached = %+v, err %v", info, err)
	}
	if info, err := app.ResolveSubtitleEditSource("", sub.ID, libA); err != nil || info.ConversationID != "" || info.ConversationTitle != "caps.srt" {
		t.Fatalf("ResolveSubtitleEditSource detached = %+v, err %v", info, err)
	}
	if info, err := app.ResolveMarkdownEditSource("", doc.ID, libA); err != nil || info.ConversationID != "" || info.ConversationTitle != "scene.fountain" {
		t.Fatalf("ResolveMarkdownEditSource detached = %+v, err %v", info, err)
	}

	// 3. Cross-library, standalone, wrong-kind, and missing-library refusals.
	if _, err := app.ResolveEditSource("conv_up_res_b", img.ID, ""); err == nil {
		t.Fatal("another library's chat must not resolve libA's upload")
	}
	if _, err := app.ResolveEditSource("conv_up_res_solo", img.ID, ""); err == nil {
		t.Fatal("standalone chat must not resolve a library upload")
	}
	if _, err := app.ResolveEditSource("", img.ID, libB.ID); err == nil {
		t.Fatal("wrong library id must not resolve libA's upload")
	}
	if _, err := app.ResolveVideoEditSource("", img.ID, libA); err == nil {
		t.Fatal("wrong kind (image as video) must fail")
	}
	if _, err := app.ResolveMarkdownEditSource("", sub.ID, libA); err == nil {
		t.Fatal("wrong kind (subtitle as markdown) must fail")
	}
	if _, err := app.ResolveEditSource("", img.ID, ""); err == nil {
		t.Fatal("empty conversation and empty library must fail")
	}
}

func TestEditUploadedImageActiveChatAndDetachedBirth(t *testing.T) {
	config := editTestHome(t)
	libID, projID := setupUploadEditLibrary(t, config, "conv_up_img_active")
	img := mustUploadLibraryAsset(t, config, libID, "", "hero.png", "image", dataURLFor("image/png", editTestFixturePNG(t, 16, 12, color.RGBA{R: 120, G: 80, B: 200, A: 255})))
	app := editTestOfflineApp()
	t.Cleanup(func() { app.shutdown(context.Background()) })

	// Active chat: submit crop on upload → child session under active chat;
	// active chat untouched until adoption.
	src, err := app.ResolveEditSource("conv_up_img_active", img.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	crop := &CropOperationParams{X: 0, Y: 0, Width: 8, Height: 6, SourceWidth: 16, SourceHeight: 12}
	state, err := app.SubmitImageEdit(ImageEditSubmitRequest{
		Kind:                 editOperationKindCrop,
		ParentConversationID: "conv_up_img_active",
		SourceArtifactID:     img.ID,
		SourceDigest:         src.SourceDigest,
		Crop:                 crop,
	})
	if err != nil {
		t.Fatalf("SubmitImageEdit active upload: %v", err)
	}
	if !state.CreatedSession || state.CreatedParent || state.ParentConversationID != "conv_up_img_active" {
		t.Fatalf("unexpected active state: %+v", state)
	}
	op := waitForEditTerminal(t, config.Storage, state.SessionConversationID, state.Operation.ID)
	if op.Status != editOperationStatusCompleted {
		t.Fatalf("op status = %s (%s)", op.Status, op.Error)
	}
	activeDetail, err := getConversation(config.Storage, "conv_up_img_active")
	if err != nil || len(activeDetail.Turns) != 1 {
		t.Fatalf("active chat should stay untouched before adoption: turns=%d err=%v", len(activeDetail.Turns), err)
	}
	if _, err := app.AddEditResultToConversation(state.SessionConversationID, op.ID); err != nil {
		t.Fatalf("AddEditResultToConversation active: %v", err)
	}

	// Detached refusals leave zero orphaned conversation dirs.
	dirsBefore := countConversationDirs(t, config.Storage)
	if _, err := app.SubmitImageEdit(ImageEditSubmitRequest{
		Kind: editOperationKindCrop, SourceArtifactID: img.ID, LibraryID: libID, Crop: crop,
	}); err == nil {
		t.Fatal("detached submit without lifecycle must fail")
	}
	if _, err := app.SubmitImageEdit(ImageEditSubmitRequest{
		Kind: editOperationKindCrop, SourceArtifactID: img.ID, SourceDigest: "stale",
		LibraryID: libID, Lifecycle: &EditorSaveLifecycle{ProjectID: projID}, Crop: crop,
	}); err == nil {
		t.Fatal("stale digest must fail before birthing parent")
	}
	if countConversationDirs(t, config.Storage) != dirsBefore {
		t.Fatalf("refused detached submits leaked directories: got %d want %d", countConversationDirs(t, config.Storage), dirsBefore)
	}

	// Detached birth: resolve + submit crop → births host chat with turn 1
	// referencing ast_ + child edit session linked to it + adoption works.
	detSrc, err := app.ResolveEditSource("", img.ID, libID)
	if err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	detState, err := app.SubmitImageEdit(ImageEditSubmitRequest{
		Kind:             editOperationKindCrop,
		SourceArtifactID: img.ID,
		SourceDigest:     detSrc.SourceDigest,
		LibraryID:        libID,
		Lifecycle: &EditorSaveLifecycle{
			ProjectID:      projID,
			Workspace:      workspace,
			ChatModel:      "llama3",
			ChatSystem:     "be concise",
			ModelOverrides: &ConversationModelOverrides{PrimaryModel: "qwen3"},
		},
		Crop: crop,
	})
	if err != nil {
		t.Fatalf("SubmitImageEdit detached upload: %v", err)
	}
	if !detState.CreatedParent || !detState.CreatedSession || detState.ParentConversationID == "" || detState.ParentTitle != "hero.png" {
		t.Fatalf("unexpected detached state: %+v", detState)
	}
	bornDetail, err := getConversation(config.Storage, detState.ParentConversationID)
	if err != nil {
		t.Fatal(err)
	}
	if bornDetail.Conversation.Kind != "chat" || bornDetail.Conversation.ProjectID != projID || bornDetail.Conversation.Title != "hero.png" || bornDetail.Conversation.Defaults.ChatModel != "llama3" {
		t.Fatalf("born parent = %+v", bornDetail.Conversation)
	}
	if len(bornDetail.Turns) != 1 || bornDetail.Turns[0].Role != "user" || len(bornDetail.Turns[0].Content) < 2 || bornDetail.Turns[0].Content[1].ArtifactID != img.ID || !filepath.IsAbs(bornDetail.Turns[0].Content[1].Path) {
		t.Fatalf("born turn 1 = %+v", bornDetail.Turns)
	}
	detOp := waitForEditTerminal(t, config.Storage, detState.SessionConversationID, detState.Operation.ID)
	if detOp.Status != editOperationStatusCompleted {
		t.Fatalf("detached op status = %s (%s)", detOp.Status, detOp.Error)
	}
	if _, err := app.AddEditResultToConversation(detState.SessionConversationID, detOp.ID); err != nil {
		t.Fatalf("AddEditResultToConversation detached: %v", err)
	}
	// Upload record still wins the library fold (one row, role "upload").
	libAssets, err := listLibraryAssets(config.Storage, libID)
	if err != nil {
		t.Fatal(err)
	}
	uploadHits := 0
	for _, a := range libAssets {
		if a.ID == img.ID {
			uploadHits++
			if a.Role != "upload" {
				t.Fatalf("upload %s demoted to role %q", a.ID, a.Role)
			}
		}
	}
	if uploadHits != 1 {
		t.Fatalf("upload %s appeared %d times in library assets, want 1", img.ID, uploadHits)
	}
}

func TestEditUploadedVideoActiveChatAndDetachedBirth(t *testing.T) {
	config := editTestHome(t)
	installFakeMediaCLIs(t, &config)
	libID, projID := setupUploadEditLibrary(t, config, "conv_up_vid_active")
	vid := mustUploadLibraryAsset(t, config, libID, "", "clip.mp4", "video", dataURLFor("video/mp4", mediasnifftest.MP4WithDuration(0, 1000, 6000)))
	app := editTestOfflineApp()
	t.Cleanup(func() { app.shutdown(context.Background()) })

	// Detached resolve caches preview under ("", ast_*) and first submit births
	// host chat + child edit session and reuses that preview.
	detSrc, err := app.ResolveVideoEditSource("", vid.ID, libID)
	if err != nil {
		t.Fatalf("ResolveVideoEditSource detached: %v", err)
	}
	t.Cleanup(func() {
		_ = app.ReleaseVideoEditSourcePreview(detSrc.URL)
		for _, u := range detSrc.Thumbnails {
			_ = app.ReleaseVideoEditSourcePreview(u)
		}
	})
	trim := &VideoTrimParams{
		Version:  1,
		Source:   VideoReframeSource{Width: detSrc.Width, Height: detSrc.Height, DurationSeconds: detSrc.DurationSeconds},
		Segments: []VideoTrimSegment{{StartSeconds: 0, EndSeconds: 2}},
	}
	// Stale digest fails before birthing anything.
	dirsBefore := countConversationDirs(t, config.Storage)
	if _, err := app.SubmitVideoEdit(VideoEditSubmitRequest{
		SourceArtifactID: vid.ID, SourceDigest: "wrong", LibraryID: libID,
		Lifecycle: &EditorSaveLifecycle{ProjectID: projID}, Trim: trim,
	}); err == nil {
		t.Fatal("stale digest must fail before birthing")
	}
	if countConversationDirs(t, config.Storage) != dirsBefore {
		t.Fatalf("refused detached video submit leaked dirs: got %d want %d", countConversationDirs(t, config.Storage), dirsBefore)
	}

	state, err := app.SubmitVideoEdit(VideoEditSubmitRequest{
		SourceArtifactID: vid.ID,
		SourceDigest:     detSrc.SourceDigest,
		LibraryID:        libID,
		Lifecycle:        &EditorSaveLifecycle{ProjectID: projID},
		Trim:             trim,
	})
	if err != nil {
		t.Fatalf("SubmitVideoEdit detached: %v", err)
	}
	if !state.CreatedParent || !state.CreatedSession || state.ParentTitle != "clip.mp4" {
		t.Fatalf("unexpected video detached state: %+v", state)
	}
	op := waitForEditTerminal(t, config.Storage, state.SessionConversationID, state.Operation.ID)
	if op.Status != editOperationStatusCompleted {
		t.Fatalf("video op status = %s (%s)", op.Status, op.Error)
	}
	if _, err := app.AddEditResultToConversation(state.SessionConversationID, op.ID); err != nil {
		t.Fatalf("AddEditResultToConversation detached video: %v", err)
	}
	born, err := getConversation(config.Storage, state.ParentConversationID)
	if err != nil || len(born.Turns) != 2 {
		t.Fatalf("born video parent should have source turn + adopted result: turns=%d err=%v", len(born.Turns), err)
	}
}

func TestEditUploadedAudioActiveChatAndDetachedBirth(t *testing.T) {
	config := editTestHome(t)
	installFakeMediaCLIs(t, &config)
	libID, projID := setupUploadEditLibrary(t, config, "conv_up_aud_active")
	aud := mustUploadLibraryAsset(t, config, libID, "", "voice.wav", "audio", dataURLFor("audio/wav", mediasnifftest.WAV(8000)))
	app := editTestOfflineApp()
	t.Cleanup(func() { app.shutdown(context.Background()) })

	detSrc, err := app.ResolveAudioEditSource("", aud.ID, libID)
	if err != nil {
		t.Fatalf("ResolveAudioEditSource detached: %v", err)
	}
	trim := &AudioTrimParams{
		Version:  1,
		Source:   AudioTrimSource{DurationSeconds: detSrc.DurationSeconds},
		Segments: []AudioTrimSegment{{StartSeconds: 0, EndSeconds: 2}},
	}
	state, err := app.SubmitAudioEdit(AudioEditSubmitRequest{
		SourceArtifactID: aud.ID,
		SourceDigest:     detSrc.SourceDigest,
		LibraryID:        libID,
		Lifecycle:        &EditorSaveLifecycle{ProjectID: projID},
		Trim:             trim,
	})
	if err != nil {
		t.Fatalf("SubmitAudioEdit detached: %v", err)
	}
	if !state.CreatedParent || !state.CreatedSession || state.ParentTitle != "voice.wav" {
		t.Fatalf("unexpected audio detached state: %+v", state)
	}
	op := waitForEditTerminal(t, config.Storage, state.SessionConversationID, state.Operation.ID)
	if op.Status != editOperationStatusCompleted {
		t.Fatalf("audio op status = %s (%s)", op.Status, op.Error)
	}
	if _, err := app.AddEditResultToConversation(state.SessionConversationID, op.ID); err != nil {
		t.Fatalf("AddEditResultToConversation detached audio: %v", err)
	}
}

func TestSaveUploadedSubtitleAndMarkdownDetachedBirth(t *testing.T) {
	config := editTestHome(t)
	libID, projID := setupUploadEditLibrary(t, config, "conv_up_doc_active")
	sub := mustUploadLibraryAsset(t, config, libID, "", "caps.srt", "subtitle", dataURLFor("text/vtt", []byte("1\n00:00:00,000 --> 00:00:02,000\nLine one\n")))
	doc := mustUploadLibraryAsset(t, config, libID, "", "notes.md", "markdown", dataURLFor("text/markdown", []byte("# Draft\n\nBody.\n")))
	app := editTestOfflineApp()

	// Refusals leave no dirs.
	dirsBefore := countConversationDirs(t, config.Storage)
	if _, err := app.SaveSubtitleEdit(SaveSubtitleEditRequest{
		SourceArtifactID: sub.ID, Format: subtitleFormatSRT,
		Cues: []SubtitleCue{{StartSeconds: 0, EndSeconds: 2, Text: "Line one"}},
	}); err == nil {
		t.Fatal("detached subtitle save without lifecycle must fail")
	}
	if _, err := app.SaveMarkdownEdit(SaveMarkdownEditRequest{
		SourceArtifactID: doc.ID, Format: "markdown", Text: "# Draft\n",
		Lifecycle: &EditorSaveLifecycle{ProjectID: "proj_missing"},
	}); err == nil {
		t.Fatal("detached markdown save with unknown project must fail")
	}
	if countConversationDirs(t, config.Storage) != dirsBefore {
		t.Fatalf("refused detached doc saves leaked dirs: got %d want %d", countConversationDirs(t, config.Storage), dirsBefore)
	}

	// Detached subtitle save births host chat titled "caps.srt", second save appends.
	subSaved, err := app.SaveSubtitleEdit(SaveSubtitleEditRequest{
		SourceArtifactID: sub.ID,
		Format:           subtitleFormatSRT,
		Cues:             []SubtitleCue{{StartSeconds: 0, EndSeconds: 2, Text: "Updated line"}},
		Lifecycle:        &EditorSaveLifecycle{ProjectID: projID, ChatModel: "llama3"},
	})
	if err != nil {
		t.Fatalf("SaveSubtitleEdit detached: %v", err)
	}
	if subSaved.ConversationID == "" || !strings.HasPrefix(subSaved.ArtifactID, "trc_") {
		t.Fatalf("subSaved = %+v", subSaved)
	}
	subDetail, err := getConversation(config.Storage, subSaved.ConversationID)
	if err != nil || subDetail.Conversation.Title != "caps.srt" || subDetail.Conversation.ProjectID != projID || len(subDetail.Turns) != 1 {
		t.Fatalf("born subtitle conversation = %+v turns=%d err=%v", subDetail.Conversation, len(subDetail.Turns), err)
	}
	subSaved2, err := app.SaveSubtitleEdit(SaveSubtitleEditRequest{
		ConversationID:   subSaved.ConversationID,
		SourceArtifactID: subSaved.ArtifactID,
		Format:           subtitleFormatVTT,
		Cues:             []SubtitleCue{{StartSeconds: 0, EndSeconds: 3, Text: "Second revision"}},
	})
	if err != nil || subSaved2.ConversationID != subSaved.ConversationID {
		t.Fatalf("second subtitle save = %+v err %v", subSaved2, err)
	}
	if detail, err := getConversation(config.Storage, subSaved.ConversationID); err != nil || len(detail.Turns) != 2 {
		t.Fatalf("expected 2 turns after second subtitle save, got %d err %v", len(detail.Turns), err)
	}

	// Detached markdown save births host chat titled "notes.md", second save appends.
	docSaved, err := app.SaveMarkdownEdit(SaveMarkdownEditRequest{
		SourceArtifactID: doc.ID,
		Format:           "markdown",
		Text:             "# Updated\n\nBody.\n",
		Lifecycle:        &EditorSaveLifecycle{ProjectID: projID, Workspace: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("SaveMarkdownEdit detached: %v", err)
	}
	if docSaved.ConversationID == "" || !strings.HasPrefix(docSaved.ArtifactID, "md_") {
		t.Fatalf("docSaved = %+v", docSaved)
	}
	docDetail, err := getConversation(config.Storage, docSaved.ConversationID)
	if err != nil || docDetail.Conversation.Title != "notes.md" || docDetail.Conversation.ProjectID != projID || len(docDetail.Turns) != 1 {
		t.Fatalf("born markdown conversation = %+v turns=%d err=%v", docDetail.Conversation, len(docDetail.Turns), err)
	}
	// File on disk actually exists at the returned URL path.
	if _, err := os.Stat(strings.TrimPrefix(docSaved.URL, artifactPrefix)); err != nil {
		t.Fatalf("saved markdown artifact missing: %v", err)
	}
}
