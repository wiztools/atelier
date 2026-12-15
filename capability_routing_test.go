package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// writeSchemaFixture copies a testdata fal schema into the schema-cache
// directory the SchemaCache reads from, simulating a warm disk cache. This
// avoids going to the network for capability detection tests. FetchedAt is set
// to now so readFresh treats the entry as within TTL (a zero FetchedAt would be
// seen as expired and trigger a re-fetch).
func writeSchemaFixture(t *testing.T, cacheDir, modelID, fixtureName string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "fal-schemas", fixtureName+".json"))
	if err != nil {
		t.Fatal(err)
	}
	entry, err := json.Marshal(cachedSchema{FetchedAt: time.Now(), Raw: raw})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cacheDir, sanitizeModelID(modelID)+".json")
	if err := os.WriteFile(path, entry, 0o644); err != nil {
		t.Fatal(err)
	}
}

// --- Fix #1: capability helper ---

// TestVideoModelSupportsAudio_TrueWhenSchemaHasGenerateAudio seeds the disk
// cache with the Veo 3.1 schema (which declares generate_audio) and asserts the
// helper detects the capability. All three resolved video models are pinned to
// the fixture-backed id so the result is deterministic.
func TestVideoModelSupportsAudio_TrueWhenSchemaHasGenerateAudio(t *testing.T) {
	dir := t.TempDir()
	const model = "veo/test"
	writeSchemaFixture(t, filepath.Join(dir, "schema-cache"), model, "veo3.1")

	app := NewApp()
	config := defaultAppConfig()
	config.Storage.Root = dir
	config.Providers.Fal.VideoModel = model
	config.Providers.Fal.VideoImageModel = model
	config.Providers.Fal.VideoExtendModel = model

	if !videoModelSupportsAudio(context.Background(), config, app) {
		t.Fatal("expected videoModelSupportsAudio=true for a model whose schema has generate_audio")
	}
}

// TestVideoModelSupportsAudio_FalseWhenSchemaLacksGenerateAudio sets ALL three
// resolved video models to a fixture-backed id with the Kling image-to-video
// schema (no generate_audio field), so the result is deterministic regardless of
// whether the test machine has a fal key (which would let the helper fetch real
// schemas for the default model ids).
func TestVideoModelSupportsAudio_FalseWhenSchemaLacksGenerateAudio(t *testing.T) {
	dir := t.TempDir()
	const model = "kling/test"
	writeSchemaFixture(t, filepath.Join(dir, "schema-cache"), model, "kling-image-to-video")

	app := NewApp()
	config := defaultAppConfig()
	config.Storage.Root = dir
	// Pin all three resolved video models so the helper never falls back to a
	// default id whose real schema could be fetched over the network.
	config.Providers.Fal.VideoModel = model
	config.Providers.Fal.VideoImageModel = model
	config.Providers.Fal.VideoExtendModel = model

	if videoModelSupportsAudio(context.Background(), config, app) {
		t.Fatal("expected videoModelSupportsAudio=false for a model without generate_audio")
	}
}

// TestVideoModelSupportsAudio_FalseWhenAppNil asserts the helper degrades
// gracefully (returns false, no panic) when no App is available — the path
// tests and the gateway rebuild take.
func TestVideoModelSupportsAudio_FalseWhenAppNil(t *testing.T) {
	config := defaultAppConfig()
	config.Providers.Fal.VideoModel = "anything"
	if videoModelSupportsAudio(context.Background(), config, nil) {
		t.Fatal("expected false with nil app")
	}
}

// TestVideoModelSupportsAudio_FalseWhenSchemaMissing asserts that when no
// schema is available for any configured model (cold cache, unreachable fetch),
// the helper reports false rather than erroring. All three video models are
// pinned to a non-existent id so no real schema can be fetched — this keeps the
// test deterministic even on a machine with a fal key in the keychain.
func TestVideoModelSupportsAudio_FalseWhenSchemaMissing(t *testing.T) {
	dir := t.TempDir()
	app := NewApp()
	config := defaultAppConfig()
	config.Storage.Root = dir
	const ghost = "fal-ai/test-ghost-model-does-not-exist"
	config.Providers.Fal.VideoModel = ghost
	config.Providers.Fal.VideoImageModel = ghost
	config.Providers.Fal.VideoExtendModel = ghost
	if videoModelSupportsAudio(context.Background(), config, app) {
		t.Fatal("expected false when the schema is unavailable for every configured model")
	}
}

// TestVideoModelSupportsAudio_RunwareReadsTheIndexAudioTag pins the Runware
// branch: its video schemas carry no generate_audio toggle, so the capability
// comes from the public models index, whose "audio" tag marks the packagings
// that render synchronized audio from the prompt. One recorded conversation is
// the failure being fixed: with the branch hard-wired false, the planner never
// learned that MiniMax H3 can voice a line itself, called generate_video
// without the spoken text, and paid for a separate generate_speech clip the
// turn then delivered unassembled.
func TestVideoModelSupportsAudio_RunwareReadsTheIndexAudioTag(t *testing.T) {
	resetIndex := func() {
		runwareIndexCache.Lock()
		runwareIndexCache.models, runwareIndexCache.fetchedAt = nil, time.Time{}
		runwareIndexCache.Unlock()
	}
	resetIndex()
	t.Cleanup(resetIndex)

	const audioModel, silentModel = "minimax:h3@0", "klingai:kling-video@4.0"
	app := NewApp()
	app.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return runwareResponseOf(200, `[
			{"id":"minimax-h3","air":"`+audioModel+`","name":"MiniMax H3","status":"live","capabilities":["text-to-video","image-to-video","audio"]},
			{"id":"klingai-video-4-0","air":"`+silentModel+`","name":"Kling VIDEO 4.0","status":"live","capabilities":["text-to-video","image-to-video"]}
		]`), nil
	})
	pinned := func(model string) AppConfig {
		config := mergeAppConfig(AppConfig{Models: ConfigModels{VideoProvider: "runware"}})
		config.Providers.Runware.VideoModel = model
		config.Providers.Runware.VideoImageModel = model
		config.Providers.Runware.VideoExtendModel = model
		return config
	}

	if !videoModelSupportsAudio(context.Background(), pinned(audioModel), app) {
		t.Fatal("an index entry tagged \"audio\" must report audio capability")
	}
	if videoModelSupportsAudio(context.Background(), pinned(silentModel), app) {
		t.Fatal("an untagged index entry must not report audio capability")
	}
	if videoModelSupportsAudio(context.Background(), pinned(audioModel), nil) {
		t.Fatal("expected false with nil app")
	}

	// An unreachable index fails closed to the generic description.
	resetIndex()
	app.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return runwareResponseOf(500, `{}`), nil
	})
	if videoModelSupportsAudio(context.Background(), pinned(audioModel), app) {
		t.Fatal("expected false when the models index is unavailable")
	}
}

