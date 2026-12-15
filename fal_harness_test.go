package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/zalando/go-keyring"

	"atelier/internal/mediasniff/mediasnifftest"
)

// falTestPricingResponse answers fal's pricing API (api.fal.ai/v1/models/
// pricing) for the media-cost ledger: every gateway-wrapped fal generation
// asks for unit pricing after success (fal_pricing.go), so the strict test
// transports in this file must serve it or they fatal on the unexpected GET.
func falTestPricingResponse() *http.Response {
	return jsonResponse(`{"prices":[` +
		`{"endpoint_id":"fal-ai/flux/schnell","unit_price":0.003,"unit":"image","currency":"USD"},` +
		`{"endpoint_id":"fal-ai/flux/dev/image-to-image","unit_price":0.025,"unit":"image","currency":"USD"},` +
		`{"endpoint_id":"fal-ai/kling-video/v2/master/text-to-video","unit_price":0.07,"unit":"second","currency":"USD"},` +
		`{"endpoint_id":"fal-ai/kling-video/v2/master/image-to-video","unit_price":0.07,"unit":"second","currency":"USD"},` +
		`{"endpoint_id":"fal-ai/veo3.1/extend-video","unit_price":0.4,"unit":"second","currency":"USD"},` +
		`{"endpoint_id":"fal-ai/kling-video/v2.6/pro/motion-control","unit_price":0.07,"unit":"second","currency":"USD"},` +
		`{"endpoint_id":"fal-ai/video-upscaler","unit_price":0.05,"unit":"request","currency":"USD"},` +
		`{"endpoint_id":"fal-ai/elevenlabs/tts/multilingual-v2","unit_price":0.0005,"unit":"character","currency":"USD"},` +
		`{"endpoint_id":"fal-ai/f5-tts","unit_price":0.05,"unit":"request","currency":"USD"},` +
		`{"endpoint_id":"fal-ai/elevenlabs/sound-effects/v2","unit_price":0.05,"unit":"request","currency":"USD"},` +
		`{"endpoint_id":"fal-ai/stable-audio-25/inpaint","unit_price":0.03,"unit":"second","currency":"USD"},` +
		`{"endpoint_id":"fal-ai/wizper","unit_price":0.001,"unit":"second","currency":"USD"},` +
		`{"endpoint_id":"fal-ai/esrgan","unit_price":0.01,"unit":"image","currency":"USD"},` +
		`{"endpoint_id":"fal-ai/sync-lipsync/v3/image-to-video","unit_price":0.15,"unit":"request","currency":"USD"},` +
		`{"endpoint_id":"fal-ai/sync-lipsync/v2/pro","unit_price":0.15,"unit":"request","currency":"USD"},` +
		`{"endpoint_id":"fal-ai/elevenlabs/voice-changer","unit_price":0.3,"unit":"minutes","currency":"USD"},` +
		`{"endpoint_id":"` + defaultFalDialogueModel + `","unit_price":0.1,"unit":"1000 characters","currency":"USD"}` +
		`],"next_cursor":null,"has_more":false}`)
}

// falTestPlatformResponse answers the Platform API reads the gateway makes
// after a fal generation, so a strict test transport routes both through one
// guard: the pricing quote the estimate reads, and the billing-events feed the
// reported-cost lookup reads first (fal_pricing.go). The feed answers with no
// events — the state of a request whose billing has not posted yet — so these
// tests keep pinning the estimate, which is what that lookup falls back to.
// Tests that need a reported charge serve the route themselves
// (TestFalReportedCost… in fal_pricing_test.go). Two non-platform reads ride
// the same guard: the OpenAPI schema of the voice-changer endpoint and of the
// dialogue endpoint. The change_voice registry entry reads the first once per
// stream to list the planner's voices (voiceChangerVoices — the same
// build-time read the video narration check makes), and the generate_dialogue
// entry reads the second whenever fal speech is configured, so every strict
// transport in a fal-keyed test sees those GETs whether or not the test
// exercises the tools.
func falTestPlatformResponse(req *http.Request) (*http.Response, bool) {
	switch {
	case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/v1/models/billing-events"):
		return jsonResponse(`{"billing_events":[],"next_cursor":null,"has_more":false}`), true
	case strings.HasPrefix(req.URL.Path, "/v1/models/pricing"):
		return falTestPricingResponse(), true
	case req.Method == http.MethodGet:
		fixture := map[string]string{
			defaultFalVoiceChangerModel: "elevenlabs-voice-changer.json",
			defaultFalDialogueModel:     falElevenLabsDialogueFixture,
		}[req.URL.Query().Get("endpoint_id")]
		if fixture == "" {
			return nil, false
		}
		raw, err := os.ReadFile(filepath.Join("testdata", "fal-schemas", fixture))
		if err != nil {
			return nil, false
		}
		return jsonResponse(string(raw)), true
	}
	return nil, false
}

