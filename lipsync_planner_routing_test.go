package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

// === Fix 1: lip_sync force-hosts media ===
//
// conv_b54423f43ab17a060948e74f (and the two before it) failed at lip_sync
// with a deterministic fal 500 "downstream_service_error" because sync-lipsync
// v3 rejects inline data:image URIs at the downstream layer. resolveMediaURL
// kept small images inline (≤1 MB), so the data URI reached fal unmodified.
// resolveMediaURLHosted force-uploads every payload regardless of size. These
// tests mirror the existing resolveMediaURL tests (fal_client_test.go:711+).

// TestResolveMediaURLHostedUploadsSmallPayload is the headline regression: a
// small payload that resolveMediaURL would keep inline is uploaded by the
// hosted variant. This is the exact size tier the lipsync 500 came from.
func TestResolveMediaURLHostedUploadsSmallPayload(t *testing.T) {
	tokenIssued := false
	fileUploaded := false
	client := newFalTestClient(t, falHandler(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(req.URL.String(), "storage/auth/token"):
			tokenIssued = true
			return jsonResp(`{"token":"cdn-test-token","token_type":"Bearer","base_url":"https://v3.test.fal.media"}`), nil
		case strings.HasSuffix(req.URL.Path, "/files/upload"):
			fileUploaded = true
			return jsonResp(`{"access_url":"https://v3.test.fal.media/files/abc/face.png"}`), nil
		default:
			t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
			return nil, nil
		}
	}))

	// tinyPNG is well under the 1 MB inline threshold; the non-hosted variant
	// would keep it inline. The hosted variant must upload it.
	got, err := client.resolveMediaURLHosted(context.Background(), tinyPNG, "image/png", "face-image.png")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "https://v3.test.fal.media/files/abc/face.png" {
		t.Fatalf("resolveMediaURLHosted(small) = %q, want the CDN access_url", got)
	}
	if !tokenIssued || !fileUploaded {
		t.Fatal("expected a CDN token + file upload for the force-host path")
	}
}

// TestResolveMediaURLHostedPassesThroughHostedURL asserts an already-hosted
// http(s) URL is NOT re-uploaded — the force-host rule only applies to inline
// payloads.
func TestResolveMediaURLHostedPassesThroughHostedURL(t *testing.T) {
	client := newFalTestClient(t, falHandler(func(req *http.Request) (*http.Response, error) {
		t.Fatalf("no HTTP calls expected for a hosted URL: %s %s", req.Method, req.URL)
		return nil, nil
	}))
	got, err := client.resolveMediaURLHosted(context.Background(), "https://v3.fal.media/files/abc/clip.mp4", "video/mp4", "x.mp4")
	if err != nil || got != "https://v3.fal.media/files/abc/clip.mp4" {
		t.Fatalf("resolveMediaURLHosted(hosted) = %q, %v — want pass-through", got, err)
	}
}

// TestResolveMediaURLHostedFallsBackToInlineOnUploadFailure asserts the hosted
// variant preserves the fail-soft contract: a CDN upload failure falls back to
// the inline data URI rather than dropping the media or erroring.
func TestResolveMediaURLHostedFallsBackToInlineOnUploadFailure(t *testing.T) {
	client := newFalTestClient(t, falHandler(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.String(), "storage/auth/token") {
			return jsonResp(`{"token":"t","token_type":"Bearer","base_url":"https://v3.test.fal.media"}`), nil
		}
		return &http.Response{StatusCode: 500, Status: "500 Internal Server Error",
			Body: io.NopCloser(strings.NewReader(`{"detail":"cdn down"}`)), Header: http.Header{}}, nil
	}))
	got, err := client.resolveMediaURLHosted(context.Background(), tinyPNG, "image/png", "face.png")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.HasPrefix(got, "data:image/") {
		t.Fatalf("expected inline data URI fallback on upload failure, got %q", got[:min(40, len(got))])
	}
}