// --- Fix #1: capability-aware descriptions ---

func TestVideoGenerationDescription_AudioCapableSteersToSingleCall(t *testing.T) {
	desc := videoGenerationDescription(true)
	if !strings.Contains(desc, "synchronized audio") {
		t.Fatalf("audio-capable description should mention synchronized audio: %q", desc)
	}
	if !strings.Contains(desc, "prefer a single generate_video") {
		t.Fatalf("audio-capable description should steer away from the chain: %q", desc)
	}
	// A thought spoken with no lip movement stays a single call, phrased as a
	// voice-over — otherwise the model animates the line as on-screen speech.
	if !strings.Contains(desc, "inner monologue") || !strings.Contains(desc, "lips stay still") {
		t.Fatalf("audio-capable description should teach the inner-voice phrasing: %q", desc)
	}
}

func TestVideoGenerationDescription_NotCapableOmitsAudioHint(t *testing.T) {
	desc := videoGenerationDescription(false)
	if strings.Contains(desc, "synchronized audio") {
		t.Fatalf("non-audio description must not claim audio capability: %q", desc)
	}
}

func TestSpeechGenerationDescription_ChainHintOnlyWhenVideoLacksAudio(t *testing.T) {
	withHint := speechGenerationDescription(false, "fal")
	withoutHint := speechGenerationDescription(true, "fal")
	if !strings.Contains(withHint, "carries forward to lip_sync") {
		t.Fatalf("non-audio-video description should explain the chain: %q", withHint)
	}
	if !strings.Contains(withHint, "generate_speech") {
		t.Fatalf("chain hint should name generate_speech: %q", withHint)
	}
	if strings.Contains(withoutHint, "carries forward") {
		t.Fatalf("audio-capable-video description should not mention the chain: %q", withoutHint)
	}
}

func TestSoundEffectsDescriptionHasNoChainHint(t *testing.T) {
	desc := soundEffectsGenerationDescription("fal")
	if strings.Contains(desc, "lip_sync") {
		t.Fatalf("sound description must not suggest the speech-only lip_sync chain: %q", desc)
	}
	if !strings.Contains(desc, "sound effect") || !strings.Contains(desc, "music") {
		t.Fatalf("sound description should cover both music and sound effects: %q", desc)
	}
}

func TestLipsyncDescription_ChainHintOnlyWhenVideoLacksAudio(t *testing.T) {
	withHint := lipsyncDescription(false)
	withoutHint := lipsyncDescription(true)
	if !strings.Contains(withHint, "carries forward automatically") {
		t.Fatalf("non-audio-video lip_sync description should explain generated-audio carry: %q", withHint)
	}
	if strings.Contains(withoutHint, "carries forward") {
		t.Fatalf("audio-capable-video lip_sync description should not mention carry: %q", withoutHint)
	}
}

// TestRegistryVideoAudioCapableReflectsDescription asserts the registry
// predicate reads the capability from the generate_video description (the
// single source of truth), so triage's conditional hint cannot drift from the
// description the planner sees.
func TestRegistryVideoAudioCapableReflectsDescription(t *testing.T) {
	capable := newHarnessToolRegistry([]HarnessToolDefinition{videoGenerationToolDefinition(AppConfig{}, true)})
	if !capable.VideoAudioCapable() {
		t.Fatal("VideoAudioCapable should be true when generate_video is audio-capable")
	}
	notCapable := newHarnessToolRegistry([]HarnessToolDefinition{videoGenerationToolDefinition(AppConfig{}, false)})
	if notCapable.VideoAudioCapable() {
		t.Fatal("VideoAudioCapable should be false when generate_video is not audio-capable")
	}
	// Absent generate_video → false, not a crash.
	empty := newHarnessToolRegistry(nil)
	if empty.VideoAudioCapable() {
		t.Fatal("VideoAudioCapable should be false when generate_video is absent")
	}
}

// --- Fix #2: triage routing hint ---

