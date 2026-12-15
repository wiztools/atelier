package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/zalando/go-keyring"
)

// Dialogue fixtures: the pinned schemas each resolver is verified against
// (captured 2026-12-15 — fal's public OpenAPI route, Runware's public docs,
// and Replicate's public model schema pages, which carry the same document
// latest_version.openapi_schema serves).
const (
	falElevenLabsDialogueFixture = "elevenlabs-text-to-dialogue-eleven-v3.json"
	falMurekaPodcastFixture      = "mureka-api-generate-podcast.json"
	falVibeVoiceFixture          = "vibevoice.json"
	// VibeVoice 7B — the same shape as the 1.5B above, and the variant still
	// served (the 1.5B answers 410 Gone while fal lists it active).
	falVibeVoice7BFixture = "vibevoice-7b.json"
	// Google's Gemini TTS as fal packages it: speakers[] + turns[], the third
	// shape the same two models take across the three providers.
	falGeminiDialogueFixture     = "google-gemini-3.8-flash-tts.json"
	runwareGeminiDialogueFixture = "google-gemini-3.8-flash-tts.json"
	runwareFishS3Fixture         = "fishaudio-s3-pro.json"
	runwareDia2Fixture           = "runware-dia2-2b.json"
	// The Gemini 3.8 Flash and Flash Lite packagings publish an identical
	// input schema; one pin serves both ids.
	replicateGeminiDialogueFixture = "google-gemini-3.8-flash-tts.json"
	replicateVibeVoiceFixture      = "microsoft-vibevoice.json"
	replicateDiaFixture            = "zsxkib-dia.json"
)

func parseFalFixture(t *testing.T, name string) *ModelInputSchema {
	t.Helper()
	schema, err := parseModelInputSchema(readVoiceFixture(t, "fal-schemas", name))
	if err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	return schema
}

func dialogueLines(lines ...string) []DialogueTurn {
	turns, problems := parseDialogueScript(strings.Join(lines, "\n"))
	if len(problems) > 0 {
		panic("test fixture script has problems: " + strings.Join(problems, "; "))
	}
	return turns
}

func dialogueRequest(model string, lines ...string) DialogueGenerateRequest {
	return DialogueGenerateRequest{Model: model, Turns: dialogueLines(lines...)}
}

func TestParseDialogueScript(t *testing.T) {
	tests := []struct {
		name     string
		script   string
		want     []DialogueTurn
		problems int
	}{
		{name: "one turn per line", script: "Aria: Good evening.\nCharlotte: Happy to be here.",
			want: []DialogueTurn{{Speaker: "Aria", Text: "Good evening."}, {Speaker: "Charlotte", Text: "Happy to be here."}}},
		{name: "literal backslash-n from the kwarg dialects", script: `Aria: Hi.\nCharlotte: Hello.`,
			want: []DialogueTurn{{Speaker: "Aria", Text: "Hi."}, {Speaker: "Charlotte", Text: "Hello."}}},
		{name: "CRLF and blank lines", script: "Aria: Hi.\r\n\r\n  \r\nCharlotte: Hello.\r\n",
			want: []DialogueTurn{{Speaker: "Aria", Text: "Hi."}, {Speaker: "Charlotte", Text: "Hello."}}},
		{name: "list markers on a pasted script", script: "1. Aria: Hi.\n2) Charlotte: Hello.\n- Aria: Again.\n* Charlotte: Sure.",
			want: []DialogueTurn{{Speaker: "Aria", Text: "Hi."}, {Speaker: "Charlotte", Text: "Hello."}, {Speaker: "Aria", Text: "Again."}, {Speaker: "Charlotte", Text: "Sure."}}},
		{name: "only the first colon splits", script: "Aria: Meet me at 3:30, sharp.",
			want: []DialogueTurn{{Speaker: "Aria", Text: "Meet me at 3:30, sharp."}}},
		{name: "a full-width colon splits too", script: "Aria：こんにちは",
			want: []DialogueTurn{{Speaker: "Aria", Text: "こんにちは"}}},
		{name: "a direction closes the label", script: "Aria (whispering): Come here.",
			want: []DialogueTurn{{Speaker: "Aria", Direction: "whispering", Text: "Come here."}}},
		{name: "a cue inside the words stays in the text", script: "Aria: [laughs] That's funny.",
			want: []DialogueTurn{{Speaker: "Aria", Text: "[laughs] That's funny."}}},
		{name: "a line without a label is reported, not dropped", script: "Aria: Hi.\nJust some narration.\nCharlotte: Hello.",
			want: []DialogueTurn{{Speaker: "Aria", Text: "Hi."}, {Speaker: "Charlotte", Text: "Hello."}}, problems: 1},
		{name: "a label without words is reported", script: "Aria:", problems: 1},
		{name: "an empty script has no turns", script: "  \n\n"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			turns, problems := parseDialogueScript(test.script)
			if len(problems) != test.problems {
				t.Fatalf("problems = %v, want %d", problems, test.problems)
			}
			if len(problems) > 0 && !strings.Contains(problems[0], "line ") {
				t.Fatalf("a problem should name its line: %q", problems[0])
			}
			if !reflect.DeepEqual(turns, test.want) {
				t.Fatalf("turns = %+v, want %+v", turns, test.want)
			}
		})
	}
}

func TestDialogueSpeakerProblem(t *testing.T) {
	for _, label := range []string{"Aria", "Kore", "en-Alice_woman", "bf322df2096a46f18c579d0baa36f41d"} {
		if problem := dialogueSpeakerProblem(label); problem != "" {
			t.Errorf("%q is a plausible voice label, got %q", label, problem)
		}
	}
	if problem := dialogueSpeakerProblem("a gruff old pirate"); !strings.Contains(problem, "description, not a voice") {
		t.Errorf("a phrase should be corrected as a description, got %q", problem)
	}
	// A 32-hex label is Fish Audio's spelling, so its shape alone is never
	// refused — the designed-voice reading rides only a catalog that lacks it.
	if hint := dialogueUnknownVoiceHint("aa9746e325ff46d482a54fe5bc87890f"); !strings.Contains(hint, "generate_speech") {
		t.Errorf("a 32-hex label should carry the designed-voice hint, got %q", hint)
	}
	if hint := dialogueUnknownVoiceHint("Aria"); hint != "" {
		t.Errorf("a catalog name adds no hint, got %q", hint)
	}
}

