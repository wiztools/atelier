package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/zalando/go-keyring"
)

// seedSchemaCache writes a fresh cachedSchema entry into a SchemaCache
// directory — a warm disk cache — for inline schemas and the non-fal cache
// directories (writeSchemaFixture covers the fal testdata fixtures).
func seedSchemaCache(t *testing.T, cacheDir, model string, raw []byte) {
	t.Helper()
	entry, err := json.Marshal(cachedSchema{FetchedAt: time.Now(), Raw: raw})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cacheDir, sanitizeModelID(model)+".json"), entry, 0o644); err != nil {
		t.Fatal(err)
	}
}

func readVoiceFixture(t *testing.T, parts ...string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(append([]string{"testdata"}, parts...)...))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// seedRunwareSpeechSchema pins a Runware model's schema the way the cache
// stores it: the public doc rewrapped into its RunwareTaskInput component.
func seedRunwareSpeechSchema(t *testing.T, root, model string, publicDoc []byte) {
	t.Helper()
	wrapped, err := rewrapRunwareSchema(publicDoc)
	if err != nil {
		t.Fatalf("rewrap %s: %v", model, err)
	}
	seedSchemaCache(t, filepath.Join(root, "schema-cache", "runware"), model, wrapped)
}

const heygenRunwareModel = "heygen:voice@1.0"

// geminiRunwareSpeechFixture is google:gemini@3.8-flash-tts's voice shape:
// the name rides in const and the shared gender/tone traits in description,
// with a declared default.
const geminiRunwareSpeechFixture = `{"openapi":"3.1.0","info":{"title":"Gemini TTS","version":"1"},
"components":{"schemas":{"RequestBody":{"type":"array","items":{
	"type":"object","additionalProperties":false,
	"properties":{
		"model":{"type":"string","const":"google:gemini@3.8-flash-tts"},
		"taskType":{"type":"string","const":"audioInference"},
		"speech":{"type":"object","required":["text"],"properties":{
			"text":{"type":"string"},
			"voice":{"type":"string","default":"Zephyr","oneOf":[
				{"description":"Female, Soft","const":"Achernar"},
				{"description":"Female, Bright","const":"Autonoe"},
				{"description":"Female, Bright","const":"Zephyr"}
			]}
		}},
		"outputType":{"type":"string","enum":["URL","base64Data","dataURI"]}
	}
}}}}}`

func voiceCatalogTestConfig(root, provider, model string) AppConfig {
	config := defaultAppConfig()
	config.Storage.Root = root
	config.Models.SpeechProvider = provider
	switch provider {
	case "runware":
		config.Providers.Runware.SpeechModel = model
	case "replicate":
		config.Providers.Replicate.SpeechModel = model
	case "ollama":
		config.Providers.Ollama.Models.Speech = model
	default:
		config.Providers.Fal.AudioModel = model
	}
	return config
}

// TestVoiceOptionsFromProperty covers the three schema shapes a speech
// catalog arrives in: const options with a human label (HeyGen's hex ids),
// const options whose id is the name (Gemini TTS — "Female" is a shared trait
// and must not become one), and the enum/examples/default merge with
// case-insensitive dedup (the voiceChangerVoices order).
func TestVoiceOptionsFromProperty(t *testing.T) {
	heygen := parseRunwareFixture(t, string(readVoiceFixture(t, "runware-schemas", "heygen-voice-1.0.json")))
	prop, ok := speechVoiceProperty(heygen, "runware", heygenRunwareModel, Overrides{})
	if !ok {
		t.Fatal("the pinned HeyGen schema declares speech.voice")
	}
	voices, closed := voiceOptionsFromProperty(prop)
	if len(voices) != 24 {
		t.Fatalf("HeyGen voices = %d, want the schema's 24 public voices", len(voices))
	}
	if !closed {
		t.Error("a const-backed catalog is a closed set")
	}
	want := VoiceOption{ID: "fca00394b42949c2a939acd456e3291f", Name: "Bram", Description: "calm and gentle"}
	if voices[0] != want {
		t.Errorf("first voice = %+v, want %+v", voices[0], want)
	}
	if !reflect.DeepEqual(prop.Patterns, []string{"^[0-9a-f]{32}$"}) {
		t.Errorf("the cloned-voice pattern branch must ride: %v", prop.Patterns)
	}

	gemini := parseRunwareFixture(t, geminiRunwareSpeechFixture)
	prop, _ = speechVoiceProperty(gemini, "runware", "google:gemini@3.8-flash-tts", Overrides{})
	voices, closed = voiceOptionsFromProperty(prop)
	wantGemini := []VoiceOption{
		{ID: "Achernar", Description: "Female, Soft"},
		{ID: "Autonoe", Description: "Female, Bright"},
		{ID: "Zephyr", Description: "Female, Bright"},
	}
	if !reflect.DeepEqual(voices, wantGemini) || !closed {
		t.Errorf("gemini voices = %+v (closed=%v), want %+v", voices, closed, wantGemini)
	}

	merged, closed := voiceOptionsFromProperty(SchemaProperty{
		Enum:     []string{"af_heart", "AF_BELLA"},
		Examples: []string{"af_bella", "am_michael"},
		Default:  "af_heart",
	})
	wantMerged := []VoiceOption{{ID: "af_heart"}, {ID: "AF_BELLA"}, {ID: "am_michael"}}
	if !reflect.DeepEqual(merged, wantMerged) || !closed {
		t.Errorf("merged voices = %+v (closed=%v), want %+v", merged, closed, wantMerged)
	}
	if examples, closed := voiceOptionsFromProperty(SchemaProperty{Examples: []string{"Aria"}}); closed || len(examples) != 1 {
		t.Error("an examples-only property is advice, not a closed set")
	}
}