// TestTriageSystemPromptRoutingHintConditional asserts the narration-routing
// hint appears ONLY when the registry's generate_video is audio-capable. The
// hint itself must reference generate_video / lip_sync (the tool names), not a
// specific model id — checked against the hint sentence in isolation since the
// broader tool description legitimately mentions "Veo extend".
func TestTriageSystemPromptRoutingHintConditional(t *testing.T) {
	capable := newHarnessToolRegistry([]HarnessToolDefinition{videoGenerationToolDefinition(AppConfig{}, true)})
	with := triageSystemPrompt(capable, nil, "/tmp/ws", false)
	if !strings.Contains(with, "route to generate_video alone") {
		t.Fatalf("triage prompt should include the narration-routing hint when video is audio-capable")
	}
	// The routing hint is the capability-conditional paragraph; assert it names
	// tools, not models. Isolate just that paragraph — the rest of the prompt
	// (the generate_video tool description) legitimately says "Veo extend".
	hintStart := strings.Index(with, "When the user wants speech")
	if hintStart < 0 {
		t.Fatalf("could not locate routing hint in triage prompt")
	}
	hintEnd := strings.Index(with[hintStart:], "Set needsTools true")
	if hintEnd < 0 {
		hintEnd = len(with[hintStart:])
	}
	hint := with[hintStart : hintStart+hintEnd]
	for _, bad := range []string{"seedance", "veo", "kling"} {
		if strings.Contains(strings.ToLower(hint), bad) {
			t.Fatalf("routing hint must not name model %q: %q", bad, hint)
		}
	}

	notCapable := newHarnessToolRegistry([]HarnessToolDefinition{videoGenerationToolDefinition(AppConfig{}, false)})
	without := triageSystemPrompt(notCapable, nil, "/tmp/ws", false)
	if strings.Contains(without, "route to generate_video alone") {
		t.Fatalf("triage prompt must omit the routing hint when video is not audio-capable")
	}
}

// TestTriagePromptListsAudioTools asserts that with the audio tools
// registered, triage's catalog and its responseMode "audio" guidance name
// generate_speech, generate_sound, generate_voice, extend_audio, AND
// add_sound_effects — the planner picks between them, so triage must surface
// all five. Also pins that the old combined generate_audio name is gone from
// the catalog.
func TestTriagePromptListsAudioTools(t *testing.T) {
	registry := newHarnessToolRegistry([]HarnessToolDefinition{
		speechGenerationToolDefinition(false, "fal"),
		soundEffectsGenerationToolDefinition("fal"),
		voiceGenerationToolDefinition(),
		extendAudioToolDefinition("fal"),
		soundEffectsVideoToolDefinition("fal"),
	})
	catalog := registry.PromptCatalog()
	for _, want := range []string{"generate_speech", "generate_sound", "generate_voice", "extend_audio", "add_sound_effects"} {
		if !strings.Contains(catalog, want) {
			t.Fatalf("tool catalog missing %q:\n%s", want, catalog)
		}
	}
	prompt := triageSystemPrompt(registry, nil, "/tmp/ws", false)
	if !strings.Contains(prompt, "generate_speech, generate_dialogue, generate_sound, generate_voice, extend_audio, or add_sound_effects tool") {
		t.Fatalf("audio-mode guidance should name all six audio tools:\n%s", prompt)
	}
	// A multi-speaker conversation is generate_dialogue's: the prompt names it
	// for the planner and forbids the one-voice reading of a two-voice script,
	// with the per-speaker fallback for when the tool is not offered.
	if !strings.Contains(prompt, "A CONVERSATION between two or more voices is generate_dialogue's") {
		t.Fatalf("audio-mode guidance should route a conversation to generate_dialogue:\n%s", prompt)
	}
	// In one recorded conversation, a "create tts voice" brief was routed to
	// text as "not directly executable" and the reply invented a vocal spec
	// instead of generating the voice. The prompt must split the lookalike
	// asks: designing a voice is generate_voice's, speaking text is
	// generate_speech's.
	if !strings.Contains(prompt, "never generate_speech's") {
		t.Fatalf("audio-mode guidance should route voice design to generate_voice:\n%s", prompt)
	}
	// Generated sound for an attached video (add_sound_effects) must not be
	// confused with the replace_audio mediaEdit: the sound is generated from
	// the picture, not provided by the user.
	if !strings.Contains(prompt, "sound effects ONTO an attached video") {
		t.Fatalf("audio-mode guidance should route video sound effects to add_sound_effects:\n%s", prompt)
	}
	// In one recorded conversation a small harness model routed a bare "extend
	// this clip by 20s" (clip attached) to text mode to ask what the addition
	// should sound like. The prompt must connect attached clips to extend_audio
	// and bless the description-less request.
	if !strings.Contains(prompt, "extend_audio can extend an attached audio clip") {
		t.Fatalf("attachments line should name extend_audio:\n%s", prompt)
	}
	if !strings.Contains(prompt, `do not route it to "text" to ask what the added audio should sound like`) {
		t.Fatalf("audio-mode guidance should bless bare extend requests:\n%s", prompt)
	}
	if strings.Contains(prompt, "generate_audio") {
		t.Fatalf("the retired generate_audio tool name must not appear in the triage prompt:\n%s", prompt)
	}
}

// TestTriagePromptRoutesSilencePaddingToPadAudio pins the routing carve-out
// between cloud extend_audio (generates new sound) and local pad_audio (pads
// with silence/empty fillers to a target length via ffmpeg). Without the
// carve-out, "extend for 5s with empty fillers at the end" falls into audio
// mode and bills extend_audio for generated sound.
func TestTriagePromptRoutesSilencePaddingToPadAudio(t *testing.T) {
	registry := newHarnessToolRegistry([]HarnessToolDefinition{
		extendAudioToolDefinition("fal"),
		padAudioToolDefinition(),
	})
	prompt := triageSystemPrompt(registry, nil, "/tmp/ws", false)
	for _, want := range []string{
		"pad_audio",
		"empty fillers",
		"pad_audio can pad an attached audio clip with silence",
		`route it as a mediaEdit with responseMode "text" and name pad_audio in toolTask instead of extend_audio`,
		// The stated amount is not the total —
		// it is added to the clip's length, which the note states.
		`so "add 2s of silence" to a 4.376s clip is written duration:"6.376", never duration:"2"`,
		`the "[Attachments: ...]" / "[Available media: ...]" note states that length ("1 audio clip (4.376s)")`,
		"never from a clip remembered from an earlier turn",
		// The audio bullet's "length to add → duration:N" rule is for
		// generated length and must not be applied to silence padding.
		"silence padding is the one case where the stated number is an amount to add and pad_audio's duration is the finished total",
		// The attachment paragraph teaches where the length comes from.
		`The note states each audio clip's length too ("1 audio clip (4.376s)")`,
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("triage prompt missing %q:\n%s", want, prompt)
		}
	}
}