func TestCheckDialogueBounds(t *testing.T) {
	three := dialogueLines("A: One.", "B: Two.", "C: Three.")
	tests := []struct {
		name   string
		turns  []DialogueTurn
		bounds dialogueBounds
		want   string // substring of the refusal; empty means no error
	}{
		{name: "unset bounds never refuse", turns: three, bounds: dialogueBounds{}},
		{name: "a single speaker on an exactly-two model", turns: dialogueLines("A: One."), bounds: dialogueBounds{minSpeakers: 2, maxSpeakers: 2}, want: "speaks exactly 2 speakers in dialogue mode; the script names 1"},
		{name: "three speakers on an exactly-two model", turns: three, bounds: dialogueBounds{minSpeakers: 2, maxSpeakers: 2}, want: "speaks at most 2 speakers; the script names 3"},
		{name: "a voice cap names the split remedy", turns: three, bounds: dialogueBounds{maxVoices: 2}, want: "at most 2 distinct voices per request"},
		{name: "a turn cap", turns: three, bounds: dialogueBounds{maxTurns: 2}, want: "at most 2 turns per request"},
		{name: "a character cap", turns: dialogueLines("A: 12345"), bounds: dialogueBounds{maxChars: 4}, want: "at most 4 characters of dialogue per request; the script runs to 5"},
		{name: "at the cap passes", turns: three, bounds: dialogueBounds{minSpeakers: 1, maxSpeakers: 3, maxVoices: 3, maxTurns: 3, maxChars: 15}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := checkDialogueBounds("m", test.turns, test.bounds)
			if test.want == "" {
				if err != nil {
					t.Fatalf("unexpected refusal: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("err = %v, want it to contain %q", err, test.want)
			}
		})
	}
}

// TestFalDialogueFlavors pins the classification against real schemas: the
// two turn-list endpoints and VibeVoice are dialogue-shaped, and nothing else
// in the pinned fal catalog is.
func TestFalDialogueFlavors(t *testing.T) {
	tests := map[string]string{
		falElevenLabsDialogueFixture:    dialogueFlavorTurnList,
		falMurekaPodcastFixture:         dialogueFlavorTurnList,
		falVibeVoiceFixture:             dialogueFlavorScriptSpeakers,
		falVibeVoice7BFixture:           dialogueFlavorScriptSpeakers,
		falGeminiDialogueFixture:        dialogueFlavorSpeakerTurns,
		"elevenlabs-tts-eleven-v3.json": "",
		"elevenlabs-voice-changer.json": "",
		"kokoro-american-english.json":  "",
	}
	for fixture, want := range tests {
		flavor, path := falDialogueFlavor(parseFalFixture(t, fixture))
		if flavor != want {
			t.Errorf("%s flavor = %q, want %q", fixture, flavor, want)
		}
		switch fixture {
		case falElevenLabsDialogueFixture:
			if path != "inputs" {
				t.Errorf("ElevenLabs turns ride %q, want inputs", path)
			}
		case falMurekaPodcastFixture:
			if path != "conversations" {
				t.Errorf("Mureka turns ride %q, want conversations", path)
			}
		case falGeminiDialogueFixture:
			if path != "turns" {
				t.Errorf("Gemini turns ride %q, want turns", path)
			}
		}
	}
	if flavor, _ := falDialogueFlavor(nil); flavor != "" {
		t.Errorf("a nil schema has no flavor, got %q", flavor)
	}
	if flavor := runwareDialogueFlavor(nil); flavor != "" {
		t.Errorf("a nil Runware schema has no flavor, got %q", flavor)
	}
	if flavor := replicateDialogueFlavor(nil); flavor != "" {
		t.Errorf("a nil Replicate schema has no flavor, got %q", flavor)
	}
}

func TestResolveFalDialogueBodyElevenLabs(t *testing.T) {
	schema := parseFalFixture(t, falElevenLabsDialogueFixture)
	t.Run("turns map onto inputs with per-turn voices", func(t *testing.T) {
		body, notices, err := resolveFalDialogueBody(schema, dialogueRequest(defaultFalDialogueModel,
			"Aria: Good evening, everyone.", "Charlotte: [laughs] Happy to be here."))
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		want := map[string]any{"inputs": []map[string]any{
			{"voice": "Aria", "text": "Good evening, everyone."},
			{"voice": "Charlotte", "text": "[laughs] Happy to be here."},
		}}
		if !reflect.DeepEqual(body, want) {
			t.Fatalf("body = %v, want %v", body, want)
		}
		if len(notices) != 0 {
			t.Fatalf("notices = %v, want none", notices)
		}
	})
	t.Run("a label matches its catalog spelling case-insensitively", func(t *testing.T) {
		body, _, err := resolveFalDialogueBody(schema, dialogueRequest(defaultFalDialogueModel, "aria: Hello."))
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if voice := body["inputs"].([]map[string]any)[0]["voice"]; voice != "Aria" {
			t.Fatalf("voice = %v, want the catalog spelling Aria", voice)
		}
	})
	t.Run("an off-list name rides for the endpoint to judge — the examples are not an enum", func(t *testing.T) {
		body, _, err := resolveFalDialogueBody(schema, dialogueRequest(defaultFalDialogueModel, "Rachel: Hello."))
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if voice := body["inputs"].([]map[string]any)[0]["voice"]; voice != "Rachel" {
			t.Fatalf("voice = %v, want Rachel passed through", voice)
		}
	})
	t.Run("a direction becomes a bracket cue", func(t *testing.T) {
		body, _, err := resolveFalDialogueBody(schema, dialogueRequest(defaultFalDialogueModel, "Aria (whispering): Come here."))
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if text := body["inputs"].([]map[string]any)[0]["text"]; text != "[whispering] Come here." {
			t.Fatalf("text = %q, want the direction as a bracket cue", text)
		}
	})
	t.Run("eleven voices refuse with the split remedy", func(t *testing.T) {
		lines := make([]string, 0, 11)
		for i := 0; i < 11; i++ {
			lines = append(lines, fmt.Sprintf("V%d: Line.", i))
		}
		_, _, err := resolveFalDialogueBody(schema, dialogueRequest(defaultFalDialogueModel, lines...))
		if err == nil || !strings.Contains(err.Error(), "at most 10 distinct voices per request") {
			t.Fatalf("err = %v, want the documented ten-voice ceiling", err)
		}
	})
	t.Run("a script past 2,000 characters refuses with the split remedy", func(t *testing.T) {
		long := strings.Repeat("word ", 500)
		_, _, err := resolveFalDialogueBody(schema, dialogueRequest(defaultFalDialogueModel, "Aria: "+long))
		if err == nil || !strings.Contains(err.Error(), "at most 2000 characters of dialogue per request") {
			t.Fatalf("err = %v, want the documented character ceiling", err)
		}
	})
	t.Run("attached clips are reported unused", func(t *testing.T) {
		req := dialogueRequest(defaultFalDialogueModel, "Aria: Hello.")
		req.References = []DialogueSpeakerReference{{Speaker: "Aria", Audio: "data:audio/mpeg;base64,AA"}}
		_, notices, err := resolveFalDialogueBody(schema, req)
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if len(notices) != 1 || !strings.Contains(notices[0], "were not used") {
			t.Fatalf("notices = %v, want the unused-reference notice", notices)
		}
	})
	t.Run("a nil schema refuses rather than guessing a shape", func(t *testing.T) {
		if _, _, err := resolveFalDialogueBody(nil, dialogueRequest("fal-ai/elevenlabs/text-to-dialogue/eleven-v3", "Aria: Hi.")); !errors.Is(err, errDialogueNoSchema) {
			t.Fatalf("err = %v, want errDialogueNoSchema", err)
		}
	})
	t.Run("a single-voice endpoint refuses with the Settings remedy", func(t *testing.T) {
		_, _, err := resolveFalDialogueBody(parseFalFixture(t, "elevenlabs-tts-eleven-v3.json"), dialogueRequest("fal-ai/elevenlabs/tts/eleven-v3", "Aria: Hi."))
		if err == nil || !strings.Contains(err.Error(), "takes no dialogue turns") {
			t.Fatalf("err = %v, want the non-dialogue refusal", err)
		}
	})
}

func TestResolveFalDialogueBodyMurekaAndVibeVoice(t *testing.T) {
	t.Run("Mureka: a closed enum refuses an unknown voice, naming the catalog", func(t *testing.T) {
		schema := parseFalFixture(t, falMurekaPodcastFixture)
		if _, _, err := resolveFalDialogueBody(schema, dialogueRequest("mureka/api/generate/podcast", "Aria: Hello.")); err == nil || !strings.Contains(err.Error(), "Ethan, Victoria, Jake, Luna, Emma") {
			t.Fatalf("err = %v, want the refusal listing Mureka's five voices", err)
		}
		body, _, err := resolveFalDialogueBody(schema, dialogueRequest("mureka/api/generate/podcast", "ethan: Hello.", "Victoria: Hi there."))
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		want := map[string]any{"conversations": []map[string]any{{"voice": "Ethan", "text": "Hello."}, {"voice": "Victoria", "text": "Hi there."}}}
		if !reflect.DeepEqual(body, want) {
			t.Fatalf("body = %v, want %v", body, want)
		}
	})
	t.Run("Mureka: eleven turns refuse on the schema's maxItems", func(t *testing.T) {
		schema := parseFalFixture(t, falMurekaPodcastFixture)
		lines := make([]string, 0, 11)
		for i := 0; i < 11; i++ {
			lines = append(lines, []string{"Ethan: Line.", "Victoria: Line."}[i%2])
		}
		if _, _, err := resolveFalDialogueBody(schema, dialogueRequest("mureka/api/generate/podcast", lines...)); err == nil || !strings.Contains(err.Error(), "at most 10 turns per request") {
			t.Fatalf("err = %v, want the schema's ten-turn cap", err)
		}
	})
	t.Run("VibeVoice: presets bind by speaker index and the script takes Speaker N prefixes", func(t *testing.T) {
		schema := parseFalFixture(t, falVibeVoiceFixture)
		body, notices, err := resolveFalDialogueBody(schema, dialogueRequest("acme/vibevoice-shape",
			"Alice: Welcome to the show.", "Carter: Thanks for having me.", "Alice: Shall we begin?"))
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		want := map[string]any{
			"script":   "Speaker1: Welcome to the show.\nSpeaker2: Thanks for having me.\nSpeaker1: Shall we begin?",
			"speakers": []map[string]any{{"preset": "Alice [EN]"}, {"preset": "Carter [EN]"}},
		}
		if !reflect.DeepEqual(body, want) {
			t.Fatalf("body = %v, want %v", body, want)
		}
		if len(notices) != 0 {
			t.Fatalf("notices = %v, want none", notices)
		}
	})
	t.Run("VibeVoice: a direction is left out under a notice, an unknown preset refuses", func(t *testing.T) {
		schema := parseFalFixture(t, falVibeVoiceFixture)
		_, notices, err := resolveFalDialogueBody(schema, dialogueRequest("acme/vibevoice-shape", "Alice (excited): Welcome!"))
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if len(notices) != 1 || !strings.Contains(notices[0], "takes no per-line direction") {
			t.Fatalf("notices = %v, want the dropped-direction notice", notices)
		}
		if _, _, err := resolveFalDialogueBody(schema, dialogueRequest("acme/vibevoice-shape", "Rachel: Welcome!")); err == nil || !strings.Contains(err.Error(), "Alice [EN]") {
			t.Fatalf("err = %v, want the refusal listing the presets", err)
		}
	})
}

func parseRunwareDialogueFixture(t *testing.T, name string) *ModelInputSchema {
	t.Helper()
	return parseRunwareFixture(t, string(readVoiceFixture(t, "runware-schemas", name)))
}

// TestResolveFalDialogueBodyGemini covers the speaker-turns shape fal gives
// Google's Gemini TTS: the two speakers are configured apart from the turns
// that reference them by alias, and a line's direction rides as that turn's
// delivery style rather than as a cue inside the words.
func TestResolveFalDialogueBodyGemini(t *testing.T) {
	schema := parseFalFixture(t, falGeminiDialogueFixture)
	t.Run("speakers and turns, each turn pointing at its speaker", func(t *testing.T) {
		body, notices, err := resolveFalDialogueBody(schema, dialogueRequest("google/gemini-3.8-flash-tts",
			"Kore: Good evening.", "Puck (excited): Evening!", "Kore: So we begin."))
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		want := map[string]any{
			"speakers": []any{
				map[string]any{"speaker_id": "Speaker1", "voice": "Kore"},
				map[string]any{"speaker_id": "Speaker2", "voice": "Puck"},
			},
			"turns": []any{
				map[string]any{"speaker_id": "Speaker1", "text": "Good evening."},
				map[string]any{"speaker_id": "Speaker2", "text": "Evening!", "style_instructions": "excited"},
				map[string]any{"speaker_id": "Speaker1", "text": "So we begin."},
			},
		}
		// Compared as it goes over the wire: the resolver builds typed maps
		// and slices, the request body is JSON.
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var sent map[string]any
		if err := json.Unmarshal(raw, &sent); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !reflect.DeepEqual(sent, want) {
			t.Fatalf("body = %s, want %v", raw, want)
		}
		// "For dialogue, omit prompt": the single-speaker input never rides.
		if _, has := body["prompt"]; has {
			t.Fatalf("prompt must be omitted in dialogue mode: %v", body)
		}
		if len(notices) != 0 {
			t.Fatalf("notices = %v, want none", notices)
		}
	})
	t.Run("one speaker refuses — the speakers array insists on two", func(t *testing.T) {
		_, _, err := resolveFalDialogueBody(schema, dialogueRequest("google/gemini-3.8-flash-tts", "Kore: A monologue."))
		if err == nil || !strings.Contains(err.Error(), "speaks exactly 2 speakers") {
			t.Fatalf("err = %v, want the exactly-two refusal", err)
		}
	})
	t.Run("three speakers refuse on the schema's maxItems", func(t *testing.T) {
		_, _, err := resolveFalDialogueBody(schema, dialogueRequest("google/gemini-3.8-flash-tts", "Kore: A.", "Puck: B.", "Charon: C."))
		if err == nil || !strings.Contains(err.Error(), "speaks at most 2 speakers; the script names 3") {
			t.Fatalf("err = %v, want the two-speaker cap", err)
		}
	})
	t.Run("an unknown voice refuses, naming the catalog", func(t *testing.T) {
		_, _, err := resolveFalDialogueBody(schema, dialogueRequest("google/gemini-3.8-flash-tts", "Kore: A.", "Aria: B."))
		if err == nil || !strings.Contains(err.Error(), "Zephyr") || !strings.Contains(err.Error(), "Aria") {
			t.Fatalf("err = %v, want the refusal listing Gemini's voices", err)
		}
	})
	t.Run("attached clips are reported unused", func(t *testing.T) {
		req := dialogueRequest("google/gemini-3.8-flash-tts", "Kore: A.", "Puck: B.")
		req.References = []DialogueSpeakerReference{{Speaker: "Kore", Audio: "data:audio/mpeg;base64,AA"}}
		_, notices, err := resolveFalDialogueBody(schema, req)
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if len(notices) != 1 || !strings.Contains(notices[0], "were not used") {
			t.Fatalf("notices = %v, want the unused-reference notice", notices)
		}
	})
}

func TestRunwareDialogueFlavors(t *testing.T) {
	tests := map[string]string{
		runwareGeminiDialogueFixture: dialogueFlavorSpeechVoices,
		runwareFishS3Fixture:         dialogueFlavorSpeechVoiceIDs,
		runwareDia2Fixture:           dialogueFlavorS1S2,
		// Fish S2.1 Pro: the same library-id casting as S3, found by the live
		// index sweep (2026-12-15).
		"fishaudio-s2.1-pro.json": dialogueFlavorSpeechVoiceIDs,
		"heygen-voice-1.0.json":   "",
	}
	for fixture, want := range tests {
		if flavor := runwareDialogueFlavor(parseRunwareDialogueFixture(t, fixture)); flavor != want {
			t.Errorf("%s flavor = %q, want %q", fixture, flavor, want)
		}
	}
}

func TestResolveRunwareDialogueTaskGemini(t *testing.T) {
	schema := parseRunwareDialogueFixture(t, runwareGeminiDialogueFixture)
	t.Run("two speakers bind through neutral aliases", func(t *testing.T) {
		task, notices, err := resolveRunwareDialogueTask(schema, dialogueRequest(defaultRunwareDialogueModel,
			"Kore: Good evening.", "Puck (excited): Evening!"))
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		speech := task["speech"].(map[string]any)
		if speech["text"] != "[Speaker1] Good evening.\n[Speaker2] [excited] Evening!" {
			t.Fatalf("speech.text = %q", speech["text"])
		}
		want := []any{
			map[string]any{"speaker": "Speaker1", "voice": "Kore"},
			map[string]any{"speaker": "Speaker2", "voice": "Puck"},
		}
		if !reflect.DeepEqual(speech["voices"], want) {
			t.Fatalf("speech.voices = %v, want %v", speech["voices"], want)
		}
		if task["taskType"] != "audioInference" || task["model"] != defaultRunwareDialogueModel {
			t.Fatalf("task = %v, want an audioInference task on the dialogue model", task)
		}
		if !runwareTaskValid(schema, task) {
			t.Fatalf("the task must satisfy the schema's own rules: %v", task)
		}
		if len(notices) != 0 {
			t.Fatalf("notices = %v, want none", notices)
		}
	})
	t.Run("one speaker refuses — dialogue mode needs both", func(t *testing.T) {
		_, _, err := resolveRunwareDialogueTask(schema, dialogueRequest(defaultRunwareDialogueModel, "Kore: A monologue."))
		if err == nil || !strings.Contains(err.Error(), "speaks exactly 2 speakers") {
			t.Fatalf("err = %v, want the exactly-two refusal", err)
		}
	})
	t.Run("three speakers refuse on the schema's maxItems", func(t *testing.T) {
		_, _, err := resolveRunwareDialogueTask(schema, dialogueRequest(defaultRunwareDialogueModel, "Kore: A.", "Puck: B.", "Charon: C."))
		if err == nil || !strings.Contains(err.Error(), "speaks at most 2 speakers; the script names 3") {
			t.Fatalf("err = %v, want the two-speaker cap", err)
		}
	})
	t.Run("an unknown voice refuses, naming the catalog", func(t *testing.T) {
		_, _, err := resolveRunwareDialogueTask(schema, dialogueRequest(defaultRunwareDialogueModel, "Kore: A.", "Aria: B."))
		if err == nil || !strings.Contains(err.Error(), "Kore") || !strings.Contains(err.Error(), "Zephyr") || !strings.Contains(err.Error(), "Aria") {
			t.Fatalf("err = %v, want the refusal listing Gemini's voices", err)
		}
	})
	t.Run("a designed-voice id refuses with the speech remedy", func(t *testing.T) {
		// Validation let the 32-hex label through (Fish Audio's spelling); the
		// catalog check is where it is unknown, and says where it DOES speak.
		_, _, err := resolveRunwareDialogueTask(schema, dialogueRequest(defaultRunwareDialogueModel, "Kore: A.", "aa9746e325ff46d482a54fe5bc87890f: B."))
		if err == nil || !strings.Contains(err.Error(), "generate_speech") {
			t.Fatalf("err = %v, want the refusal with the designed-voice hint", err)
		}
	})
	t.Run("attached clips are reported unused", func(t *testing.T) {
		req := dialogueRequest(defaultRunwareDialogueModel, "Kore: A.", "Puck: B.")
		req.References = []DialogueSpeakerReference{{Speaker: "Kore", Audio: "data:audio/mpeg;base64,AA"}}
		_, notices, err := resolveRunwareDialogueTask(schema, req)
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if len(notices) != 1 || !strings.Contains(notices[0], "were not used") {
			t.Fatalf("notices = %v, want the unused-reference notice", notices)
		}
	})
	t.Run("a single-voice speech model refuses with the Settings remedy", func(t *testing.T) {
		_, _, err := resolveRunwareDialogueTask(parseRunwareDialogueFixture(t, "heygen-voice-1.0.json"), dialogueRequest("heygen:voice@1.0", "Bram: Hi.", "Cove: Hello."))
		if err == nil || !strings.Contains(err.Error(), "takes no dialogue turns") {
			t.Fatalf("err = %v, want the non-dialogue refusal", err)
		}
	})
	t.Run("a nil schema refuses rather than guessing a shape", func(t *testing.T) {
		if _, _, err := resolveRunwareDialogueTask(nil, dialogueRequest(defaultRunwareDialogueModel, "Kore: A.", "Puck: B.")); !errors.Is(err, errDialogueNoSchema) {
			t.Fatalf("err = %v, want errDialogueNoSchema", err)
		}
	})
}

func TestResolveRunwareDialogueTaskFishAndDia2(t *testing.T) {
	const (
		alice = "bf322df2096a46f18c579d0baa36f41d"
		bob   = "0f4a44e11a2b4c3d8e5f9a8b7c6d5e4f"
	)
	t.Run("Fish Audio: speakers index the voices list and tag the text inline", func(t *testing.T) {
		schema := parseRunwareDialogueFixture(t, runwareFishS3Fixture)
		task, notices, err := resolveRunwareDialogueTask(schema, dialogueRequest("fishaudio:s3@pro", alice+": Hello.", bob+" (whispers): Hi."))
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		speech := task["speech"].(map[string]any)
		if speech["text"] != "<|speaker:0|> Hello.\n<|speaker:1|> [whispers] Hi." {
			t.Fatalf("speech.text = %q", speech["text"])
		}
		if !reflect.DeepEqual(speech["voices"], []any{alice, bob}) {
			t.Fatalf("speech.voices = %v, want the two library ids in speaker order", speech["voices"])
		}
		if !runwareTaskValid(schema, task) {
			t.Fatalf("the task must satisfy the schema's own rules: %v", task)
		}
		if len(notices) != 0 {
			t.Fatalf("notices = %v, want none", notices)
		}
	})
	t.Run("Fish Audio: a name is not a library id", func(t *testing.T) {
		schema := parseRunwareDialogueFixture(t, runwareFishS3Fixture)
		_, _, err := resolveRunwareDialogueTask(schema, dialogueRequest("fishaudio:s3@pro", "Alice: Hello.", "Carter: Hi."))
		if err == nil || !strings.Contains(err.Error(), "Fish Audio library voice id") {
			t.Fatalf("err = %v, want the library-id refusal", err)
		}
	})
	t.Run("Fish Audio: nine speakers refuse on the schema's maxItems", func(t *testing.T) {
		schema := parseRunwareDialogueFixture(t, runwareFishS3Fixture)
		lines := make([]string, 0, 9)
		for i := 0; i < 9; i++ {
			lines = append(lines, fmt.Sprintf("%032x: Line.", i))
		}
		if _, _, err := resolveRunwareDialogueTask(schema, dialogueRequest("fishaudio:s3@pro", lines...)); err == nil || !strings.Contains(err.Error(), "speaks at most 8 speakers") {
			t.Fatalf("err = %v, want the eight-speaker cap", err)
		}
	})
	t.Run("Dia2: a clip too large to send inline keeps every clip home", func(t *testing.T) {
		// [S1] takes the first clip, so dropping only the oversize one would
		// hand the other speaker's voice to [S1].
		schema := parseRunwareDialogueFixture(t, runwareDia2Fixture)
		req := dialogueRequest("runware:dia2@2b", "Anybody: Hello.", "Somebody: Hi.")
		big := "data:audio/wav;base64," + strings.Repeat("A", base64.StdEncoding.EncodedLen(runwareDialogueReferenceMaxBytes+1))
		req.References = []DialogueSpeakerReference{{Speaker: "Anybody", Audio: big}, {Speaker: "Somebody", Audio: "data:audio/wav;base64,AA"}}
		task, notices, err := resolveRunwareDialogueTask(schema, req)
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if _, has := task["inputs"]; has {
			t.Fatalf("inputs = %v, want none when one clip cannot ride inline", task["inputs"])
		}
		if len(notices) != 1 || !strings.Contains(notices[0], "1 of the 2 attached reference clip(s) were too large to send inline") || !strings.Contains(notices[0], "chose the speakers' voices itself") {
			t.Fatalf("notices = %v, want the oversize notice", notices)
		}
	})
	t.Run("Dia2: [S1]/[S2] tags, and a notice when no clips are attached", func(t *testing.T) {
		schema := parseRunwareDialogueFixture(t, runwareDia2Fixture)
		task, notices, err := resolveRunwareDialogueTask(schema, dialogueRequest("runware:dia2@2b", "Anybody: Hello.", "Somebody (laughs): Hi."))
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		speech := task["speech"].(map[string]any)
		if speech["text"] != "[S1] Hello.\n[S2] (laughs) Hi." {
			t.Fatalf("speech.text = %q", speech["text"])
		}
		if _, has := task["inputs"]; has {
			t.Fatalf("inputs = %v, want none without reference clips", task["inputs"])
		}
		if len(notices) != 1 || !strings.Contains(notices[0], "chose the speakers' voices itself") {
			t.Fatalf("notices = %v, want the no-clips notice", notices)
		}
	})
	t.Run("Dia2: reference clips ride inputs.audios in speaker order", func(t *testing.T) {
		schema := parseRunwareDialogueFixture(t, runwareDia2Fixture)
		req := dialogueRequest("runware:dia2@2b", "Anybody: Hello.", "Somebody: Hi.")
		req.References = []DialogueSpeakerReference{{Speaker: "Somebody", Audio: "22222222-2222-4222-8222-222222222222"}, {Speaker: "Anybody", Audio: "11111111-1111-4111-8111-111111111111"}}
		task, notices, err := resolveRunwareDialogueTask(schema, req)
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		audios := task["inputs"].(map[string]any)["audios"].([]any)
		if !reflect.DeepEqual(audios, []any{"11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"}) {
			t.Fatalf("audios = %v, want the clips in speaker order", audios)
		}
		if len(notices) != 0 {
			t.Fatalf("notices = %v, want none with both clips", notices)
		}
	})
	t.Run("Dia2: three speakers refuse — two tags exist", func(t *testing.T) {
		schema := parseRunwareDialogueFixture(t, runwareDia2Fixture)
		_, _, err := resolveRunwareDialogueTask(schema, dialogueRequest("runware:dia2@2b", "A: One.", "B: Two.", "C: Three."))
		if err == nil || !strings.Contains(err.Error(), "speaks at most 2 speakers") {
			t.Fatalf("err = %v, want the two-speaker cap", err)
		}
	})
}

func parseReplicateDialogueFixture(t *testing.T, name string) *ModelInputSchema {
	t.Helper()
	return parseReplicateFixtureSchema(t, string(readVoiceFixture(t, "replicate-schemas", name)))
}

func TestReplicateDialogueFlavors(t *testing.T) {
	tests := map[string]string{
		replicateGeminiDialogueFixture: dialogueFlavorSecondVoice,
		replicateVibeVoiceFixture:      dialogueFlavorSpeakerSlots,
		replicateDiaFixture:            dialogueFlavorS1S2,
		"minimax-speech-2.8-hd.json":   "",
		"elevenlabs-v3.json":           "",
	}
	for fixture, want := range tests {
		if flavor := replicateDialogueFlavor(parseReplicateDialogueFixture(t, fixture)); flavor != want {
			t.Errorf("%s flavor = %q, want %q", fixture, flavor, want)
		}
	}
}

func TestResolveReplicateDialogueInput(t *testing.T) {
	t.Run("Gemini: Google's line spelling with both voices cast", func(t *testing.T) {
		schema := parseReplicateDialogueFixture(t, replicateGeminiDialogueFixture)
		body, notices, err := resolveReplicateDialogueInput(schema, dialogueRequest(defaultReplicateDialogueModel,
			"kore: Good evening.", "Puck (warmly): Evening to you."))
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		want := map[string]any{
			"text":         "kore: Good evening.\nPuck (warmly): Evening to you.",
			"voice":        "Kore",
			"second_voice": "Puck",
		}
		if !reflect.DeepEqual(body, want) {
			t.Fatalf("body = %v, want %v", body, want)
		}
		if len(notices) != 0 {
			t.Fatalf("notices = %v, want none", notices)
		}
	})
	t.Run("Gemini: exactly two speakers", func(t *testing.T) {
		schema := parseReplicateDialogueFixture(t, replicateGeminiDialogueFixture)
		if _, _, err := resolveReplicateDialogueInput(schema, dialogueRequest(defaultReplicateDialogueModel, "Kore: A monologue.")); err == nil || !strings.Contains(err.Error(), "speaks exactly 2 speakers") {
			t.Fatalf("err = %v, want the exactly-two refusal", err)
		}
		if _, _, err := resolveReplicateDialogueInput(schema, dialogueRequest(defaultReplicateDialogueModel, "Kore: A.", "Puck: B.", "Charon: C.")); err == nil || !strings.Contains(err.Error(), "speaks at most 2 speakers") {
			t.Fatalf("err = %v, want the two-speaker cap", err)
		}
	})
	t.Run("Gemini: 'none' as the second voice would switch the mode off", func(t *testing.T) {
		schema := parseReplicateDialogueFixture(t, replicateGeminiDialogueFixture)
		if _, _, err := resolveReplicateDialogueInput(schema, dialogueRequest(defaultReplicateDialogueModel, "Kore: A.", "none: B.")); err == nil || !strings.Contains(err.Error(), "switch two-speaker mode off") {
			t.Fatalf("err = %v, want the none refusal", err)
		}
	})
	t.Run("Gemini: an unknown second voice refuses", func(t *testing.T) {
		schema := parseReplicateDialogueFixture(t, replicateGeminiDialogueFixture)
		if _, _, err := resolveReplicateDialogueInput(schema, dialogueRequest(defaultReplicateDialogueModel, "Kore: A.", "Aria: B.")); err == nil || !strings.Contains(err.Error(), "second voice") {
			t.Fatalf("err = %v, want the second-voice refusal", err)
		}
	})
	t.Run("VibeVoice: speaker slots fill in order of first appearance", func(t *testing.T) {
		schema := parseReplicateDialogueFixture(t, replicateVibeVoiceFixture)
		body, notices, err := resolveReplicateDialogueInput(schema, dialogueRequest("microsoft/vibevoice",
			"Carter: Welcome back.", "Alice: Good to be here.", "Carter: Shall we?"))
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		want := map[string]any{
			"script":    "Speaker1: Welcome back.\nSpeaker2: Good to be here.\nSpeaker1: Shall we?",
			"speaker_1": "en-Carter_man",
			"speaker_2": "en-Alice_woman",
		}
		if !reflect.DeepEqual(body, want) {
			t.Fatalf("body = %v, want %v", body, want)
		}
		if len(notices) != 0 {
			t.Fatalf("notices = %v, want none", notices)
		}
	})
	t.Run("VibeVoice: a fifth speaker refuses on the slot count", func(t *testing.T) {
		schema := parseReplicateDialogueFixture(t, replicateVibeVoiceFixture)
		_, _, err := resolveReplicateDialogueInput(schema, dialogueRequest("microsoft/vibevoice", "Alice: A.", "Carter: B.", "Frank: C.", "Maya: D.", "Samuel: E."))
		if err == nil || !strings.Contains(err.Error(), "speaks at most 4 speakers") {
			t.Fatalf("err = %v, want the four-slot cap", err)
		}
	})
	t.Run("Dia: tags, parenthesized cues, and attached clips that cannot ride", func(t *testing.T) {
		// The packaging refuses a reference clip without its transcript
		// ("Audio Prompt Text input cannot be empty when using audio prompt",
		// live 2026-12-15) though its schema calls the transcript optional, and
		// the call has none to give: no audio_prompt rides, and the notice
		// says so instead of sending the call into that refusal.
		schema := parseReplicateDialogueFixture(t, replicateDiaFixture)
		req := dialogueRequest("zsxkib/dia", "Anybody: Hello.", "Somebody (whispers): Hi.")
		req.References = []DialogueSpeakerReference{{Speaker: "Anybody", Audio: "data:audio/wav;base64,AA"}, {Speaker: "Somebody", Audio: "data:audio/wav;base64,BB"}}
		body, notices, err := resolveReplicateDialogueInput(schema, req)
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		want := map[string]any{"text": "[S1] Hello.\n[S2] (whispers) Hi."}
		if !reflect.DeepEqual(body, want) {
			t.Fatalf("body = %v, want %v", body, want)
		}
		if len(notices) != 1 || !strings.Contains(notices[0], "needs the transcript of a reference clip") || !strings.Contains(notices[0], "2 attached reference clip(s) were not used") {
			t.Fatalf("notices = %v, want the transcript notice", notices)
		}
	})
	t.Run("Dia with no clips attached adds no notice", func(t *testing.T) {
		schema := parseReplicateDialogueFixture(t, replicateDiaFixture)
		body, notices, err := resolveReplicateDialogueInput(schema, dialogueRequest("zsxkib/dia", "Anybody: Hello.", "Somebody: Hi."))
		if err != nil || len(notices) != 0 {
			t.Fatalf("body = %v notices = %v err = %v, want the tags alone", body, notices, err)
		}
	})
	t.Run("a single-voice model refuses with the Settings remedy", func(t *testing.T) {
		_, _, err := resolveReplicateDialogueInput(parseReplicateDialogueFixture(t, "minimax-speech-2.8-hd.json"), dialogueRequest("minimax/speech-2.8-hd", "Wise_Woman: Hello.", "Wallace: Hi."))
		if err == nil || !strings.Contains(err.Error(), "takes no dialogue turns") {
			t.Fatalf("err = %v, want the non-dialogue refusal", err)
		}
	})
	t.Run("a nil schema refuses rather than guessing a shape", func(t *testing.T) {
		if _, _, err := resolveReplicateDialogueInput(nil, dialogueRequest(defaultReplicateDialogueModel, "Kore: A.", "Puck: B.")); !errors.Is(err, errDialogueNoSchema) {
			t.Fatalf("err = %v, want errDialogueNoSchema", err)
		}
	})
}

func TestDialogueVoiceCatalog(t *testing.T) {
	t.Run("ElevenLabs: the item-level examples, with descriptors from the table", func(t *testing.T) {
		schema := parseFalFixture(t, falElevenLabsDialogueFixture)
		catalog := dialogueVoiceCatalog("fal", defaultFalDialogueModel, schema)
		if len(catalog.Voices) != 20 || catalog.Closed {
			t.Fatalf("catalog = %d voices closed=%v, want the 20 open examples", len(catalog.Voices), catalog.Closed)
		}
		if catalog.Voices[0].ID != "Aria" || catalog.Voices[0].Description == "" {
			t.Fatalf("first voice = %+v, want Aria with a descriptor", catalog.Voices[0])
		}
	})
	t.Run("VibeVoice: the speaker presets", func(t *testing.T) {
		catalog := dialogueVoiceCatalog("fal", "fal-ai/vibevoice", parseFalFixture(t, falVibeVoiceFixture))
		if len(catalog.Voices) != 8 || !catalog.Closed {
			t.Fatalf("catalog = %+v, want the eight closed presets", catalog.Voices)
		}
	})
	t.Run("Gemini on fal: the speakers[].voice enum, with no default to omit to", func(t *testing.T) {
		// The single-speaker voice beside it defaults to Kore; a dialogue
		// speaker's voice declares none, because each speaker is cast.
		catalog := dialogueVoiceCatalog("fal", "google/gemini-3.8-flash-tts", parseFalFixture(t, falGeminiDialogueFixture))
		if len(catalog.Voices) != 30 || !catalog.Closed || catalog.Default != "" {
			t.Fatalf("catalog = %d voices closed=%v default=%q, want Gemini's thirty closed names and no default", len(catalog.Voices), catalog.Closed, catalog.Default)
		}
	})
	t.Run("Gemini on Runware: the voices[] enum", func(t *testing.T) {
		catalog := dialogueVoiceCatalog("runware", defaultRunwareDialogueModel, parseRunwareDialogueFixture(t, runwareGeminiDialogueFixture))
		if len(catalog.Voices) != 30 {
			t.Fatalf("catalog = %d voices, want Gemini's thirty", len(catalog.Voices))
		}
	})
	t.Run("Gemini on Replicate: voice, without the second_voice 'none' member", func(t *testing.T) {
		catalog := dialogueVoiceCatalog("replicate", defaultReplicateDialogueModel, parseReplicateDialogueFixture(t, replicateGeminiDialogueFixture))
		if len(catalog.Voices) != 30 {
			t.Fatalf("catalog = %d voices, want Gemini's thirty", len(catalog.Voices))
		}
	})
	t.Run("Fish Audio and Dia cast by other means", func(t *testing.T) {
		if _, ok := dialogueVoiceProperty(parseRunwareDialogueFixture(t, runwareFishS3Fixture), "runware"); ok {
			t.Fatal("Fish Audio publishes no voice list")
		}
		if _, ok := dialogueVoiceProperty(parseRunwareDialogueFixture(t, runwareDia2Fixture), "runware"); ok {
			t.Fatal("Dia2 publishes no voice list")
		}
	})
	t.Run("the description embeds a small catalog and points at list_voices", func(t *testing.T) {
		hint := dialogueVoiceCatalogHint("fal", defaultFalDialogueModel, parseFalFixture(t, falElevenLabsDialogueFixture))
		if !strings.Contains(hint, "Available voices for "+defaultFalDialogueModel) || !strings.Contains(hint, "Aria") || !strings.Contains(hint, "Call list_voices") {
			t.Fatalf("hint = %q", hint)
		}
		if hint := dialogueVoiceCatalogHint("runware", "runware:dia2@2b", parseRunwareDialogueFixture(t, runwareDia2Fixture)); hint != "" {
			t.Fatalf("a reference-cast model adds no catalog paragraph, got %q", hint)
		}
		if hint := dialogueVoiceCatalogHint("fal", defaultFalDialogueModel, nil); !strings.Contains(hint, "not listed here") {
			t.Fatalf("an unreadable schema fails soft to the list_voices pointer, got %q", hint)
		}
	})
}

// TestListVoicesOnDialogueModel drives list_voices' catalog loader on a
// dialogue model: the fallback through dialogueVoiceProperty finds the voices
// where the dialogue shape keeps them.
func TestListVoicesOnDialogueModel(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := filepath.Join(home, ".atelier")
	seedSchemaCache(t, filepath.Join(root, "schema-cache"), defaultFalDialogueModel, readVoiceFixture(t, "fal-schemas", falElevenLabsDialogueFixture))
	app := &App{client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		t.Fatalf("list_voices should read the seeded cache, got %s %s", req.Method, req.URL)
		return nil, nil
	})}}
	catalog, err := loadSpeechVoiceCatalog(context.Background(), AppConfig{Storage: ConfigStorage{Root: root}}, app, "fal", defaultFalDialogueModel)
	if err != nil {
		t.Fatalf("loadSpeechVoiceCatalog: %v", err)
	}
	if len(catalog.Voices) != 20 {
		t.Fatalf("catalog = %d voices, want the dialogue model's twenty", len(catalog.Voices))
	}
	if result, _ := voiceListResult(catalog, "charlott"); result.Matched != 1 || result.Voices[0].ID != "Charlotte" {
		t.Fatalf("filter = %+v, want Charlotte", result)
	}
}

