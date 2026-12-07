package main

// ATELIER_TEST_FFMPEG=1 enables the real editor pipeline, with all history and
// config confined to test temp directories and network calls forbidden.

import (
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeRealVideoEditorParent(t *testing.T, config AppConfig, id, sourcePath string) string {
	t.Helper()
	artifactID := randomID("vid")
	conversation := HistoryConversation{SchemaVersion: currentConversationSchemaVersion, ID: id,
		Kind: "chat", Title: "Video editor verification", CreatedAt: "2026-10-08T10:00:00Z", UpdatedAt: "2026-10-08T10:00:00Z",
		Workspace: config.Tools.Filesystem.Root, Stats: HistoryConversationStats{TurnCount: 1, ArtifactCount: 1}}
	turn := HistoryTurn{SchemaVersion: 1, ID: "turn_000001", ConversationID: id, CreatedAt: conversation.CreatedAt,
		Kind: "chat", Role: "user", Content: []HistoryContent{{Type: "video", ArtifactID: artifactID,
			Path: "artifacts/" + artifactID + ".mp4", MimeType: "video/mp4"}}}
	writeSearchConversation(t, config.Storage, "2026/10/"+id, conversation, turn)
	dir := filepath.Join(config.Storage.History, "conversations", "2026", "10", id, "artifacts")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, artifactID+".mp4"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	return artifactID
}

func TestVideoEditorRealPipeline(t *testing.T) {
	if os.Getenv("ATELIER_TEST_FFMPEG") != "1" {
		t.Skip("set ATELIER_TEST_FFMPEG=1 to verify real editor normalization/render/persistence")
	}
	withRealLocalLookup(t)
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatal(err)
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []struct {
		name                       string
		audio, rotated, anamorphic bool
		early, vfr                 bool
	}{
		{"silent", false, false, false, false, false},
		{"delayed-audio", true, false, false, false, false},
		{"early-audio", true, false, false, true, false},
		{"variable-frame-rate", true, false, false, false, true},
		{"rotated", false, true, false, false, false},
		{"anamorphic", false, false, true, false, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			config := editTestHome(t)
			config.Providers.Local.FFmpeg.Binary = ffmpeg
			config.Providers.Local.FFprobe.Binary = ffprobe
			if err := writeAppConfig(config); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			input := filepath.Join(dir, "source.mp4")
			args := []string{"-v", "error", "-nostdin", "-f", "lavfi", "-i", "testsrc2=s=160x96:r=20:d=4"}
			if scenario.audio {
				args = append(args, "-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000:duration=3.8")
			}
			filter := "setpts=PTS+5/TB"
			if scenario.vfr {
				filter = "select='not(eq(mod(n,3),1))'," + filter
			}
			if scenario.anamorphic {
				filter += ",setsar=4/3"
			}
			args = append(args, "-vf", filter, "-fps_mode", "passthrough", "-c:v", "libx264", "-pix_fmt", "yuv420p")
			if scenario.audio {
				audioOrigin := "5.2"
				if scenario.early {
					audioOrigin = "4.8"
				}
				args = append(args, "-af", "asetpts=PTS+"+audioOrigin+"/TB", "-c:a", "aac")
			}
			args = append(args, "-copyts", input)
			videoReframeRealCommand(t, ffmpeg, args...)
			if scenario.rotated {
				rotated := filepath.Join(dir, "rotated.mp4")
				videoReframeRealCommand(t, ffmpeg, "-v", "error", "-display_rotation:v:0", "90", "-i", input, "-c", "copy", rotated)
				input = rotated
			}
			parentID := randomID("conv")
			artifactID := writeRealVideoEditorParent(t, config, parentID, input)
			app := editTestOfflineApp()
			defer app.shutdown(t.Context())
			info, err := app.ResolveVideoEditSource(parentID, artifactID, "")
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = app.ReleaseVideoEditSourcePreview(info.URL)
				for _, url := range info.Thumbnails {
					_ = app.ReleaseVideoEditSourcePreview(url)
				}
			}()
			if info.MediaKind != "video" || info.Width <= 0 || info.Height <= 0 || info.DurationSeconds <= 0 || len(info.Thumbnails) > 30 {
				t.Fatalf("invalid editor source: %+v", info)
			}
			previewProbe := videoReframeProbeFile(t, ffprobe, strings.TrimPrefix(info.URL, artifactPrefix), true)
			if first := videoReframeTestSeconds(t, previewProbe.Frames[0].Timestamp); math.Abs(first) > 0.001 {
				t.Fatalf("preview video did not start at zero: %g", first)
			}
			if scenario.rotated && info.Height <= info.Width {
				t.Fatalf("rotation not baked in preview: %dx%d", info.Width, info.Height)
			}
			if scenario.anamorphic && math.Abs(float64(info.Width)/float64(info.Height)-20.0/9) > 0.03 {
				t.Fatalf("anamorphic aspect not corrected: %dx%d", info.Width, info.Height)
			}
			before, err := listConversations(config.Storage)
			if err != nil || len(before) != 1 {
				t.Fatalf("opening created a saved draft: %d, %v", len(before), err)
			}
			crop, err := fitVideoReframeCrop(info.Width, info.Height, "9:16")
			if err != nil {
				t.Fatal(err)
			}
			left, right := crop, crop
			left.X = 0
			right.X = info.Width - crop.Width
			params := VideoReframeParams{Version: 1, Source: VideoReframeSource{Width: info.Width, Height: info.Height, DurationSeconds: info.DurationSeconds},
				AspectRatio: "9:16", Output: VideoReframeOutput{Width: crop.Width, Height: crop.Height}, Markers: []VideoReframeMarker{
					{VideoReframeRect: left, TimeSeconds: 0, InterpolationToNext: "smooth"},
					{VideoReframeRect: right, TimeSeconds: 2, InterpolationToNext: "hold"},
				}}
			state, err := app.SubmitVideoEdit(VideoEditSubmitRequest{ParentConversationID: parentID, SourceArtifactID: artifactID, SourceDigest: info.SourceDigest, Reframe: &params})
			if err != nil {
				t.Fatal(err)
			}
			op := waitForEditTerminal(t, config.Storage, state.SessionConversationID, state.Operation.ID)
			if op.Status != editOperationStatusCompleted {
				t.Fatalf("render %s: %s", op.Status, op.Error)
			}
			deadline := time.Now().Add(3 * time.Second)
			for app.editOpRunning(state.SessionConversationID) && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			if op.Backend != "ffmpeg" || op.Provider != "" || op.Model != "" || op.CostMicros != 0 || op.CostUnknown || op.Reframe == nil {
				t.Fatalf("incorrect local attribution/instructions: %+v", op)
			}
			reopened, err := app.ListEditSession(state.SessionConversationID)
			if err != nil || reopened.Source.MediaKind != "video" || len(reopened.Operations) != 1 {
				t.Fatalf("reopen failed: %+v, %v", reopened, err)
			}
			resultSource, err := app.ResolveVideoEditInput(state.SessionConversationID, op.ResultArtifactID)
			if err != nil {
				t.Fatal(err)
			}
			defer app.ReleaseVideoEditSourcePreview(resultSource.URL)
			if resultSource.Width != crop.Width || resultSource.Height != crop.Height {
				t.Fatalf("output dimensions %dx%d, want %dx%d", resultSource.Width, resultSource.Height, crop.Width, crop.Height)
			}
			if math.Abs(resultSource.DurationSeconds-info.DurationSeconds) > 0.1 {
				t.Fatalf("duration changed %.4f → %.4f", info.DurationSeconds, resultSource.DurationSeconds)
			}
			probe := videoReframeProbeFile(t, ffprobe, strings.TrimPrefix(resultSource.URL, artifactPrefix), false)
			if scenario.audio {
				found := false
				for _, stream := range probe.Streams {
					if stream.CodecType == "audio" {
						found = true
						expectedOffset := 0.2
						if scenario.early {
							expectedOffset = 0
						}
						if offset := videoReframeTestSeconds(t, stream.StartTime); math.Abs(offset-expectedOffset) > 0.1 {
							t.Fatalf("intentional audio delay lost: %.4f", offset)
						}
					}
				}
				if !found {
					t.Fatal("audio track lost")
				}
			}
			if _, err := app.AddEditResultToConversation(state.SessionConversationID, op.ID); err != nil {
				t.Fatal(err)
			}
			parentDetail, err := getConversation(config.Storage, parentID)
			if err != nil {
				t.Fatal(err)
			}
			adoption := parentDetail.Turns[len(parentDetail.Turns)-1].ProviderResponse["editAdoption"].(map[string]any)
			if adoption["sessionId"] != state.SessionConversationID {
				t.Fatal("adoption lost child-session provenance")
			}
			if _, err := app.AddEditResultToConversation(state.SessionConversationID, op.ID); err == nil {
				t.Fatal("duplicate adoption accepted")
			}
			assets, err := listConversationAssets(config.Storage, parentID)
			if err != nil || len(assets) != 2 || assets[1].Kind != "video" {
				t.Fatalf("adopted video missing: %+v, %v", assets, err)
			}
			if err := app.DeleteConversation(parentID); err != nil {
				t.Fatal(err)
			}
			orphan, err := app.ListEditSession(state.SessionConversationID)
			if err != nil || orphan.ParentAvailable || orphan.Source.URL == "" {
				t.Fatalf("child lost independent source: %+v, %v", orphan, err)
			}
			if _, err := os.Stat(strings.TrimPrefix(orphan.Source.URL, artifactPrefix)); err != nil {
				t.Fatal(err)
			}
			t.Logf("%s: preview %dx%d, output %dx%d, duration %.3fs; session/reopen/adoption verified", scenario.name, info.Width, info.Height, crop.Width, crop.Height, resultSource.DurationSeconds)
		})
	}
}