// === Fix 2 + 3: planner media routing guidance ===

// newPlannerRegistry builds a registry with the audio-capable or non-capable
// generate_video tool so the planner guidance tests can exercise both gates.
func newPlannerRegistry(audioCapable bool) HarnessToolRegistry {
	return newHarnessToolRegistry([]HarnessToolDefinition{videoGenerationToolDefinition(AppConfig{}, audioCapable)})
}

// TestPlannerMediaRoutingGuidancePresentWhenCapable asserts the routing rule
// appears in BOTH planner prompt variants when the video model is audio-capable
// — the gap behind conv_b54423f43ab17a060948e74f, where triage routed correctly
// but the planner ignored it and ran generate_speech + lip_sync.
func TestPlannerMediaRoutingGuidancePresentWhenCapable(t *testing.T) {
	engine := newHarnessEngine(defaultAppConfig())
	registry := newPlannerRegistry(true)
	req := ChatRequest{Messages: []ChatMessage{{Role: "user", Content: "narrate this"}}}

	for name, prompt := range map[string]string{
		"json":   engine.plannerSystemPrompt(registry, req, nil, "", "", false),
		"native": engine.plannerSystemPromptNative(registry, req, nil, "", "", false),
	} {
		t.Run(name, func(t *testing.T) {
			if !strings.Contains(prompt, "call generate_video ONCE") {
				t.Fatalf("%s planner prompt should include the narration routing rule", name)
			}
			if !strings.Contains(prompt, "Do NOT chain generate_speech + lip_sync") {
				t.Fatalf("%s planner prompt should explicitly forbid the chain for narration", name)
			}
		})
	}
}

// TestPlannerMediaRoutingGuidanceAbsentWhenNotCapable asserts the rule is
// omitted when the video model cannot produce audio — the chain is the correct
// path then, so forbidding it would be wrong.
func TestPlannerMediaRoutingGuidanceAbsentWhenNotCapable(t *testing.T) {
	engine := newHarnessEngine(defaultAppConfig())
	registry := newPlannerRegistry(false)
	req := ChatRequest{Messages: []ChatMessage{{Role: "user", Content: "narrate this"}}}

	for name, prompt := range map[string]string{
		"json":   engine.plannerSystemPrompt(registry, req, nil, "", "", false),
		"native": engine.plannerSystemPromptNative(registry, req, nil, "", "", false),
	} {
		t.Run(name, func(t *testing.T) {
			if strings.Contains(prompt, "call generate_video ONCE") {
				t.Fatalf("%s planner prompt must omit the routing rule when video is not audio-capable", name)
			}
		})
	}
}

// TestPlannerMediaRoutingGuidanceIncludesFallbackRule asserts Fix 3: the
// guidance tells the planner to fall back to generate_video if lip_sync fails,
// so a single tool failure does not sink the turn when an alternative exists.
func TestPlannerMediaRoutingGuidanceIncludesFallbackRule(t *testing.T) {
	engine := newHarnessEngine(defaultAppConfig())
	registry := newPlannerRegistry(true)
	req := ChatRequest{Messages: []ChatMessage{{Role: "user", Content: "narrate this"}}}
	prompt := engine.plannerSystemPrompt(registry, req, nil, "", "", false)
	if !strings.Contains(prompt, "If a lip_sync call fails") {
		t.Fatalf("planner guidance should include the lip_sync-failure fallback rule")
	}
	if !strings.Contains(prompt, "single generate_video call") {
		t.Fatalf("planner guidance should name generate_video as the fallback")
	}
}