func TestDialogueGenerationConfigured(t *testing.T) {
	// The false legs need no keychain state: airplane mode, the local route,
	// and an empty slot each close the gate before any key is read.
	airplane := defaultAppConfig()
	airplane.AirplaneMode = true
	if dialogueGenerationConfigured(airplane) {
		t.Fatal("airplane mode must close the gate")
	}
	local := mergeAppConfig(defaultAppConfig())
	local.Models.SpeechProvider = "ollama"
	local.Providers.Ollama.Models.Speech = "phonon"
	local.Providers.Fal.DialogueModel = defaultFalDialogueModel
	if dialogueGenerationConfigured(local) {
		t.Fatal("the Ollama speech route serves no dialogue")
	}
	empty := defaultAppConfig()
	empty.Models.SpeechProvider = "replicate"
	if dialogueGenerationConfigured(empty) {
		t.Fatal("an empty Replicate dialogue slot must close the gate")
	}
	emptyRunware := defaultAppConfig()
	emptyRunware.Models.SpeechProvider = "runware"
	if dialogueGenerationConfigured(emptyRunware) {
		t.Fatal("an empty Runware dialogue slot must close the gate")
	}

	// The true legs need the mocked keychain: each provider's slot opens the
	// gate on that provider's own key alone, and airplane mode closes it again.
	keyring.MockInit()
	for _, save := range []func(string) error{saveFalAPIKey, saveReplicateAPIKey, saveRunwareAPIKey} {
		if err := save("test-key"); err != nil {
			t.Fatalf("saving a test key: %v", err)
		}
	}
	t.Cleanup(func() {
		_ = clearFalAPIKey()
		_ = clearReplicateAPIKey()
		_ = clearRunwareAPIKey()
	})
	fal := defaultAppConfig()
	fal.Providers.Fal.DialogueModel = defaultFalDialogueModel
	if !dialogueGenerationConfigured(fal) {
		t.Fatal("a fal slot and key should open the gate")
	}
	replicate := defaultAppConfig()
	replicate.Models.SpeechProvider = "replicate"
	replicate.Providers.Replicate.DialogueModel = defaultReplicateDialogueModel
	if !dialogueGenerationConfigured(replicate) {
		t.Fatal("a Replicate slot and key should open the gate")
	}
	runware := defaultAppConfig()
	runware.Models.SpeechProvider = "runware"
	runware.Providers.Runware.DialogueModel = defaultRunwareDialogueModel
	if !dialogueGenerationConfigured(runware) {
		t.Fatal("a Runware slot and key should open the gate")
	}
	// A key alone opens nothing: with every key stored, the provider whose
	// slot is empty stays closed.
	bare := defaultAppConfig()
	if dialogueGenerationConfigured(bare) {
		t.Fatal("keys without a dialogue slot must not open the gate")
	}
	airplaneOn := runware
	airplaneOn.AirplaneMode = true
	if dialogueGenerationConfigured(airplaneOn) {
		t.Fatal("airplane mode must close a configured gate")
	}
}