// TestVideoTrimRealPipeline drives the trim kind through the same real
// normalization/render/persistence path the reframe editor e2e covers: a
// PTS-offset source, a mid-clip delete (two kept segments), then the usual
// session/reopen/adoption checks with geometry expected to survive untouched.
func TestVideoTrimRealPipeline(t *testing.T) {
	if os.Getenv("ATELIER_TEST_FFMPEG") != "1" {
		t.Skip("set ATELIER_TEST_FFMPEG=1 to verify real trim normalization/render/persistence")
	}
	withRealLocalLookup(t)
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatal(err)
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Fatal(err)
	}
	config := editTestHome(t)
	config.Providers.Local.FFmpeg.Binary = ffmpeg
	config.Providers.Local.FFprobe.Binary = ffprobe
	if err := writeAppConfig(config); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	input := filepath.Join(dir, "source.mp4")
	// 4s of video plus 3.8s of audio delayed 0.2s behind the video origin —
	// normalization must rebase both before the cuts apply.
	videoReframeRealCommand(t, ffmpeg, "-v", "error", "-nostdin",
		"-f", "lavfi", "-i", "testsrc2=s=160x96:r=20:d=4",
		"-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000:duration=3.8",
		"-vf", "setpts=PTS+5/TB", "-af", "asetpts=PTS+5.2/TB", "-fps_mode", "passthrough",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-copyts", input)
	parentID := randomID("conv")
	artifactID := writeRealVideoEditorParent(t, config, parentID, input)
	app := editTestOfflineApp()
	defer app.shutdown(t.Context())
	info, err := app.ResolveVideoEditSource(parentID, artifactID, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = app.ReleaseVideoEditSourcePreview(info.URL)
		for _, url := range info.Thumbnails {
			_ = app.ReleaseVideoEditSourcePreview(url)
		}
	}()
	// Keep 0.5–1.5s and 2.0–3.5s: a head trim, a mid-clip delete, and a tail
	// trim in one submission — 2.5s expected.
	params := VideoTrimParams{Version: 1, Source: VideoReframeSource{Width: info.Width, Height: info.Height, DurationSeconds: info.DurationSeconds},
		Segments: []VideoTrimSegment{{StartSeconds: 0.5, EndSeconds: 1.5}, {StartSeconds: 2.0, EndSeconds: 3.5}}}
	state, err := app.SubmitVideoEdit(VideoEditSubmitRequest{ParentConversationID: parentID, SourceArtifactID: artifactID, SourceDigest: info.SourceDigest, Trim: &params})
	if err != nil {
		t.Fatal(err)
	}
	op := waitForEditTerminal(t, config.Storage, state.SessionConversationID, state.Operation.ID)
	if op.Status != editOperationStatusCompleted {
		t.Fatalf("render %s: %s", op.Status, op.Error)
	}
	if op.Backend != "ffmpeg" || op.Provider != "" || op.Model != "" || op.CostMicros != 0 || op.CostUnknown || op.Trim == nil || op.Reframe != nil {
		t.Fatalf("incorrect local attribution/instructions: %+v", op)
	}
	deadline := time.Now().Add(3 * time.Second)
	for app.editOpRunning(state.SessionConversationID) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	resultSource, err := app.ResolveVideoEditInput(state.SessionConversationID, op.ResultArtifactID)
	if err != nil {
		t.Fatal(err)
	}
	defer app.ReleaseVideoEditSourcePreview(resultSource.URL)
	if resultSource.Width != info.Width || resultSource.Height != info.Height {
		t.Fatalf("trim changed dimensions: %dx%d", resultSource.Width, resultSource.Height)
	}
	if math.Abs(resultSource.DurationSeconds-2.5) > 0.15 {
		t.Fatalf("kept duration %.4f, want ~2.5", resultSource.DurationSeconds)
	}
	probe := videoReframeProbeFile(t, ffprobe, strings.TrimPrefix(resultSource.URL, artifactPrefix), false)
	audioFound := false
	for _, stream := range probe.Streams {
		if stream.CodecType == "audio" {
			audioFound = true
		}
	}
	if !audioFound {
		t.Fatal("audio track lost in trim")
	}
	reopened, err := app.ListEditSession(state.SessionConversationID)
	if err != nil || len(reopened.Operations) != 1 || reopened.Operations[0].Trim == nil {
		t.Fatalf("reopen failed: %+v, %v", reopened, err)
	}
	if _, err := app.AddEditResultToConversation(state.SessionConversationID, op.ID); err != nil {
		t.Fatal(err)
	}
	parentDetail, err := getConversation(config.Storage, parentID)
	if err != nil {
		t.Fatal(err)
	}
	adoption := parentDetail.Turns[len(parentDetail.Turns)-1].ProviderResponse["editAdoption"].(map[string]any)
	if adoption["kind"] != editOperationKindTrim || !strings.Contains(editOperationAdoptionSummary(op), "trim: 2 segment(s), 2.5s kept") {
		t.Fatalf("adoption lost trim provenance/summary: %v / %q", adoption["kind"], editOperationAdoptionSummary(op))
	}
	t.Logf("trim: kept %.3fs of %.3fs, dims %dx%d; session/reopen/adoption verified", resultSource.DurationSeconds, info.DurationSeconds, resultSource.Width, resultSource.Height)
}

