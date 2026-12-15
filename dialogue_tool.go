package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// generate_dialogue — multi-speaker text-to-speech. The tool takes a script of
// "Voice: text" lines (dialogue.go) and renders the whole conversation in one
// clip on the configured dialogue model. It follows Models.SpeechProvider like
// generate_speech, so each backend's slot and resolver switch in under one
// rule; the local Ollama route serves no dialogue (its speech endpoint takes
// one voice per request), so the gate closes there.

const dialogueGenerationToolName = "generate_dialogue"

// dialogueGenerationConfigured reports whether generate_dialogue should be
// offered. The tool follows Models.SpeechProvider and needs that provider's
// dialogue slot plus its key — the speechGenerationConfigured rule one tool
// over. The Ollama route has no dialogue endpoint, and airplane mode drops
// every cloud route.
func dialogueGenerationConfigured(config AppConfig) bool {
	if airplaneModeActive(config) {
		return false
	}
	switch resolveSpeechProvider(config) {
	case "replicate":
		return strings.TrimSpace(config.Providers.Replicate.DialogueModel) != "" && replicateKeyConfigured()
	case "runware":
		return strings.TrimSpace(config.Providers.Runware.DialogueModel) != "" && runwareKeyConfigured()
	case "ollama":
		return false
	}
	return strings.TrimSpace(config.Providers.Fal.DialogueModel) != "" && falKeyConfigured()
}

// resolveDefaultDialogueModel returns the dialogue model generate_dialogue uses
// when the call doesn't override it, routed by the effective speech provider.
// Empty on the Ollama route, which serves no dialogue.
func resolveDefaultDialogueModel(config AppConfig) string {
	switch resolveSpeechProvider(config) {
	case "replicate":
		if model := strings.TrimSpace(config.Providers.Replicate.DialogueModel); model != "" {
			return model
		}
		return defaultReplicateDialogueModel
	case "runware":
		if model := strings.TrimSpace(config.Providers.Runware.DialogueModel); model != "" {
			return model
		}
		return defaultRunwareDialogueModel
	case "ollama":
		return ""
	}
	if model := strings.TrimSpace(config.Providers.Fal.DialogueModel); model != "" {
		return model
	}
	return defaultFalDialogueModel
}

// dialogueModelFacts is what the tool description says about the configured
// dialogue model — read from its schema at registry build, so the planner is
// taught the model it will actually call: how voices are cast, which cue
// syntax the text takes, whether a per-line direction is honored, and what one
// call may hold.
type dialogueModelFacts struct {
	casting string
	cues    string
	// direction is the sentence for "Voice (style): text" — honored as a cue,
	// passed through, or left out, by flavor.
	direction string
	bounds    dialogueBounds
}