func TestResolveDefaultDialogueModel(t *testing.T) {
	fal := defaultAppConfig()
	fal.Providers.Fal.DialogueModel = "fal-ai/custom-dialogue"
	if got := resolveDefaultDialogueModel(fal); got != "fal-ai/custom-dialogue" {
		t.Fatalf("fal default = %q", got)
	}
	if got := resolveDefaultDialogueModel(defaultAppConfig()); got != defaultFalDialogueModel {
		t.Fatalf("the fal belt = %q", got)
	}
	replicate := defaultAppConfig()
	replicate.Models.SpeechProvider = "replicate"
	if got := resolveDefaultDialogueModel(replicate); got != defaultReplicateDialogueModel {
		t.Fatalf("replicate default = %q", got)
	}
	runware := defaultAppConfig()
	runware.Models.SpeechProvider = "runware"
	if got := resolveDefaultDialogueModel(runware); got != defaultRunwareDialogueModel {
		t.Fatalf("runware default = %q", got)
	}
	local := defaultAppConfig()
	local.Models.SpeechProvider = "ollama"
	if got := resolveDefaultDialogueModel(local); got != "" {
		t.Fatalf("the Ollama route has no dialogue model, got %q", got)
	}
}

func TestMergeAppConfigSeedsDialogueModel(t *testing.T) {
	// fal stays opt-in: no speech model, no dialogue slot.
	bare := mergeAppConfig(defaultAppConfig())
	if bare.Providers.Fal.DialogueModel != "" {
		t.Fatalf("a config with no speech model must not gain a fal dialogue slot, got %q", bare.Providers.Fal.DialogueModel)
	}
	// Speech configured on fal seeds the slot the speech-implied way.
	speech := mergeAppConfig(AppConfig{Providers: ConfigProviders{Fal: ConfigFal{AudioModel: defaultFalAudioModel}}})
	if speech.Providers.Fal.DialogueModel != defaultFalDialogueModel {
		t.Fatalf("fal dialogue slot = %q, want the seed once speech is configured", speech.Providers.Fal.DialogueModel)
	}
	// The other two providers pin their default on selection, and a stored
	// slot is never overwritten.
	replicate := mergeAppConfig(AppConfig{Models: ConfigModels{SpeechProvider: "replicate"}})
	if replicate.Providers.Replicate.DialogueModel != defaultReplicateDialogueModel {
		t.Fatalf("replicate dialogue slot = %q", replicate.Providers.Replicate.DialogueModel)
	}
	pinned := mergeAppConfig(AppConfig{Models: ConfigModels{SpeechProvider: "runware"}, Providers: ConfigProviders{Runware: ConfigRunware{DialogueModel: "runware:custom@1"}}})
	if pinned.Providers.Runware.DialogueModel != "runware:custom@1" || pinned.Providers.Replicate.DialogueModel != "" {
		t.Fatalf("stored slots must stand: runware=%q replicate=%q", pinned.Providers.Runware.DialogueModel, pinned.Providers.Replicate.DialogueModel)
	}
}