// TestVideoSpeedRealPipeline drives the speed kind through the real
// normalization/render/persistence path: two ranges over a 4s source — a
// half-speed stretch and a double-speed stretch with normal-speed footage
// around and between them — then the usual session/reopen/adoption checks,
// with the geometry expected to survive and the audio to ride the retiming.
func TestVideoSpeedRealPipeline(t *testing.T) {
	if os.Getenv("ATELIER_TEST_FFMPEG") != "1" {
		t.Skip("set ATELIER_TEST_FFMPEG=1 to verify real speed normalization/render/persistence")
	}
	withRealLocalLookup(t)
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatal(err)
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []struct {
		name  string
		audio bool
	}{
		{"audio", true},
		{"silent", false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			config := editTestHome(t)
			config.Providers.Local.FFmpeg.Binary = ffmpeg
			config.Providers.Local.FFprobe.Binary = ffprobe
			if err := writeAppConfig(config); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			input := filepath.Join(dir, "source.mp4")
			args := []string{"-v", "error", "-nostdin", "-f", "lavfi", "-i", "testsrc2=s=160x96:r=20:d=4"}
			if scenario.audio {
				args = append(args, "-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000:duration=4")
			}
			videoReframeRealCommand(t, ffmpeg, append(args, "-c:v", "libx264", "-pix_fmt", "yuv420p", input)...)
			parentID := randomID("conv")
			artifactID := writeRealVideoEditorParent(t, config, parentID, input)
			app := editTestOfflineApp()
			defer app.shutdown(t.Context())
			info, err := app.ResolveVideoEditSource(parentID, artifactID, "")
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = app.ReleaseVideoEditSourcePreview(info.URL)
				for _, url := range info.Thumbnails {
					_ = app.ReleaseVideoEditSourcePreview(url)
				}
			}()
			// [1s,2s] at 0.5x renders 2s and [2.5s,3.5s] at 2x renders 0.5s:
			// 4s - 2s + 2.5s = 4.5s.
			params := VideoSpeedParams{Version: 1, Source: VideoReframeSource{Width: info.Width, Height: info.Height, DurationSeconds: info.DurationSeconds},
				Ranges: []VideoSpeedRange{{StartSeconds: 1, EndSeconds: 2, Speed: 0.5}, {StartSeconds: 2.5, EndSeconds: 3.5, Speed: 2}}}
			state, err := app.SubmitVideoEdit(VideoEditSubmitRequest{ParentConversationID: parentID, SourceArtifactID: artifactID, SourceDigest: info.SourceDigest, Speed: &params})
			if err != nil {
				t.Fatal(err)
			}
			op := waitForEditTerminal(t, config.Storage, state.SessionConversationID, state.Operation.ID)
			if op.Status != editOperationStatusCompleted {
				t.Fatalf("render %s: %s", op.Status, op.Error)
			}
			if op.Backend != "ffmpeg" || op.Provider != "" || op.Model != "" || op.CostMicros != 0 || op.CostUnknown || op.Speed == nil || op.Trim != nil || op.Reframe != nil {
				t.Fatalf("incorrect local attribution/instructions: %+v", op)
			}
			deadline := time.Now().Add(3 * time.Second)
			for app.editOpRunning(state.SessionConversationID) && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			resultSource, err := app.ResolveVideoEditInput(state.SessionConversationID, op.ResultArtifactID)
			if err != nil {
				t.Fatal(err)
			}
			defer app.ReleaseVideoEditSourcePreview(resultSource.URL)
			if resultSource.Width != info.Width || resultSource.Height != info.Height {
				t.Fatalf("speed changed dimensions: %dx%d", resultSource.Width, resultSource.Height)
			}
			if math.Abs(resultSource.DurationSeconds-4.5) > 0.15 {
				t.Fatalf("retimed duration %.4f, want ~4.5", resultSource.DurationSeconds)
			}
			probe := videoReframeProbeFile(t, ffprobe, strings.TrimPrefix(resultSource.URL, artifactPrefix), false)
			audioFound := false
			for _, stream := range probe.Streams {
				if stream.CodecType == "audio" {
					audioFound = true
				}
			}
			if audioFound != scenario.audio {
				t.Fatalf("audio presence %v, want %v", audioFound, scenario.audio)
			}
			reopened, err := app.ListEditSession(state.SessionConversationID)
			if err != nil || len(reopened.Operations) != 1 || reopened.Operations[0].Speed == nil {
				t.Fatalf("reopen failed: %+v, %v", reopened, err)
			}
			if _, err := app.AddEditResultToConversation(state.SessionConversationID, op.ID); err != nil {
				t.Fatal(err)
			}
			parentDetail, err := getConversation(config.Storage, parentID)
			if err != nil {
				t.Fatal(err)
			}
			adoption := parentDetail.Turns[len(parentDetail.Turns)-1].ProviderResponse["editAdoption"].(map[string]any)
			if adoption["kind"] != editOperationKindSpeed || !strings.Contains(editOperationAdoptionSummary(op), "speed: 0.5x from 1s to 2s, 2x from 2.5s to 3.5s") {
				t.Fatalf("adoption lost speed provenance/summary: %v / %q", adoption["kind"], editOperationAdoptionSummary(op))
			}
			assets, err := listConversationAssets(config.Storage, parentID)
			if err != nil || len(assets) != 2 || assets[1].Kind != "video" {
				t.Fatalf("adopted video missing: %+v, %v", assets, err)
			}
			t.Logf("speed: rendered %.3fs from %.3fs, dims %dx%d; session/reopen/adoption verified", resultSource.DurationSeconds, info.DurationSeconds, resultSource.Width, resultSource.Height)
		})
	}
}