// TestTriagePromptBaresVideoExtendAsVideoMode pins the video sibling of the
// audio-extend guidance above: in one recorded turn, a bare "extend this video
// by 5s" follow-up with no attachment, was routed to text mode because the
// small harness model reasoned "there is no 'extend_video' tool" — no tool ran,
// and the primary model claimed in prose that the extension happened. The
// prompt must teach that generate_video IS the extend tool, that the source
// clip is fetched from history when not attached, and that the video-mode
// enumeration itself names extension.
func TestTriagePromptBaresVideoExtendAsVideoMode(t *testing.T) {
	registry := newHarnessToolRegistry([]HarnessToolDefinition{videoGenerationToolDefinition(AppConfig{}, false)})
	prompt := triageSystemPrompt(registry, nil, "/tmp/ws", false)
	if !strings.Contains(prompt, "create, animate, extend, restyle, or render a video") {
		t.Fatalf("video-mode enumeration should name extension and restyling:\n%s", prompt)
	}
	if !strings.Contains(prompt, "there is no separate extend_video tool") {
		t.Fatalf("video-mode guidance should preempt the invented-tool-name reasoning:\n%s", prompt)
	}
	if !strings.Contains(prompt, "fetching the source from conversation history when it is not attached") {
		t.Fatalf("video-mode guidance should cover the unattached recent-clip case:\n%s", prompt)
	}
	if !strings.Contains(prompt, `do not route it to "text" and describe the extension as if it happened`) {
		t.Fatalf("video-mode guidance should forbid prose claims of success:\n%s", prompt)
	}
}

// TestTriagePromptExplainsAvailableMediaNote pins the grounding contract for
// the second bracketed note: the prompt must define "[Available media: ...]",
// say where the media comes from (@-mentions or the conversation's recent
// artifacts), tie bare extend/continue/animate references to media mode, and
// guard against over-routing (the note alone doesn't mean the user wants new
// media).
func TestTriagePromptExplainsAvailableMediaNote(t *testing.T) {
	registry := newHarnessToolRegistry([]HarnessToolDefinition{videoGenerationToolDefinition(AppConfig{}, false)})
	prompt := triageSystemPrompt(registry, nil, "/tmp/ws", false)
	for _, want := range []string{
		`"[Available media: ...]"`,
		"resolved from @-mentioned assets or the conversation's recent artifacts",
		`never in "text" as feedback or description`,
		"it does not by itself mean the user wants new media",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("triage prompt missing %q:\n%s", want, prompt)
		}
	}
}

// TestTriageChatTurnGroundsHistoryVideoForExtend reproduces the routing half of
// a recorded failure: after an earlier generate_video turn, a bare "Extend this
// video: ..." follow-up with no attachment was routed to text mode as "feedback
// on the previous response format" — the routing model had no evidence any
// video existed (assistant media is stripped from history and generated
// artifacts never ride back as attachments). resolveTurnMedia's history
// fallback holds the clip, so triage must surface it as an "[Available media: 1
// video]" note on the latest user message while still keeping the bytes out of
// the routing request.
func TestTriageChatTurnGroundsHistoryVideoForExtend(t *testing.T) {
	var requestBodies []string
	app := NewApp()
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		data, _ := io.ReadAll(req.Body)
		requestBodies = append(requestBodies, string(data))
		decision := `{"needsTools":true,"responseMode":"video","toolTask":"generate_video extends the recent clip","reason":"extend request with a recent video"}`
		body := `{"model":"chat-box-model","message":{"role":"assistant","content":` + strconv.Quote(decision) + `},"done":true,"done_reason":"stop","eval_count":1}`
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	})
	engine := newHarnessEngine(defaultAppConfig(), app)
	historyVideo := "data:video/mp4;base64,SElTVE9SWVZJREVP" // sentinel bytes — must never reach the routing model
	decision, _, _ := engine.triageChatTurn(context.Background(), ChatRequest{
		BaseURL: "http://ollama.test",
		Messages: []ChatMessage{
			{Role: "user", Content: `Create video: The character comes inside the house and sits in the couch reading.`},
			{Role: "assistant", Content: "The video has been generated based on your request."},
			{Role: "user", Content: "Extend this video: the girl experiences earthquake like rumble noise, and everything around her starts shaking."},
		},
	}, harnessTarget{model: "chat-box-model", provider: "ollama"}, nil, nil, turnMediaSlots{videos: []string{historyVideo}})
	if decision.Error != "" || !decision.NeedsTools || decision.ResponseMode != "video" {
		t.Fatalf("decision = %+v, want the clean video+tools routing", decision)
	}
	if len(requestBodies) != 1 {
		t.Fatalf("routing calls = %d, want 1", len(requestBodies))
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(requestBodies[0]), &payload); err != nil {
		t.Fatalf("routing request is not JSON: %v", err)
	}
	wireMessages, _ := payload["messages"].([]any)
	lastUser := ""
	for i := len(wireMessages) - 1; i >= 0; i-- {
		if msg, _ := wireMessages[i].(map[string]any); msg["role"] == "user" {
			lastUser, _ = msg["content"].(string)
			break
		}
	}
	if !strings.HasPrefix(lastUser, "[Available media: 1 video]\n") {
		t.Fatalf("latest user message = %q, want it to lead with the available-media note", lastUser)
	}
	if strings.HasPrefix(lastUser, "[Attachments:") {
		t.Fatalf("nothing was attached — latest user message = %q must carry no attachment note", lastUser)
	}
	if strings.Contains(requestBodies[0], "SElTVE9SWVZJREVP") {
		t.Fatalf("history video bytes must stay out of the routing request:\n%s", requestBodies[0])
	}
}