// TestHarnessGeneratesImageViaFal is the fal.ai counterpart of
// TestHarnessGeneratesImageViaPlannedTool. It runs the full chat turn
// (triage → planner → generate_image tool → fal queue API → final response) and
// confirms the generated image is persisted as a history artifact.
//
// This is a regression test for a bug where the fal client returned the raw fal
// result JSON alongside the downloaded image data URL. The tool's
// collectImagesFromJSON backstop then re-harvested the source https URL from
// that raw JSON, so appendChatAssistantTurnWithImages received two images: the
// decodable data URL and a bare URL that decodeImagePayload could not handle.
// writeChatImageArtifacts wrote the first artifact and then errored on the
// second, aborting the whole turn save and orphaning the artifact on disk — the
// assistant turn never appeared in history.
func TestHarnessGeneratesImageViaFal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	keyring.MockInit()
	if err := saveFalAPIKey("fal-test-key"); err != nil {
		t.Fatalf("saveFalAPIKey: %v", err)
	}
	t.Cleanup(func() { _ = clearFalAPIKey() })

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "chat-box-model"
	config.Models.ImageProvider = "fal"
	config.Providers.Fal.Model = "fal-ai/flux/schnell"
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig: %v", err)
	}

	// Minimal valid PNG the fal result "hosts" for the client to download.
	pngBytes := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x00, 0x00, 0x0D,
		0x49, 0x48, 0x44, 0x52, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01, 0x08, 0x06, 0x00, 0x00, 0x00, 0x1F, 0x15, 0xC4, 0x89,
		0x00, 0x00, 0x00, 0x0D, 0x49, 0x44, 0x41, 0x54, 0x78, 0x9C, 0x63, 0x60, 0x00, 0x00, 0x00, 0x00, 0x02, 0x00, 0x01, 0xE2, 0x21, 0xBC, 0x33,
		0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4E, 0x44, 0xAE, 0x42, 0x60, 0x82}

	app := NewApp()
	falCalls := 0
	statusPolls := 0
	prepCalls := 0
	nonStreamCount := 0
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if resp, ok := falTestPlatformResponse(req); ok {
			return resp, nil
		}
		if strings.Contains(req.URL.Path, "/api/openapi/") {
			// Minimal flux/schnell text-to-image schema so resolveImageBody can
			// map the canonical request onto fal's native field names.
			return jsonResponse(`{"components":{"schemas":{"FluxSchnellInput":{"type":"object","required":["prompt"],"properties":{"prompt":{"type":"string"},"image_size":{"type":"object","properties":{"width":{"type":"integer"},"height":{"type":"integer"}}},"num_images":{"type":"integer","default":1}}}}}}`), nil
		}
		if strings.Contains(req.URL.Host, "fal.run") {
			falCalls++
			if req.Method == http.MethodPost {
				return jsonResponse(`{"request_id":"req-fal-1"}`), nil
			}
			if strings.HasSuffix(req.URL.Path, "/status") {
				statusPolls++
				if statusPolls == 1 {
					return jsonResponse(`{"status":"IN_PROGRESS"}`), nil
				}
				return jsonResponse(`{"status":"COMPLETED"}`), nil
			}
			if strings.HasSuffix(req.URL.Path, "/requests/req-fal-1") {
				return jsonResponse(`{"images":[{"url":"https://queue.fal.run/generated.png"}]}`), nil
			}
			return &http.Response{StatusCode: 200, Status: "200 OK",
				Body:   io.NopCloser(strings.NewReader(string(pngBytes))),
				Header: http.Header{"Content-Type": []string{"image/png"}}}, nil
		}
		switch req.URL.Path {
		case "/api/show":
			return jsonResponse(`{"capabilities":[],"model_info":{},"details":{"family":"test","parameter_size":"1B"}}`), nil
		case "/api/chat":
			payload := chatPayload(t, req)
			if payload["stream"] == false {
				nonStreamCount++
				if nonStreamCount == 1 {
					decision := `{"needsTools":true,"responseMode":"image","toolTask":"Generate an image of a small house.","reason":"The user asked for an image."}`
					return chatCompletion("harness-model", decision), nil
				}
				prepCalls++
				body := `{"brief":"Generate the requested image.","needsTools":true,"reason":"image","toolCalls":[{"name":"generate_image","content":"a small house with a red roof"}]}`
				if prepCalls > 1 {
					body = `{"brief":"The image was generated.","needsTools":false,"reason":"done","toolCalls":[]}`
				}
				return chatCompletion("harness-model", body), nil
			}
			body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"Here is the small house."},"done":false}`) +
				fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
			return &http.Response{StatusCode: 200, Status: "200 OK",
				Body:   io.NopCloser(strings.NewReader(body)),
				Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
		default:
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
			return nil, nil
		}
	})

	app.runChatStream(context.Background(), "request-fal-image", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Create an image of a small house"},
		},
	})

	if falCalls == 0 || statusPolls == 0 {
		t.Fatalf("fal queue was never called: falCalls=%d statusPolls=%d", falCalls, statusPolls)
	}

	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations: %v", err)
	}
	if len(conversations) != 1 {
		t.Fatalf("conversation count = %d, want 1", len(conversations))
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation: %v", err)
	}
	if len(detail.Turns) != 2 {
		t.Fatalf("turn count = %d, want user + assistant (the regression: the assistant turn was not saved)", len(detail.Turns))
	}
	if detail.Conversation.Stats.ArtifactCount != 1 {
		t.Fatalf("artifactCount = %d, want 1", detail.Conversation.Stats.ArtifactCount)
	}
	assistant := detail.Turns[1]
	images := historyImagesForTest(assistant.Content)
	if len(images) != 1 {
		t.Fatalf("assistant image content = %+v, want one image artifact", assistant.Content)
	}
	tool, ok := assistant.ProviderResponse["tool"].(map[string]any)
	if !ok || tool["name"] != "image_generation" || tool["model"] != "fal-ai/flux/schnell" {
		t.Fatalf("assistant provider tool = %+v, want image_generation via fal-ai/flux/schnell", assistant.ProviderResponse["tool"])
	}
	// The persisted run's tool_call activity must carry the image model, kind,
	// count, and routed provider — the image model burns no tokens, so without
	// these fields the turn's telemetry shows no image consumption at all.
	run, ok := assistant.ProviderResponse["harnessRun"].(map[string]any)
	if !ok {
		t.Fatalf("assistant provider response missing harness run: %+v", assistant.ProviderResponse)
	}
	steps, _ := run["steps"].([]any)
	var mediaActivity map[string]any
	for _, stepAny := range steps {
		step, _ := stepAny.(map[string]any)
		if step == nil || step["kind"] != "tool_call" {
			continue
		}
		tools, _ := step["tools"].([]any)
		for _, toolAny := range tools {
			if typed, _ := toolAny.(map[string]any); typed != nil && typed["name"] == "generate_image" {
				mediaActivity = typed
			}
		}
	}
	if mediaActivity == nil {
		t.Fatalf("no generate_image activity in tool_call steps: %+v", steps)
	}
	if mediaActivity["model"] != "fal-ai/flux/schnell" || mediaActivity["mediaKind"] != "image" || mediaActivity["mediaCount"] != float64(1) || mediaActivity["provider"] != "fal" {
		t.Fatalf("image activity media = %v/%v/%v/%v, want fal-ai/flux/schnell/image/1/fal", mediaActivity["model"], mediaActivity["mediaKind"], mediaActivity["mediaCount"], mediaActivity["provider"])
	}
	// The cost ledger end to end: 1 image × $0.003 (falTestPricingResponse)
	// estimated at the gateway and persisted on the activity.
	if mediaActivity["costMicros"] != float64(3000) {
		t.Fatalf("image activity costMicros = %v, want 3000", mediaActivity["costMicros"])
	}
}

// TestHarnessGeneratesVideoViaFal runs the full chat turn (triage → planner →
// generate_video tool → fal queue API → download → final response) and confirms
// the generated clip is persisted as a file-path "video" history artifact — the
// mp4 lands on disk under artifacts/, history references it by path (never
// base64), and the provider tool metadata records the video generation.
func TestHarnessGeneratesVideoViaFal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	keyring.MockInit()
	if err := saveFalAPIKey("fal-test-key"); err != nil {
		t.Fatalf("saveFalAPIKey: %v", err)
	}
	t.Cleanup(func() { _ = clearFalAPIKey() })

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "chat-box-model"
	config.Providers.Fal.VideoModel = defaultFalVideoModel
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig: %v", err)
	}

	app := NewApp()
	falCalls := 0
	statusPolls := 0
	nonStreamCount := 0
	prepCalls := 0
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if resp, ok := falTestPlatformResponse(req); ok {
			return resp, nil
		}
		if strings.Contains(req.URL.Path, "/api/openapi/") {
			// Minimal kling text-to-video schema so resolveVideoBody can map the
			// canonical params onto native fields.
			return jsonResponse(`{"components":{"schemas":{"KlingVideoInput":{"type":"object","required":["prompt"],"properties":{"prompt":{"type":"string"},"duration":{"type":"string"},"aspect_ratio":{"type":"string"},"negative_prompt":{"type":"string"},"generate_audio":{"type":"boolean"}}}}}}`), nil
		}
		if strings.Contains(req.URL.Host, "fal.run") {
			falCalls++
			if req.Method == http.MethodPost {
				return jsonResponse(`{"request_id":"req-vid-1"}`), nil
			}
			if strings.HasSuffix(req.URL.Path, "/status") {
				statusPolls++
				if statusPolls == 1 {
					return jsonResponse(`{"status":"IN_PROGRESS"}`), nil
				}
				return jsonResponse(`{"status":"COMPLETED"}`), nil
			}
			if strings.HasSuffix(req.URL.Path, "/requests/req-vid-1") {
				return jsonResponse(`{"video":{"url":"https://queue.fal.run/generated.mp4","content_type":"video/mp4"}}`), nil
			}
			return &http.Response{StatusCode: 200, Status: "200 OK",
				Body:   io.NopCloser(strings.NewReader(string(tinyMP4()))),
				Header: http.Header{"Content-Type": []string{"video/mp4"}}}, nil
		}
		switch req.URL.Path {
		case "/api/show":
			return jsonResponse(`{"capabilities":[],"model_info":{},"details":{"family":"test","parameter_size":"1B"}}`), nil
		case "/api/chat":
			payload := chatPayload(t, req)
			if payload["stream"] == false {
				nonStreamCount++
				if nonStreamCount == 1 {
					decision := `{"needsTools":true,"responseMode":"video","toolTask":"Generate a video of a forest flyover.","reason":"The user asked for a video."}`
					return chatCompletion("harness-model", decision), nil
				}
				prepCalls++
				body := `{"brief":"Generate the requested video.","needsTools":true,"reason":"video","toolCalls":[{"name":"generate_video","content":"a drone shot over a misty forest"}]}`
				if prepCalls > 1 {
					body = `{"brief":"The video was generated.","needsTools":false,"reason":"done","toolCalls":[]}`
				}
				return chatCompletion("harness-model", body), nil
			}
			body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"Here is the clip."},"done":false}`) +
				fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
			return &http.Response{StatusCode: 200, Status: "200 OK",
				Body:   io.NopCloser(strings.NewReader(body)),
				Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
		default:
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
			return nil, nil
		}
	})

	app.runChatStream(context.Background(), "request-fal-video", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Create a video of a forest flyover"},
		},
	})

	if falCalls == 0 || statusPolls == 0 {
		t.Fatalf("fal queue was never called: falCalls=%d statusPolls=%d", falCalls, statusPolls)
	}

	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations: %v", err)
	}
	if len(conversations) != 1 {
		t.Fatalf("conversation count = %d, want 1", len(conversations))
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation: %v", err)
	}
	if len(detail.Turns) != 2 {
		t.Fatalf("turn count = %d, want user + assistant", len(detail.Turns))
	}
	if detail.Conversation.Stats.ArtifactCount != 1 {
		t.Fatalf("artifactCount = %d, want 1", detail.Conversation.Stats.ArtifactCount)
	}
	assistant := detail.Turns[1]
	var video *HistoryContent
	for i := range assistant.Content {
		if assistant.Content[i].Type == "video" {
			video = &assistant.Content[i]
		}
	}
	if video == nil {
		t.Fatalf("assistant content has no video artifact: %+v", assistant.Content)
	}
	if video.MimeType != "video/mp4" {
		t.Errorf("video mime = %q, want video/mp4", video.MimeType)
	}
	if !strings.HasPrefix(video.Path, "artifacts/") || !strings.HasSuffix(video.Path, ".mp4") {
		t.Errorf("video path = %q, want artifacts/*.mp4", video.Path)
	}
	// getConversation hydrates disk-backed artifacts to an /atelier-artifact URL;
	// its presence confirms the file exists on disk.
	if !strings.HasPrefix(video.Text, "/atelier-artifact/") {
		t.Errorf("hydrated video text = %q, want /atelier-artifact/ URL (file missing on disk?)", video.Text)
	}
	tool, ok := assistant.ProviderResponse["tool"].(map[string]any)
	if !ok || tool["name"] != "video_generation" || tool["model"] != defaultFalVideoModel {
		t.Fatalf("assistant provider tool = %+v, want video_generation via %s", assistant.ProviderResponse["tool"], defaultFalVideoModel)
	}
	// The persisted run's tool_call activity must carry the video model, kind,
	// and count — the video model burns no tokens, so without these fields the
	// turn's telemetry shows no video consumption at all.
	run, ok := assistant.ProviderResponse["harnessRun"].(map[string]any)
	if !ok {
		t.Fatalf("assistant provider response missing harness run: %+v", assistant.ProviderResponse)
	}
	steps, _ := run["steps"].([]any)
	var mediaActivity map[string]any
	for _, stepAny := range steps {
		step, _ := stepAny.(map[string]any)
		if step == nil || step["kind"] != "tool_call" {
			continue
		}
		tools, _ := step["tools"].([]any)
		for _, toolAny := range tools {
			if typed, _ := toolAny.(map[string]any); typed != nil && typed["name"] == "generate_video" {
				mediaActivity = typed
			}
		}
	}
	if mediaActivity == nil {
		t.Fatalf("no generate_video activity in tool_call steps: %+v", steps)
	}
	if mediaActivity["model"] != defaultFalVideoModel || mediaActivity["mediaKind"] != "video" || mediaActivity["mediaCount"] != float64(1) || mediaActivity["provider"] != "fal" {
		t.Fatalf("video activity media = %v/%v/%v/%v, want %s/video/1/fal", mediaActivity["model"], mediaActivity["mediaKind"], mediaActivity["mediaCount"], mediaActivity["provider"], defaultFalVideoModel)
	}
	// The plan passed no duration, so the configured default (5s) prices the
	// per-second ledger: 5 × $0.07 (falTestPricingResponse) = $0.35.
	if mediaActivity["costMicros"] != float64(350000) {
		t.Fatalf("video activity costMicros = %v, want 350000", mediaActivity["costMicros"])
	}
}