// TestAudioTrimRealPipeline drives the audio trim kind through the real
// pipeline: a generated sine tone as the conversation artifact, a mid-clip
// delete (two kept segments), then the usual render/attribution/reopen/
// adoption checks with the kept duration and audio-only output verified.
func TestAudioTrimRealPipeline(t *testing.T) {
	if os.Getenv("ATELIER_TEST_FFMPEG") != "1" {
		t.Skip("set ATELIER_TEST_FFMPEG=1 to verify real audio trim normalization/render/persistence")
	}
	withRealLocalLookup(t)
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatal(err)
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Fatal(err)
	}
	config := editTestHome(t)
	config.Providers.Local.FFmpeg.Binary = ffmpeg
	config.Providers.Local.FFprobe.Binary = ffprobe
	if err := writeAppConfig(config); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	input := filepath.Join(dir, "source.m4a")
	videoReframeRealCommand(t, ffmpeg, "-v", "error", "-nostdin",
		"-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000:duration=4", "-c:a", "aac", input)
	parentID := randomID("conv")
	artifactID := writeRealAudioEditorParent(t, config, parentID, input)
	app := editTestOfflineApp()
	defer app.shutdown(t.Context())
	info, err := app.ResolveAudioEditSource(parentID, artifactID, "")
	if err != nil {
		t.Fatal(err)
	}
	if info.MediaKind != "audio" || info.DurationSeconds <= 0 || info.SourceDigest == "" {
		t.Fatalf("invalid audio editor source: %+v", info)
	}
	// Keep 0.5–1.5s and 2.0–3.5s: a head trim, a mid-clip delete, and a tail
	// trim in one submission — 2.5s expected.
	params := AudioTrimParams{Version: 1, Source: AudioTrimSource{DurationSeconds: info.DurationSeconds},
		Segments: []AudioTrimSegment{{StartSeconds: 0.5, EndSeconds: 1.5}, {StartSeconds: 2.0, EndSeconds: 3.5}}}
	state, err := app.SubmitAudioEdit(AudioEditSubmitRequest{ParentConversationID: parentID, SourceArtifactID: artifactID, SourceDigest: info.SourceDigest, Trim: &params})
	if err != nil {
		t.Fatal(err)
	}
	op := waitForEditTerminal(t, config.Storage, state.SessionConversationID, state.Operation.ID)
	if op.Status != editOperationStatusCompleted {
		t.Fatalf("render %s: %s", op.Status, op.Error)
	}
	if op.Backend != "ffmpeg" || op.Provider != "" || op.Model != "" || op.CostMicros != 0 || op.CostUnknown || op.AudioTrim == nil || op.Trim != nil {
		t.Fatalf("incorrect local attribution/payload: %+v", op)
	}
	deadline := time.Now().Add(3 * time.Second)
	for app.editOpRunning(state.SessionConversationID) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	resultSource, err := app.ResolveAudioEditInput(state.SessionConversationID, op.ResultArtifactID)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(resultSource.DurationSeconds-2.5) > 0.15 {
		t.Fatalf("kept duration %.4f, want ~2.5", resultSource.DurationSeconds)
	}
	probe := videoReframeProbeFile(t, ffprobe, strings.TrimPrefix(resultSource.URL, artifactPrefix), false)
	audioFound, videoFound := false, false
	for _, stream := range probe.Streams {
		switch stream.CodecType {
		case "audio":
			audioFound = true
		case "video":
			videoFound = true
		}
	}
	if !audioFound || videoFound {
		t.Fatalf("render is not audio-only (audio=%v video=%v)", audioFound, videoFound)
	}
	reopened, err := app.ListEditSession(state.SessionConversationID)
	if err != nil || len(reopened.Operations) != 1 || reopened.Operations[0].AudioTrim == nil {
		t.Fatalf("reopen failed: %+v, %v", reopened, err)
	}
	if _, err := app.AddEditResultToConversation(state.SessionConversationID, op.ID); err != nil {
		t.Fatal(err)
	}
	parentDetail, err := getConversation(config.Storage, parentID)
	if err != nil {
		t.Fatal(err)
	}
	adoption := parentDetail.Turns[len(parentDetail.Turns)-1].ProviderResponse["editAdoption"].(map[string]any)
	if adoption["kind"] != editOperationKindAudioTrim || !strings.Contains(editOperationAdoptionSummary(op), "trim: 2 segment(s), 2.5s kept") {
		t.Fatalf("adoption lost audio trim provenance/summary: %v / %q", adoption["kind"], editOperationAdoptionSummary(op))
	}
	assets, err := listConversationAssets(config.Storage, parentID)
	if err != nil || len(assets) != 2 || assets[1].Kind != "audio" {
		t.Fatalf("adopted audio missing: %+v, %v", assets, err)
	}
	t.Logf("audio trim: kept %.3fs of %.3fs; session/reopen/adoption verified", resultSource.DurationSeconds, info.DurationSeconds)
}