// TestSpeechVoiceCatalogRunware reads the pinned HeyGen Voice schema through
// the disk cache: 24 named voices behind opaque ids, no default (the model
// demands a voice or a cloning clip), and the cloned-voice pattern.
func TestSpeechVoiceCatalogRunware(t *testing.T) {
	root := t.TempDir()
	seedRunwareSpeechSchema(t, root, heygenRunwareModel, readVoiceFixture(t, "runware-schemas", "heygen-voice-1.0.json"))
	config := voiceCatalogTestConfig(root, "runware", heygenRunwareModel)

	catalog, err := loadSpeechVoiceCatalog(context.Background(), config, NewApp(), "runware", heygenRunwareModel)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if catalog.Provider != "runware" || catalog.Model != heygenRunwareModel || !catalog.Closed || catalog.Default != "" {
		t.Errorf("catalog = %+v, want runware/heygen, closed, no default", catalog)
	}
	if len(catalog.Voices) != 24 || catalog.Voices[0].Name != "Bram" || catalog.Voices[14].Name != "Meredith" {
		t.Errorf("voices = %+v", catalog.Voices)
	}
	if !reflect.DeepEqual(catalog.Patterns, []string{"^[0-9a-f]{32}$"}) {
		t.Errorf("patterns = %v, want HeyGen's cloned-voice branch", catalog.Patterns)
	}
}

// TestSpeechVoiceCatalogFal covers fal's two catalog shapes: kokoro's enum
// (closed, default first) and ElevenLabs' examples plus an off-list default
// (advice, the default a valid target too).
func TestSpeechVoiceCatalogFal(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(root, "schema-cache")
	writeSchemaFixture(t, cacheDir, "fal-ai/kokoro/american-english", "kokoro-american-english")
	writeSchemaFixture(t, cacheDir, "fal-ai/elevenlabs/tts/eleven-v3", "elevenlabs-tts-eleven-v3")
	app := NewApp()

	kokoro, err := loadSpeechVoiceCatalog(context.Background(), voiceCatalogTestConfig(root, "fal", "fal-ai/kokoro/american-english"), app, "fal", "fal-ai/kokoro/american-english")
	if err != nil {
		t.Fatalf("kokoro: %v", err)
	}
	if len(kokoro.Voices) != 20 || kokoro.Voices[0].ID != "af_heart" || kokoro.Default != "af_heart" || !kokoro.Closed {
		t.Errorf("kokoro catalog = %+v", kokoro)
	}

	eleven, err := loadSpeechVoiceCatalog(context.Background(), voiceCatalogTestConfig(root, "fal", "fal-ai/elevenlabs/tts/eleven-v3"), app, "fal", "fal-ai/elevenlabs/tts/eleven-v3")
	if err != nil {
		t.Fatalf("elevenlabs: %v", err)
	}
	if len(eleven.Voices) != 21 || eleven.Voices[0].ID != "Aria" || eleven.Voices[20].ID != "Rachel" || eleven.Default != "Rachel" {
		t.Errorf("elevenlabs catalog = %+v", eleven.Voices)
	}
	if eleven.Closed {
		t.Error("fal publishes ElevenLabs voices as examples, not a closed enum")
	}
}

