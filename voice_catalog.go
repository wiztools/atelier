package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// listVoicesToolName names the read-only tool that reports the voices
// generate_speech can use on a speech model.
const listVoicesToolName = "list_voices"

// voiceListMaxVoices bounds how many voices one list_voices result carries.
// Tool evidence is capped at toolResultMessageMaxChars, and a cap applied
// there cuts the JSON mid-voice — so the tool truncates structurally
// instead: the result stays well-formed, reports the full count, and the
// summary tells the planner to narrow with filter. 150 carries Inworld TTS
// 2's 133 names whole and keeps MiniMax's 332 snake_case ids under the cap.
const voiceListMaxVoices = 150

// VoiceOption is one voice a speech model accepts: ID is the exact value
// generate_speech's voice parameter takes, Name the human-friendly name the
// schema documents when it differs from the id (HeyGen's "Bram" for a 32-char
// hex id), and Description the style ("calm and gentle", "Female, Soft").
type VoiceOption struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
}

// VoiceCatalog is a speech model's voice list as its published schema (or, on
// Ollama, its model manifest) declares it.
type VoiceCatalog struct {
	Provider string
	Model    string
	Voices   []VoiceOption
	// Default is the voice the model speaks in when a call names none; empty
	// when it declares none.
	Default string
	// Closed is true for an enum- or const-backed catalog — a closed set the
	// endpoint validates — and false for one published as illustrative
	// examples (fal's ElevenLabs voice names), where a name outside the list
	// still rides for the endpoint to judge.
	Closed bool
	// Patterns lists the regex branches the schema accepts beside the named
	// voices (HeyGen's ^[0-9a-f]{32}$ for a voice cloned in the same org).
	Patterns []string
}

// voiceOptionsFromProperty reads a speech model's voice property into catalog
// options. Const options come first and carry their human-friendly label (the
// resolveRunwareVoice rule: only a label no sibling shares, so Gemini's
// "Female" never becomes a name); enum members, examples, and the declared
// default follow, deduplicated case-insensitively — the voiceChangerVoices
// order, an explicit enum outranking illustrative examples. closed reports
// whether the list is a set the endpoint validates.
func voiceOptionsFromProperty(prop SchemaProperty) (voices []VoiceOption, closed bool) {
	seen := map[string]bool{}
	add := func(id, name, description string) {
		id = strings.TrimSpace(id)
		key := strings.ToLower(id)
		if id == "" || seen[key] {
			return
		}
		seen[key] = true
		voices = append(voices, VoiceOption{ID: id, Name: strings.TrimSpace(name), Description: strings.TrimSpace(description)})
	}
	for _, opt := range prop.ConstOptions {
		if label := uniqueConstOptionLabel(prop.ConstOptions, opt); label != "" && !strings.EqualFold(label, opt.Value) {
			add(opt.Value, label, schemaOptionDetail(opt.Description, label))
			continue
		}
		add(opt.Value, "", strings.TrimRight(strings.TrimSpace(opt.Description), "."))
	}
	for _, member := range prop.Enum {
		add(member, "", "")
	}
	for _, example := range prop.Examples {
		add(example, "", "")
	}
	if def, isStr := prop.Default.(string); isStr {
		add(def, "", "")
	}
	return voices, len(prop.Enum) > 0 || len(prop.ConstOptions) > 0
}

// speechVoiceProperty finds a speech model's voice property in its parsed
// input schema, by provider: Runware's standardized speech.voice, and the
// same synonym walk the Replicate and fal speech resolvers resolve against —
// so a listing can never disagree with what a call sends. ok is false for a
// model that takes no voice parameter: a cloning endpoint speaks from the
// attached clip alone.
func speechVoiceProperty(schema *ModelInputSchema, provider, model string, falOverrides Overrides) (SchemaProperty, bool) {
	if schema == nil {
		return SchemaProperty{}, false
	}
	switch provider {
	case "runware":
		speechProp, ok := schema.property("speech")
		if !ok || speechProp.Kind != schemaObject {
			return SchemaProperty{}, false
		}
		prop, ok := speechProp.Nested["voice"]
		return prop, ok
	case "replicate":
		_, prop, ok := findNative(schema, Overrides{}, "replicate-speech", model, "voice")
		return prop, ok
	}
	_, prop, ok := findNative(schema, falOverrides, "audio", model, "voice")
	return prop, ok
}

// loadSpeechSchema reads a cloud speech model's input schema through its
// provider's disk-backed cache — the same copy the resolvers read, so a
// listing costs no more than a generation does. Nil when unavailable.
func loadSpeechSchema(ctx context.Context, config AppConfig, app *App, provider, model string) *ModelInputSchema {
	if app == nil || app.client == nil {
		return nil
	}
	switch provider {
	case "replicate":
		return newReplicateSchemaCache(app.client, config.Storage.Root).Get(ctx, model)
	case "runware":
		return newRunwareSchemaCache(app.client, config.Storage.Root).Get(ctx, model)
	}
	return newFalSchemaCache(app.client, config.Storage.Root).Get(ctx, model)
}