// TestHarnessAnimatesAttachedImageViaFal is the regression test for a recorded
// "Animate this image..." turn and the schema/runtime drift fix for a second
// recorded turn. When the user attaches an image, generate_video must switch to
// image-to-video: use the image-to-video model and pass the attached frame to
// fal. Kling's published schema declares a scalar image_url, but its runtime
// rejects it with 422 demanding image_urls (a list), so the builtin override
// routes the source onto image_urls as a one-element list — never silently
// dropping the image and running text-to-video.
func TestHarnessAnimatesAttachedImageViaFal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	keyring.MockInit()
	if err := saveFalAPIKey("fal-test-key"); err != nil {
		t.Fatalf("saveFalAPIKey: %v", err)
	}
	t.Cleanup(func() { _ = clearFalAPIKey() })

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "chat-box-model"
	// Only the text-to-video model is configured; the image-to-video model falls
	// back to its default, so an attached image works out of the box.
	config.Providers.Fal.VideoModel = defaultFalVideoModel
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig: %v", err)
	}

	app := NewApp()
	submittedModelPath := ""
	sawImageURL := false
	nonStreamCount := 0
	prepCalls := 0
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if resp, ok := falTestPlatformResponse(req); ok {
			return resp, nil
		}
		if strings.Contains(req.URL.Path, "/api/openapi/") {
			// Minimal kling image-to-video schema so resolveVideoBody can run.
			// The schema declares a scalar image_url, but the builtin override
			// (builtinFalOverrides) compensates for fal's schema/runtime drift
			// by routing the source onto image_urls as a list — the runtime
			// rejects image_url with 422 "Input should be a valid list".
			return jsonResponse(`{"components":{"schemas":{"KlingImageToVideoInput":{"type":"object","required":["prompt","image_url"],"properties":{"prompt":{"type":"string"},"image_url":{"type":"string"},"duration":{"type":"string"},"aspect_ratio":{"type":"string"}}}}}}`), nil
		}
		if strings.Contains(req.URL.Host, "fal.run") {
			if req.Method == http.MethodPost {
				submittedModelPath = req.URL.Path
				body, _ := io.ReadAll(req.Body)
				// fal rejects bare base64 with a 422; the frontend sends bare
				// base64, so the client must wrap it as a data URI. The override
				// routes the source onto image_urls (a one-element list).
				sawImageURL = strings.Contains(string(body), `"image_urls":["data:image/`)
				return jsonResponse(`{"request_id":"req-i2v-1"}`), nil
			}
			if strings.HasSuffix(req.URL.Path, "/status") {
				return jsonResponse(`{"status":"COMPLETED"}`), nil
			}
			if strings.HasSuffix(req.URL.Path, "/requests/req-i2v-1") {
				return jsonResponse(`{"video":{"url":"https://queue.fal.run/generated.mp4","content_type":"video/mp4"}}`), nil
			}
			return &http.Response{StatusCode: 200, Status: "200 OK",
				Body:   io.NopCloser(strings.NewReader(string(tinyMP4()))),
				Header: http.Header{"Content-Type": []string{"video/mp4"}}}, nil
		}
		switch req.URL.Path {
		case "/api/show":
			return jsonResponse(`{"capabilities":[],"model_info":{},"details":{"family":"test","parameter_size":"1B"}}`), nil
		case "/api/chat":
			payload := chatPayload(t, req)
			if payload["stream"] == false {
				nonStreamCount++
				if nonStreamCount == 1 {
					decision := `{"needsTools":true,"responseMode":"video","toolTask":"Animate the attached image.","reason":"The user asked to animate an image."}`
					return chatCompletion("harness-model", decision), nil
				}
				prepCalls++
				body := `{"brief":"Animate the attached image.","needsTools":true,"reason":"video","toolCalls":[{"name":"generate_video","content":"make the character talk"}]}`
				if prepCalls > 1 {
					body = `{"brief":"The video was generated.","needsTools":false,"reason":"done","toolCalls":[]}`
				}
				return chatCompletion("harness-model", body), nil
			}
			body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"Here is the animation."},"done":false}`) +
				fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
			return &http.Response{StatusCode: 200, Status: "200 OK",
				Body:   io.NopCloser(strings.NewReader(body)),
				Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
		default:
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
			return nil, nil
		}
	})

	app.runChatStream(context.Background(), "request-fal-animate", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{
			// Bare base64 — exactly what the frontend sends (the data: prefix is
			// stripped for Ollama). fal needs it re-wrapped as a data URI.
			{Role: "user", Content: "Animate this image as if the character is talking", Images: []string{tinyPNG}},
		},
	})

	if !sawImageURL {
		t.Fatal("fal submit did not include image_urls as a one-element data-URI list — the runtime rejects a bare image_url string with 422")
	}
	if submittedModelPath != "/"+defaultFalVideoImageModel {
		t.Fatalf("submitted to %q, want the image-to-video model %q", submittedModelPath, "/"+defaultFalVideoImageModel)
	}

	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations: %v", err)
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation: %v", err)
	}
	assistant := detail.Turns[len(detail.Turns)-1]
	hasVideo := false
	for _, c := range assistant.Content {
		if c.Type == "video" {
			hasVideo = true
		}
	}
	if !hasVideo {
		t.Fatalf("assistant turn has no video artifact: %+v", assistant.Content)
	}
}

// TestHarnessMotionControlsAttachedImageAndVideoViaFal runs the full chat turn
// with BOTH an image and a video attached (triage → planner → generate_video →
// fal queue → download → final response) and confirms the turn routes to the
// motion-control model and the submitted body carries both sources plus the
// defaulted character_orientation — the exact shape Kling v2.6 motion-control
// requires, where image_url, video_url, and character_orientation are all
// required fields.
func TestHarnessMotionControlsAttachedImageAndVideoViaFal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	keyring.MockInit()
	if err := saveFalAPIKey("fal-test-key"); err != nil {
		t.Fatalf("saveFalAPIKey: %v", err)
	}
	t.Cleanup(func() { _ = clearFalAPIKey() })

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "chat-box-model"
	// No motion model configured — the resolver falls back to the Kling
	// motion-control default, so an image+video turn works out of the box.
	config.Providers.Fal.VideoModel = defaultFalVideoModel
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig: %v", err)
	}

	app := NewApp()
	submittedModelPath := ""
	sawMotionBody := false
	nonStreamCount := 0
	prepCalls := 0
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if resp, ok := falTestPlatformResponse(req); ok {
			return resp, nil
		}
		if strings.Contains(req.URL.String(), "storage/auth/token") {
			return jsonResponse(`{"token":"cdn-test-token","token_type":"Bearer","base_url":"https://v3.test.fal.media"}`), nil
		}
		if strings.HasSuffix(req.URL.Path, "/files/upload") {
			return jsonResponse(`{"access_url":"https://v3.test.fal.media/files/abc/motion-source.mp4","uploaded":true}`), nil
		}
		if strings.Contains(req.URL.Path, "/api/openapi/") {
			// Minimal motion-control schema (the shape of Kling v2.6
			// motion-control): image_url, video_url, and character_orientation
			// are all required, so resolveVideoBody must map both attachments
			// and default the orientation for the request to pass fal's gates.
			return jsonResponse(`{"components":{"schemas":{"MotionControlInput":{"type":"object","required":["image_url","video_url","character_orientation"],"properties":{"prompt":{"type":"string"},"image_url":{"type":"string"},"video_url":{"type":"string"},"character_orientation":{"type":"string","enum":["image","video"]}}}}}}`), nil
		}
		if strings.Contains(req.URL.Host, "fal.run") {
			if req.Method == http.MethodPost {
				submittedModelPath = req.URL.Path
				body, _ := io.ReadAll(req.Body)
				// The motion video force-hosts to fal's CDN (extend and
				// video-to-video endpoints fetch video_url server-side);
				// the subject image keeps the inline data URI.
				sawMotionBody = strings.Contains(string(body), `"image_url":"data:image/png;base64,`) &&
					strings.Contains(string(body), `"video_url":"https://v3.test.fal.media/files/abc/motion-source.mp4"`) &&
					strings.Contains(string(body), `"character_orientation":"video"`)
				return jsonResponse(`{"request_id":"req-mc-1"}`), nil
			}
			if strings.HasSuffix(req.URL.Path, "/status") {
				return jsonResponse(`{"status":"COMPLETED"}`), nil
			}
			if strings.HasSuffix(req.URL.Path, "/requests/req-mc-1") {
				return jsonResponse(`{"video":{"url":"https://queue.fal.run/generated.mp4","content_type":"video/mp4"}}`), nil
			}
			return &http.Response{StatusCode: 200, Status: "200 OK",
				Body:   io.NopCloser(strings.NewReader(string(tinyMP4()))),
				Header: http.Header{"Content-Type": []string{"video/mp4"}}}, nil
		}
		switch req.URL.Path {
		case "/api/show":
			return jsonResponse(`{"capabilities":[],"model_info":{},"details":{"family":"test","parameter_size":"1B"}}`), nil
		case "/api/chat":
			payload := chatPayload(t, req)
			if payload["stream"] == false {
				nonStreamCount++
				if nonStreamCount == 1 {
					decision := `{"needsTools":true,"responseMode":"video","toolTask":"Transfer the video's motion onto the attached image.","reason":"The user attached an image and a motion video."}`
					return chatCompletion("harness-model", decision), nil
				}
				prepCalls++
				body := `{"brief":"Transfer the motion.","needsTools":true,"reason":"video","toolCalls":[{"name":"generate_video","content":"the character dances like the reference video"}]}`
				if prepCalls > 1 {
					body = `{"brief":"The video was generated.","needsTools":false,"reason":"done","toolCalls":[]}`
				}
				return chatCompletion("harness-model", body), nil
			}
			body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"Here is the motion transfer."},"done":false}`) +
				fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
			return &http.Response{StatusCode: 200, Status: "200 OK",
				Body:   io.NopCloser(strings.NewReader(body)),
				Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
		default:
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
			return nil, nil
		}
	})

	app.runChatStream(context.Background(), "request-fal-motion", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{
			// Both attached: the image is the subject, the video the motion
			// source. tinyPNG is bare base64 (exactly what the frontend sends);
			// the video rides as a data URI with MP4 bytes that pass
			// isVideoBytes when the artifact is persisted.
			{Role: "user", Content: "Make this character dance like in this video", Images: []string{tinyPNG}, Videos: []string{"data:video/mp4;base64," + base64.StdEncoding.EncodeToString(tinyMP4())}},
		},
	})

	if !sawMotionBody {
		t.Fatal("fal submit did not carry image_url + video_url + character_orientation — the motion-control request shape")
	}
	if submittedModelPath != "/"+defaultFalVideoMotionModel {
		t.Fatalf("submitted to %q, want the motion-control model %q", submittedModelPath, "/"+defaultFalVideoMotionModel)
	}
}

// TestHarnessGeneratesAudioViaFal runs the full chat turn (triage → planner →
// generate_speech tool → fal queue → download → final response) and confirms the
// clip is persisted as a file-path "audio" history artifact.
func TestHarnessGeneratesAudioViaFal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	keyring.MockInit()
	if err := saveFalAPIKey("fal-test-key"); err != nil {
		t.Fatalf("saveFalAPIKey: %v", err)
	}
	t.Cleanup(func() { _ = clearFalAPIKey() })

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "chat-box-model"
	config.Providers.Fal.AudioModel = defaultFalAudioModel
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig: %v", err)
	}

	app := NewApp()
	nonStreamCount := 0
	prepCalls := 0
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if resp, ok := falTestPlatformResponse(req); ok {
			return resp, nil
		}
		if strings.Contains(req.URL.Path, "/api/openapi/") {
			return jsonResponse(`{"components":{"schemas":{"TtsInput":{"type":"object","required":["text"],"properties":{"text":{"type":"string"},"voice":{"type":"string","default":"Rachel"}}}}}}`), nil
		}
		if strings.Contains(req.URL.Host, "fal.run") {
			if req.Method == http.MethodPost {
				return jsonResponse(`{"request_id":"req-aud-1"}`), nil
			}
			if strings.HasSuffix(req.URL.Path, "/status") {
				return jsonResponse(`{"status":"COMPLETED"}`), nil
			}
			if strings.HasSuffix(req.URL.Path, "/requests/req-aud-1") {
				return jsonResponse(`{"audio":{"url":"https://queue.fal.run/generated.mp3","content_type":"audio/mpeg"}}`), nil
			}
			return &http.Response{StatusCode: 200, Status: "200 OK",
				Body:   io.NopCloser(strings.NewReader(string(append([]byte("ID3\x04\x00\x00\x00\x00\x00\x00"), 0xFF, 0xFB, 0x90, 0x00)))),
				Header: http.Header{"Content-Type": []string{"audio/mpeg"}}}, nil
		}
		switch req.URL.Path {
		case "/api/show":
			return jsonResponse(`{"capabilities":[],"model_info":{},"details":{"family":"test","parameter_size":"1B"}}`), nil
		case "/api/chat":
			payload := chatPayload(t, req)
			if payload["stream"] == false {
				nonStreamCount++
				if nonStreamCount == 1 {
					return chatCompletion("harness-model", `{"needsTools":true,"responseMode":"audio","toolTask":"Narrate the line.","reason":"The user asked for speech."}`), nil
				}
				prepCalls++
				body := `{"brief":"Narrate the line.","needsTools":true,"reason":"audio","toolCalls":[{"name":"generate_speech","content":"The happiness of your life depends upon the quality of your thoughts."}]}`
				if prepCalls > 1 {
					body = `{"brief":"Done.","needsTools":false,"reason":"done","toolCalls":[]}`
				}
				return chatCompletion("harness-model", body), nil
			}
			body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"Here is the narration."},"done":false}`) +
				fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
			return &http.Response{StatusCode: 200, Status: "200 OK",
				Body:   io.NopCloser(strings.NewReader(body)),
				Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
		default:
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
			return nil, nil
		}
	})

	app.runChatStream(context.Background(), "request-fal-audio", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Read this out loud: The happiness of your life depends upon the quality of your thoughts."},
		},
	})

	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations: %v", err)
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation: %v", err)
	}
	assistant := detail.Turns[len(detail.Turns)-1]
	var audio *HistoryContent
	for i := range assistant.Content {
		if assistant.Content[i].Type == "audio" {
			audio = &assistant.Content[i]
		}
	}
	if audio == nil {
		t.Fatalf("assistant content has no audio artifact: %+v", assistant.Content)
	}
	if !strings.HasPrefix(audio.Path, "artifacts/") || !strings.HasSuffix(audio.Path, ".mp3") {
		t.Errorf("audio path = %q, want artifacts/*.mp3", audio.Path)
	}
	if !strings.HasPrefix(audio.Text, "/atelier-artifact/") {
		t.Errorf("hydrated audio text = %q, want /atelier-artifact/ URL (file missing?)", audio.Text)
	}
	tool, ok := assistant.ProviderResponse["tool"].(map[string]any)
	if !ok || tool["name"] != "audio_generation" {
		t.Fatalf("assistant provider tool = %+v, want audio_generation", assistant.ProviderResponse["tool"])
	}
}