// dialogueFactsFor reads a dialogue model's facts. A schema that could not be
// loaded, or that is not dialogue-shaped, yields the generic facts: the call
// will then refuse at the resolver with the Settings remedy, and the
// description still teaches the script form.
func dialogueFactsFor(provider string, schema *ModelInputSchema, model string) dialogueModelFacts {
	const bracketCues = "Delivery rides inside the text as bracketed cues the model reads, such as [laughs], [whispers], or [short pause]."
	const catalogCasting = "Label each line with a voice from the model's catalog, spelled as the catalog spells it."
	const bracketDirection = "A direction on one line — \"Voice (whispering): …\" — rides as a [whispering] cue on that line."
	const noDirection = "This model takes no per-line direction: a style written after the voice is left out."
	switch dialogueFlavorFor(provider, schema) {
	case dialogueFlavorTurnList:
		return dialogueModelFacts{
			casting:   catalogCasting,
			cues:      bracketCues,
			direction: bracketDirection,
			bounds:    falDialogueBounds(schema, dialogueFlavorTurnList, dialogueTurnListPath(schema), model),
		}
	case dialogueFlavorScriptSpeakers:
		return dialogueModelFacts{
			casting:   "Label each line with one of the model's speaker presets, spelled as the presets are listed.",
			cues:      "",
			direction: noDirection,
			bounds:    falDialogueBounds(schema, dialogueFlavorScriptSpeakers, "script", model),
		}
	case dialogueFlavorSpeechVoices:
		return dialogueModelFacts{
			casting:   catalogCasting,
			cues:      bracketCues,
			direction: bracketDirection,
			bounds:    runwareDialogueBounds(schema, dialogueFlavorSpeechVoices),
		}
	case dialogueFlavorSpeechVoiceIDs:
		return dialogueModelFacts{
			casting:   "Voices are Fish Audio library voice ids — the 32-character id at the end of a voice's page URL on fish.audio — that the user supplies; when the request names none, ask for them rather than inventing ids.",
			cues:      "Delivery rides inside the text as bracketed cues such as [laughs] or [whispers sweetly], or paired tags like <emphasis>…</emphasis>.",
			direction: bracketDirection,
			bounds:    runwareDialogueBounds(schema, dialogueFlavorSpeechVoiceIDs),
		}
	case dialogueFlavorS1S2:
		// Runware's Dia2 clones from attached clips; Replicate's Dia cannot —
		// its packaging demands each clip's transcript beside it, which the
		// call cannot carry (resolveReplicateDialogueInput).
		if provider == "replicate" {
			return dialogueModelFacts{
				casting:   "The speakers' voices are the model's own: this model cannot clone from an attached reference clip (it would need the clip's transcript), so do not promise a particular voice.",
				cues:      "Non-verbal cues ride in parentheses, such as (laughs) or (whispers).",
				direction: "A direction on one line — \"Voice (nervous): …\" — rides as a (nervous) cue on that line.",
				bounds:    replicateDialogueBounds(schema, dialogueFlavorS1S2),
			}
		}
		return dialogueModelFacts{
			casting:   "The speakers' voices are cloned from up to two attached reference clips, one per speaker in script order; with no clips attached the model chooses the voices itself.",
			cues:      "Non-verbal cues ride in parentheses, such as (laughs) or (whispers).",
			direction: "A direction on one line — \"Voice (nervous): …\" — rides as a (nervous) cue on that line.",
			bounds:    runwareDialogueBounds(schema, dialogueFlavorS1S2),
		}
	case dialogueFlavorSecondVoice:
		return dialogueModelFacts{
			casting:   catalogCasting + " Both speakers are cast — the model speaks exactly two.",
			cues:      "Delivery rides inside the text as angle-bracket tags such as <laugh>, <gasp>, or <short pause>, and a quick reaction from the other speaker can be wrapped in pipes, like \"So it's Thursday |oh hmm| are we ready?\".",
			direction: "A direction on one line — \"Voice (warmly): …\" — directs that line.",
			bounds:    replicateDialogueBounds(schema, dialogueFlavorSecondVoice),
		}
	case dialogueFlavorSpeakerSlots:
		return dialogueModelFacts{
			casting:   "Label each line with one of the model's speaker presets, spelled as the presets are listed.",
			cues:      "",
			direction: noDirection,
			bounds:    replicateDialogueBounds(schema, dialogueFlavorSpeakerSlots),
		}
	case dialogueFlavorSpeakerTurns:
		return dialogueModelFacts{
			casting:   catalogCasting + " Both speakers are cast — the model speaks exactly two.",
			cues:      "Delivery rides inside the text as angle-bracket tags such as <laugh> or <sigh>.",
			direction: "A direction on one line — \"Voice (warmly): …\" — is sent as that line's delivery style.",
			bounds:    falDialogueBounds(schema, dialogueFlavorSpeakerTurns, "turns", model),
		}
	}
	return dialogueModelFacts{casting: catalogCasting, cues: bracketCues, direction: bracketDirection}
}

// dialogueTurnListPath names the turn-list property on a schema already
// classified as one.
func dialogueTurnListPath(schema *ModelInputSchema) string {
	_, path := falDialogueFlavor(schema)
	return path
}

// dialogueBoundsSentence states what one call may hold, with the remedy.
func dialogueBoundsSentence(b dialogueBounds) string {
	sentences := []string{}
	switch {
	case b.minSpeakers > 0 && b.minSpeakers == b.maxSpeakers:
		sentences = append(sentences, fmt.Sprintf("The model speaks exactly %d speakers.", b.minSpeakers))
	case b.maxSpeakers > 0:
		sentences = append(sentences, fmt.Sprintf("Up to %d speakers per call; a larger cast is split into calls, each keeping a speaker's lines together, joined with join_audios.", b.maxSpeakers))
	}
	if b.maxVoices > 0 && b.maxVoices != b.maxSpeakers {
		sentences = append(sentences, fmt.Sprintf("Up to %d distinct voices per call.", b.maxVoices))
	}
	if b.maxTurns > 0 {
		sentences = append(sentences, fmt.Sprintf("Up to %d turns per call; split a longer script at a turn boundary and join the calls with join_audios.", b.maxTurns))
	}
	if b.maxChars > 0 {
		sentences = append(sentences, fmt.Sprintf("Up to %d characters of dialogue per call; split a longer script at a turn boundary into calls under that length and join them with join_audios.", b.maxChars))
	}
	return strings.Join(sentences, " ")
}