// loadSpeechVoiceCatalog reads a speech model's voice catalog: the provider's
// schema cache for the cloud backends, and the local server's model manifest
// for Ollama. An unavailable schema is an error — the listing never falls
// back to an invented list.
func loadSpeechVoiceCatalog(ctx context.Context, config AppConfig, app *App, provider, model string) (VoiceCatalog, error) {
	catalog := VoiceCatalog{Provider: provider, Model: model}
	if app == nil || app.client == nil {
		return catalog, errors.New("voice listing is unavailable without the app's HTTP client")
	}
	if provider == "ollama" {
		names, err := app.ollamaClient(config.Providers.Ollama.BaseURL).ListSpeechVoices(ctx, model)
		if err != nil {
			return catalog, err
		}
		// "default" is the voice an unnamed call gets, not a catalog entry.
		for _, name := range names {
			name = strings.TrimSpace(name)
			switch {
			case name == "":
			case strings.EqualFold(name, "default"):
				catalog.Default = name
			default:
				catalog.Voices = append(catalog.Voices, VoiceOption{ID: name})
			}
		}
		catalog.Closed = true
		return catalog, nil
	}
	schema := loadSpeechSchema(ctx, config, app, provider, model)
	if schema == nil {
		return catalog, fmt.Errorf("the %s schema for speech model %q could not be loaded", provider, model)
	}
	prop, ok := speechVoiceProperty(schema, provider, model, loadFalOverrides(config.Storage.Root))
	if !ok {
		// A dialogue model publishes its voices wherever its shape keeps them
		// (the turn list's items, speakers[] presets, speaker_N slots) — read
		// that location before reporting no catalog, so a listing on a
		// dialogue model names the voices generate_dialogue casts with.
		prop, ok = dialogueVoiceProperty(schema, provider)
	}
	if !ok {
		return catalog, nil
	}
	catalog.Patterns = append(catalog.Patterns, prop.Patterns...)
	catalog.Voices, catalog.Closed = voiceOptionsFromProperty(prop)
	if def, isStr := prop.Default.(string); isStr {
		catalog.Default = strings.TrimSpace(def)
	}
	return catalog, nil
}

// ToolVoiceListResult is list_voices' payload: the voices a speech model
// accepts — the exact values generate_speech's voice parameter takes.
type ToolVoiceListResult struct {
	Provider string        `json:"provider"`
	Model    string        `json:"model"`
	Voices   []VoiceOption `json:"voices"`
	// Default is the voice a call speaks in when it names none; empty means
	// the model has none.
	Default string `json:"default,omitempty"`
	// Closed marks an enum-backed catalog the endpoint validates; false means
	// the list is illustrative examples and another of the provider's voice
	// ids may still be accepted.
	Closed bool `json:"closed"`
	// Patterns lists the other value forms the schema accepts beside the
	// named voices (HeyGen's ^[0-9a-f]{32}$ for a cloned voice id).
	Patterns []string `json:"patterns,omitempty"`
	// Total is the catalog's size, Matched the voices the filter selected, and
	// Shown how many of those the result carries; Truncated is true when
	// voiceListMaxVoices cut the list.
	Total     int    `json:"total"`
	Matched   int    `json:"matched"`
	Shown     int    `json:"shown"`
	Truncated bool   `json:"truncated"`
	Filter    string `json:"filter,omitempty"`
}

// voiceListResult filters and caps a catalog into the tool's result and
// renders its summary.
func voiceListResult(catalog VoiceCatalog, filter string) (ToolVoiceListResult, string) {
	result := ToolVoiceListResult{
		Provider: catalog.Provider,
		Model:    catalog.Model,
		Voices:   []VoiceOption{},
		Default:  catalog.Default,
		Closed:   catalog.Closed,
		Patterns: catalog.Patterns,
		Total:    len(catalog.Voices),
		Filter:   strings.TrimSpace(filter),
	}
	filter = strings.ToLower(result.Filter)
	for _, voice := range catalog.Voices {
		if filter != "" && !strings.Contains(strings.ToLower(voice.ID+" "+voice.Name+" "+voice.Description), filter) {
			continue
		}
		result.Matched++
		if len(result.Voices) < voiceListMaxVoices {
			result.Voices = append(result.Voices, voice)
		}
	}
	result.Shown = len(result.Voices)
	result.Truncated = result.Shown < result.Matched
	return result, voiceListSummary(result)
}

func voiceListSummary(result ToolVoiceListResult) string {
	subject := fmt.Sprintf("%s (%s)", result.Model, result.Provider)
	switch {
	case result.Total == 0:
		return fmt.Sprintf("%s declares no voice catalog — it speaks in its own default voice or clones from an attached clip", subject)
	case result.Matched == 0:
		return fmt.Sprintf("none of %s's %d voices match %q", subject, result.Total, result.Filter)
	case result.Truncated && result.Filter != "":
		return fmt.Sprintf("%d of %s's %d voices match, showing the first %d — pass filter to narrow (a language, gender, or style word)", result.Matched, subject, result.Total, result.Shown)
	case result.Truncated:
		return fmt.Sprintf("%s has %d voices, showing the first %d — pass filter to narrow (a language, gender, or style word)", subject, result.Total, result.Shown)
	case result.Filter != "":
		return fmt.Sprintf("%d of %s's %d voices match %q", result.Matched, subject, result.Total, result.Filter)
	case !result.Closed && result.Total == 1:
		return fmt.Sprintf("%s declares only its default voice %q — it takes other voice ids from the provider's own library (pass id as generate_speech's voice)", subject, result.Default)
	case result.Default == "":
		return fmt.Sprintf("%s has %d voices and no default — every generate_speech call names one (pass id as voice)", subject, result.Total)
	}
	return fmt.Sprintf("%s has %d voices; %q is its default (pass id as generate_speech's voice)", subject, result.Total, result.Default)
}