// TestHarnessAppendsLoopNoticeForUnsupportedModel drives a "looping sound"
// request via generate_sound against a configured sound model that has no loop
// parameter, and confirms the deterministic caveat is appended to the persisted
// assistant turn (Route B), not silently dropped.
func TestHarnessAppendsLoopNoticeForUnsupportedModel(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	keyring.MockInit()
	if err := saveFalAPIKey("fal-test-key"); err != nil {
		t.Fatalf("saveFalAPIKey: %v", err)
	}
	t.Cleanup(func() { _ = clearFalAPIKey() })

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "chat-box-model"
	config.Providers.Fal.SoundEffectsModel = "fal-ai/some/sound-model" // no loop support
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig: %v", err)
	}

	app := NewApp()
	nonStreamCount := 0
	prepCalls := 0
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if resp, ok := falTestPlatformResponse(req); ok {
			return resp, nil
		}
		if strings.Contains(req.URL.Path, "/api/openapi/") {
			// Sound schema — prompt + duration only, no loop parameter.
			return jsonResponse(`{"components":{"schemas":{"SoundInput":{"type":"object","required":["prompt"],"properties":{"prompt":{"type":"string"},"duration_seconds":{"type":"number"}}}}}}`), nil
		}
		if strings.Contains(req.URL.Host, "fal.run") {
			if req.Method == http.MethodPost {
				return jsonResponse(`{"request_id":"req-loop-1"}`), nil
			}
			if strings.HasSuffix(req.URL.Path, "/status") {
				return jsonResponse(`{"status":"COMPLETED"}`), nil
			}
			if strings.HasSuffix(req.URL.Path, "/requests/req-loop-1") {
				return jsonResponse(`{"audio":{"url":"https://queue.fal.run/generated.mp3","content_type":"audio/mpeg"}}`), nil
			}
			return &http.Response{StatusCode: 200, Status: "200 OK",
				Body:   io.NopCloser(strings.NewReader(string(append([]byte("ID3\x04\x00\x00\x00\x00\x00\x00"), 0xFF, 0xFB, 0x90, 0x00)))),
				Header: http.Header{"Content-Type": []string{"audio/mpeg"}}}, nil
		}
		switch req.URL.Path {
		case "/api/show":
			return jsonResponse(`{"capabilities":[],"model_info":{},"details":{"family":"test","parameter_size":"1B"}}`), nil
		case "/api/chat":
			payload := chatPayload(t, req)
			if payload["stream"] == false {
				nonStreamCount++
				if nonStreamCount == 1 {
					return chatCompletion("harness-model", `{"needsTools":true,"responseMode":"audio","toolTask":"Make a looping ambient sound.","reason":"The user asked for a loop."}`), nil
				}
				prepCalls++
				body := `{"brief":"Make a looping ambient sound.","needsTools":true,"reason":"audio","toolCalls":[{"name":"generate_sound","content":"gentle ambient rain","loop":true}]}`
				if prepCalls > 1 {
					body = `{"brief":"Done.","needsTools":false,"reason":"done","toolCalls":[]}`
				}
				return chatCompletion("harness-model", body), nil
			}
			body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"Here is your ambient sound."},"done":false}`) +
				fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
			return &http.Response{StatusCode: 200, Status: "200 OK",
				Body:   io.NopCloser(strings.NewReader(body)),
				Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
		default:
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
			return nil, nil
		}
	})

	app.runChatStream(context.Background(), "request-loop-notice", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Make a looping ambient rain sound."},
		},
	})

	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations: %v", err)
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation: %v", err)
	}
	assistant := detail.Turns[len(detail.Turns)-1]
	raw, _ := json.Marshal(assistant)
	if !strings.Contains(string(raw), "loop") || !strings.Contains(string(raw), "⚠️") {
		t.Fatalf("expected a loop caveat in the saved assistant turn, got: %s", raw)
	}
}

// TestHarnessGeneratesSoundViaFal is the generate_sound happy path: a music
// request routed through the sound-effects tool against the default
// fal-ai/elevenlabs/sound-effects/v2 shape (text + duration_seconds + loop),
// confirming the clip persists as an audio artifact with no resolver notices.
func TestHarnessGeneratesSoundViaFal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	keyring.MockInit()
	if err := saveFalAPIKey("fal-test-key"); err != nil {
		t.Fatalf("saveFalAPIKey: %v", err)
	}
	t.Cleanup(func() { _ = clearFalAPIKey() })

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "chat-box-model"
	config.Providers.Fal.SoundEffectsModel = defaultFalSoundEffectsModel
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig: %v", err)
	}

	app := NewApp()
	var submittedBody map[string]any
	nonStreamCount := 0
	prepCalls := 0
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if resp, ok := falTestPlatformResponse(req); ok {
			return resp, nil
		}
		if strings.Contains(req.URL.Path, "/api/openapi/") {
			// Minimized fal-ai/elevenlabs/sound-effects/v2 shape (see
			// testdata/fal-schemas/sfx-v2-real.json): text + duration_seconds + loop.
			return jsonResponse(`{"components":{"schemas":{"ElevenlabsSoundEffectsV2Input":{"type":"object","required":["text"],"properties":{"text":{"type":"string"},"duration_seconds":{"type":"number"},"loop":{"type":"boolean","default":false}}}}}}`), nil
		}
		if strings.Contains(req.URL.Host, "fal.run") {
			if req.Method == http.MethodPost {
				if err := json.NewDecoder(req.Body).Decode(&submittedBody); err != nil {
					t.Fatalf("decode fal submit body: %v", err)
				}
				return jsonResponse(`{"request_id":"req-snd-1"}`), nil
			}
			if strings.HasSuffix(req.URL.Path, "/status") {
				return jsonResponse(`{"status":"COMPLETED"}`), nil
			}
			if strings.HasSuffix(req.URL.Path, "/requests/req-snd-1") {
				return jsonResponse(`{"audio":{"url":"https://queue.fal.run/generated.mp3","content_type":"audio/mpeg"}}`), nil
			}
			// The clip the call asked for: 383 frames ≈ 10.005s for the
			// 10s request. The result measures what was delivered and
			// notices a disagreement with the requested length
			// (soundLengthNotice), so a one-frame stub would no longer be
			// the no-notice happy path.
			mp3 := append([]byte("ID3\x04\x00\x00\x00\x00\x00\x00"), mediasnifftest.MP3(383)...)
			return &http.Response{StatusCode: 200, Status: "200 OK",
				Body:   io.NopCloser(bytes.NewReader(mp3)),
				Header: http.Header{"Content-Type": []string{"audio/mpeg"}}}, nil
		}
		switch req.URL.Path {
		case "/api/show":
			return jsonResponse(`{"capabilities":[],"model_info":{},"details":{"family":"test","parameter_size":"1B"}}`), nil
		case "/api/chat":
			payload := chatPayload(t, req)
			if payload["stream"] == false {
				nonStreamCount++
				if nonStreamCount == 1 {
					return chatCompletion("harness-model", `{"needsTools":true,"responseMode":"audio","toolTask":"Create the ambient bed.","reason":"The user asked for a sound."}`), nil
				}
				prepCalls++
				body := `{"brief":"Create the ambient bed.","needsTools":true,"reason":"audio","toolCalls":[{"name":"generate_sound","content":"gentle ambient rain","duration":"10","loop":true}]}`
				if prepCalls > 1 {
					body = `{"brief":"Done.","needsTools":false,"reason":"done","toolCalls":[]}`
				}
				return chatCompletion("harness-model", body), nil
			}
			body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"Here is your ambient sound."},"done":false}`) +
				fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
			return &http.Response{StatusCode: 200, Status: "200 OK",
				Body:   io.NopCloser(strings.NewReader(body)),
				Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
		default:
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
			return nil, nil
		}
	})

	app.runChatStream(context.Background(), "request-fal-sound", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Make a gentle 10-second looping rain ambience."},
		},
	})

	if submittedBody["duration_seconds"] != float64(10) {
		t.Errorf("fal submit body duration_seconds = %v, want 10 (body: %v)", submittedBody["duration_seconds"], submittedBody)
	}
	if submittedBody["loop"] != true {
		t.Errorf("fal submit body loop = %v, want true (body: %v)", submittedBody["loop"], submittedBody)
	}

	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations: %v", err)
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation: %v", err)
	}
	assistant := detail.Turns[len(detail.Turns)-1]
	var audio *HistoryContent
	for i := range assistant.Content {
		if assistant.Content[i].Type == "audio" {
			audio = &assistant.Content[i]
		}
	}
	if audio == nil {
		t.Fatalf("assistant content has no audio artifact: %+v", assistant.Content)
	}
	if !strings.HasPrefix(audio.Path, "artifacts/") || !strings.HasSuffix(audio.Path, ".mp3") {
		t.Errorf("audio path = %q, want artifacts/*.mp3", audio.Path)
	}
	if !strings.HasPrefix(audio.Text, "/atelier-artifact/") {
		t.Errorf("hydrated audio text = %q, want /atelier-artifact/ URL (file missing?)", audio.Text)
	}
	raw, _ := json.Marshal(assistant)
	if strings.Contains(string(raw), "⚠️") {
		t.Errorf("supported duration/loop should produce no notices, got: %s", raw)
	}
}