// TestSpeechVoiceCatalogReplicate covers Cog's enum idiom — a component
// referenced through a single-branch allOf, which the parser now resolves
// like a direct $ref — and the free-string voice id with only a default.
func TestSpeechVoiceCatalogReplicate(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(root, "schema-cache", "replicate")
	seedSchemaCache(t, cacheDir, "elevenlabs/v3", readVoiceFixture(t, "replicate-schemas", "elevenlabs-v3.json"))
	seedSchemaCache(t, cacheDir, "minimax/speech-2.8-hd", readVoiceFixture(t, "replicate-schemas", "minimax-speech-2.8-hd.json"))
	app := NewApp()

	eleven, err := loadSpeechVoiceCatalog(context.Background(), voiceCatalogTestConfig(root, "replicate", "elevenlabs/v3"), app, "replicate", "elevenlabs/v3")
	if err != nil {
		t.Fatalf("elevenlabs: %v", err)
	}
	if len(eleven.Voices) != 26 || eleven.Voices[0].ID != "Rachel" || eleven.Default != "Rachel" || !eleven.Closed {
		t.Errorf("elevenlabs catalog = %+v (closed=%v)", eleven.Voices, eleven.Closed)
	}

	minimax, err := loadSpeechVoiceCatalog(context.Background(), voiceCatalogTestConfig(root, "replicate", "minimax/speech-2.8-hd"), app, "replicate", "minimax/speech-2.8-hd")
	if err != nil {
		t.Fatalf("minimax: %v", err)
	}
	if len(minimax.Voices) != 1 || minimax.Voices[0].ID != "English_Wiselady" || minimax.Default != "English_Wiselady" || minimax.Closed {
		t.Errorf("a free-string voice id declares only its default: %+v (closed=%v)", minimax.Voices, minimax.Closed)
	}

	if _, err := loadSpeechVoiceCatalog(context.Background(), voiceCatalogTestConfig(root, "replicate", "minimax/speech-2.8-hd"), app, "replicate", "minimax/not-cached"); err == nil {
		t.Fatal("an unavailable schema must be an error, never an invented list")
	}
}

