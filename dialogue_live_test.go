package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"atelier/internal/mediasniff"
)

// liveDialogueSchemaCheck is one endpoint of TestLiveDialogueSchemas: the
// flavor its live schema must read as, and the pinned fixture its parsed
// input must still match (empty for the single-voice guards).
type liveDialogueSchemaCheck struct {
	model, flavor, fixture string
}

// liveDialogueSchemaChecks lists every dialogue endpoint the resolvers were
// written against, plus the single-voice neighbors whose schemas must keep
// reading as "not a dialogue model" — the fal ones, because generate_speech
// refuses a dialogue endpoint up front and the speech picker hides it.
func liveDialogueSchemaChecks(provider string) []liveDialogueSchemaCheck {
	switch provider {
	case "fal":
		return []liveDialogueSchemaCheck{
			{model: defaultFalDialogueModel, flavor: dialogueFlavorTurnList, fixture: falElevenLabsDialogueFixture},
			{model: "mureka/api/generate/podcast", flavor: dialogueFlavorTurnList, fixture: falMurekaPodcastFixture},
			{model: "fal-ai/vibevoice", flavor: dialogueFlavorScriptSpeakers, fixture: falVibeVoiceFixture},
			{model: "fal-ai/vibevoice/7b", flavor: dialogueFlavorScriptSpeakers, fixture: falVibeVoice7BFixture},
			{model: "google/gemini-3.8-flash-tts", flavor: dialogueFlavorSpeakerTurns, fixture: falGeminiDialogueFixture},
			{model: "google/gemini-3.8-flash-lite-tts", flavor: dialogueFlavorSpeakerTurns, fixture: falGeminiDialogueFixture},
			{model: defaultFalAudioModel, flavor: ""},
			{model: defaultFalAudioCloneModel, flavor: ""},
			// The single-speaker VibeVoice: the same id marker, no dialogue mode.
			{model: "fal-ai/vibevoice/0.5b", flavor: ""},
		}
	case "runware":
		return []liveDialogueSchemaCheck{
			{model: defaultRunwareDialogueModel, flavor: dialogueFlavorSpeechVoices, fixture: runwareGeminiDialogueFixture},
			{model: "fishaudio:s3@pro", flavor: dialogueFlavorSpeechVoiceIDs, fixture: runwareFishS3Fixture},
			{model: "fishaudio:s2.1@pro", flavor: dialogueFlavorSpeechVoiceIDs, fixture: "fishaudio-s2.1-pro.json"},
			{model: "runware:dia2@2b", flavor: dialogueFlavorS1S2, fixture: runwareDia2Fixture},
			{model: heygenRunwareModel, flavor: ""},
		}
	default:
		return []liveDialogueSchemaCheck{
			{model: defaultReplicateDialogueModel, flavor: dialogueFlavorSecondVoice, fixture: replicateGeminiDialogueFixture},
			{model: "google/gemini-3.8-flash-lite-tts", flavor: dialogueFlavorSecondVoice, fixture: replicateGeminiDialogueFixture},
			{model: "microsoft/vibevoice", flavor: dialogueFlavorSpeakerSlots, fixture: replicateVibeVoiceFixture},
			{model: "zsxkib/dia", flavor: dialogueFlavorS1S2, fixture: replicateDiaFixture},
		}
	}
}

// dialogueFlavorOf is the per-provider classifier behind one name, for the
// live table.
func dialogueFlavorOf(provider string, schema *ModelInputSchema) string {
	switch provider {
	case "runware":
		return runwareDialogueFlavor(schema)
	case "replicate":
		return replicateDialogueFlavor(schema)
	default:
		flavor, _ := falDialogueFlavor(schema)
		return flavor
	}
}