func jsonResponse(body string) *http.Response {
	return &http.Response{StatusCode: 200, Status: "200 OK",
		Body:   io.NopCloser(strings.NewReader(body)),
		Header: http.Header{"Content-Type": []string{"application/json"}}}
}

func chatCompletion(model, content string) *http.Response {
	return jsonResponse(`{"model":"` + model + `","message":{"role":"assistant","content":` + strconv.Quote(content) + `},"done":true,"done_reason":"stop","eval_count":2}`)
}

// TestHarnessTranscribesAudioViaFal drives a turn that attaches an audio clip
// and asks for a transcription. The planner runs transcribe_audio against
// fal-ai/wizper, whose result (the transcript) flows as tool evidence into the
// primary model's reply. Covers the AttachedAudios plumbing and the
// provider-agnostic audio path (runs on an Ollama primary model — the guard
// that used to reject this was removed so transcribe works on any provider).
func TestHarnessTranscribesAudioViaFal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	keyring.MockInit()
	if err := saveFalAPIKey("fal-test-key"); err != nil {
		t.Fatalf("saveFalAPIKey: %v", err)
	}
	t.Cleanup(func() { _ = clearFalAPIKey() })

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "chat-box-model"
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig: %v", err)
	}

	// A minimal WAV data URL the user "attached".
	wav := base64.StdEncoding.EncodeToString(append([]byte("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x40\x1f\x00\x00\x40\x1f\x00\x00\x01\x00\x08\x00data\x00\x00\x00\x00"), 0x00))
	attachedAudio := "data:audio/wav;base64," + wav

	var sawTranscribeSubmit bool
	app := NewApp()
	nonStreamCount := 0
	prepCalls := 0
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if resp, ok := falTestPlatformResponse(req); ok {
			return resp, nil
		}
		if strings.Contains(req.URL.Host, "fal.run") {
			if req.Method == http.MethodPost && req.URL.Path == "/"+defaultFalTranscribeModel {
				sawTranscribeSubmit = true
				return jsonResponse(`{"request_id":"req-tr-1"}`), nil
			}
			if strings.HasSuffix(req.URL.Path, "/status") {
				return jsonResponse(`{"status":"COMPLETED"}`), nil
			}
			if strings.HasSuffix(req.URL.Path, "/requests/req-tr-1") {
				return jsonResponse(`{"text":"hello world, this is the transcript"}`), nil
			}
			t.Fatalf("unexpected fal request: %s %s", req.Method, req.URL)
			return nil, nil
		}
		switch req.URL.Path {
		case "/api/show":
			return jsonResponse(`{"capabilities":[],"model_info":{},"details":{"family":"test","parameter_size":"1B"}}`), nil
		case "/api/chat":
			payload := chatPayload(t, req)
			if payload["stream"] == false {
				nonStreamCount++
				if nonStreamCount == 1 {
					return chatCompletion("chat-box-model", `{"needsTools":true,"responseMode":"text","toolTask":"Transcribe the attached audio.","reason":"The user asked for a transcription."}`), nil
				}
				prepCalls++
				body := `{"brief":"Transcribe the clip.","needsTools":true,"reason":"transcribe","toolCalls":[{"name":"transcribe_audio"}]}`
				if prepCalls > 1 {
					body = `{"brief":"Done.","needsTools":false,"reason":"done","toolCalls":[]}`
				}
				return chatCompletion("chat-box-model", body), nil
			}
			body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"Transcript: hello world, this is the transcript"},"done":false}`) +
				fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
			return &http.Response{StatusCode: 200, Status: "200 OK",
				Body:   io.NopCloser(strings.NewReader(body)),
				Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
		default:
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
			return nil, nil
		}
	})

	app.runChatStream(context.Background(), "request-fal-transcribe", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{{
			Role:    "user",
			Content: "Transcribe this clip.",
			Audios:  []string{attachedAudio},
		}},
	})

	if !sawTranscribeSubmit {
		t.Fatal("transcribe_audio never submitted to fal — the tool did not run")
	}
	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations: %v", err)
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation: %v", err)
	}
	// The user turn must have persisted the audio attachment as an artifact, so a
	// later retry / cross-turn transcription can re-read it.
	var userAudio *HistoryContent
	for i := range detail.Turns[0].Content {
		if detail.Turns[0].Content[i].Type == "audio" {
			userAudio = &detail.Turns[0].Content[i]
		}
	}
	if userAudio == nil {
		t.Fatalf("user turn did not persist the audio attachment: %+v", detail.Turns[0].Content)
	}
	assistant := detail.Turns[len(detail.Turns)-1]
	if !strings.Contains(assistant.Content[0].Text, "hello world, this is the transcript") {
		t.Errorf("assistant reply = %q, want it to include the transcript", assistant.Content[0].Text)
	}
}

// TestHarnessMentionedAssetDrivesTranscribe pins the @-mention transport end
// to end: turn 2 of an existing conversation references a prior turn's audio
// artifact by asset ID with no direct attachment; the harness resolves it into
// the audio attachment slot, transcribe_audio submits the clip to fal, and the
// user turn persists a reference to the existing artifact rather than a copy.
func TestHarnessMentionedAssetDrivesTranscribe(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	keyring.MockInit()
	if err := saveFalAPIKey("fal-test-key"); err != nil {
		t.Fatalf("saveFalAPIKey: %v", err)
	}
	t.Cleanup(func() { _ = clearFalAPIKey() })

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "chat-box-model"
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig: %v", err)
	}

	// Seed the conversation: turn 1 user text, turn 2 assistant audio artifact
	// with real WAV bytes on disk so the mention can resolve to a data URL.
	wavBytes := append([]byte("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x40\x1f\x00\x00\x40\x1f\x00\x00\x01\x00\x08\x00data\x00\x00\x00\x00"), 0x00)
	writeSearchConversation(t, config.Storage, filepath.Join("2026", "08", "conv_mention1"),
		searchConversationFixture("conv_mention1", "Mention", "2026-08-03T10:00:00Z"),
		searchTurnFixture("turn_000001", "user", "2026-08-03T10:00:00Z",
			HistoryContent{Type: "text", Text: "make a clip"},
		),
		searchTurnFixture("turn_000002", "assistant", "2026-08-03T10:00:05Z",
			HistoryContent{Type: "text", Text: "here you go"},
			HistoryContent{Type: "audio", ArtifactID: "aud_mention1", Path: "artifacts/aud_mention1.wav", MimeType: "audio/wav"},
		),
	)
	convArtifacts := filepath.Join(config.Storage.History, "conversations", "2026", "08", "conv_mention1", "artifacts")
	if err := os.MkdirAll(convArtifacts, 0755); err != nil {
		t.Fatalf("MkdirAll artifacts: %v", err)
	}
	if err := os.WriteFile(filepath.Join(convArtifacts, "aud_mention1.wav"), wavBytes, 0644); err != nil {
		t.Fatalf("write seed artifact: %v", err)
	}

	var transcribeBody string
	app := NewApp()
	nonStreamCount := 0
	prepCalls := 0
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if resp, ok := falTestPlatformResponse(req); ok {
			return resp, nil
		}
		if strings.Contains(req.URL.Host, "fal.run") {
			if req.Method == http.MethodPost && req.URL.Path == "/"+defaultFalTranscribeModel {
				data, _ := io.ReadAll(req.Body)
				transcribeBody = string(data)
				return jsonResponse(`{"request_id":"req-mention-1"}`), nil
			}
			if strings.HasSuffix(req.URL.Path, "/status") {
				return jsonResponse(`{"status":"COMPLETED"}`), nil
			}
			if strings.HasSuffix(req.URL.Path, "/requests/req-mention-1") {
				return jsonResponse(`{"text":"transcribed from the mentioned clip"}`), nil
			}
			t.Fatalf("unexpected fal request: %s %s", req.Method, req.URL)
			return nil, nil
		}
		switch req.URL.Path {
		case "/api/show":
			return jsonResponse(`{"capabilities":[],"model_info":{},"details":{"family":"test","parameter_size":"1B"}}`), nil
		case "/api/chat":
			payload := chatPayload(t, req)
			if payload["stream"] == false {
				nonStreamCount++
				if nonStreamCount == 1 {
					return chatCompletion("chat-box-model", `{"needsTools":true,"responseMode":"text","toolTask":"Transcribe the mentioned audio.","reason":"The user asked for a transcription."}`), nil
				}
				prepCalls++
				body := `{"brief":"Transcribe the mentioned clip.","needsTools":true,"reason":"transcribe","toolCalls":[{"name":"transcribe_audio"}]}`
				if prepCalls > 1 {
					body = `{"brief":"Done.","needsTools":false,"reason":"done","toolCalls":[]}`
				}
				return chatCompletion("chat-box-model", body), nil
			}
			body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"Transcript: transcribed from the mentioned clip"},"done":false}`) +
				fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
			return &http.Response{StatusCode: 200, Status: "200 OK",
				Body:   io.NopCloser(strings.NewReader(body)),
				Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
		default:
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
			return nil, nil
		}
	})

	app.runChatStream(context.Background(), "request-fal-mention", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{{
			Role:    "user",
			Content: "Transcribe @narration take 1.",
		}},
		ConversationID:     "conv_mention1",
		ReferencedAssetIDs: []string{"aud_mention1"},
	})

	if !strings.Contains(transcribeBody, "data:audio/wav") {
		t.Fatalf("transcribe submit body did not carry the mentioned clip as audio input: %q", transcribeBody)
	}
	detail, err := getConversation(config.Storage, "conv_mention1")
	if err != nil {
		t.Fatalf("getConversation: %v", err)
	}
	// The new user turn (turn_000003) must persist a reference entry pointing
	// at the existing artifact — no byte copy, no second artifact on disk.
	var refEntry *HistoryContent
	for i := range detail.Turns[2].Content {
		if detail.Turns[2].Content[i].Type == "audio" {
			refEntry = &detail.Turns[2].Content[i]
		}
	}
	if refEntry == nil {
		t.Fatalf("user turn did not persist the mention reference: %+v", detail.Turns[2].Content)
	}
	if refEntry.ArtifactID != "aud_mention1" || refEntry.Path != "artifacts/aud_mention1.wav" {
		t.Fatalf("mention reference = id:%q path:%q, want the original artifact entry", refEntry.ArtifactID, refEntry.Path)
	}
	files, err := os.ReadDir(convArtifacts)
	if err != nil || len(files) != 1 {
		t.Fatalf("artifacts dir should hold exactly the one original artifact, got %d (err=%v)", len(files), err)
	}
}