func TestConversationModelOverridesDialogueModel(t *testing.T) {
	base := func() AppConfig {
		config := defaultAppConfig()
		config.Models.SpeechProvider = "replicate"
		return config
	}
	overlaid, _, err := overlayModelOverrides(base(), ChatRequest{Provider: "ollama", Model: "m"}, ConversationModelOverrides{DialogueModel: "google/gemini-3.8-flash-lite-tts"})
	if err != nil {
		t.Fatalf("overlay: %v", err)
	}
	if overlaid.Providers.Replicate.DialogueModel != "google/gemini-3.8-flash-lite-tts" || overlaid.Providers.Fal.DialogueModel != "" {
		t.Fatalf("the override must land on the effective provider's slot: replicate=%q fal=%q", overlaid.Providers.Replicate.DialogueModel, overlaid.Providers.Fal.DialogueModel)
	}
	// A provider override moves the slot the dialogue override lands on — the
	// SpeechProvider overlay applies first, like AudioModel's.
	switched, _, err := overlayModelOverrides(defaultAppConfig(), ChatRequest{Provider: "ollama", Model: "m"}, ConversationModelOverrides{SpeechProvider: "runware", DialogueModel: "runware:dia2@2b"})
	if err != nil {
		t.Fatalf("overlay: %v", err)
	}
	if switched.Providers.Runware.DialogueModel != "runware:dia2@2b" || switched.Providers.Fal.DialogueModel != "" {
		t.Fatalf("switched: runware=%q fal=%q", switched.Providers.Runware.DialogueModel, switched.Providers.Fal.DialogueModel)
	}
}

func TestDialogueToolValidation(t *testing.T) {
	def := dialogueGenerationToolDefinition("fal", dialogueFactsFor("fal", parseFalFixture(t, falElevenLabsDialogueFixture), defaultFalDialogueModel), VoiceCatalog{}, false)
	tests := []struct {
		name    string
		content string
		want    []string // substrings; empty means valid
	}{
		{name: "a two-speaker script", content: "Aria: Good evening.\nCharlotte: Happy to be here."},
		{name: "a directed line", content: "Aria (whispering): Come here."},
		{name: "empty content", content: "   ", want: []string{"content is required for generate_dialogue"}},
		{name: "an unlabeled line names its line", content: "Aria: Hi.\nNarration here.\nCharlotte: Hello.", want: []string{"content line 2 has no turn"}},
		{name: "a description for a label", content: "a gruff old pirate: Arrr.", want: []string{"description, not a voice"}},
		// A 32-hex label is Fish Audio's spelling, so validation lets it through:
		// only the model's own catalog can say it is unknown (the resolver).
		{name: "a 32-hex id stays the resolver's call", content: "aa9746e325ff46d482a54fe5bc87890f: Hello.\nbf322df2096a46f18c579d0baa36f41d: Hi."},
		{name: "only unlabeled lines", content: "Just words.", want: []string{"line 1 has no turn"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			problems := def.Validate("toolCalls[0]", HarnessToolCall{Content: test.content})
			if len(test.want) == 0 {
				if len(problems) != 0 {
					t.Fatalf("problems = %v, want none", problems)
				}
				return
			}
			joined := strings.Join(problems, "\n")
			for _, want := range test.want {
				if !strings.Contains(joined, want) {
					t.Fatalf("problems = %v, want one containing %q", problems, want)
				}
			}
			if !strings.HasPrefix(problems[0], "toolCalls[0].content ") {
				t.Fatalf("every correction should point at the content field: %v", problems[0])
			}
		})
	}
	if def.Name != dialogueGenerationToolName || def.Risk != HarnessToolRiskRead {
		t.Fatalf("def = %s (%s), want the read-risk generate_dialogue tool", def.Name, def.Risk)
	}
}

func TestDialogueToolExecute(t *testing.T) {
	var captured DialogueGenerateRequest
	tools := HarnessToolExecutionContext{
		Config: defaultAppConfig(),
		GenerateDialogue: func(ctx context.Context, req DialogueGenerateRequest) (GeneratedAudio, error) {
			captured = req
			return GeneratedAudio{Data: tinyMP3(), MimeType: "audio/mpeg"}, nil
		},
		AttachedAudios: []string{"data:audio/mpeg;base64,AAAA", "data:audio/mpeg;base64,BBBB", "data:audio/mpeg;base64,CCCC"},
	}
	def := dialogueGenerationToolDefinition("runware", dialogueFactsFor("runware", parseRunwareDialogueFixture(t, runwareDia2Fixture), "runware:dia2@2b"), VoiceCatalog{}, false)
	out, summary, err := def.Execute(context.Background(), tools, HarnessToolCall{Content: "A: Hello.\nB (laughs): Hi.\nA: Again.", Model: " runware:dia2@2b "})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if captured.Model != "runware:dia2@2b" || len(captured.Turns) != 3 || captured.Turns[1].Direction != "laughs" {
		t.Fatalf("request = %+v", captured)
	}
	// One reference per speaker, in speaker order — the third clip has no
	// speaker to clone.
	wantRefs := []DialogueSpeakerReference{{Speaker: "A", Audio: "data:audio/mpeg;base64,AAAA"}, {Speaker: "B", Audio: "data:audio/mpeg;base64,BBBB"}}
	if !reflect.DeepEqual(captured.References, wantRefs) {
		t.Fatalf("references = %+v, want %+v", captured.References, wantRefs)
	}
	audio, ok := out.(ToolAudioResult)
	if !ok || audio.Count != 1 || audio.Model != "runware:dia2@2b" {
		t.Fatalf("result = %#v, want a ToolAudioResult on the call's model", out)
	}
	if !strings.Contains(summary, "dialogue between A (2 lines), B (1 line) with runware:dia2@2b") {
		t.Fatalf("summary = %q, want the casting", summary)
	}
	activity := def.Activity(HarnessToolResult{Name: dialogueGenerationToolName, Status: "completed", Result: out})
	if activity.Provider != "runware" || strings.Join(activity.Command, " ") != "runware generate runware:dia2@2b" {
		t.Fatalf("activity = provider %q command %v", activity.Provider, activity.Command)
	}

	t.Run("the model defaults from the config", func(t *testing.T) {
		config := defaultAppConfig()
		config.Models.SpeechProvider = "replicate"
		tools.Config = config
		if _, _, err := def.Execute(context.Background(), tools, HarnessToolCall{Content: "Kore: Hi.\nPuck: Hello."}); err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if captured.Model != defaultReplicateDialogueModel {
			t.Fatalf("model = %q, want the routed default", captured.Model)
		}
	})
	t.Run("an unlabeled line fails the call", func(t *testing.T) {
		if _, _, err := def.Execute(context.Background(), tools, HarnessToolCall{Content: "A: Hi.\nNarration."}); err == nil || !strings.Contains(err.Error(), "line 2 has no turn") {
			t.Fatalf("err = %v, want the line named", err)
		}
	})
	t.Run("without the hook the call fails honestly", func(t *testing.T) {
		if _, _, err := def.Execute(context.Background(), HarnessToolExecutionContext{Config: defaultAppConfig()}, HarnessToolCall{Content: "A: Hi.\nB: Hello."}); err == nil {
			t.Fatal("expected the unavailable error")
		}
	})
}

// TestDialoguePlanCarriesScript pins the format-schema transport: a plan
// naming generate_dialogue decodes with its script's line breaks intact, and
// the grammar needs no new slot — content already carries the script.
func TestDialoguePlanCarriesScript(t *testing.T) {
	registry := newHarnessToolRegistry([]HarnessToolDefinition{dialogueGenerationToolDefinition("fal", dialogueModelFacts{}, VoiceCatalog{}, false)})
	if def, ok := registry.Get(dialogueGenerationToolName); !ok || strings.TrimSpace(def.Example) == "" {
		t.Fatal("the registry should carry generate_dialogue with an example")
	}
	script := "Aria: Good evening.\nCharlotte: [laughs] Happy to be here."
	plan, problems := parseHarnessToolPlanWithRegistry(`{"brief":"dialogue","needsTools":true,"reason":"asked for","toolCalls":[{"name":"generate_dialogue","content":"`+strings.ReplaceAll(script, "\n", `\n`)+`"}]}`, registry)
	if len(problems) != 0 {
		t.Fatalf("plan problems = %v", problems)
	}
	if len(plan.ToolCalls) != 1 || plan.ToolCalls[0].Content != script {
		t.Fatalf("toolCalls = %+v, want the script with its line breaks", plan.ToolCalls)
	}
}