// TestLiveDialogueSchemas reads every dialogue endpoint's live input schema —
// fal's and Replicate's with the keychain keys read in-process (fal's route is
// public but its client requires a key), Runware's from its public docs — and
// checks the two things a pinned fixture cannot say on its own: the flavor
// classifier still reads each LIVE schema as the flavor its resolver was
// written for, and that schema still matches the pin the resolver tests run
// against. It submits no generation and spends nothing; a provider without a
// key in the keychain is skipped with a log line. The keys are read
// in-process and never logged.
//
//	ATELIER_LIVE_DIALOGUE_SCHEMAS=1 go test -run TestLiveDialogueSchemas -v .
func TestLiveDialogueSchemas(t *testing.T) {
	if os.Getenv("ATELIER_LIVE_DIALOGUE_SCHEMAS") == "" {
		t.Skip("set ATELIER_LIVE_DIALOGUE_SCHEMAS=1 to read every dialogue endpoint's live schema (free: no generation is submitted)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	client := &http.Client{Timeout: 30 * time.Second}
	root := t.TempDir()
	for _, provider := range []string{"fal", "runware", "replicate"} {
		provider := provider
		t.Run(provider, func(t *testing.T) {
			var fetch func(ctx context.Context, model string) ([]byte, error)
			switch provider {
			case "fal":
				apiKey, err := loadFalAPIKey()
				if err != nil || strings.TrimSpace(apiKey) == "" {
					t.Skipf("no fal key in the keychain (err=%v)", err)
				}
				fetch = newFalSchemaCache(client, root).fetch
			case "replicate":
				apiKey, err := loadReplicateAPIKey()
				if err != nil || strings.TrimSpace(apiKey) == "" {
					t.Skipf("no Replicate key in the keychain (err=%v)", err)
				}
				fetch = newReplicateSchemaCache(client, root).fetch
			default:
				fetch = newRunwareSchemaCache(client, root).fetch
			}
			for _, check := range liveDialogueSchemaChecks(provider) {
				raw, err := fetch(ctx, check.model)
				if err != nil {
					t.Errorf("%s: the live schema could not be read: %v", check.model, err)
					continue
				}
				live, err := parseModelInputSchema(raw)
				if err != nil {
					t.Errorf("%s: the live schema does not parse: %v", check.model, err)
					continue
				}
				if got := dialogueFlavorOf(provider, live); got != check.flavor {
					t.Errorf("%s: the live schema reads as flavor %q, want %q", check.model, got, check.flavor)
					continue
				}
				if check.fixture == "" {
					continue
				}
				pinnedRaw := readVoiceFixture(t, provider+"-schemas", check.fixture)
				if provider == "runware" {
					// The cache stores Runware's public doc rewrapped into its
					// task component, so the pin is rewrapped the same way.
					if pinnedRaw, err = rewrapRunwareSchema(pinnedRaw); err != nil {
						t.Fatalf("rewrap %s: %v", check.fixture, err)
					}
				}
				pinned, err := parseModelInputSchema(pinnedRaw)
				if err != nil {
					t.Fatalf("%s: the pinned schema does not parse: %v", check.fixture, err)
				}
				if !reflect.DeepEqual(live.Properties, pinned.Properties) || !reflect.DeepEqual(live.Required, pinned.Required) {
					t.Errorf("%s: the live input schema differs from the pinned %s — re-pin it and rerun the resolver tests (differing properties: %s)",
						check.model, check.fixture, strings.Join(liveSchemaDrift(live, pinned), ", "))
				}
			}
		})
	}
}

// liveSchemaDrift names the properties whose parsed shape differs between two
// schemas, so a drifted pin says what to look at.
func liveSchemaDrift(live, pinned *ModelInputSchema) []string {
	var drifted []string
	seen := map[string]bool{}
	for _, name := range append(append([]string{}, live.order...), pinned.order...) {
		if seen[name] {
			continue
		}
		seen[name] = true
		a, aOK := live.Properties[name]
		b, bOK := pinned.Properties[name]
		if aOK != bOK || !reflect.DeepEqual(a, b) {
			drifted = append(drifted, name)
		}
	}
	if !reflect.DeepEqual(live.Required, pinned.Required) {
		drifted = append(drifted, fmt.Sprintf("required %v → %v", pinned.Required, live.Required))
	}
	return drifted
}

// The three paid checks below run generate_dialogue through the real tool
// gateway against the live provider with the keychain's key — the
// TestLiveFalVoiceChange stance. Each spends real money on ONE short
// two-voice conversation, keeps the clip for listening in
// ATELIER_LIVE_DIALOGUE_OUT (a fresh temp directory when unset), and confirms
// what no mock can: the gate opens on a real key, the provider accepts the
// body the resolver builds, and the result is audio of about the length two
// spoken lines take. Whether the two voices SOUND like two people needs ears.
// The keys are read in-process and never logged.
//
//	ATELIER_LIVE_FAL_DIALOGUE=1 go test -run TestLiveFalDialogue -v .
//	ATELIER_LIVE_RUNWARE_DIALOGUE=1 go test -run TestLiveRunwareDialogue -v .
//	ATELIER_LIVE_REPLICATE_DIALOGUE=1 go test -run TestLiveReplicateDialogue -v .

// liveDialogueRun carries one paid generation's setup.
type liveDialogueRun struct {
	provider string
	// model overrides the provider's default dialogue slot; empty keeps it.
	model string
	// script is the line-per-turn conversation.
	script string
	// references, when set, are speaker clips in speaker order (Dia's casting).
	references [][]byte
}

// liveDialogueVoiceLabels are the speaker labels each provider's default
// model casts by — its published catalog names.
const (
	liveDialogueGeminiScript = "Kore: Welcome back to the show.\nPuck: Thanks. Glad to be here."
	liveDialogueElevenScript = "Aria: Welcome back to the show.\nCharlotte: Thanks. Happy to be here."
)

func runLiveDialogue(t *testing.T, run liveDialogueRun) ToolAudioResult {
	t.Helper()
	var key string
	var err error
	switch run.provider {
	case "runware":
		key, err = loadRunwareAPIKey()
	case "replicate":
		key, err = loadReplicateAPIKey()
	default:
		key, err = loadFalAPIKey()
	}
	if err != nil || strings.TrimSpace(key) == "" {
		t.Fatalf("no %s key in the keychain (err=%v)", run.provider, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	app := NewApp()
	// A fresh storage root keeps the schema cache and the overrides out of the
	// user's ~/.atelier. mergeAppConfig then seeds exactly what a stock
	// install offers on that provider (fal's slots seed once speech is set).
	seed := AppConfig{Storage: ConfigStorage{Root: t.TempDir()}}
	switch run.provider {
	case "runware":
		seed.Models.SpeechProvider = "runware"
	case "replicate":
		seed.Models.SpeechProvider = "replicate"
	default:
		seed.Providers.Fal.AudioModel = defaultFalAudioModel
	}
	config := mergeAppConfig(seed)
	if run.model != "" {
		switch run.provider {
		case "runware":
			config.Providers.Runware.DialogueModel = run.model
		case "replicate":
			config.Providers.Replicate.DialogueModel = run.model
		default:
			config.Providers.Fal.DialogueModel = run.model
		}
	}
	if !dialogueGenerationConfigured(config) {
		t.Fatalf("generate_dialogue is not offered with a %s key on the %s speech route", run.provider, run.provider)
	}
	definition, ok := defaultHarnessToolRegistry(ctx, config, app).Get(dialogueGenerationToolName)
	if !ok {
		t.Fatal("generate_dialogue passes its gate but is missing from the registry")
	}
	t.Logf("description as the planner reads it:\n%s", definition.Description)
	gateway := newToolGateway(app, config)
	for _, clip := range run.references {
		gateway.tools.AttachedAudios = append(gateway.tools.AttachedAudios, "data:audio/wav;base64,"+base64.StdEncoding.EncodeToString(clip))
	}

	began := time.Now()
	result, summary, err := definition.Execute(ctx, gateway.tools, HarnessToolCall{Name: dialogueGenerationToolName, Content: run.script})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	typed, ok := result.(ToolAudioResult)
	if !ok {
		t.Fatalf("result = %T, want ToolAudioResult", result)
	}
	if typed.Count != 1 || len(typed.Audios) != 1 {
		t.Fatalf("tool result = %+v, want one dialogue clip", typed)
	}
	// The harness deletes a staged clip once it is saved; nothing saves it here.
	t.Cleanup(func() { _ = os.Remove(typed.Audios[0].TempPath) })
	delivered, err := os.ReadFile(typed.Audios[0].TempPath)
	if err != nil {
		t.Fatalf("read the delivered clip: %v", err)
	}
	t.Logf("%s in %s; model=%s mime=%s notices=%v", summary, time.Since(began).Round(time.Millisecond),
		typed.Model, typed.Audios[0].MimeType, typed.Notices)
	seconds, ok := mediasniff.AudioDuration(delivered)
	if !ok {
		t.Errorf("the delivered clip (%d bytes, %s) is not audio the sniffer can read", len(delivered), typed.Audios[0].MimeType)
	} else {
		t.Logf("delivered: %d bytes, %.2fs", len(delivered), seconds)
		// Two short spoken lines take a few seconds; silence or a truncated
		// answer would read far outside that.
		if seconds < 1.5 || seconds > 60 {
			t.Errorf("delivered %.2fs for two short lines — listen to the clip", seconds)
		}
	}
	if typed.CostMicros > 0 {
		t.Logf("recorded cost: $%.6f", float64(typed.CostMicros)/1e6)
	}

	// Keep the clip for listening.
	outDir := os.Getenv("ATELIER_LIVE_DIALOGUE_OUT")
	if outDir == "" {
		if outDir, err = os.MkdirTemp("", "atelier-dialogue-"); err != nil {
			t.Fatalf("create the output directory: %v", err)
		}
	} else if err = os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatalf("create the output directory: %v", err)
	}
	name := strings.NewReplacer("/", "_", ":", "_", "@", "_").Replace(run.provider + "-" + typed.Model)
	_ = os.WriteFile(filepath.Join(outDir, name+audioExtensionForMediaType(typed.Audios[0].MimeType)), delivered, 0o644)
	t.Logf("clip for listening: %s", outDir)
	return typed
}

// TestLiveFalDialogue is the paid fal check. The default model is ElevenLabs'
// text-to-dialogue; ATELIER_LIVE_FAL_DIALOGUE_MODEL picks another fal dialogue
// endpoint instead — google/gemini-3.8-flash-tts (Gemini in two-speaker mode,
// "Kore" and "Puck") or mureka/api/generate/podcast. Both VibeVoice ids refuse
// up front: fal retired them (falRetiredDialogueEndpoints), verified live
// 2026-12-15.
//
// Verified live 2026-12-15:
//
//   - ElevenLabs: a 3.55s MP3 of the two lines in 8.0s, no notices,
//     estimated $0.005 (66 characters at $0.10 per 1,000);
//
//   - Gemini 3.8 Flash TTS: a 2.99s WAV in 8.6s, no notices, estimated
//     $0.0022;
//
//   - VibeVoice, the 1.5B id and the 7B alias alike: the submit accepted, the
//     request held about 85 seconds, then the result read answered 410 Gone,
//     "This endpoint is deprecated and no longer available", while fal's
//     catalog listed both "active" and still served their schemas.
//
//     ATELIER_LIVE_FAL_DIALOGUE=1 go test -run TestLiveFalDialogue -v .
func TestLiveFalDialogue(t *testing.T) {
	if os.Getenv("ATELIER_LIVE_FAL_DIALOGUE") == "" {
		t.Skip("set ATELIER_LIVE_FAL_DIALOGUE=1 to run one paid two-voice dialogue against the live fal API (about $0.005)")
	}
	run := liveDialogueRun{provider: "fal", model: os.Getenv("ATELIER_LIVE_FAL_DIALOGUE_MODEL"), script: liveDialogueElevenScript}
	switch {
	case strings.Contains(run.model, "vibevoice"):
		run.script = "Alice: Welcome back to the show.\nCarter: Thanks. Glad to be here."
	case strings.Contains(run.model, "gemini"):
		run.script = liveDialogueGeminiScript
	}
	runLiveDialogue(t, run)
}

// TestLiveRunwareDialogue is the paid Runware check. The default model is
// Gemini TTS in its two-speaker mode. ATELIER_LIVE_RUNWARE_DIALOGUE_MODEL
// picks another Runware dialogue model: runware:dia2@2b (voices cloned from
// two clips this synthesizes with macOS `say`, sent inline) or a Fish Audio
// model (labels must then be Fish Audio library voice ids, which only
// ATELIER_LIVE_RUNWARE_DIALOGUE_IDS can supply — two 32-character ids,
// comma-separated). Against the live index on 2026-12-15 the picker offered
// exactly four models: Dia2, Fish S2.1 Pro, Fish S3 Pro, Gemini 3.8 Flash TTS.
//
// Verified live 2026-12-15:
//
//   - Gemini: a 3.65s MP3 in 3.9s, no notices, $0.0016 as Runware reported it;
//   - Dia2 with two inline reference clips: a 3.77s MP3 in 12.4s, $0.0111.
//
// The first Dia2 attempt uploaded the clips through mediaStorage, the way the
// transcription path does, and Runware refused: "Value for 'inputs.audios.0'
// parameter must be publicly accessible" — about 38 seconds in, for the stored
// UUID and for its mediaURL alike (an anonymous GET of that URL answered 404:
// storage is private to the account, while Dia2's worker fetches a reference
// over public HTTP). The same clip as a data URI was accepted, so the clips
// ride inline now. Neither Fish Audio model has been run paid: its speakers
// are Fish Audio library voice ids this test cannot invent.
//
//	ATELIER_LIVE_RUNWARE_DIALOGUE=1 go test -run TestLiveRunwareDialogue -v .
func TestLiveRunwareDialogue(t *testing.T) {
	if os.Getenv("ATELIER_LIVE_RUNWARE_DIALOGUE") == "" {
		t.Skip("set ATELIER_LIVE_RUNWARE_DIALOGUE=1 to run one paid two-voice dialogue against the live Runware API (cents)")
	}
	run := liveDialogueRun{provider: "runware", model: os.Getenv("ATELIER_LIVE_RUNWARE_DIALOGUE_MODEL"), script: liveDialogueGeminiScript}
	switch {
	case strings.Contains(run.model, "dia"):
		run.references = [][]byte{
			liveSpeechLine(t, "Daniel", "This is the host of the evening show, speaking a calm and steady line."),
			liveSpeechLine(t, "Samantha", "And this is the guest, delighted to join the conversation tonight."),
		}
	case strings.Contains(run.model, "fish"):
		ids := strings.Split(os.Getenv("ATELIER_LIVE_RUNWARE_DIALOGUE_IDS"), ",")
		if len(ids) != 2 || !fishVoiceID.MatchString(strings.TrimSpace(ids[0])) || !fishVoiceID.MatchString(strings.TrimSpace(ids[1])) {
			t.Skip("Fish Audio casts by library voice id: set ATELIER_LIVE_RUNWARE_DIALOGUE_IDS to two 32-character ids, comma-separated")
		}
		run.script = strings.TrimSpace(ids[0]) + ": Welcome back to the show.\n" + strings.TrimSpace(ids[1]) + ": Thanks. Glad to be here."
	}
	runLiveDialogue(t, run)
}

// TestLiveReplicateDialogue is the paid Replicate check: Google's Gemini TTS
// packaging in two-speaker mode. ATELIER_LIVE_REPLICATE_DIALOGUE_MODEL picks
// another Replicate dialogue model: microsoft/vibevoice ("Alice" and "Carter"
// as its speaker labels) or zsxkib/dia (which takes no reference clips — see
// below). Space runs at least a minute apart: an account under $5 of credit may
// create one prediction per ten seconds.
//
// Verified live 2026-12-15:
//
//   - Gemini: a 3.63s WAV in 7.7s, no notices (Replicate reports no price);
//   - VibeVoice: 4.34s of audio in 53.9s, an L40S cold start;
//   - Dia: a 16.66s WAV in 92.9s — the model pads far past two short lines —
//     with the reference clips left home under their notice.
//
// Two things only the live run showed. microsoft/vibevoice and zsxkib/dia are
// COMMUNITY models (is_official false): the model-scoped prediction route
// answered 404 for them while their pages and schemas read fine, so they now
// run by version (createPrediction), and a low-credit account's one-create
// burst is not spent on the attempt that 404s. And Dia refuses a reference
// clip without its transcript — "Audio Prompt Text input cannot be empty when
// using audio prompt" — though its schema calls the transcript optional, so
// the resolver leaves the clips home and says so.
//
//	ATELIER_LIVE_REPLICATE_DIALOGUE=1 go test -run TestLiveReplicateDialogue -v .
func TestLiveReplicateDialogue(t *testing.T) {
	if os.Getenv("ATELIER_LIVE_REPLICATE_DIALOGUE") == "" {
		t.Skip("set ATELIER_LIVE_REPLICATE_DIALOGUE=1 to run one paid two-voice dialogue against the live Replicate API (cents; Replicate reports no price)")
	}
	run := liveDialogueRun{provider: "replicate", model: os.Getenv("ATELIER_LIVE_REPLICATE_DIALOGUE_MODEL"), script: liveDialogueGeminiScript}
	switch {
	case strings.Contains(run.model, "vibevoice"):
		run.script = "Alice: Welcome back to the show.\nCarter: Thanks. Glad to be here."
	case strings.Contains(run.model, "dia"):
		run.references = [][]byte{
			liveSpeechLine(t, "Daniel", "This is the host of the evening show, speaking a calm and steady line."),
			liveSpeechLine(t, "Samantha", "And this is the guest, delighted to join the conversation tonight."),
		}
	}
	runLiveDialogue(t, run)
}

// liveSpeechLine returns a few seconds of real speech as WAV bytes in the
// named macOS `say` voice (the default voice when that one is not installed),
// so a reference-cloning model has two speakers to clone. It skips the test
// off macOS.
func liveSpeechLine(t *testing.T, voice, text string) []byte {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("reference clips need macOS `say` to synthesize two voices")
	}
	path := filepath.Join(t.TempDir(), "line.wav")
	args := []string{"-o", path, "--file-format=WAVE", "--data-format=LEI16@22050"}
	if out, err := exec.Command("say", append(args, "-v", voice, text)...).CombinedOutput(); err != nil {
		t.Logf("`say` has no %q voice (%v); using the default voice", voice, strings.TrimSpace(string(out)))
		if out, err = exec.Command("say", append(args, text)...).CombinedOutput(); err != nil {
			t.Skipf("macOS `say` could not synthesize a reference clip (%v: %s)", err, out)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the synthesized clip: %v", err)
	}
	return data
}