// --- Fix #6 (backstop): findNative nil-schema safety ---

func TestFindNativeNilSchemaReturnsFalse(t *testing.T) {
	if _, _, ok := findNative(nil, builtinFalOverrides(), "video", "any", "generateAudio"); ok {
		t.Fatal("findNative must return false on a nil schema, not panic")
	}
	if _, _, ok := findNative(nil, builtinFalOverrides(), "video", "any", "prompt"); ok {
		t.Fatal("findNative must return false on a nil schema for any canonical param")
	}
}

// --- Fix #3: temp-file → data-URL conversion ---

// TestTempAudioFileAsDataURL_RoundTrip writes a real MP3-frame-sync header to a
// temp file and asserts the helper produces a playable data URL the lip_sync /
// transcribe_audio tools accept. This is the conversion that makes generated
// audio consumable by a later tool in the same turn.
func TestTempAudioFileAsDataURL_RoundTrip(t *testing.T) {
	// Minimal MP3 frame sync header (0xFF 0xE0) so isAudioBytes returns true.
	audio := []byte{0xFF, 0xE0, 0x00, 0x00, 'd', 'u', 'm', 'm', 'y'}
	tmp, err := os.CreateTemp("", "atelier-audio-*.mp3")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(audio); err != nil {
		t.Fatal(err)
	}
	tmp.Close()

	dataURL, err := tempAudioFileAsDataURL(tmp.Name(), "audio/mpeg")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.HasPrefix(dataURL, "data:audio/mpeg;base64,") {
		t.Fatalf("expected audio data URL, got %q", dataURL)
	}
}

// TestTempAudioFileAsDataURL_EmptyPathReturnsEmpty asserts the helper yields
// ("", nil) for a missing temp path — the swallow-error contract that keeps a
// missing media result from failing the whole tool batch.
func TestTempAudioFileAsDataURL_EmptyPathReturnsEmpty(t *testing.T) {
	dataURL, err := tempAudioFileAsDataURL("", "audio/mpeg")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if dataURL != "" {
		t.Fatalf("expected empty data URL for empty path, got %q", dataURL)
	}
}

// TestTempAudioFileAsDataURL_NonAudioReturnsEmpty asserts a temp file that
// isn't audio yields ("", nil) rather than a malformed data URL.
func TestTempAudioFileAsDataURL_NonAudioReturnsEmpty(t *testing.T) {
	tmp, err := os.CreateTemp("", "not-audio-*.bin")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(tmp.Name())
	tmp.Write([]byte("plain text, not audio"))
	tmp.Close()
	dataURL, err := tempAudioFileAsDataURL(tmp.Name(), "audio/mpeg")
	if err != nil || dataURL != "" {
		t.Fatalf("expected (\"\", nil) for non-audio bytes, got (%q, %v)", dataURL, err)
	}
}

// TestTempVideoFileAsDataURL_RoundTrip is the video sibling: an MP4 ftyp box
// header must produce a video data URL.
func TestTempVideoFileAsDataURL_RoundTrip(t *testing.T) {
	// Minimal MP4: "ftyp" box at offset 4 so isVideoBytes returns true.
	video := []byte{0x00, 0x00, 0x00, 0x08, 'f', 't', 'y', 'p', 'm', 'p', '4', '2'}
	tmp, err := os.CreateTemp("", "atelier-video-*.mp4")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(video); err != nil {
		t.Fatal(err)
	}
	tmp.Close()

	dataURL, err := tempVideoFileAsDataURL(tmp.Name(), "video/mp4")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.HasPrefix(dataURL, "data:video/mp4;base64,") {
		t.Fatalf("expected video data URL, got %q", dataURL)
	}
}

// --- Fix #3: forwardableMediaFromResults (Part A extraction) ---

// TestForwardableMediaFromAudioResult asserts a completed generate_audio result
// contributes a data URL built from its temp file. This is the exact extraction
// that feeds lip_sync in the recorded scenario.
func TestForwardableMediaFromAudioResult(t *testing.T) {
	audio := []byte{0xFF, 0xE0, 0x00, 0x00, 'x'}
	tmp, err := os.CreateTemp("", "atelier-audio-*.mp3")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(tmp.Name())
	tmp.Write(audio)
	tmp.Close()

	results := []HarnessToolResult{{
		Name:   "generate_audio",
		Status: "completed",
		Result: ToolAudioResult{
			Model:  "tts",
			Prompt: "hello",
			Audios: []ToolAudioFile{{TempPath: tmp.Name(), MimeType: "audio/mpeg"}},
		},
	}}
	media := forwardableMediaFromResults(results)
	if media == nil {
		t.Fatal("expected forwardable media from a completed audio result")
	}
	if !strings.HasPrefix(media.Audio, "data:audio/") {
		t.Fatalf("expected audio data URL, got %q", media.Audio)
	}
	if media.Video != "" {
		t.Fatalf("expected no video from an audio result, got %q", media.Video)
	}
}