// TestSpeechVoiceCatalogOllama covers the three server shapes list_voices
// meets on the local route: a manifest that publishes voices, an older server
// whose unknown-voice error lists them, and a server that validates nothing.
func TestSpeechVoiceCatalogOllama(t *testing.T) {
	showBody := `{"capabilities":["speech"],"voices":["Alfie","default","Zoey"]}`
	probeStatus, probes := http.StatusBadRequest, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/show":
			_, _ = w.Write([]byte(showBody))
		case "/v1/audio/speech":
			probes++
			var body struct {
				Voice string `json:"voice"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Voice != ollamaVoiceListProbe {
				t.Errorf("probe voice = %q, want the sentinel", body.Voice)
			}
			w.WriteHeader(probeStatus)
			if probeStatus == http.StatusOK {
				_, _ = w.Write(buildTestWAV(uint32(36+16), 16, 8))
				return
			}
			_, _ = w.Write([]byte(`{"error":{"message":"voice \"` + ollamaVoiceListProbe + `\" not found; available voices: Alfie, Zoey"}}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	config := voiceCatalogTestConfig(t.TempDir(), "ollama", "phonon")
	config.Providers.Ollama.BaseURL = server.URL
	ctx := context.Background()

	catalog, err := loadSpeechVoiceCatalog(ctx, config, NewApp(), "ollama", "phonon")
	if err != nil {
		t.Fatalf("manifest: %v", err)
	}
	// "default" is the unnamed call's voice, not a catalog entry.
	want := []VoiceOption{{ID: "Alfie"}, {ID: "Zoey"}}
	if !reflect.DeepEqual(catalog.Voices, want) || catalog.Default != "default" || !catalog.Closed || probes != 0 {
		t.Errorf("manifest catalog = %+v (default=%q probes=%d), want %+v with default and no probe", catalog.Voices, catalog.Default, probes, want)
	}

	showBody = `{"capabilities":["speech"]}`
	catalog, err = loadSpeechVoiceCatalog(ctx, config, NewApp(), "ollama", "phonon")
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if !reflect.DeepEqual(catalog.Voices, want) || catalog.Default != "" || probes != 1 {
		t.Errorf("probe catalog = %+v (probes=%d), want the error's list after one probe", catalog.Voices, probes)
	}

	probeStatus = http.StatusOK
	if _, err := loadSpeechVoiceCatalog(ctx, config, NewApp(), "ollama", "phonon"); err == nil || !strings.Contains(err.Error(), "publishes no voice list") {
		t.Errorf("a server that accepts any voice has no list to report, got %v", err)
	}
}

func TestVoiceListResultFilterAndCap(t *testing.T) {
	catalog := VoiceCatalog{Provider: "runware", Model: "minimax:speech@2.8", Closed: true}
	for i := 1; i <= 332; i++ {
		voice := VoiceOption{ID: fmt.Sprintf("English_Voice_%03d", i)}
		if i%5 == 0 {
			voice.Description = "female"
		}
		catalog.Voices = append(catalog.Voices, voice)
	}

	result, summary := voiceListResult(catalog, "")
	if result.Total != 332 || result.Matched != 332 || result.Shown != voiceListMaxVoices || !result.Truncated {
		t.Errorf("unfiltered = total %d matched %d shown %d truncated %v", result.Total, result.Matched, result.Shown, result.Truncated)
	}
	for _, want := range []string{"332 voices", "showing the first 150", "pass filter to narrow"} {
		if !strings.Contains(summary, want) {
			t.Errorf("truncated summary %q missing %q", summary, want)
		}
	}
	// A catalog that fits whole states the no-default rule instead.
	_, summary = voiceListResult(VoiceCatalog{Provider: "runware", Model: heygenRunwareModel, Closed: true, Voices: catalog.Voices[:24]}, "")
	if !strings.Contains(summary, "24 voices and no default") {
		t.Errorf("whole-catalog summary = %q", summary)
	}
	// The evidence stays well-formed under the planner's 8 KiB result cap.
	encoded, err := json.Marshal(result)
	if err != nil || len(encoded) > toolResultMessageMaxChars {
		t.Errorf("a capped listing must fit the evidence cap: %d bytes (err %v)", len(encoded), err)
	}

	result, summary = voiceListResult(catalog, "FEMALE")
	if result.Matched != 66 || result.Shown != 66 || result.Truncated || result.Filter != "FEMALE" {
		t.Errorf("filtered = matched %d shown %d truncated %v", result.Matched, result.Shown, result.Truncated)
	}
	if !strings.Contains(summary, `66 of minimax:speech@2.8 (runware)'s 332 voices match "FEMALE"`) {
		t.Errorf("filtered summary = %q", summary)
	}

	if _, summary = voiceListResult(catalog, "british"); !strings.Contains(summary, `none of minimax:speech@2.8 (runware)'s 332 voices match "british"`) {
		t.Errorf("no-match summary = %q", summary)
	}

	_, summary = voiceListResult(VoiceCatalog{Provider: "runware", Model: "runware:dia2@2b"}, "")
	if !strings.Contains(summary, "declares no voice catalog") {
		t.Errorf("no-catalog summary = %q", summary)
	}
	_, summary = voiceListResult(VoiceCatalog{Provider: "replicate", Model: "minimax/speech-2.8-hd", Default: "English_Wiselady", Voices: []VoiceOption{{ID: "English_Wiselady"}}}, "")
	if !strings.Contains(summary, `declares only its default voice "English_Wiselady"`) {
		t.Errorf("open-catalog summary = %q", summary)
	}
	_, summary = voiceListResult(VoiceCatalog{Provider: "fal", Model: "kokoro", Closed: true, Default: "af_heart", Voices: []VoiceOption{{ID: "af_heart"}}}, "")
	if !strings.Contains(summary, `"af_heart" is its default`) {
		t.Errorf("defaulted summary = %q", summary)
	}
}

// TestListVoicesExecutesThroughGateway drives list_voices through the wired
// gateway hook: the per-turn config picks provider and model, filter narrows,
// and the activity follows the speech provider.
func TestListVoicesExecutesThroughGateway(t *testing.T) {
	root := t.TempDir()
	seedRunwareSpeechSchema(t, root, heygenRunwareModel, readVoiceFixture(t, "runware-schemas", "heygen-voice-1.0.json"))
	seedRunwareSpeechSchema(t, root, "google:gemini@3.8-flash-tts", []byte(geminiRunwareSpeechFixture))
	config := voiceCatalogTestConfig(root, "runware", heygenRunwareModel)
	tools := newToolGateway(NewApp(), config, newHarnessToolRegistry(nil)).tools
	def := listVoicesToolDefinition()
	ctx := context.Background()

	out, summary, err := def.Execute(ctx, tools, HarnessToolCall{})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	result, ok := out.(ToolVoiceListResult)
	if !ok || result.Provider != "runware" || result.Model != heygenRunwareModel || len(result.Voices) != 24 {
		t.Fatalf("result = %+v (%T), want 24 HeyGen voices on the configured model", out, out)
	}
	if !strings.Contains(summary, "24 voices") || !strings.Contains(summary, "no default") {
		t.Errorf("summary = %q", summary)
	}

	out, summary, err = def.Execute(ctx, tools, HarnessToolCall{Filter: "serious"})
	if err != nil {
		t.Fatalf("Execute filtered: %v", err)
	}
	if result = out.(ToolVoiceListResult); result.Matched != 1 || result.Voices[0].Name != "Meredith" || !strings.Contains(summary, "1 of") {
		t.Errorf("filtered result = %+v summary %q", result, summary)
	}

	out, _, err = def.Execute(ctx, tools, HarnessToolCall{Model: "google:gemini@3.8-flash-tts"})
	if err != nil {
		t.Fatalf("Execute model override: %v", err)
	}
	if result = out.(ToolVoiceListResult); result.Model != "google:gemini@3.8-flash-tts" || len(result.Voices) != 3 || result.Default != "Zephyr" {
		t.Errorf("model override result = %+v", result)
	}

	activity := def.Activity(HarnessToolResult{Name: listVoicesToolName, Status: "completed", Result: result})
	if activity.Provider != "runware" || !reflect.DeepEqual(activity.Command, []string{"runware", "list-voices", "google:gemini@3.8-flash-tts"}) {
		t.Errorf("activity = provider %q command %v", activity.Provider, activity.Command)
	}

	if _, _, err := def.Execute(ctx, HarnessToolExecutionContext{Config: config}, HarnessToolCall{}); err == nil || !strings.Contains(err.Error(), "not available in this context") {
		t.Errorf("an unwired hook must fail the call, got %v", err)
	}
}

// TestListVoicesRegistryGating pins list_voices to generate_speech's gate:
// wherever speech is registered the listing is, and nowhere else — including
// airplane mode on a cloud route and the keyless local Ollama route.
func TestListVoicesRegistryGating(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(func() { _ = clearFalAPIKey() })

	cases := []struct {
		name   string
		mutate func(*AppConfig)
		want   bool
	}{
		{"unconfigured", func(c *AppConfig) { c.Providers.Fal.AudioModel = "" }, false},
		{"fal without a key", func(c *AppConfig) { c.Providers.Fal.AudioModel = "fal-ai/kokoro/american-english" }, false},
		{"ollama needs no key", func(c *AppConfig) {
			c.Models.SpeechProvider = "ollama"
			c.Providers.Ollama.Models.Speech = "phonon"
		}, true},
		{"airplane mode drops the cloud route", func(c *AppConfig) {
			c.Models.SpeechProvider = "ollama"
			c.Providers.Ollama.Models.Speech = "phonon"
			c.Models.SpeechProvider = "fal"
			c.AirplaneMode = true
		}, false},
		{"airplane mode keeps the local route", func(c *AppConfig) {
			c.Models.SpeechProvider = "ollama"
			c.Providers.Ollama.Models.Speech = "phonon"
			c.AirplaneMode = true
		}, true},
	}
	for _, tc := range cases {
		config := defaultAppConfig()
		tc.mutate(&config)
		registry := defaultHarnessToolRegistry(context.Background(), config, nil)
		_, hasList := registry.Get(listVoicesToolName)
		_, hasSpeech := registry.Get("generate_speech")
		if hasList != tc.want || hasList != hasSpeech {
			t.Errorf("%s: list_voices registered = %v, generate_speech = %v, want %v", tc.name, hasList, hasSpeech, tc.want)
		}
	}

	if err := saveFalAPIKey("fal-test-key"); err != nil {
		t.Fatalf("saveFalAPIKey: %v", err)
	}
	config := defaultAppConfig()
	config.Providers.Fal.AudioModel = "fal-ai/kokoro/american-english"
	definition, ok := defaultHarnessToolRegistry(context.Background(), config, nil).Get(listVoicesToolName)
	if !ok {
		t.Fatal("list_voices should be registered beside generate_speech")
	}
	if definition.Risk != HarnessToolRiskRead || definition.RequiresPermission() {
		t.Error("a read-only listing must never ask permission")
	}
	if !strings.Contains(definition.Example, `"name":"list_voices"`) {
		t.Errorf("example = %q", definition.Example)
	}
}

// TestListVoicesPlanCarriesFilter pins both transport halves of the filter
// field: the format grammar declares it, a plan that names it decodes onto
// the call, and the kwarg dialect fills the same field.
func TestListVoicesPlanCarriesFilter(t *testing.T) {
	registry := newHarnessToolRegistry([]HarnessToolDefinition{listVoicesToolDefinition()})
	plan, problems := parseHarnessToolPlanWithRegistry(`{"brief":"voices","needsTools":true,"reason":"asked","toolCalls":[`+
		`{"name":"list_voices","model":"heygen:voice@1.0","filter":"serious"}]}`, registry)
	if len(problems) != 0 {
		t.Fatalf("plan errors = %v", problems)
	}
	if len(plan.ToolCalls) != 1 || plan.ToolCalls[0].Filter != "serious" || plan.ToolCalls[0].Model != "heygen:voice@1.0" {
		t.Fatalf("plan toolCalls = %+v, want one list_voices call carrying filter and model", plan.ToolCalls)
	}
	var call HarnessToolCall
	applyKwargs(&call, "filter='british'")
	if call.Filter != "british" {
		t.Fatalf("applyKwargs filter = %q, want british", call.Filter)
	}
	properties := planSchemaCallProperties(t, registry)
	if _, ok := properties["filter"].(map[string]any); !ok {
		t.Errorf("plan grammar toolCalls properties missing filter (has %v)", propertiesKeys(properties))
	}
}

// TestSpeechVoiceCatalogHint covers the paragraph generate_speech's
// description carries: the embedded catalog for each provider's shape, the
// no-default rule that makes the planner choose a voice deliberately, and
// the list_voices pointer when nothing can be embedded.
func TestSpeechVoiceCatalogHint(t *testing.T) {
	root := t.TempDir()
	seedRunwareSpeechSchema(t, root, heygenRunwareModel, readVoiceFixture(t, "runware-schemas", "heygen-voice-1.0.json"))
	seedRunwareSpeechSchema(t, root, "google:gemini@3.8-flash-tts", []byte(geminiRunwareSpeechFixture))
	seedSchemaCache(t, filepath.Join(root, "schema-cache", "replicate"), "elevenlabs/v3", readVoiceFixture(t, "replicate-schemas", "elevenlabs-v3.json"))
	writeSchemaFixture(t, filepath.Join(root, "schema-cache"), "fal-ai/kokoro/american-english", "kokoro-american-english")
	app := NewApp()
	ctx := context.Background()

	hint := speechVoiceCatalogHint(ctx, voiceCatalogTestConfig(root, "runware", heygenRunwareModel), app)
	for _, want := range []string{`Available voices for heygen:voice@1.0 (pass the voice name, e.g. "Bram")`, "Bram (calm and gentle)", "Meredith (serious and composed)", "Call list_voices to search the full catalog", "This model has no default voice: when the user names none, pick a catalog voice that suits the text"} {
		if !strings.Contains(hint, want) {
			t.Errorf("heygen hint missing %q: %q", want, hint)
		}
	}
	if strings.Contains(hint, "fca00394b42949c2a939acd456e3291f") || strings.Contains(hint, "Omit voice") {
		t.Errorf("heygen hint must carry names, not hex ids, and no default rule: %q", hint)
	}

	if hint := speechVoiceCatalogHint(ctx, voiceCatalogTestConfig(root, "runware", "google:gemini@3.8-flash-tts"), app); !strings.Contains(hint, "Achernar (Female, Soft)") || !strings.Contains(hint, "Omit voice to use that default.") {
		t.Errorf("gemini hint = %q, want the catalog and the default rule", hint)
	}

	if hint := speechVoiceCatalogHint(ctx, voiceCatalogTestConfig(root, "fal", "fal-ai/kokoro/american-english"), app); !strings.Contains(hint, `Available voices for fal-ai/kokoro/american-english (pass the voice name, e.g. "af_heart"): af_heart, af_alloy`) || !strings.Contains(hint, `"af_heart" is the model's default.`) {
		t.Errorf("kokoro hint = %q", hint)
	}

	if hint := speechVoiceCatalogHint(ctx, voiceCatalogTestConfig(root, "replicate", "elevenlabs/v3"), app); !strings.Contains(hint, "Available voices for elevenlabs/v3") || !strings.Contains(hint, "Rachel, Drew, Clyde") || !strings.Contains(hint, `"Rachel" is the model's default.`) {
		t.Errorf("replicate hint = %q", hint)
	}

	// The registry carries the paragraph on the tool the planner reads.
	keyring.MockInit()
	if err := saveRunwareAPIKey("runware-test-key"); err != nil {
		t.Fatalf("saveRunwareAPIKey: %v", err)
	}
	t.Cleanup(func() { _ = clearRunwareAPIKey() })
	config := voiceCatalogTestConfig(root, "runware", heygenRunwareModel)
	speech, ok := defaultHarnessToolRegistry(ctx, config, app).Get("generate_speech")
	if !ok || !strings.Contains(speech.Description, "Bram (calm and gentle)") {
		t.Errorf("generate_speech description = %q", speech.Description)
	}
}

func TestSpeechVoiceCatalogHintFallbacks(t *testing.T) {
	pointer := "The model's voices are not listed here: call list_voices to see them"

	// No app, an unreachable schema, and the Ollama route all fail soft to
	// the pointer; the local route reads nothing at registry build.
	if hint := speechVoiceCatalogHint(context.Background(), defaultAppConfig(), nil); !strings.Contains(hint, pointer) {
		t.Errorf("nil app hint = %q", hint)
	}
	app := NewApp()
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusNotFound, Status: "404 Not Found", Body: http.NoBody}, nil
	})
	if hint := speechVoiceCatalogHint(context.Background(), voiceCatalogTestConfig(t.TempDir(), "replicate", "minimax/speech-2.8-hd"), app); !strings.Contains(hint, pointer) {
		t.Errorf("unreachable schema hint = %q", hint)
	}
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		t.Fatalf("the Ollama route must not read the catalog at registry build: %s %s", req.Method, req.URL)
		return nil, nil
	})
	if hint := speechVoiceCatalogHint(context.Background(), voiceCatalogTestConfig(t.TempDir(), "ollama", "phonon"), app); !strings.Contains(hint, pointer) {
		t.Errorf("ollama hint = %q", hint)
	}

	// A catalog too large to embed points at the tool instead.
	big := VoiceCatalog{Provider: "fal", Model: "fal-ai/big", Closed: true}
	for i := 0; i <= runwareSpeechCatalogHintMaxVoices; i++ {
		big.Voices = append(big.Voices, VoiceOption{ID: fmt.Sprintf("voice_%d", i)})
	}
	if hint := formatVoiceCatalogHint(big); hint != "" {
		t.Errorf("a %d-voice catalog must not embed: %q", len(big.Voices), hint)
	}
	examples := VoiceCatalog{Provider: "fal", Model: "fal-ai/elevenlabs/tts/eleven-v3", Voices: []VoiceOption{{ID: "Aria"}, {ID: "Rachel"}}, Default: "Rachel"}
	if hint := formatVoiceCatalogHint(examples); !strings.Contains(hint, `e.g. "Rachel"`) || !strings.Contains(hint, "examples, not a closed set") {
		t.Errorf("examples hint = %q", hint)
	}
}