func chatPayload(t *testing.T, req *http.Request) map[string]any {
	t.Helper()
	data, _ := io.ReadAll(req.Body)
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatalf("provider request body is not JSON: %v", err)
	}
	return payload
}

// TestHarnessExtendsAudioViaFal drives two turns of extend_audio against the
// default inpaint endpoint. Turn 1 attaches a 1s WAV and extends by 2s —
// pinning the attachment-driven source, the duration probe (the mask must sit
// at the probed clip length), the forced CDN upload (sonauto's public-URL
// rule applies to every extend model), and the mask math. Turn 2 is a bare
// follow-up with no attachment: the newest audio artifact is re-read from
// conversation history (audio's per-kind latest-wins fallback) and extended
// again.
func TestHarnessExtendsAudioViaFal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	keyring.MockInit()
	if err := saveFalAPIKey("fal-test-key"); err != nil {
		t.Fatalf("saveFalAPIKey: %v", err)
	}
	t.Cleanup(func() { _ = clearFalAPIKey() })

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "harness-model"
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig: %v", err)
	}

	// A 1s WAV the user "attached" (8 kHz mono 8-bit, 8000 payload bytes).
	attached := "data:audio/wav;base64," + base64.StdEncoding.EncodeToString(mediasnifftest.WAV(8000))
	const cdnSource = "https://v3.test.fal.media/files/abc/source.wav"

	var submitted []map[string]any
	app := NewApp()
	harnessCalls := 0
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if resp, ok := falTestPlatformResponse(req); ok {
			return resp, nil
		}
		switch {
		case strings.Contains(req.URL.String(), "storage/auth/token"):
			return jsonResponse(`{"token":"cdn-test-token","token_type":"Bearer","base_url":"https://v3.test.fal.media"}`), nil
		case strings.HasSuffix(req.URL.Path, "/files/upload"):
			if auth := req.Header.Get("Authorization"); auth != "Bearer cdn-test-token" {
				t.Errorf("upload auth = %q, want Bearer cdn-test-token", auth)
			}
			return jsonResponse(`{"access_url":"` + cdnSource + `","uploaded":true}`), nil
		case strings.Contains(req.URL.Path, "/api/openapi/"):
			// The inpaint flavor builds its body from verified endpoint
			// contracts, not the schema — an empty document suffices here.
			return jsonResponse(`{}`), nil
		case strings.Contains(req.URL.Host, "fal.run"):
			if req.Method == http.MethodPost {
				var body map[string]any
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Fatalf("decode fal submit body: %v", err)
				}
				submitted = append(submitted, body)
				return jsonResponse(fmt.Sprintf(`{"request_id":"req-ext-%d"}`, len(submitted))), nil
			}
			if strings.HasSuffix(req.URL.Path, "/status") {
				return jsonResponse(`{"status":"COMPLETED"}`), nil
			}
			if strings.Contains(req.URL.Path, "/requests/") {
				return jsonResponse(fmt.Sprintf(`{"audio":{"url":"https://queue.fal.run/extended.wav","content_type":"audio/wav"}}`)), nil
			}
			// Download: a WAV probing to exactly 1s, so turn 2's fallback
			// probe computes mask_start=1.
			return &http.Response{StatusCode: 200, Status: "200 OK",
				Body:   io.NopCloser(bytes.NewReader(mediasnifftest.WAV(8000))),
				Header: http.Header{"Content-Type": []string{"audio/wav"}}}, nil
		}
		switch req.URL.Path {
		case "/api/show":
			return jsonResponse(`{"capabilities":[],"model_info":{},"details":{"family":"test","parameter_size":"1B"}}`), nil
		case "/api/chat":
			payload := chatPayload(t, req)
			if payload["stream"] == false {
				switch payload["model"] {
				case "harness-model":
					harnessCalls++
					switch harnessCalls {
					case 1: // turn 1 triage
						return chatCompletion("harness-model", `{"needsTools":true,"responseMode":"audio","toolTask":"Extend the clip.","reason":"The user asked to extend audio."}`), nil
					case 2: // turn 1 plan
						return chatCompletion("harness-model", `{"brief":"Extend the attached clip by 2 seconds.","needsTools":true,"reason":"extend","toolCalls":[{"name":"extend_audio","content":"gentle rain continues","duration":"2"}]}`), nil
					case 3:
						return chatCompletion("harness-model", `{"brief":"Done.","needsTools":false,"reason":"done","toolCalls":[]}`), nil
					case 4: // turn 2 triage
						return chatCompletion("harness-model", `{"needsTools":true,"responseMode":"audio","toolTask":"Extend the newest clip.","reason":"The user asked to extend audio again."}`), nil
					case 5: // turn 2 plan
						return chatCompletion("harness-model", `{"brief":"Extend the newest clip by 1 second.","needsTools":true,"reason":"extend","toolCalls":[{"name":"extend_audio","content":"rain swells once more","duration":"1"}]}`), nil
					case 6:
						return chatCompletion("harness-model", `{"brief":"Done.","needsTools":false,"reason":"done","toolCalls":[]}`), nil
					}
					t.Fatalf("unexpected harness call #%d", harnessCalls)
					return nil, nil
				default:
					// Title generation runs once, on the primary model, after
					// turn 1 — not part of the harness sequence.
					return chatCompletion("chat-box-model", `"Extended rain"`), nil
				}
			}
			body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"Here is the longer clip."},"done":false}`) +
				fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
			return &http.Response{StatusCode: 200, Status: "200 OK",
				Body:   io.NopCloser(strings.NewReader(body)),
				Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
		default:
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
			return nil, nil
		}
	})

	// Turn 1: attach the clip and extend by 2s.
	app.runChatStream(context.Background(), "request-ext-1", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{{
			Role:    "user",
			Content: "Extend this clip by 2 more seconds of rain.",
			Audios:  []string{attached},
		}},
	})

	if len(submitted) < 1 {
		t.Fatal("extend_audio never submitted to fal — the tool did not run")
	}
	first := submitted[0]
	if first["audio_url"] != cdnSource {
		t.Errorf("turn 1 audio_url = %v, want the CDN-hosted source (sonauto's public-URL rule)", first["audio_url"])
	}
	if first["mask_start"] != float64(1) || first["mask_end"] != float64(3) || first["seconds_total"] != float64(3) {
		t.Errorf("turn 1 mask math (1s source + 2s) = %v", first)
	}
	if first["prompt"] != "gentle rain continues" {
		t.Errorf("turn 1 prompt = %v", first["prompt"])
	}

	conversations, err := listConversations(config.Storage)
	if err != nil || len(conversations) == 0 {
		t.Fatalf("listConversations: %v (%d)", err, len(conversations))
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation: %v", err)
	}
	turn1 := detail.Turns[len(detail.Turns)-1]
	var audio *HistoryContent
	for i := range turn1.Content {
		if turn1.Content[i].Type == "audio" {
			audio = &turn1.Content[i]
		}
	}
	if audio == nil {
		t.Fatalf("turn 1 assistant content has no audio artifact: %+v", turn1.Content)
	}
	if !strings.HasPrefix(audio.Path, "artifacts/") || !strings.HasSuffix(audio.Path, ".wav") {
		t.Errorf("turn 1 audio path = %q, want artifacts/*.wav", audio.Path)
	}
	if !strings.HasPrefix(audio.Text, "/atelier-artifact/") {
		t.Errorf("hydrated audio text = %q, want /atelier-artifact/ URL", audio.Text)
	}

	// Turn 2: a bare follow-up — the history fallback re-reads turn 1's
	// artifact (the downloaded 1s WAV) as the source.
	app.runChatStream(context.Background(), "request-ext-2", ChatRequest{
		BaseURL:        "http://ollama.test",
		Model:          "chat-box-model",
		ConversationID: conversations[0].ID,
		Messages: []ChatMessage{{
			Role:    "user",
			Content: "Extend it again by 1 second.",
		}},
	})

	if len(submitted) != 2 {
		t.Fatalf("expected 2 fal submissions, got %d", len(submitted))
	}
	second := submitted[1]
	if second["mask_start"] != float64(1) || second["mask_end"] != float64(2) || second["seconds_total"] != float64(2) {
		t.Errorf("turn 2 mask math (1s source from history + 1s) = %v", second)
	}
	if second["prompt"] != "rain swells once more" {
		t.Errorf("turn 2 prompt = %v", second["prompt"])
	}
}

// TestHarnessExtendsVideoViaFal runs the full chat turn with a video attached
// (triage → planner → generate_video → fal queue → download → final response)
// and confirms the extend turn submits its source as a fal CDN URL, not an
// inline data URI. Extend endpoints fetch video_url server-side and cannot
// read a data: URI — pixverse extend failed with file_download_error on a
// 528KB clip that stayed inline under the 1 MB threshold — so video sources
// force-host regardless of size, the upscale/reframe/restyle/lipsync rule. The
// image sibling keeps the threshold (TestHarnessAnimatesAttachedImageViaFal
// pins a data URI there).
func TestHarnessExtendsVideoViaFal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	keyring.MockInit()
	if err := saveFalAPIKey("fal-test-key"); err != nil {
		t.Fatalf("saveFalAPIKey: %v", err)
	}
	t.Cleanup(func() { _ = clearFalAPIKey() })

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "harness-model"
	config.Providers.Fal.VideoModel = defaultFalVideoModel
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig: %v", err)
	}

	// A 24-byte clip — far under the 1 MB inline threshold, the exact size
	// tier the old resolveMediaURL call kept inline and pixverse's downloader
	// rejected.
	clip := "data:video/mp4;base64," + base64.StdEncoding.EncodeToString(tinyMP4())
	const cdnSource = "https://v3.test.fal.media/files/abc/source.mp4"

	cdnUpload := false
	submittedModelPath := ""
	var submitted map[string]any
	app := NewApp()
	harnessCalls := 0
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if resp, ok := falTestPlatformResponse(req); ok {
			return resp, nil
		}
		switch {
		case strings.Contains(req.URL.String(), "storage/auth/token"):
			return jsonResponse(`{"token":"cdn-test-token","token_type":"Bearer","base_url":"https://v3.test.fal.media"}`), nil
		case strings.HasSuffix(req.URL.Path, "/files/upload"):
			if auth := req.Header.Get("Authorization"); auth != "Bearer cdn-test-token" {
				t.Errorf("upload auth = %q, want Bearer cdn-test-token", auth)
			}
			cdnUpload = true
			return jsonResponse(`{"access_url":"` + cdnSource + `","uploaded":true}`), nil
		case strings.Contains(req.URL.Path, "/api/openapi/"):
			// Minimal extend schema: a scalar video_url is all
			// resolveVideoBody needs to map the source clip.
			return jsonResponse(`{"components":{"schemas":{"ExtendVideoInput":{"type":"object","required":["video_url","prompt"],"properties":{"video_url":{"type":"string"},"prompt":{"type":"string"},"duration":{"type":"string"}}}}}}`), nil
		case strings.Contains(req.URL.Host, "fal.run"):
			if req.Method == http.MethodPost {
				submittedModelPath = req.URL.Path
				var body map[string]any
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Fatalf("decode fal submit body: %v", err)
				}
				submitted = body
				return jsonResponse(`{"request_id":"req-ext-v1"}`), nil
			}
			if strings.HasSuffix(req.URL.Path, "/status") {
				return jsonResponse(`{"status":"COMPLETED"}`), nil
			}
			if strings.Contains(req.URL.Path, "/requests/") {
				return jsonResponse(`{"video":{"url":"https://queue.fal.run/extended.mp4","content_type":"video/mp4"}}`), nil
			}
			// Download of the generated clip.
			return &http.Response{StatusCode: 200, Status: "200 OK",
				Body:   io.NopCloser(bytes.NewReader(tinyMP4())),
				Header: http.Header{"Content-Type": []string{"video/mp4"}}}, nil
		}
		switch req.URL.Path {
		case "/api/show":
			return jsonResponse(`{"capabilities":[],"model_info":{},"details":{"family":"test","parameter_size":"1B"}}`), nil
		case "/api/chat":
			payload := chatPayload(t, req)
			if payload["stream"] == false {
				switch payload["model"] {
				case "harness-model":
					harnessCalls++
					switch harnessCalls {
					case 1: // triage
						return chatCompletion("harness-model", `{"needsTools":true,"responseMode":"video","toolTask":"Extend the clip by 2 seconds.","reason":"The user asked to extend a video."}`), nil
					case 2: // plan round 1
						return chatCompletion("harness-model", `{"brief":"Extend the clip by 2 seconds.","needsTools":true,"reason":"extend","toolCalls":[{"name":"generate_video","content":"the train keeps rolling","duration":"2"}]}`), nil
					case 3: // plan round 2 — the evidence is in, wrap up
						return chatCompletion("harness-model", `{"brief":"Done.","needsTools":false,"reason":"done","toolCalls":[]}`), nil
					}
					t.Fatalf("unexpected harness call #%d", harnessCalls)
					return nil, nil
				default:
					// Title generation runs once, on the primary model, after
					// the turn — not part of the harness sequence.
					return chatCompletion("chat-box-model", `"Extended train"`), nil
				}
			}
			body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"Here is the longer clip."},"done":false}`) +
				fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
			return &http.Response{StatusCode: 200, Status: "200 OK",
				Body:   io.NopCloser(strings.NewReader(body)),
				Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
		default:
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
			return nil, nil
		}
	})

	app.runChatStream(context.Background(), "request-fal-extend-video", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{{
			Role:    "user",
			Content: "Extend this clip by 2 seconds.",
			Videos:  []string{clip},
		}},
	})

	if submitted == nil {
		t.Fatal("generate_video never submitted to fal — the tool did not run")
	}
	if submittedModelPath != "/"+defaultFalVideoExtendModel {
		t.Fatalf("submitted to %q, want the extend model %q", submittedModelPath, "/"+defaultFalVideoExtendModel)
	}
	if !cdnUpload {
		t.Fatal("expected the source clip to upload to fal's CDN — a data URI would fail pixverse's downloader")
	}
	if submitted["video_url"] != cdnSource {
		t.Fatalf("submitted video_url = %v, want the CDN-hosted source (extend endpoints cannot read data URIs)", submitted["video_url"])
	}
	if submitted["prompt"] != "the train keeps rolling" {
		t.Errorf("submitted prompt = %v", submitted["prompt"])
	}

	conversations, err := listConversations(config.Storage)
	if err != nil || len(conversations) == 0 {
		t.Fatalf("listConversations: %v (%d)", err, len(conversations))
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation: %v", err)
	}
	assistant := detail.Turns[len(detail.Turns)-1]
	hasVideo := false
	for _, c := range assistant.Content {
		if c.Type == "video" {
			hasVideo = true
		}
	}
	if !hasVideo {
		t.Fatalf("assistant turn has no video artifact: %+v", assistant.Content)
	}
}