// TestForwardableMediaSkipsFailedResults asserts a failed generate_audio
// contributes no audio — so lip_sync surfaces its usual attachment error
// rather than consuming partial output.
func TestForwardableMediaSkipsFailedResults(t *testing.T) {
	results := []HarnessToolResult{{
		Name:   "generate_audio",
		Status: "failed",
		Error:  "audio generation failed",
	}}
	if media := forwardableMediaFromResults(results); media != nil {
		t.Fatalf("expected nil media from a failed result, got %+v", media)
	}
}

// TestForwardableMediaFromVideoAndImage asserts video and image results map to
// their respective slots (video temp file → data URL; images already data URLs).
func TestForwardableMediaFromVideoAndImage(t *testing.T) {
	video := []byte{0x00, 0x00, 0x00, 0x08, 'f', 't', 'y', 'p', 'm', 'p', '4', '2'}
	tmp, err := os.CreateTemp("", "atelier-video-*.mp4")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(tmp.Name())
	tmp.Write(video)
	tmp.Close()

	results := []HarnessToolResult{
		{
			Name:   "generate_video",
			Status: "completed",
			Result: ToolVideoResult{
				Model:  "veo",
				Videos: []ToolVideoFile{{TempPath: tmp.Name(), MimeType: "video/mp4"}},
			},
		},
		{
			Name:   "generate_image",
			Status: "completed",
			Result: ToolImageResult{
				Model:  "flux",
				Images: []string{"data:image/png;base64,AAAA"},
			},
		},
	}
	media := forwardableMediaFromResults(results)
	if media == nil {
		t.Fatal("expected forwardable media")
	}
	if !strings.HasPrefix(media.Video, "data:video/") {
		t.Fatalf("expected video data URL, got %q", media.Video)
	}
	if len(media.Images) != 1 || media.Images[0] != "data:image/png;base64,AAAA" {
		t.Fatalf("expected the image data URL, got %v", media.Images)
	}
}

// TestForwardableMediaNewestFirstShadows asserts a later result shadows an
// earlier one within the same batch, matching latestAttached*ForTurn's
// newest-first precedence.
func TestForwardableMediaNewestFirstShadows(t *testing.T) {
	a1 := []byte{0xFF, 0xE0, 0x01}
	a2 := []byte{0xFF, 0xE0, 0x02}
	t1, _ := os.CreateTemp("", "a1-*.mp3")
	defer os.Remove(t1.Name())
	t1.Write(a1)
	t1.Close()
	t2, _ := os.CreateTemp("", "a2-*.mp3")
	defer os.Remove(t2.Name())
	t2.Write(a2)
	t2.Close()

	results := []HarnessToolResult{
		{Name: "generate_audio", Status: "completed", Result: ToolAudioResult{
			Audios: []ToolAudioFile{{TempPath: t1.Name(), MimeType: "audio/mpeg"}}}},
		{Name: "generate_audio", Status: "completed", Result: ToolAudioResult{
			Audios: []ToolAudioFile{{TempPath: t2.Name(), MimeType: "audio/mpeg"}}}},
	}
	media := forwardableMediaFromResults(results)
	if media == nil {
		t.Fatal("expected media")
	}
	// The newest (second) result's audio should win. Assert the data URL carries
	// a2's base64, not a1's.
	wantSuffix := base64.StdEncoding.EncodeToString(a2)
	if !strings.HasSuffix(media.Audio, wantSuffix) {
		t.Fatalf("expected newest audio (a2) to win, got %q", media.Audio)
	}
}

// --- Fix #3 integration: the generate_speech → lip_sync composition ---
//
// This is the headline regression test for a recorded failure: a planner
// requests generate_speech then lip_sync in the same round, and lip_sync must
// see the audio the first call produced. It builds a ToolGateway with fake tool
// functions (same package, so unexported fields are reachable) and applies the
// same per-result forward-feed runHarnessToolCalls does, so the composition
// itself is exercised end to end without a keychain or network.