// listVoicesToolDefinition exposes list_voices: the configured speech model's
// catalog as evidence. It rides generate_speech's gate — the whole value of
// the listing is the model a call would speak on — and is read-only and free,
// so it never asks permission. The provider and model resolve from the
// per-turn config at execution (the audioGenerationExecute rule), so a
// conversation's model override lists the model it actually uses.
func listVoicesToolDefinition() HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        listVoicesToolName,
		Title:       "List speech voices",
		Description: "Use this when the user asks which voices are available, what a voice sounds like, or to find a voice matching a description (a gender, language, accent, or tone) before a generate_speech call — and whenever generate_speech spoke in a voice the user did not want. Reports the voices the configured speech model (or model) accepts — the exact values generate_speech's voice parameter takes — each with its description, plus the model's default voice. filter narrows the list with a case-insensitive substring (\"female\", \"british\", \"calm\"); a large catalog is truncated, so filter to see the rest. Read-only and free: nothing is generated.",
		Example:     `{"name":"list_voices"}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: listVoicesParamSchema(),
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			if tools.SpeechVoices == nil {
				return nil, "voice list failed", errors.New("voice listing is not available in this context")
			}
			provider := resolveSpeechProvider(tools.Config)
			model := strings.TrimSpace(call.Model)
			if model == "" {
				model = resolveDefaultSpeechModel(tools.Config)
			}
			if model == "" {
				return nil, "voice list failed", errors.New("no speech model is configured")
			}
			catalog, err := tools.SpeechVoices(ctx, provider, model)
			if err != nil {
				return nil, "voice list failed", err
			}
			result, summary := voiceListResult(catalog, call.Filter)
			return result, summary, nil
		},
		Activity: func(result HarnessToolResult) HarnessToolActivity {
			activity := defaultHarnessToolActivity(result)
			// The engine layer defaults audio activities to fal (the fal-only
			// era); the listing follows the speech provider, so the builder
			// stamps it — the generate_speech pattern.
			if typed, ok := result.Result.(ToolVoiceListResult); ok {
				activity.Provider = typed.Provider
				activity.Command = []string{typed.Provider, "list-voices", typed.Model}
			}
			return activity
		},
	}
}

// listVoicesParamSchema is list_voices' planner-facing schema. model reuses
// the shared call field; filter is HarnessToolCall.Filter.
func listVoicesParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"model":  stringParam("Optional — a speech model on the configured provider to inspect instead of the configured one."),
			"filter": stringParam("Optional — a case-insensitive substring matched against each voice's id, name, and description (\"female\", \"british\", \"calm\"). Narrow a large catalog with it."),
		},
		"required": []string{},
	}
}

// formatVoiceOption renders one catalog voice for a sentence: a named voice
// with its style, else the id alone ("Bram (calm and gentle)", "af_heart").
func formatVoiceOption(voice VoiceOption) string {
	name := voice.Name
	if name == "" {
		name = voice.ID
	}
	if voice.Description != "" && !strings.EqualFold(voice.Description, name) {
		return fmt.Sprintf("%s (%s)", name, voice.Description)
	}
	return name
}

// formatVoiceCatalogHint embeds a small fal or Replicate speech catalog in
// generate_speech's description — the runwareSpeechVoiceCatalogHint shape,
// for the providers that publish voices as enums and examples rather than
// const options. The schema is the authority: kokoro's enum, MiniMax's and
// ElevenLabs' examples. A model that publishes no list, or too many names to
// embed, returns "" and the caller's list_voices pointer stands.
func formatVoiceCatalogHint(catalog VoiceCatalog) string {
	if len(catalog.Voices) == 0 || len(catalog.Voices) > runwareSpeechCatalogHintMaxVoices {
		return ""
	}
	entries := make([]string, 0, len(catalog.Voices))
	for _, voice := range catalog.Voices {
		entries = append(entries, formatVoiceOption(voice))
	}
	example := catalog.Voices[0].ID
	if catalog.Default != "" {
		example = catalog.Default
	}
	hint := fmt.Sprintf("Available voices for %s (pass the voice name, e.g. %q): %s.", catalog.Model, example, strings.Join(entries, ", "))
	if catalog.Default != "" {
		hint += fmt.Sprintf(" %q is the model's default.", catalog.Default)
	}
	if !catalog.Closed {
		hint += " The schema lists these as examples, not a closed set: another of the provider's voice ids may still be accepted."
	}
	return hint
}