// TestPlannerMediaRoutingGuidanceHelperDirect covers the helper standalone:
// the narration rule gated on audio capability, the extend note present
// whenever generate_video is offered (audio-capable or not), and empty output
// only when the registry has no generate_video tool at all.
func TestPlannerMediaRoutingGuidanceHelperDirect(t *testing.T) {
	got := plannerMediaRoutingGuidance(newPlannerRegistry(false))
	if strings.Contains(got, "generate_video ONCE") {
		t.Fatalf("guidance must omit the narration rule when video is not audio-capable, got %q", got)
	}
	if !strings.Contains(got, "no separate extend_video tool") {
		t.Fatalf("guidance must keep the extend note without audio capability, got %q", got)
	}
	if got := plannerMediaRoutingGuidance(newPlannerRegistry(true)); !strings.Contains(got, "generate_video ONCE") {
		t.Fatalf("capable guidance should mention generate_video ONCE, got %q", got)
	}
	if got := plannerMediaRoutingGuidance(newHarnessToolRegistry([]HarnessToolDefinition{{Name: "read_file"}})); got != "" {
		t.Fatalf("guidance must be empty when generate_video is not offered, got %q", got)
	}
}

// TestPlannerMediaRoutingGuidanceCarvesPadAudioOutOfLengthRule is the
// regression for a recorded failure: the duration note above tells
// the planner to pass the user's stated length as the call's duration, and
// pad_audio is the one length-taking tool whose duration is a finished total —
// "Add 2s silent padding to the end" became duration:"2" on a 4.376s clip. The
// carve-out rides beside that note whenever pad_audio is offered, reaches both
// planner prompts, and stays out when the tool is not.
func TestPlannerMediaRoutingGuidanceCarvesPadAudioOutOfLengthRule(t *testing.T) {
	padOnly := newHarnessToolRegistry([]HarnessToolDefinition{padAudioToolDefinition()})
	got := plannerMediaRoutingGuidance(padOnly)
	for _, want := range []string{"pad_audio's duration is a TOTAL, not the stated length", `is duration:"6.376", never duration:"2"`, `("1 audio clip (4.376s)")`} {
		if !strings.Contains(got, want) {
			t.Fatalf("pad_audio carve-out missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Clip length is a parameter, not prose") {
		t.Fatalf("pad_audio alone must not pull in the generation length rule:\n%s", got)
	}

	// Beside the generation tools the carve-out follows the rule it excepts.
	both := newHarnessToolRegistry([]HarnessToolDefinition{padAudioToolDefinition(), videoGenerationToolDefinition(AppConfig{}, false)})
	guidance := plannerMediaRoutingGuidance(both)
	rule, carveOut := strings.Index(guidance, "Clip length is a parameter, not prose"), strings.Index(guidance, "pad_audio's duration is a TOTAL")
	if rule < 0 || carveOut < rule {
		t.Fatalf("the carve-out must follow the length rule it excepts (rule at %d, carve-out at %d):\n%s", rule, carveOut, guidance)
	}
	if got := plannerMediaRoutingGuidance(newPlannerRegistry(false)); strings.Contains(got, "pad_audio's duration is a TOTAL") {
		t.Fatalf("a registry without pad_audio must carry no carve-out:\n%s", got)
	}

	engine := newHarnessEngine(defaultAppConfig())
	req := ChatRequest{Messages: []ChatMessage{{Role: "user", Content: "Add 2s silent padding to the end of @aud_1a2b3c4d"}}}
	for name, prompt := range map[string]string{
		"json":   engine.plannerSystemPrompt(padOnly, req, nil, "pad_audio with duration 2 seconds at the end of @aud_1a2b3c4d", "text", false),
		"native": engine.plannerSystemPromptNative(padOnly, req, nil, "pad_audio with duration 2 seconds at the end of @aud_1a2b3c4d", "text", false),
	} {
		if !strings.Contains(prompt, "pad_audio's duration is a TOTAL, not the stated length") {
			t.Fatalf("%s planner prompt missing the pad_audio carve-out", name)
		}
	}
}

// TestPlannerMediaRoutingGuidanceIncludesExtendNote is the regression for
// conv_b387ee0cf745e471d71e3207: triage routed the extend turn correctly, but
// the planner hallucinated a nonexistent extend_video tool in native tool mode
// (names are not enum-locked there) until the planning loop gave up. The extend
// note must reach BOTH planner prompt variants whenever generate_video is
// offered — including a non-audio-capable video model, which is exactly the
// registry shape where the narration rule stays out.
func TestPlannerMediaRoutingGuidanceIncludesExtendNote(t *testing.T) {
	engine := newHarnessEngine(defaultAppConfig())
	req := ChatRequest{Messages: []ChatMessage{{Role: "user", Content: "extend this video by 7s"}}}

	for _, audioCapable := range []bool{true, false} {
		registry := newPlannerRegistry(audioCapable)
		for name, prompt := range map[string]string{
			"json":   engine.plannerSystemPrompt(registry, req, nil, "", "", false),
			"native": engine.plannerSystemPromptNative(registry, req, nil, "", "", false),
		} {
			capability := "audio-capable"
			if !audioCapable {
				capability = "not audio-capable"
			}
			t.Run(capability+"/"+name, func(t *testing.T) {
				if !strings.Contains(prompt, "there is no separate extend_video tool") {
					t.Fatalf("%s planner prompt should name generate_video as the extend tool", name)
				}
			})
		}
	}
}

// TestPlannerMediaRoutingGuidanceIncludesDurationNote is the regression for
// conv_9639d9f6dbc3c6be9c09bc05: the user asked for "a 3s video", the planner
// dropped the length entirely (no duration param, not even prose), and the
// executor filled the gap with the configured default — a clip three times
// the requested length. A stated length must ride the call's duration
// parameter, and the note rides every length-taking generation tool.
func TestPlannerMediaRoutingGuidanceIncludesDurationNote(t *testing.T) {
	got := plannerMediaRoutingGuidance(newPlannerRegistry(false))
	if !strings.Contains(got, "Clip length is a parameter, not prose") {
		t.Fatalf("guidance must teach the duration parameter rule, got %q", got)
	}
	if !strings.Contains(got, `duration:"3"`) {
		t.Fatalf("the rule should carry a concrete duration example, got %q", got)
	}
	if got := plannerMediaRoutingGuidance(newHarnessToolRegistry([]HarnessToolDefinition{{Name: "generate_speech"}})); strings.Contains(got, "Clip length") {
		t.Fatalf("generate_speech takes no duration; the note must stay out, got %q", got)
	}
	if got := plannerMediaRoutingGuidance(newHarnessToolRegistry([]HarnessToolDefinition{{Name: "read_file"}})); strings.Contains(got, "Clip length") {
		t.Fatalf("guidance must be empty without a length-taking tool, got %q", got)
	}
}

// TestPlannerMediaRoutingGuidanceIncludesKeyframesNote is the regression for
// conv_3bf4561b7c7dbb19316e2936: triage routed the turn as a two-frame
// transition, but the planner authored the generate_video call without
// imageRole — only prompt prose — and the executor's default diagnosis sent
// both frames as loose reference media, so the paid clip's ending was never
// anchored to the frame the user named as the end. A transition is a
// structured role like the duration: it must ride the call, and the note
// rides generate_video only.
func TestPlannerMediaRoutingGuidanceIncludesKeyframesNote(t *testing.T) {
	got := plannerMediaRoutingGuidance(newPlannerRegistry(false))
	if !strings.Contains(got, "A start→end transition is a parameter, not prose") {
		t.Fatalf("guidance must teach the keyframes role rule, got %q", got)
	}
	if !strings.Contains(got, `imageRole:"keyframes"`) {
		t.Fatalf("the rule should name the parameter, got %q", got)
	}
	if !strings.Contains(got, `openingFrame:"second"`) {
		t.Fatalf("the rule should carry the opening-frame example, got %q", got)
	}
	if got := plannerMediaRoutingGuidance(newHarnessToolRegistry([]HarnessToolDefinition{{Name: "generate_image"}})); strings.Contains(got, "start→end transition") {
		t.Fatalf("generate_image takes no keyframes role; the note must stay out, got %q", got)
	}
}

// TestPlannerMediaRoutingGuidancePromptCompletenessRule pins the
// conv_f20d9814014b5f5204178459 rule: the user asked for "no lip movement",
// the planner read it as a tool-choice reason, and the generate_video prompt
// it wrote never mentioned lips — the constraint died in the rewrite on a paid
// generation. The note must ride whenever ANY prompt-authored generation tool
// is offered (the loss is the same everywhere) and stay out of a registry
// with only exact-parameter tools.
func TestPlannerMediaRoutingGuidancePromptCompletenessRule(t *testing.T) {
	for _, registry := range []HarnessToolRegistry{
		newPlannerRegistry(false),
		newPlannerRegistry(true),
		newHarnessToolRegistry([]HarnessToolDefinition{{Name: "generate_image"}}),
		newHarnessToolRegistry([]HarnessToolDefinition{{Name: "generate_speech"}}),
	} {
		got := plannerMediaRoutingGuidance(registry)
		for _, phrase := range []string{"cannot see this conversation", "NEGATIVE ones", "no lip movement"} {
			if !strings.Contains(got, phrase) {
				t.Fatalf("guidance with a prompt-authored generation tool must carry %q, got %q", phrase, got)
			}
		}
	}
	if got := plannerMediaRoutingGuidance(newHarnessToolRegistry([]HarnessToolDefinition{{Name: "read_file"}})); strings.Contains(got, "cannot see this conversation") {
		t.Fatalf("a registry without prompt-authored generation tools must not carry the rule, got %q", got)
	}

	engine := newHarnessEngine(defaultAppConfig())
	req := ChatRequest{Messages: []ChatMessage{{Role: "user", Content: "make a video"}}}
	registry := newPlannerRegistry(false)
	for name, prompt := range map[string]string{
		"json":   engine.plannerSystemPrompt(registry, req, nil, "", "", false),
		"native": engine.plannerSystemPromptNative(registry, req, nil, "", "", false),
	} {
		if !strings.Contains(prompt, "NEGATIVE ones") {
			t.Fatalf("%s planner prompt must carry the prompt-completeness rule", name)
		}
	}
}

// TestPlannerMediaRoutingGuidanceConstraintRetryRule pins the generation-
// constraint retry note (conv_2d4937338a9bd96d05420e98): a generate_image 422
// naming the model's output-area window came back with a planning round still
// available and the planner apologized instead of resending the call with
// explicit width/height inside the named range. The note rides the same
// registry gate as the media-routing notes — present whenever a generation
// tool is offered, absent from a non-media registry.
func TestPlannerMediaRoutingGuidanceConstraintRetryRule(t *testing.T) {
	if got := plannerMediaRoutingGuidance(newPlannerRegistry(false)); !strings.Contains(got, "Generation constraint failures") {
		t.Fatalf("guidance must teach the constraint retry when generate_video is offered, got %q", got)
	}
	imageOnly := newHarnessToolRegistry([]HarnessToolDefinition{{Name: "generate_image"}})
	if got := plannerMediaRoutingGuidance(imageOnly); !strings.Contains(got, "Generation constraint failures") {
		t.Fatalf("guidance must teach the constraint retry when generate_image is offered, got %q", got)
	}
	if got := plannerMediaRoutingGuidance(newHarnessToolRegistry([]HarnessToolDefinition{{Name: "read_file"}})); got != "" {
		t.Fatalf("guidance must stay empty without a generation tool, got %q", got)
	}
	constrained := plannerMediaRoutingGuidance(newPlannerRegistry(true))
	for _, phrase := range []string{"inside the stated window", "explicit width and height", "adjusted retry fails"} {
		if !strings.Contains(constrained, phrase) {
			t.Fatalf("constraint guidance must carry %q, got %q", phrase, constrained)
		}
	}
}