func TestDialogueGenerationDescription(t *testing.T) {
	gemini := dialogueGenerationDescription("runware", dialogueFactsFor("runware", parseRunwareDialogueFixture(t, runwareGeminiDialogueFixture), defaultRunwareDialogueModel), true)
	for _, want := range []string{"Runware dialogue model", "one turn per line", "exactly 2 speakers", "[short pause]", "[whispering] cue", "use one generate_speech call per line instead"} {
		if !strings.Contains(gemini, want) {
			t.Errorf("Gemini description missing %q:\n%s", want, gemini)
		}
	}
	if strings.Contains(gemini, "lip_sync") {
		t.Error("an audio-capable video model needs no lipsync chain sentence")
	}
	fish := dialogueGenerationDescription("runware", dialogueFactsFor("runware", parseRunwareDialogueFixture(t, runwareFishS3Fixture), "fishaudio:s3@pro"), false)
	if !strings.Contains(fish, "Fish Audio library voice ids") || !strings.Contains(fish, "Up to 8 speakers per call") || !strings.Contains(fish, "lip_sync") {
		t.Errorf("the Fish Audio description should teach its casting, cap, and the lipsync chain:\n%s", fish)
	}
	eleven := dialogueGenerationDescription("fal", dialogueFactsFor("fal", parseFalFixture(t, falElevenLabsDialogueFixture), defaultFalDialogueModel), true)
	if !strings.Contains(eleven, "Up to 10 distinct voices per call") || !strings.Contains(eleven, "Up to 2000 characters of dialogue per call") {
		t.Errorf("the ElevenLabs description should state the documented limits:\n%s", eleven)
	}
	vibe := dialogueGenerationDescription("replicate", dialogueFactsFor("replicate", parseReplicateDialogueFixture(t, replicateVibeVoiceFixture), "microsoft/vibevoice"), true)
	if !strings.Contains(vibe, "takes no per-line direction") || !strings.Contains(vibe, "Up to 4 speakers per call") {
		t.Errorf("the VibeVoice description should state its direction limit and cap:\n%s", vibe)
	}
	falGemini := dialogueGenerationDescription("fal", dialogueFactsFor("fal", parseFalFixture(t, falGeminiDialogueFixture), "google/gemini-3.8-flash-tts"), true)
	for _, want := range []string{"The model speaks exactly 2 speakers.", "<laugh>", "sent as that line's delivery style", "configured fal.ai dialogue model"} {
		if !strings.Contains(falGemini, want) {
			t.Errorf("the fal Gemini description missing %q:\n%s", want, falGemini)
		}
	}
	diaReplicate := dialogueGenerationDescription("replicate", dialogueFactsFor("replicate", parseReplicateDialogueFixture(t, replicateDiaFixture), "zsxkib/dia"), true)
	if !strings.Contains(diaReplicate, "cannot clone from an attached reference clip") {
		t.Errorf("Replicate's Dia description should say it cannot clone:\n%s", diaReplicate)
	}
	diaRunware := dialogueGenerationDescription("runware", dialogueFactsFor("runware", parseRunwareDialogueFixture(t, runwareDia2Fixture), "runware:dia2@2b"), true)
	if !strings.Contains(diaRunware, "cloned from up to two attached reference clips") {
		t.Errorf("Runware's Dia2 description should promise cloning:\n%s", diaRunware)
	}
	// The generate_speech boundary rides every provider.
	for _, provider := range []string{"fal", "replicate", "runware", "ollama"} {
		if description := speechGenerationDescription(true, provider); !strings.Contains(description, "never read a two-speaker script in one voice") {
			t.Errorf("generate_speech's %s description should draw the dialogue boundary", provider)
		}
	}
}

func TestFalDialogueEndpointMarkers(t *testing.T) {
	dialogue := []string{"fal-ai/elevenlabs/text-to-dialogue/eleven-v3", "mureka/api/generate/podcast", "fal-ai/vibevoice", "fal-ai/vibevoice/7b"}
	for _, id := range dialogue {
		if !isFalDialogueModel(FalModel{ID: id}) {
			t.Errorf("%s should be a dialogue endpoint", id)
		}
	}
	for _, id := range []string{"fal-ai/elevenlabs/tts/eleven-v3", "fal-ai/minimax/speech-2.8-hd", "fal-ai/elevenlabs/sound-effects/v2"} {
		if isFalDialogueModel(FalModel{ID: id}) {
			t.Errorf("%s is not a dialogue endpoint", id)
		}
	}
	// Google's Gemini TTS is dual-use on fal: its id says nothing, the
	// catalog's "dialogue" tag admits it to the dialogue picker, and it stays
	// in the speech picker (one voice through prompt + voice).
	gemini := FalModel{ID: "google/gemini-3.8-flash-tts", Tags: []string{"text-to-speech", "Dialogue"}}
	if isFalDialogueModel(gemini) || !isFalDialogueCandidate(gemini) {
		t.Fatalf("Gemini: dialogue-only=%v candidate=%v, want dual-use (kept in the speech picker, offered in the dialogue picker)", isFalDialogueModel(gemini), isFalDialogueCandidate(gemini))
	}
	if isFalDialogueCandidate(FalModel{ID: "fal-ai/minimax/speech-2.8-hd", Tags: []string{"text-to-speech"}}) {
		t.Error("a plain speech endpoint is not a dialogue candidate")
	}
	// A retired endpoint is recognized by its own words, wherever they sit.
	retired := errors.New("fal GET https://queue.fal.run/fal-ai/vibevoice/requests/x returned 410 Gone: {\"detail\": \"This endpoint is deprecated and no longer available.\"}")
	if !falEndpointRetired(retired) || falEndpointRetired(errors.New("fal POST x returned 422 Unprocessable Entity: deprecated")) || falEndpointRetired(nil) {
		t.Error("falEndpointRetired should match only a 410 that says deprecated")
	}
	// The sound picker still relies on the "dialogue" marker to keep the
	// ElevenLabs endpoint out of generate_sound's list.
	if !isFalSpeechModel(FalModel{ID: defaultFalDialogueModel}) {
		t.Error("isFalSpeechModel should still match the dialogue endpoint for the sound picker's exclusion")
	}
}

// TestListFalDialogueModels pins the picker: the default leads, the id markers
// admit candidates from both audio categories, a marker match whose schema is
// not dialogue-shaped stays out (the picker once offered that shape's opposite
// — a dialogue endpoint as a speech model), an unreadable schema keeps the
// entry, and a failed catalog keeps the default alone.
func TestListFalDialogueModels(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cacheDir := filepath.Join(home, ".atelier", "schema-cache")
	seedSchemaCache(t, cacheDir, defaultFalDialogueModel, readVoiceFixture(t, "fal-schemas", falElevenLabsDialogueFixture))
	seedSchemaCache(t, cacheDir, "mureka/api/generate/podcast", readVoiceFixture(t, "fal-schemas", falMurekaPodcastFixture))
	seedSchemaCache(t, cacheDir, "fal-ai/vibevoice", readVoiceFixture(t, "fal-schemas", falVibeVoiceFixture))
	// A single-voice TTS shape under a dialogue-sounding id.
	seedSchemaCache(t, cacheDir, "acme/dialogue-announcer", readVoiceFixture(t, "fal-schemas", "elevenlabs-tts-eleven-v3.json"))
	seedSchemaCache(t, cacheDir, "google/gemini-3.8-flash-tts", readVoiceFixture(t, "fal-schemas", falGeminiDialogueFixture))
	seedSchemaCache(t, cacheDir, "acme/tagged-storyteller", readVoiceFixture(t, "fal-schemas", "elevenlabs-tts-eleven-v3.json"))
	categories := func() func(context.Context, string) ([]FalModel, error) {
		return func(_ context.Context, category string) ([]FalModel, error) {
			switch category {
			case falTextToSpeechCategory:
				return []FalModel{
					{ID: "fal-ai/minimax/speech-2.8-hd"},
					{ID: "google/gemini-3.8-flash-tts", Tags: []string{"text-to-speech", "dialogue"}},
					{ID: "acme/tagged-storyteller", Tags: []string{"text-to-speech", "multi-speaker"}},
					{ID: "mureka/api/generate/podcast"},
					{ID: defaultFalDialogueModel},
					{ID: "acme/dialogue-announcer"},
				}, nil
			case falTextToAudioCategory:
				return []FalModel{{ID: "fal-ai/elevenlabs/sound-effects/v2"}, {ID: "fal-ai/vibevoice"}, {ID: "fal-ai/vibevoice/7b"}, {ID: "acme/podcast-unreadable"}}, nil
			}
			return nil, errors.New("unexpected category " + category)
		}
	}
	app := &App{
		falCategoryFetch: categories(),
		client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			// Only the unreadable entry reaches the network.
			if req.URL.Query().Get("endpoint_id") != "acme/podcast-unreadable" {
				t.Fatalf("unexpected schema fetch %s", req.URL)
			}
			return &http.Response{StatusCode: http.StatusInternalServerError, Status: "500 Internal Server Error", Body: io.NopCloser(strings.NewReader(""))}, nil
		})},
	}
	got, err := app.ListFalDialogueModels()
	if err != nil {
		t.Fatalf("ListFalDialogueModels: %v", err)
	}
	// Gemini arrives by its "dialogue" tag; the tagged storyteller with a
	// single-voice schema is dropped by the schema check; VibeVoice's ids are
	// listed by the catalog but retired (fal answers 410), so they stay out.
	want := []string{defaultFalDialogueModel, "google/gemini-3.8-flash-tts", "mureka/api/generate/podcast", "acme/podcast-unreadable"}
	if len(got) != len(want) {
		t.Fatalf("dialogue list = %+v, want %v", got, want)
	}
	for i, id := range want {
		if got[i].ID != id {
			t.Errorf("dialogue list[%d] = %q, want %q", i, got[i].ID, id)
		}
	}

	failing := &App{falCategoryFetch: func(_ context.Context, category string) ([]FalModel, error) {
		return nil, errors.New("fal rate limited: Rate limit exceeded")
	}}
	got, err = failing.ListFalDialogueModels()
	if err != nil || len(got) != 1 || got[0].ID != defaultFalDialogueModel {
		t.Fatalf("catalog failure: list = %+v err = %v, want the static default alone", got, err)
	}
}