// TestToolErrorRemediationNotice covers the pure matcher that turns failed
// tool errors into deterministic remedies: fal's billing lock yields the
// top-up notice, a remedy the model's own answer already carries is skipped,
// and repeated identical failures collapse to one line.
func TestToolErrorRemediationNotice(t *testing.T) {
	billingErr := `fal POST https://queue.fal.run/minimax/h3-max/image-to-video returned 403 Forbidden: {"detail":"User is locked. Reason: Exhausted balance. Top up your balance at fal.ai/dashboard/billing."}`
	tests := []struct {
		name    string
		results []HarnessToolResult
		answer  string
		want    string
	}{
		{
			name:    "billing lock with vague answer appends the top-up remedy",
			results: []HarnessToolResult{{Status: "failed", Error: billingErr}},
			answer:  "The request failed because the required services were inaccessible due to account limitations.",
			want:    "> ⚠️ fal.ai declined the request — the account balance is exhausted. Top up at fal.ai/dashboard/billing, then try again.",
		},
		{
			name:    "answer that already names the balance is not duplicated",
			results: []HarnessToolResult{{Status: "failed", Error: billingErr}},
			answer:  "Your fal.ai balance is exhausted — top it up and try again.",
			want:    "",
		},
		{
			name: "repeated identical failures collapse to one line",
			results: []HarnessToolResult{
				{Status: "failed", Error: billingErr},
				{Status: "failed", Error: billingErr},
			},
			answer: "It did not work.",
			want:   "> ⚠️ fal.ai declined the request — the account balance is exhausted. Top up at fal.ai/dashboard/billing, then try again.",
		},
		{
			name:    "non-fal exhausted balance is not attributed to fal",
			results: []HarnessToolResult{{Status: "failed", Error: `POST https://other.test returned 403: Exhausted balance.`}},
			answer:  "It did not work.",
			want:    "",
		},
		{
			name:    "auth failure",
			results: []HarnessToolResult{{Status: "failed", Error: "fal authentication failed: {\"detail\":\"invalid key\"}"}},
			answer:  "It did not work.",
			want:    "> ⚠️ fal.ai rejected the API key — re-enter it in Settings → Providers.",
		},
		{
			name:    "missing key",
			results: []HarnessToolResult{{Status: "failed", Error: errFalKeyNotConfigured.Error()}},
			answer:  "It did not work.",
			want:    "> ⚠️ No fal.ai API key is configured — add one in Settings → Providers to use cloud generation.",
		},
		{
			name:    "rate limit",
			results: []HarnessToolResult{{Status: "failed", Error: "fal rate limited: too many requests"}},
			answer:  "It did not work.",
			want:    "> ⚠️ fal.ai is rate-limiting this account — wait a moment and try again.",
		},
		{
			name:    "answer naming the API key skips the auth notice",
			results: []HarnessToolResult{{Status: "failed", Error: "fal authentication failed: {\"detail\":\"invalid key\"}"}},
			answer:  "The fal API key was rejected — fix it in Settings.",
			want:    "",
		},
		{
			name:    "unrelated error has no remedy",
			results: []HarnessToolResult{{Status: "failed", Error: "connection reset by peer"}},
			answer:  "It did not work.",
			want:    "",
		},
		{
			name:    "completed results are ignored",
			results: []HarnessToolResult{{Status: "completed", Error: ""}},
			answer:  "Here is your video.",
			want:    "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := toolErrorRemediationNotice(tt.results, tt.answer)
			if got != tt.want {
				t.Errorf("toolErrorRemediationNotice() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestHarnessAppendsRemediationNoticeForFalBillingError replays a recorded
// failure: a video turn whose generate_video call dies on fal's billing lock
// (403 "Exhausted balance"), and whose final model — seeing the raw error as
// evidence — paraphrases the remedy into a vague "account limitations". The
// top-up remedy must still reach the user, appended deterministically to the
// saved reply.
func TestHarnessAppendsRemediationNoticeForFalBillingError(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	keyring.MockInit()
	if err := saveFalAPIKey("fal-test-key"); err != nil {
		t.Fatalf("saveFalAPIKey: %v", err)
	}
	t.Cleanup(func() { _ = clearFalAPIKey() })

	config := defaultAppConfig()
	config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
	}
	config.Providers.Ollama.BaseURL = "http://ollama.test"
	config.Providers.Ollama.Models.Primary = "chat-box-model"
	config.Providers.Ollama.Models.Harness = "chat-box-model"
	config.Providers.Fal.VideoModel = "fal-ai/some/video-model" // registers generate_video
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig: %v", err)
	}

	app := NewApp()
	nonStreamCount := 0
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if resp, ok := falTestPlatformResponse(req); ok {
			return resp, nil
		}
		if strings.Contains(req.URL.Path, "/api/openapi/") {
			// Video schema — prompt only.
			return jsonResponse(`{"components":{"schemas":{"VideoInput":{"type":"object","required":["prompt"],"properties":{"prompt":{"type":"string"}}}}}}`), nil
		}
		if strings.Contains(req.URL.Host, "fal.run") {
			// The billing lock, verbatim from fal.
			return &http.Response{StatusCode: http.StatusForbidden, Status: "403 Forbidden",
				Body:   io.NopCloser(strings.NewReader(`{"detail":"User is locked. Reason: Exhausted balance. Top up your balance at fal.ai/dashboard/billing."}`)),
				Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
		}
		switch req.URL.Path {
		case "/api/show":
			return jsonResponse(`{"capabilities":[],"model_info":{},"details":{"family":"test","parameter_size":"1B"}}`), nil
		case "/api/chat":
			payload := chatPayload(t, req)
			if payload["stream"] == false {
				nonStreamCount++
				if nonStreamCount == 1 {
					return chatCompletion("harness-model", `{"needsTools":true,"responseMode":"video","toolTask":"Animate a bell.","reason":"The user wants a video."}`), nil
				}
				body := `{"brief":"Animate it.","needsTools":true,"reason":"video","toolCalls":[{"name":"generate_video","content":"a bronze bell swinging"}]}`
				if nonStreamCount > 2 {
					// Planning round 2 sees the failed evidence and gives up,
					// exactly like the source conversation.
					body = `{"brief":"Done.","needsTools":false,"reason":"failed","toolCalls":[]}`
				}
				return chatCompletion("harness-model", body), nil
			}
			// The final model relays the failure but paraphrases the remedy
			// away — no "balance", no billing URL.
			body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"The animation could not be completed because the required services were inaccessible due to account limitations."},"done":false}`) +
				fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
			return &http.Response{StatusCode: 200, Status: "200 OK",
				Body:   io.NopCloser(strings.NewReader(body)),
				Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
		default:
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
			return nil, nil
		}
	})

	app.runChatStream(context.Background(), "request-billing-notice", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Animate the bell swinging."},
		},
	})

	conversations, err := listConversations(config.Storage)
	if err != nil {
		t.Fatalf("listConversations: %v", err)
	}
	detail, err := getConversation(config.Storage, conversations[0].ID)
	if err != nil {
		t.Fatalf("getConversation: %v", err)
	}
	assistant := detail.Turns[len(detail.Turns)-1]
	var reply string
	for _, c := range assistant.Content {
		if c.Type == "text" {
			reply = c.Text
		}
	}
	if !strings.Contains(reply, "account limitations") {
		t.Fatalf("expected the model's vague prose in the reply, got: %q", reply)
	}
	if !strings.Contains(reply, "fal.ai/dashboard/billing") || !strings.Contains(reply, "⚠️") {
		t.Fatalf("expected the deterministic top-up remedy appended to the reply, got: %q", reply)
	}
	if strings.Count(reply, "fal.ai/dashboard/billing") != 1 {
		t.Fatalf("expected the remedy exactly once, got: %q", reply)
	}
}