// TestListVoicesCrossReferences pins the two-way pointer between the tools:
// the listing names what its ids feed, and generate_speech names the listing
// — without the hardcoded MiniMax example name its old Runware wording
// carried (the planner copied that name onto HeyGen and 400'd).
func TestListVoicesCrossReferences(t *testing.T) {
	listing := listVoicesToolDefinition().Description
	for _, want := range []string{"generate_speech", "which voices are available", "filter narrows", "Read-only and free"} {
		if !strings.Contains(listing, want) {
			t.Errorf("list_voices description missing %q", want)
		}
	}
	runware := speechGenerationDescription(true, "runware")
	if !strings.Contains(runware, "call list_voices") || strings.Contains(runware, "English_expressive_narrator") || strings.Contains(runware, "default voice speaks") {
		t.Errorf("runware description = %q", runware)
	}
	if voice, _ := generateSpeechParamSchema()["properties"].(map[string]any)["voice"].(map[string]any)["description"].(string); !strings.Contains(voice, "list_voices") {
		t.Errorf("voice param = %q, want the listing pointer", voice)
	}
}

// TestTriagePromptRoutesVoiceCatalog pins the routing rule for a voice
// question: tool-backed, never answered from knowledge, and chained with
// generate_speech when the user also asks to speak.
func TestTriagePromptRoutesVoiceCatalog(t *testing.T) {
	registry := newHarnessToolRegistry([]HarnessToolDefinition{
		speechGenerationToolDefinition(true, "runware"),
		listVoicesToolDefinition(),
	})
	prompt := triageSystemPrompt(registry, nil, "/tmp/ws", false)
	for _, want := range []string{
		"which SPEECH VOICES are available",
		`set needsTools true with responseMode "text" and name the ask in toolTask so the planner calls list_voices`,
		`keep responseMode "audio" and name both list_voices and generate_speech in toolTask`,
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("triage prompt missing %q", want)
		}
	}
	if !strings.Contains(registry.PromptCatalog(), `{"name":"list_voices"}`) {
		t.Error("the tool catalog must carry list_voices")
	}
}