// TestListRunwareDialogueModels pins the picker: the index never says
// "dialogue", so each text-to-audio candidate is read for a dialogue shape —
// the three flavors are listed, a single-voice speech model and an unreadable
// neighbor stay out, and an index without one falls back to the default.
func TestListRunwareDialogueModels(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := filepath.Join(home, ".atelier")
	for model, fixture := range map[string]string{
		defaultRunwareDialogueModel: runwareGeminiDialogueFixture,
		"fishaudio:s3@pro":          runwareFishS3Fixture,
		"runware:dia2@2b":           runwareDia2Fixture,
		"heygen:voice@1.0":          "heygen-voice-1.0.json",
	} {
		seedRunwareSpeechSchema(t, root, model, readVoiceFixture(t, "runware-schemas", fixture))
	}
	resetIndex := func() {
		runwareIndexCache.Lock()
		runwareIndexCache.models, runwareIndexCache.fetchedAt = nil, time.Time{}
		runwareIndexCache.Unlock()
	}
	resetIndex()
	t.Cleanup(func() {
		runwareIndexCache.Lock()
		runwareIndexCache.models = nil
		runwareIndexCache.Unlock()
	})
	entry := func(air, name string) string {
		return `{"id":"doc-` + air + `","air":"` + air + `","name":"` + name + `","status":"live","capabilities":["text-to-audio"],"schema":"https://x.test/` + air + `.json"}`
	}
	index := "[" + strings.Join([]string{
		entry(defaultRunwareDialogueModel, "Gemini 3.8 Flash TTS"),
		entry("fishaudio:s3@pro", "Fish S3 Pro"),
		entry("runware:dia2@2b", "Dia2 2B"),
		entry("heygen:voice@1.0", "HeyGen Voice 1.0"),
		entry("acme:music@1", "Acme Music"),
	}, ",") + "]"
	app := &App{client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/docs/models/index.json":
			return runwareResponseOf(200, index), nil
		case req.URL.Host == "x.test":
			// The music model's schema is not seeded: unreadable.
			return runwareResponseOf(404, `{}`), nil
		}
		t.Fatalf("unexpected request %s %s", req.Method, req.URL)
		return nil, nil
	})}}
	got, err := app.ListRunwareDialogueModels()
	if err != nil {
		t.Fatalf("ListRunwareDialogueModels: %v", err)
	}
	want := []string{"runware:dia2@2b", "fishaudio:s3@pro", defaultRunwareDialogueModel}
	if len(got) != len(want) {
		t.Fatalf("dialogue list = %+v, want %v", got, want)
	}
	for i, id := range want {
		if got[i].ID != id {
			t.Errorf("dialogue list[%d] = %q, want %q", i, got[i].ID, id)
		}
	}

	// An index with only single-voice speech keeps the picker openable.
	resetIndex()
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/docs/models/index.json" {
			return runwareResponseOf(200, "["+entry("heygen:voice@1.0", "HeyGen Voice 1.0")+"]"), nil
		}
		t.Fatalf("unexpected request %s %s", req.Method, req.URL)
		return nil, nil
	})
	got, err = app.ListRunwareDialogueModels()
	if err != nil || len(got) != 1 || got[0].ID != defaultRunwareDialogueModel {
		t.Fatalf("bare index: list = %+v err = %v, want the default alone", got, err)
	}
}

// TestListReplicateDialogueModels pins the curated list: the default leads,
// and the community Dia is drivable by typing its id but never listed.
func TestListReplicateDialogueModels(t *testing.T) {
	got, err := (&App{}).ListReplicateDialogueModels()
	if err != nil {
		t.Fatalf("ListReplicateDialogueModels: %v", err)
	}
	want := []string{defaultReplicateDialogueModel, "google/gemini-3.8-flash-lite-tts", "microsoft/vibevoice"}
	if len(got) != len(want) {
		t.Fatalf("dialogue list = %+v, want %v", got, want)
	}
	for i, id := range want {
		if got[i].ID != id {
			t.Errorf("dialogue list[%d] = %q, want %q", i, got[i].ID, id)
		}
	}
}

func TestFalDialogueGateway(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	keyring.MockInit()
	if err := saveFalAPIKey("fal-test-key"); err != nil {
		t.Fatalf("saveFalAPIKey: %v", err)
	}
	t.Cleanup(func() { _ = clearFalAPIKey() })

	config := defaultAppConfig()
	config.Storage = ConfigStorage{Root: filepath.Join(home, ".atelier")}
	config.Providers.Fal.DialogueModel = defaultFalDialogueModel
	seedSchemaCache(t, filepath.Join(config.Storage.Root, "schema-cache"), defaultFalDialogueModel, readVoiceFixture(t, "fal-schemas", falElevenLabsDialogueFixture))

	var submitted map[string]any
	submits := 0
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if resp, ok := falTestPlatformResponse(req); ok {
			return resp, nil
		}
		switch {
		case req.Method == http.MethodGet && req.URL.Query().Get("endpoint_id") == defaultFalDialogueModel:
			return jsonResponse(string(readVoiceFixture(t, "fal-schemas", falElevenLabsDialogueFixture))), nil
		case strings.Contains(req.URL.Host, "fal.run"):
			switch {
			case req.Method == http.MethodPost:
				submits++
				if err := json.NewDecoder(req.Body).Decode(&submitted); err != nil {
					t.Fatalf("decode fal submit body: %v", err)
				}
				return jsonResponse(`{"request_id":"req-dialogue-1"}`), nil
			case strings.HasSuffix(req.URL.Path, "/status"):
				return jsonResponse(`{"status":"COMPLETED"}`), nil
			case strings.HasSuffix(req.URL.Path, "/requests/req-dialogue-1"):
				return jsonResponse(`{"audio":{"url":"https://queue.fal.run/dialogue.mp3","content_type":"audio/mpeg"},"seed":7}`), nil
			}
			return audioResp(tinyMP3(), "audio/mpeg"), nil
		}
		t.Fatalf("unexpected request %s %s", req.Method, req.URL)
		return nil, nil
	})
	app := &App{client: &http.Client{Transport: transport}}
	gateway := newToolGateway(app, config)

	generated, err := gateway.tools.GenerateDialogue(context.Background(), dialogueRequest(defaultFalDialogueModel,
		"Aria: Good evening, everyone.", "Charlotte: [laughs] Happy to be here."))
	if err != nil {
		t.Fatalf("GenerateDialogue: %v", err)
	}
	if len(generated.Data) == 0 || generated.MimeType != "audio/mpeg" {
		t.Fatalf("generated = %d bytes %q, want the downloaded clip", len(generated.Data), generated.MimeType)
	}
	if submits != 1 {
		t.Fatalf("submits = %d, want one paid generation", submits)
	}
	turns, ok := submitted["inputs"].([]any)
	if !ok || len(turns) != 2 {
		t.Fatalf("submitted = %v, want two turns on inputs", submitted)
	}
	if first := turns[0].(map[string]any); first["voice"] != "Aria" || first["text"] != "Good evening, everyone." {
		t.Fatalf("first turn = %v", first)
	}

	// generate_speech on a dialogue endpoint refuses before any request
	// leaves — the picker once offered it, and a config that stored it then
	// could only 422 every round.
	before := submits
	_, err = gateway.tools.GenerateAudio(context.Background(), AudioGenerateRequest{Model: defaultFalDialogueModel, Kind: audioKindSpeech, Prompt: "Hello there.", Voice: "Aria"})
	if err == nil || !strings.Contains(err.Error(), "multi-speaker dialogue endpoint") {
		t.Fatalf("err = %v, want the up-front refusal", err)
	}
	if submits != before {
		t.Fatalf("the refusal must come before any submit, got %d", submits-before)
	}

	// A pre-money refusal in the resolver never reaches fal either.
	if _, err := gateway.tools.GenerateDialogue(context.Background(), dialogueRequest(defaultFalDialogueModel, "Aria: One.", "Charlotte: Two.", "Roger: Three.", "Sarah: Four.", "Lily: Five.", "Bill: Six.", "Eric: Seven.", "Chris: Eight.", "Brian: Nine.", "Daniel: Ten.", "George: Eleven.")); err == nil {
		t.Fatal("eleven voices should refuse before the request leaves")
	}
	if submits != before {
		t.Fatalf("a refused script must not submit, got %d", submits-before)
	}

	// fal's Gemini TTS is dual-use: dialogue-shaped, and a fine single-voice
	// speech model through prompt + voice. The speech refusal must leave it
	// alone — refusing by flavor alone would break it as a Speech Model.
	seedSchemaCache(t, filepath.Join(config.Storage.Root, "schema-cache"), "google/gemini-3.8-flash-tts", readVoiceFixture(t, "fal-schemas", falGeminiDialogueFixture))
	if _, err := gateway.tools.GenerateAudio(context.Background(), AudioGenerateRequest{Model: "google/gemini-3.8-flash-tts", Kind: audioKindSpeech, Prompt: "A single narrator line.", Voice: "Kore"}); err != nil {
		t.Fatalf("generate_speech on the dual-use Gemini endpoint: %v", err)
	}
	if submits != before+1 {
		t.Fatalf("the Gemini speech turn should have submitted once, got %d", submits-before-1)
	}
	if submitted["prompt"] != "A single narrator line." || submitted["voice"] != "Kore" {
		t.Fatalf("Gemini single-voice body = %v, want prompt + voice and no dialogue fields", submitted)
	}
}