// TestGenerateSpeechFeedsLipSyncInSameBatch verifies the recorded scenario:
// generate_speech produces audio, then lip_sync consumes it without the
// "requires an attached audio clip" error that previously failed the turn.
func TestGenerateSpeechFeedsLipSyncInSameBatch(t *testing.T) {
	// Fake audio bytes the generate_speech tool will "produce".
	audioBytes := []byte{0xFF, 0xE0, 0x00, 0x00, 'n', 'a', 'r', 'r', 'a', 't', 'e'}
	audioTmp, err := os.CreateTemp("", "atelier-audio-*.mp3")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(audioTmp.Name())
	if _, err := audioTmp.Write(audioBytes); err != nil {
		t.Fatal(err)
	}
	audioTmp.Close()

	// Capture what the lip_sync audio actually saw.
	var lipsyncSawAudio string
	var lipsyncSawFace string

	registry := newHarnessToolRegistry([]HarnessToolDefinition{
		speechGenerationToolDefinition(false, "fal"),
		lipsyncToolDefinition(defaultAppConfig(), false),
	})
	tools := HarnessToolExecutionContext{
		Config: defaultAppConfig(),
		GenerateAudio: func(ctx context.Context, req AudioGenerateRequest) (GeneratedAudio, error) {
			return GeneratedAudio{Data: audioBytes, MimeType: "audio/mpeg"}, nil
		},
		GenerateLipsync: func(ctx context.Context, req LipsyncGenerateRequest) (GeneratedVideo, error) {
			lipsyncSawAudio = req.Audio
			lipsyncSawFace = req.Image
			// Minimal MP4 ftyp so the result's writeTempVideo succeeds downstream.
			return GeneratedVideo{Data: []byte{0x00, 0x00, 0x00, 0x08, 'f', 't', 'y', 'p', 'm', 'p', '4', '2'}, MimeType: "video/mp4"}, nil
		},
	}
	// The face image the user attached this turn — lip_sync should receive it.
	const userFace = "data:image/png;base64,FACE"
	tools.AttachedImages = []string{userFace}

	gateway := ToolGateway{registry: registry, tools: tools}

	// Mirror runHarnessToolCalls's per-call loop + forward-feed.
	calls := []HarnessToolCall{
		{Name: "generate_speech", Content: "narration"},
		{Name: "lip_sync"},
	}
	var results []HarnessToolResult
	for _, call := range calls {
		result := gateway.Execute(context.Background(), ToolExecutionRequest{Name: call.Name, Call: call})
		results = append(results, result)
		if generated := forwardableMediaFromResults(results); generated != nil {
			if len(gateway.tools.AttachedAudios) == 0 && strings.TrimSpace(generated.Audio) != "" {
				gateway.tools.AttachedAudios = []string{generated.Audio}
			}
			if len(gateway.tools.AttachedImages) == 0 && len(generated.Images) > 0 {
				gateway.tools.AttachedImages = generated.Images
			}
		}
	}

	// generate_speech must have completed.
	if len(results) < 2 || results[0].Status != "completed" {
		t.Fatalf("generate_speech should complete first, got %+v", results)
	}
	// lip_sync must NOT have failed for a missing audio clip — the original bug.
	if results[1].Status != "completed" {
		t.Fatalf("lip_sync should complete after consuming generated audio, got status=%q error=%q",
			results[1].Status, results[1].Error)
	}
	// And it must have seen the generated audio (carried forward) plus the face.
	if !strings.HasPrefix(lipsyncSawAudio, "data:audio/") {
		t.Fatalf("lip_sync should have received the generated audio data URL, got %q", lipsyncSawAudio)
	}
	if lipsyncSawFace != userFace {
		t.Fatalf("lip_sync should have received the user's attached face, got %q", lipsyncSawFace)
	}
}

// TestUserAttachedAudioNotOverwritten asserts the forward-feed precedence rule:
// a user-attached audio clip on the turn is never shadowed by generated audio.
// This protects "the user explicitly attached this clip" intent.
func TestUserAttachedAudioNotOverwritten(t *testing.T) {
	audioBytes := []byte{0xFF, 0xE0, 0x00, 0x00, 'g', 'e', 'n'}
	audioTmp, _ := os.CreateTemp("", "atelier-audio-*.mp3")
	defer os.Remove(audioTmp.Name())
	audioTmp.Write(audioBytes)
	audioTmp.Close()

	var lipsyncSawAudio string
	registry := newHarnessToolRegistry([]HarnessToolDefinition{
		speechGenerationToolDefinition(false, "fal"),
		lipsyncToolDefinition(defaultAppConfig(), false),
	})
	const userAudio = "data:audio/mpeg;base64,USERCLIP"
	tools := HarnessToolExecutionContext{
		Config:         defaultAppConfig(),
		AttachedAudios: []string{userAudio},
		GenerateAudio: func(ctx context.Context, req AudioGenerateRequest) (GeneratedAudio, error) {
			return GeneratedAudio{Data: audioBytes, MimeType: "audio/mpeg"}, nil
		},
		GenerateLipsync: func(ctx context.Context, req LipsyncGenerateRequest) (GeneratedVideo, error) {
			lipsyncSawAudio = req.Audio
			return GeneratedVideo{Data: []byte{0x00, 0x00, 0x00, 0x08, 'f', 't', 'y', 'p', 'm', 'p', '4', '2'}, MimeType: "video/mp4"}, nil
		},
	}
	tools.AttachedImages = []string{"data:image/png;base64,FACE"}
	gateway := ToolGateway{registry: registry, tools: tools}

	calls := []HarnessToolCall{{Name: "generate_speech", Content: "x"}, {Name: "lip_sync"}}
	var results []HarnessToolResult
	for _, call := range calls {
		result := gateway.Execute(context.Background(), ToolExecutionRequest{Name: call.Name, Call: call})
		results = append(results, result)
		// Apply the SAME precedence rule runHarnessToolCalls uses: only fill empty.
		if generated := forwardableMediaFromResults(results); generated != nil {
			if len(gateway.tools.AttachedAudios) == 0 && strings.TrimSpace(generated.Audio) != "" {
				gateway.tools.AttachedAudios = []string{generated.Audio}
			}
		}
	}
	if lipsyncSawAudio != userAudio {
		t.Fatalf("user-attached audio must win over generated; lip_sync saw %q", lipsyncSawAudio)
	}
}