// TestParseModelInputSchemaResolvesAllOfRefEnum pins Cog's enum idiom: a
// component referenced through a single-branch allOf resolves like a direct
// $ref, with the property's own default and description overlaid. A property
// carrying its own type, or a multi-branch allOf, parses exactly as before.
func TestParseModelInputSchemaResolvesAllOfRefEnum(t *testing.T) {
	schema, err := parseModelInputSchema([]byte(`{"components":{"schemas":{
		"Input":{"type":"object","properties":{
			"voice":{"allOf":[{"$ref":"#/components/schemas/voice"}],"default":"Rachel","description":"Voice choice"},
			"second_voice":{"allOf":[{"$ref":"#/components/schemas/cog_voice"}],"default":"none","description":"Voice for the second speaker"},
			"shared":{"$ref":"#/components/schemas/shape","description":"The image size"},
			"speed":{"type":"number","allOf":[{"$ref":"#/components/schemas/bounds"}]},
			"mixed":{"allOf":[{"$ref":"#/components/schemas/a"},{"$ref":"#/components/schemas/b"}]}
		}},
		"voice":{"type":"string","enum":["Rachel","Drew"]},
		"cog_voice":{"type":"string","enum":["Kore","Puck"],"description":"An enumeration."},
		"shape":{"type":"object","description":"Width and height in pixels.","properties":{"width":{"type":"integer"},"height":{"type":"integer"}}},
		"bounds":{"minimum":0.5,"maximum":2},
		"a":{"type":"string"},
		"b":{"type":"integer"}
	}}}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	voice, _ := schema.property("voice")
	if !reflect.DeepEqual(voice.Enum, []string{"Rachel", "Drew"}) || voice.Default != "Rachel" || voice.Type != "string" || voice.Description != "Voice choice" {
		t.Errorf("voice = %+v, want the referenced enum with the property's default and description", voice)
	}
	// Replicate's live schema gives every enum component the boilerplate
	// "An enumeration." and documents the input on the property beside the
	// allOf: there the property's words must win, or every resolver reading a
	// Cog enum's description reads the boilerplate.
	second, _ := schema.property("second_voice")
	if !reflect.DeepEqual(second.Enum, []string{"Kore", "Puck"}) || second.Description != "Voice for the second speaker" {
		t.Errorf("second_voice = %+v, want the enum under the property's own description", second)
	}
	// A direct $ref is the shared shape's own documentation, and keeps
	// precedence over a property that merely points at it.
	if shared, _ := schema.property("shared"); shared.Description != "Width and height in pixels." {
		t.Errorf("a direct $ref keeps its component's description: %+v", shared)
	}
	speed, _ := schema.property("speed")
	if speed.Type != "number" || len(speed.Enum) != 0 || speed.Minimum != nil {
		t.Errorf("a typed property keeps its own parse: %+v", speed)
	}
	if mixed, _ := schema.property("mixed"); len(mixed.Enum) != 0 || mixed.Type != "" {
		t.Errorf("a multi-branch allOf is untouched: %+v", mixed)
	}
}

// TestLiveVoiceCatalog reads real catalogs on this machine when
// ATELIER_LIVE_VOICE_LIST=1: the cached schemas under the real storage root
// and the running Ollama's speech manifest. It reads only — no generation and
// no spend — so it is the end-to-end check that costs nothing to run.
func TestLiveVoiceCatalog(t *testing.T) {
	if os.Getenv("ATELIER_LIVE_VOICE_LIST") != "1" {
		t.Skip("set ATELIER_LIVE_VOICE_LIST=1 to read the real catalogs")
	}
	config, err := loadAppConfig()
	if err != nil {
		t.Fatalf("loadAppConfig: %v", err)
	}
	app := NewApp()
	ctx := context.Background()
	for _, tc := range []struct{ provider, model string }{
		{"runware", "heygen:voice@1.0"},
		{"runware", "minimax:speech@2.8"},
		{"runware", "google:gemini@3.8-flash-tts"},
		{"replicate", "elevenlabs/v3"},
	} {
		catalog, err := loadSpeechVoiceCatalog(ctx, config, app, tc.provider, tc.model)
		if err != nil {
			t.Errorf("%s %s: %v", tc.provider, tc.model, err)
			continue
		}
		result, summary := voiceListResult(catalog, "")
		t.Logf("%s %s: %d voices (shown %d, truncated %v), default %q, closed %v — %s",
			tc.provider, tc.model, result.Total, result.Shown, result.Truncated, result.Default, result.Closed, summary)
	}
	speechModel := strings.TrimSpace(config.Providers.Ollama.Models.Speech)
	if speechModel == "" {
		speechModel = defaultOllamaSpeechModel
	}
	catalog, err := loadSpeechVoiceCatalog(ctx, config, app, "ollama", speechModel)
	if err != nil {
		t.Fatalf("ollama %s: %v", speechModel, err)
	}
	t.Logf("ollama %s: %d voices, default %q — %v", speechModel, len(catalog.Voices), catalog.Default, catalog.Voices[:3])
}