// TestFalDialogueRetiredEndpoint covers fal's retired VibeVoice endpoints. The
// catalog lists them "active" and serves their schemas; only the queue says
// otherwise — it accepts the submit, holds the request about 85 seconds, and
// answers the result read with 410 Gone (verified live 2026-12-15, for the 1.5B
// id and its 7B alias alike). A listed id refuses before any request leaves,
// and an unlisted id that meets the same 410 is told to pick another model
// rather than retry.
func TestFalDialogueRetiredEndpoint(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	keyring.MockInit()
	if err := saveFalAPIKey("fal-test-key"); err != nil {
		t.Fatalf("saveFalAPIKey: %v", err)
	}
	t.Cleanup(func() { _ = clearFalAPIKey() })

	config := defaultAppConfig()
	config.Storage = ConfigStorage{Root: filepath.Join(home, ".atelier")}
	config.Providers.Fal.DialogueModel = "acme/future-dialogue"
	seedSchemaCache(t, filepath.Join(config.Storage.Root, "schema-cache"), "acme/future-dialogue", readVoiceFixture(t, "fal-schemas", falVibeVoiceFixture))

	requests := 0
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		// A listed id must refuse before any request leaves.
		if strings.Contains(req.URL.Path, "fal-ai/vibevoice") {
			t.Fatalf("a retired endpoint must be refused before any request: %s", req.URL)
		}
		requests++
		if resp, ok := falTestPlatformResponse(req); ok {
			return resp, nil
		}
		switch {
		case req.Method == http.MethodPost && strings.Contains(req.URL.Host, "fal.run"):
			return jsonResponse(`{"request_id":"req-gone-1"}`), nil
		case strings.HasSuffix(req.URL.Path, "/status"):
			return jsonResponse(`{"status":"COMPLETED"}`), nil
		case strings.HasSuffix(req.URL.Path, "/requests/req-gone-1"):
			return &http.Response{
				StatusCode: http.StatusGone,
				Status:     "410 Gone",
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"detail": "This endpoint is deprecated and no longer available."}`)),
			}, nil
		}
		t.Fatalf("unexpected request %s %s", req.Method, req.URL)
		return nil, nil
	})
	gateway := newToolGateway(&App{client: &http.Client{Transport: transport}}, config)

	// The listed ids refuse up front, with nothing sent and nothing to wait for.
	for _, model := range []string{"fal-ai/vibevoice", "fal-ai/vibevoice/7b"} {
		_, err := gateway.tools.GenerateDialogue(context.Background(), dialogueRequest(model, "Alice: Hello.", "Carter: Hi."))
		if err == nil || !strings.Contains(err.Error(), "fal has retired the dialogue endpoint "+model) || !strings.Contains(err.Error(), defaultFalDialogueModel) {
			t.Errorf("%s: err = %v, want the up-front retirement refusal", model, err)
		}
	}
	if requests != 0 {
		t.Fatalf("requests = %d, want none for a listed retired endpoint", requests)
	}

	// An id not listed there meets the retirement only at the queue: fal
	// accepts the submit and the result read says 410 — the remediation rides.
	_, err := gateway.tools.GenerateDialogue(context.Background(), dialogueRequest("acme/future-dialogue", "Alice: Hello.", "Carter: Hi."))
	if err == nil {
		t.Fatal("a retired endpoint must fail the call")
	}
	for _, want := range []string{"410 Gone", "fal has retired this dialogue endpoint", defaultFalDialogueModel} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to contain %q", err, want)
		}
	}
	if requests != 3 {
		t.Fatalf("requests = %d, want exactly the submit, one status read, and the result read — a retirement is not retried", requests)
	}
}

// TestRunwareDialogueGateway pins Dia2's reference path: the clips ride the
// task INLINE as the data URIs the attachments already are, and nothing goes
// through mediaStorage. The first cut uploaded them, the way the transcription
// path does — and live, Runware refused both the stored UUID and its URL with
// "must be publicly accessible": storage is private to the account, Dia2's
// worker fetches over public HTTP, and only the inline clip was accepted
// (2026-12-15).
func TestRunwareDialogueGateway(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	keyring.MockInit()
	if err := saveRunwareAPIKey("runware-test-key"); err != nil {
		t.Fatalf("saveRunwareAPIKey: %v", err)
	}
	t.Cleanup(func() { _ = clearRunwareAPIKey() })

	root := filepath.Join(home, ".atelier")
	seedRunwareSpeechSchema(t, root, "runware:dia2@2b", readVoiceFixture(t, "runware-schemas", runwareDia2Fixture))
	seedRunwareSpeechSchema(t, root, defaultRunwareDialogueModel, readVoiceFixture(t, "runware-schemas", runwareGeminiDialogueFixture))
	var submitted []map[string]any
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodPost && req.URL.Path == "/v1":
			var tasks []map[string]any
			if err := json.NewDecoder(req.Body).Decode(&tasks); err != nil || len(tasks) == 0 {
				t.Fatalf("decode runware task: %v", err)
			}
			task := tasks[0]
			switch task["taskType"] {
			case "mediaStorage":
				// No stored media can reach Dia2: a storage task here is a
				// regression to the upload path Runware refuses.
				t.Fatalf("a dialogue call must not touch mediaStorage: %v", task)
			case "audioInference":
				submitted = append(submitted, task)
				return runwareResponseOf(200, `{"data":[{"taskType":"audioInference","taskUUID":"`+task["taskUUID"].(string)+`","status":"success","audioURL":"https://mm.runware.ai/dialogue.mp3","cost":0.0123}]}`), nil
			}
		case req.Method == http.MethodGet && req.URL.Path == "/dialogue.mp3":
			return audioResp(tinyMP3(), "audio/mpeg"), nil
		}
		t.Fatalf("unexpected request %s %s", req.Method, req.URL)
		return nil, nil
	})
	config := defaultAppConfig()
	config.Storage = ConfigStorage{Root: root}
	config.Models.SpeechProvider = "runware"
	config.Providers.Runware.DialogueModel = "runware:dia2@2b"
	gateway := newToolGateway(&App{client: &http.Client{Transport: transport}}, config)

	clip := "data:audio/mpeg;base64," + base64.StdEncoding.EncodeToString(tinyMP3())
	req := dialogueRequest("runware:dia2@2b", "Host: Welcome to the show.", "Guest: Glad to be here.")
	req.References = []DialogueSpeakerReference{{Speaker: "Host", Audio: clip}, {Speaker: "Guest", Audio: clip}}
	generated, err := gateway.tools.GenerateDialogue(context.Background(), req)
	if err != nil {
		t.Fatalf("GenerateDialogue: %v", err)
	}
	if len(generated.Data) == 0 {
		t.Fatal("no clip came back")
	}
	if len(submitted) != 1 {
		t.Fatalf("submissions = %d, want one paid task", len(submitted))
	}
	audios, _ := submitted[0]["inputs"].(map[string]any)["audios"].([]any)
	if !reflect.DeepEqual(audios, []any{runwareAudioRef(clip), runwareAudioRef(clip)}) {
		t.Fatalf("inputs.audios = %v, want the two clips inline, in speaker order", audios)
	}
	// The reported cost rides the result row.
	if generated.CostMicros != 12300 {
		t.Fatalf("CostMicros = %d, want the reported $0.0123", generated.CostMicros)
	}

	// A catalog-cast model never sends the clips.
	if _, err := gateway.tools.GenerateDialogue(context.Background(), dialogueRequest(defaultRunwareDialogueModel, "Kore: Good evening.", "Puck: Evening.")); err != nil {
		t.Fatalf("Gemini dialogue: %v", err)
	}
	if len(submitted) != 2 {
		t.Fatalf("submissions = %d, want the Gemini task as the second", len(submitted))
	}
	if inputs, has := submitted[1]["inputs"]; has {
		t.Fatalf("a catalog-cast model takes no inputs: %v", inputs)
	}
}

func TestReplicateDialogueGateway(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	keyring.MockInit()
	if err := saveReplicateAPIKey("replicate-test-key"); err != nil {
		t.Fatalf("saveReplicateAPIKey: %v", err)
	}
	t.Cleanup(func() { _ = clearReplicateAPIKey() })

	config := defaultAppConfig()
	config.Storage.Root = filepath.Join(home, ".atelier")
	config.Models.SpeechProvider = "replicate"
	config.Providers.Replicate.DialogueModel = defaultReplicateDialogueModel
	// The fal slot stays configured to prove the routing ignores it.
	config.Providers.Fal.DialogueModel = defaultFalDialogueModel

	wav := buildTestWAV(uint32(36+16), 16, 8)
	var sentInput map[string]any
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/v1/models/"+defaultReplicateDialogueModel:
			return jsonResp(`{"latest_version":{"openapi_schema":` + string(readVoiceFixture(t, "replicate-schemas", replicateGeminiDialogueFixture)) + `}}`), nil
		case req.Method == http.MethodPost && req.URL.Path == "/v1/models/"+defaultReplicateDialogueModel+"/predictions":
			var body struct {
				Input map[string]any `json:"input"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Fatalf("decode prediction body: %v", err)
			}
			sentInput = body.Input
			return jsonResp(`{"id":"pred-d1","status":"starting"}`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/v1/predictions/pred-d1":
			return jsonResp(`{"id":"pred-d1","status":"succeeded","output":"https://replicate.delivery/out/dialogue.wav"}`), nil
		case req.Method == http.MethodGet && req.URL.Path == "/out/dialogue.wav":
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader(string(wav))),
				Header:     http.Header{"Content-Type": []string{"audio/wav"}},
			}, nil
		}
		t.Fatalf("unexpected request: %s %s", req.Method, req.URL.Path)
		return nil, nil
	})
	gateway := newToolGateway(&App{client: &http.Client{Transport: transport}}, config)
	generated, err := gateway.tools.GenerateDialogue(context.Background(), dialogueRequest(defaultReplicateDialogueModel,
		"Kore: Good evening.", "Puck (warmly): Evening to you."))
	if err != nil {
		t.Fatalf("GenerateDialogue: %v", err)
	}
	if len(generated.Data) == 0 || generated.MimeType != "audio/wav" {
		t.Fatalf("generated = %d bytes %q, want the downloaded WAV", len(generated.Data), generated.MimeType)
	}
	if generated.CostMicros != 0 {
		t.Fatalf("CostMicros = %d, want 0 (unknown, not free)", generated.CostMicros)
	}
	want := map[string]any{
		"text":         "Kore: Good evening.\nPuck (warmly): Evening to you.",
		"voice":        "Kore",
		"second_voice": "Puck",
	}
	if !reflect.DeepEqual(sentInput, want) {
		t.Fatalf("prediction input = %v, want %v", sentInput, want)
	}
}

// TestHarnessGeneratesDialogueViaFal runs a whole chat turn through
// generate_dialogue on fal: triage routes a two-voice conversation to the
// tool, the planner writes the line-per-turn script, the executor renders it
// on the ElevenLabs endpoint, and the clip lands in the assistant's turn with
// a character-priced ledger entry.
func TestHarnessGeneratesDialogueViaFal(t *testing.T) {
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
	// Only the dialogue slot is set — the seed mergeAppConfig writes once
	// fal speech is configured — so generate_dialogue is the one audio tool.
	config.Providers.Fal.DialogueModel = defaultFalDialogueModel
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig: %v", err)
	}

	var submitted map[string]any
	submittedPath := ""
	app := NewApp()
	harnessCalls := 0
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if resp, ok := falTestPlatformResponse(req); ok {
			return resp, nil
		}
		switch {
		case strings.Contains(req.URL.Host, "fal.run"):
			switch {
			case req.Method == http.MethodPost:
				submittedPath = req.URL.Path
				if err := json.NewDecoder(req.Body).Decode(&submitted); err != nil {
					t.Fatalf("decode fal submit body: %v", err)
				}
				return jsonResponse(`{"request_id":"req-dlg-1"}`), nil
			case strings.HasSuffix(req.URL.Path, "/status"):
				return jsonResponse(`{"status":"COMPLETED"}`), nil
			case strings.HasSuffix(req.URL.Path, "/requests/req-dlg-1"):
				return jsonResponse(`{"audio":{"url":"https://queue.fal.run/dialogue.mp3","content_type":"audio/mpeg"},"seed":7}`), nil
			}
			// Download of the generated clip.
			return audioResp(tinyMP3(), "audio/mpeg"), nil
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
						return chatCompletion("harness-model", `{"needsTools":true,"responseMode":"audio","toolTask":"Generate the host-and-guest conversation with generate_dialogue.","reason":"The user asked for a two-voice dialogue."}`), nil
					case 2: // plan round 1
						return chatCompletion("harness-model", `{"brief":"A host and a guest trade two lines.","needsTools":true,"reason":"asked for a dialogue","toolCalls":[{"name":"generate_dialogue","content":"Aria: Good evening.\nCharlotte: Happy to be here."}]}`), nil
					case 3: // plan round 2 — the clip is in, wrap up
						return chatCompletion("harness-model", `{"brief":"Done.","needsTools":false,"reason":"done","toolCalls":[]}`), nil
					}
					t.Fatalf("unexpected harness call #%d", harnessCalls)
					return nil, nil
				default:
					// Title generation runs once, on the primary model, after
					// the turn — not part of the harness sequence.
					return chatCompletion("chat-box-model", `"Two-voice dialogue"`), nil
				}
			}
			body := fmt.Sprintln(`{"model":"chat-box-model","message":{"role":"assistant","content":"Here is your dialogue."},"done":false}`) +
				fmt.Sprintln(`{"model":"chat-box-model","done":true,"done_reason":"stop","eval_count":3}`)
			return &http.Response{StatusCode: 200, Status: "200 OK",
				Body:   io.NopCloser(strings.NewReader(body)),
				Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
		default:
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
			return nil, nil
		}
	})

	app.runChatStream(context.Background(), "request-fal-dialogue", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{{
			Role:    "user",
			Content: "Generate a short dialogue between a podcast host and a guest.",
		}},
	})

	if submitted == nil {
		t.Fatal("generate_dialogue never submitted to fal — the tool did not run")
	}
	if submittedPath != "/"+defaultFalDialogueModel {
		t.Fatalf("submitted to %q, want the dialogue endpoint %q", submittedPath, "/"+defaultFalDialogueModel)
	}
	want := map[string]any{
		"inputs": []any{
			map[string]any{"voice": "Aria", "text": "Good evening."},
			map[string]any{"voice": "Charlotte", "text": "Happy to be here."},
		},
	}
	if !reflect.DeepEqual(submitted, want) {
		t.Fatalf("submitted body = %v, want %v (the two turns, nothing else)", submitted, want)
	}

	assistant := persistedAssistantTurn(t, config, 1)
	hasAudio := false
	for _, content := range assistant.Content {
		if content.Type == "audio" {
			hasAudio = true
		}
	}
	if !hasAudio {
		t.Fatalf("assistant turn has no audio artifact: %+v", assistant.Content)
	}

	// The ledger: fal attribution, the generate command, and the estimate off
	// the characters SENT — 30 characters at $0.10 per 1,000 is $0.003 — not
	// off the tiny fixture clip's length.
	activity := persistedToolActivity(t, config)
	if activity["name"] != dialogueGenerationToolName || activity["provider"] != "fal" || activity["mediaKind"] != "audio" {
		t.Fatalf("activity = %+v, want generate_dialogue on fal producing audio", activity)
	}
	wantCommand := []any{"fal", "generate", defaultFalDialogueModel}
	if !reflect.DeepEqual(activity["command"], wantCommand) {
		t.Errorf("activity command = %v, want %v", activity["command"], wantCommand)
	}
	if activity["costMicros"] != float64(3000) || activity["costUnknown"] == true {
		t.Errorf("activity cost = %v (unknown %v), want 3000 micros: 30 characters at $0.10 per 1,000", activity["costMicros"], activity["costUnknown"])
	}
}