// dialogueGenerationDescription assembles the generate_dialogue tool
// description. The provider names the backend the way speechGenerationDescription
// does, and the facts come from the configured model's schema.
func dialogueGenerationDescription(provider string, facts dialogueModelFacts, videoAudioCapable bool) string {
	backend := "fal.ai"
	switch provider {
	case "replicate":
		backend = "Replicate"
	case "runware":
		backend = "Runware"
	}
	description := "Use this when the user asks for a CONVERSATION between two or more voices — a scripted dialogue, an interview, a podcast-style exchange, characters talking to each other — whether the lines are given or you write them. The configured " + backend + " dialogue model renders every speaker in ONE clip and it is attached to the assistant reply. Write the script in content as one turn per line, \"Voice: text\" — the voice before the first colon, the words after it. Keep the user's own wording for any line they wrote. " +
		strings.TrimSpace(facts.casting+" "+facts.cues+" "+facts.direction) + " " + dialogueBoundsSentence(facts.bounds) +
		" When the user wants each speaker's lines as SEPARATE clips, use one generate_speech call per line instead; for a single narrator reading text aloud use generate_speech."
	if !videoAudioCapable {
		description += " To put the dialogue behind a video, call generate_dialogue first then lip_sync in the same turn — the generated audio carries forward to lip_sync automatically."
	}
	return description
}

// dialogueGenerationExample is the catalog example — the only parameter
// teaching a format-schema planner reads. It carries no cues: the cue
// vocabulary differs per model and the description names the configured one's.
func dialogueGenerationExample(catalog VoiceCatalog) string {
	first, second := "Aria", "Charlotte"
	if len(catalog.Voices) >= 2 {
		first, second = catalog.Voices[0].ID, catalog.Voices[1].ID
	}
	return fmt.Sprintf(`{"name":"generate_dialogue","content":%q}`, first+": Good evening — thanks for joining me.\n"+second+": Happy to be here.")
}

// dialogueVoiceCatalog reads a dialogue model's voice catalog for the tool
// description and list_voices. The ElevenLabs premade names gain their
// descriptors from the change_voice table (the schema lists bare names); a
// flavor that casts by other means returns an empty catalog.
func dialogueVoiceCatalog(provider, model string, schema *ModelInputSchema) VoiceCatalog {
	catalog := VoiceCatalog{Provider: provider, Model: model}
	prop, ok := dialogueVoiceProperty(schema, provider)
	if !ok {
		return catalog
	}
	catalog.Patterns = append(catalog.Patterns, prop.Patterns...)
	catalog.Voices, catalog.Closed = voiceOptionsFromProperty(prop)
	if def, isStr := prop.Default.(string); isStr {
		catalog.Default = strings.TrimSpace(def)
	}
	for index := range catalog.Voices {
		if catalog.Voices[index].Description != "" {
			continue
		}
		if entry, found := lookupVoiceCatalog(catalog.Voices[index].ID); found {
			catalog.Voices[index].Description = entry.Notes
		}
	}
	return catalog
}

// dialogueVoiceCatalogHint is the catalog paragraph generate_dialogue's
// description carries — the speechVoiceCatalogHint shape: a small catalog is
// embedded so the first plan can cast both voices, anything else points at
// list_voices. A model with no catalog property (Fish Audio's library ids,
// Dia's reference clips) adds nothing: its casting sentence already says how
// voices are chosen. schema is the model's already-loaded schema (nil when it
// could not be read).
func dialogueVoiceCatalogHint(provider, model string, schema *ModelInputSchema) string {
	flavor := dialogueFlavorFor(provider, schema)
	if flavor == dialogueFlavorSpeechVoiceIDs || flavor == dialogueFlavorS1S2 || model == "" {
		return ""
	}
	hint := formatVoiceCatalogHint(dialogueVoiceCatalog(provider, model, schema))
	if hint == "" {
		return "The model's voices are not listed here: call list_voices to see them before casting the speakers."
	}
	return hint + " Call list_voices to search the full catalog."
}

// dialogueCastingSummary renders who spoke, for the tool evidence:
// "Aria (3 lines), Charlotte (2 lines)".
func dialogueCastingSummary(turns []DialogueTurn) string {
	counts := map[string]int{}
	for _, turn := range turns {
		counts[turn.Speaker]++
	}
	parts := make([]string, 0, len(counts))
	for _, speaker := range dialogueSpeakers(turns) {
		plural := "s"
		if counts[speaker] == 1 {
			plural = ""
		}
		parts = append(parts, fmt.Sprintf("%s (%d line%s)", speaker, counts[speaker], plural))
	}
	return strings.Join(parts, ", ")
}