// TestGeneratedAudioNeverBecomesVoiceReference pins the cloning provenance
// invariant: the forward-feed that hands generated audio to lip_sync must never
// turn that audio into a voice-cloning reference. A second generate_speech in
// the same batch (or a later round) still runs on the plain speech model with
// no reference — otherwise "make a whoosh, then say hello" would clone speech
// from the sound effect.
func TestGeneratedAudioNeverBecomesVoiceReference(t *testing.T) {
	audioBytes := []byte{0xFF, 0xE0, 0x00, 0x00, 'g', 'e', 'n'}
	audioTmp, _ := os.CreateTemp("", "atelier-audio-*.mp3")
	defer os.Remove(audioTmp.Name())
	audioTmp.Write(audioBytes)
	audioTmp.Close()

	config := defaultAppConfig()
	config.Providers.Fal.AudioModel = "fal-ai/speech/model"
	config.Providers.Fal.AudioCloneModel = "fal-ai/clone/model"

	var saw []AudioGenerateRequest
	registry := newHarnessToolRegistry([]HarnessToolDefinition{speechGenerationToolDefinition(false, "fal")})
	tools := HarnessToolExecutionContext{
		Config: config,
		GenerateAudio: func(ctx context.Context, req AudioGenerateRequest) (GeneratedAudio, error) {
			saw = append(saw, req)
			return GeneratedAudio{Data: audioBytes, MimeType: "audio/mpeg"}, nil
		},
	}
	gateway := ToolGateway{registry: registry, tools: tools}

	// Mirror runHarnessToolCalls's per-call loop + forward-feed: generated audio
	// fills the empty AttachedAudios slot but VoiceReference is never written —
	// exactly the real loop, which copies VoiceReference from the turn once and
	// leaves it alone (see runHarnessToolCalls / the round backfill).
	calls := []HarnessToolCall{{Name: "generate_speech", Content: "a"}, {Name: "generate_speech", Content: "b"}}
	var results []HarnessToolResult
	for _, call := range calls {
		result := gateway.Execute(context.Background(), ToolExecutionRequest{Name: call.Name, Call: call})
		results = append(results, result)
		if generated := forwardableMediaFromResults(results); generated != nil {
			if len(gateway.tools.AttachedAudios) == 0 && strings.TrimSpace(generated.Audio) != "" {
				gateway.tools.AttachedAudios = []string{generated.Audio}
			}
		}
	}
	if len(saw) != 2 {
		t.Fatalf("expected two generate_speech calls, got %d", len(saw))
	}
	for i, req := range saw {
		if req.Model != "fal-ai/speech/model" {
			t.Fatalf("call %d model = %q, want the plain speech model — generated audio must not select the clone path", i, req.Model)
		}
		if req.SourceAudio != "" {
			t.Fatalf("call %d sourceAudio = %q, want empty — generated audio must not become a voice reference", i, req.SourceAudio)
		}
	}
}

// TestUserAttachedClipSelectsCloningPath is the positive counterpart: when the
// user attached a clip (VoiceReference pinned at turn start), generate_speech
// clones from that clip — and keeps cloning from it even after generated audio
// fills the AttachedAudios carry-forward slot, so the reference never drifts.
func TestUserAttachedClipSelectsCloningPath(t *testing.T) {
	audioBytes := []byte{0xFF, 0xE0, 0x00, 0x00, 'g', 'e', 'n'}
	audioTmp, _ := os.CreateTemp("", "atelier-audio-*.mp3")
	defer os.Remove(audioTmp.Name())
	audioTmp.Write(audioBytes)
	audioTmp.Close()

	config := defaultAppConfig()
	config.Providers.Fal.AudioModel = "fal-ai/speech/model"
	config.Providers.Fal.AudioCloneModel = "fal-ai/clone/model"

	const userClip = "data:audio/mpeg;base64,USERCLIP"
	var saw []AudioGenerateRequest
	registry := newHarnessToolRegistry([]HarnessToolDefinition{speechGenerationToolDefinition(false, "fal")})
	tools := HarnessToolExecutionContext{
		Config:         config,
		AttachedAudios: []string{userClip},
		VoiceReference: userClip,
		GenerateAudio: func(ctx context.Context, req AudioGenerateRequest) (GeneratedAudio, error) {
			saw = append(saw, req)
			return GeneratedAudio{Data: audioBytes, MimeType: "audio/mpeg"}, nil
		},
	}
	gateway := ToolGateway{registry: registry, tools: tools}

	calls := []HarnessToolCall{{Name: "generate_speech", Content: "a"}, {Name: "generate_speech", Content: "b"}}
	var results []HarnessToolResult
	for _, call := range calls {
		result := gateway.Execute(context.Background(), ToolExecutionRequest{Name: call.Name, Call: call})
		results = append(results, result)
		if generated := forwardableMediaFromResults(results); generated != nil {
			if len(gateway.tools.AttachedAudios) == 0 && strings.TrimSpace(generated.Audio) != "" {
				gateway.tools.AttachedAudios = []string{generated.Audio}
			}
		}
	}
	if len(saw) != 2 {
		t.Fatalf("expected two generate_speech calls, got %d", len(saw))
	}
	for i, req := range saw {
		if req.Model != "fal-ai/clone/model" {
			t.Fatalf("call %d model = %q, want the clone model", i, req.Model)
		}
		if req.SourceAudio != userClip {
			t.Fatalf("call %d sourceAudio = %q, want the user's clip — the reference must not drift to generated audio", i, req.SourceAudio)
		}
	}
}

// TestTriagePromptRoutesTranscriptionToText pins the transcription carve-out
// in triage's mode guidance: a transcript is a TEXT deliverable gathered by
// transcribe_audio, never "audio" mode. One conversation and its successors
// kept tagging "transcribe this clip with timestamps" as audio mode because the
// request is phrased about audio — the prompt must say explicitly that
// analyzing/transcribing an EXISTING clip is text while only GENERATING a new
// clip is audio.
func TestTriagePromptRoutesTranscriptionToText(t *testing.T) {
	registry := newHarnessToolRegistry([]HarnessToolDefinition{
		speechGenerationToolDefinition(false, "fal"),
		soundEffectsGenerationToolDefinition("fal"),
		extendAudioToolDefinition("fal"),
		transcribeAudioToolDefinition(defaultAppConfig()),
	})
	prompt := triageSystemPrompt(registry, nil, "/tmp/ws", false)
	for _, want := range []string{
		"A transcript is a text deliverable",
		"GENERATE a new audio clip",
		`Transcribing, captioning, or timestamping an EXISTING clip is never "audio" mode`,
		"transcribe_audio needs an audio clip",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("triage prompt missing %q:\n%s", want, prompt)
		}
	}
}