// dialogueReferencesFromAudios pairs the script's speakers with the turn's
// audio clips in order — Dia binds its first clip to the first speaker, its
// second to the second. Whether the configured model uses them is the
// resolver's call (a catalog-cast model reports them unused).
func dialogueReferencesFromAudios(audios []string, turns []DialogueTurn) []DialogueSpeakerReference {
	references := []DialogueSpeakerReference{}
	speakers := dialogueSpeakers(turns)
	for index, audio := range audios {
		if index >= len(speakers) || strings.TrimSpace(audio) == "" {
			break
		}
		references = append(references, DialogueSpeakerReference{Speaker: speakers[index], Audio: audio})
	}
	return references
}

// dialogueGenerationParamSchema is generate_dialogue's planner-facing schema:
// the script and the shared per-call model override. The voice is part of the
// script, so there is no voice parameter.
func dialogueGenerationParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"content": stringParam("The script: one turn per line as \"Voice: text\" — the voice before the first colon, " +
				"the words after it (\"Aria: Good evening.\"). Optionally \"Voice (style): text\" to direct one line. " +
				"Keep the user's own wording for lines they wrote."),
			"model": stringParam("Optional dialogue model override (an endpoint on the configured speech provider)."),
		},
		"required": []string{"content"},
	}
}

// dialogueGenerationToolDefinition is the generate_dialogue tool. Its result is
// the ToolAudioResult every audio tool shares, so artifacts, carry-forward to
// lip_sync/replace_audio/transcribe_audio, and the usage ledger need nothing
// new; the summary names the casting so the reply can say who spoke.
func dialogueGenerationToolDefinition(provider string, facts dialogueModelFacts, catalog VoiceCatalog, videoAudioCapable bool) HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        dialogueGenerationToolName,
		Title:       "Generate dialogue",
		Description: dialogueGenerationDescription(provider, facts, videoAudioCapable),
		Example:     dialogueGenerationExample(catalog),
		Risk:        HarnessToolRiskRead,
		ParamSchema: dialogueGenerationParamSchema(),
		Validate: func(prefix string, call HarnessToolCall) []string {
			content := strings.TrimSpace(call.Content)
			if content == "" {
				return []string{prefix + ".content is required for generate_dialogue (the script: one \"Voice: text\" turn per line)"}
			}
			turns, problems := parseDialogueScript(content)
			for _, turn := range turns {
				if problem := dialogueSpeakerProblem(turn.Speaker); problem != "" {
					problems = append(problems, problem)
				}
			}
			if len(turns) == 0 && len(problems) == 0 {
				problems = append(problems, "the script has no turns — write one turn per line as "+dialogueLineFormat)
			}
			corrections := make([]string, 0, len(problems))
			for _, problem := range problems {
				corrections = append(corrections, prefix+".content "+problem)
			}
			return corrections
		},
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			if tools.GenerateDialogue == nil {
				return nil, "dialogue generation failed", errors.New("dialogue generation is not available in this context")
			}
			turns, problems := parseDialogueScript(call.Content)
			if len(problems) > 0 {
				return nil, "dialogue generation failed", fmt.Errorf("the script has %d line(s) without a turn; %s", len(problems), problems[0])
			}
			if len(turns) == 0 {
				return nil, "dialogue generation failed", errors.New("the script has no turns")
			}
			model := strings.TrimSpace(call.Model)
			if model == "" {
				model = resolveDefaultDialogueModel(tools.Config)
			}
			if model == "" {
				return nil, "dialogue generation unavailable", errors.New("no dialogue model is configured")
			}
			generated, err := tools.GenerateDialogue(ctx, DialogueGenerateRequest{
				Model:      model,
				Turns:      turns,
				References: dialogueReferencesFromAudios(tools.AttachedAudios, turns),
			})
			if err != nil {
				return nil, "dialogue generation failed", err
			}
			if len(generated.Data) == 0 {
				return nil, "dialogue generation returned no audio", errors.New("the dialogue model returned no audio data")
			}
			out, summary, err := stageGeneratedAudio(ctx, tools.Config, model, call.Content, generated)
			if audio, ok := out.(ToolAudioResult); ok {
				summary = fmt.Sprintf("generated a dialogue between %s", dialogueCastingSummary(turns))
				if audio.DurationSeconds > 0 {
					summary = fmt.Sprintf("generated a %s dialogue between %s", formatAudioLength(audio.DurationSeconds), dialogueCastingSummary(turns))
				}
				summary += " with " + model
			}
			return out, summary, err
		},
		Activity: func(result HarnessToolResult) HarnessToolActivity {
			activity := audioGenerationActivity(result)
			// The engine layer defaults audio activities to fal (the fal-only
			// era); dialogue routes by its own provider, so the builder stamps
			// it — the generate_speech pattern.
			activity.Provider = provider
			if typed, ok := result.Result.(ToolAudioResult); ok {
				activity.Command = []string{provider, "generate", typed.Model}
			}
			return activity
		},
	}
}
