package main

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Dialogue TTS — generate_dialogue's script grammar, the flavor each dialogue
// model's schema is read as, the shared limits, and the three provider
// resolvers that write the canonical turns in the endpoint's own spelling.
//
// THE SCRIPT. A multi-speaker script is one turn per line, "Voice: text" — the
// form a pasted script already has and the one Google documents for Gemini's
// two-speaker mode ("write one line per turn as "Name: what they say""). An
// optional parenthesized direction after the label ("Aria (whispering): Come
// here.") rides Google's "Name (style): what they say" spelling. Every planner
// dialect already carries a string, so the tool needs no new call field: the
// executor parses content into DialogueTurns and each resolver renders those
// turns in its model's spelling — a structured turn list on ElevenLabs and
// Mureka, "Speaker N:" prefixes on VibeVoice, [Alias] tags on Runware's Gemini
// packaging, <|speaker:N|> tags on Fish Audio, [S1]/[S2] on Dia.
//
// FLAVORS. A flavor is classified by schema shape wherever the shape is
// unambiguous (an array of {voice, text} turns, a speech.voices array,
// speaker_N enums), by a description marker where the shape is only prose
// (Dia's [S1]/[S2] tags), and by the one input that switches the mode on
// (Replicate's Gemini second_voice: its text input looks like any single-voice
// TTS endpoint). Anything else refuses before money moves — the keyframe and
// character-replace stance — naming the Settings remedy.

// The dialogue flavors, by the spelling the endpoint writes turns in.
const (
	// dialogueFlavorTurnList: an array of {voice, text} turns (fal — ElevenLabs
	// text-to-dialogue under `inputs`, Mureka's podcast endpoint under
	// `conversations`).
	dialogueFlavorTurnList = "turn-list"
	// dialogueFlavorScriptSpeakers: a free script with "Speaker N:" prefixes
	// plus a speakers[] array of presets indexed by speaker (fal — VibeVoice).
	dialogueFlavorScriptSpeakers = "script-speakers"
	// dialogueFlavorSpeechVoices: Runware's speech object with a voices[]
	// array of {speaker alias, voice} pairs and [Alias]-tagged lines (Gemini
	// TTS's two-speaker mode).
	dialogueFlavorSpeechVoices = "speech-voices"
	// dialogueFlavorSpeechVoiceIDs: speech.voices[] of library voice ids, with
	// <|speaker:N|> tags inline (Fish Audio).
	dialogueFlavorSpeechVoiceIDs = "speech-voice-ids"
	// dialogueFlavorS1S2: [S1]/[S2] line tags, voices cloned from reference
	// clips (Dia — Runware's Dia2 and Replicate's community Dia).
	dialogueFlavorS1S2 = "s1s2"
	// dialogueFlavorSecondVoice: Replicate's Gemini packaging — "Name: what
	// they say" lines, with voice and second_voice casting the two speakers.
	dialogueFlavorSecondVoice = "second-voice"
	// dialogueFlavorSpeakerSlots: a free script plus speaker_1..N enum slots
	// (Replicate — Microsoft's VibeVoice).
	dialogueFlavorSpeakerSlots = "speaker-slots"
	// dialogueFlavorSpeakerTurns: a speakers[] array of {speaker id, voice}
	// configured apart from a turns[] array of {speaker id, text} that
	// references them (fal — Google's Gemini TTS, which files the same two
	// models Runware and Replicate package, in a third shape: "For dialogue,
	// omit prompt and provide speakers and turns instead").
	dialogueFlavorSpeakerTurns = "speaker-turns"
)

const dialogueLineFormat = `"Voice: text"`

var (
	// dialogueListMarker strips the bullet or number a pasted script carries
	// in front of a turn ("1. Aria: …", "- Bob: …").
	dialogueListMarker = regexp.MustCompile(`^(?:[-*•>]+|\d{1,3}[.)]|[(（]\d{1,3}[)）])\s+`)
	// fishVoiceID is a Fish Audio library voice id — the 32 characters at the
	// end of a voice page URL, per the Runware packaging's own description.
	// The same shape is a MiniMax designed-voice id and a HeyGen voice id, so
	// a 32-hex label is never refused on its shape alone: Fish Audio's flavor
	// REQUIRES it, and everywhere else the resolver's own catalog check refuses
	// it, naming the model's voices.
	fishVoiceID = regexp.MustCompile(`^[0-9a-f]{32}$`)
	// errDialogueNoSchema refuses a dialogue call whose model schema could not
	// be read: with no shape to resolve against, any body would be a guess.
	errDialogueNoSchema = errors.New("dialogue needs the model's parameter schema to learn how it takes turns")
)

// dialogueDocumentedLimits carries the per-model limits its own documentation
// states and its schema does not. Exact ids only — the audioExtendFlavor
// stance: nothing is inferred from a keyword. ElevenLabs' text-to-dialogue
// page asks for at most 10 unique voices and 2,000 characters of dialogue per
// request ("longer requests can … return a validation error").
var dialogueDocumentedLimits = map[string]struct {
	maxVoices int
	maxChars  int
}{
	"fal-ai/elevenlabs/text-to-dialogue/eleven-v3": {maxVoices: 10, maxChars: 2000},
}

// falRetiredDialogueEndpoints are dialogue endpoints fal has retired while its
// catalog still lists them "active" and still serves their schemas — nothing
// on the read side says they are gone. Each was verified live on 2026-12-15:
// the submit is accepted, the request sits in the queue for about 85 seconds,
// and the result read answers 410 Gone, "This endpoint is deprecated and no
// longer available". The 7B id is an alias that fal routes onto the same
// retired app queue. Refusing up front saves the wait and the wasted submit;
// falEndpointRetired still names the retirement for an id not listed here, so
// an entry is only ever a shortcut — remove it if fal republishes the endpoint.
var falRetiredDialogueEndpoints = map[string]bool{
	"fal-ai/vibevoice":    true,
	"fal-ai/vibevoice/7b": true,
}

// falRetiredDialogueError refuses a listed endpoint before anything is sent.
func falRetiredDialogueError(model string) error {
	return fmt.Errorf("fal has retired the dialogue endpoint %s — it answers \"This endpoint is deprecated and no longer available\", though fal's catalog still lists it. Pick another Dialogue Model in Settings → Models (the default is %s)", model, defaultFalDialogueModel)
}

// dialogueBounds is what one dialogue model takes in one request; zero means
// the schema declares no bound and the endpoint judges.
type dialogueBounds struct {
	minSpeakers int
	maxSpeakers int
	// maxTurns caps the turns a request may carry, where the endpoint's array
	// declares one (Mureka: 10 turns, however few the speakers).
	maxTurns int
	// maxVoices caps the DISTINCT voices a request may name, where that is
	// separate from the turn count (ElevenLabs caps voices, not turns).
	maxVoices int
	maxChars  int
}

// parseDialogueScript splits a "Voice: text" script into turns. A line without
// a label, or without words after it, is reported in problems (1-based line
// numbers) rather than dropped, so plan validation can hand the planner a
// correction naming the line.
func parseDialogueScript(script string) (turns []DialogueTurn, problems []string) {
	// The kwarg and brace dialects hand a literal backslash-n through where
	// JSON decoding would already have made it a newline.
	script = strings.ReplaceAll(script, "\r\n", "\n")
	script = strings.ReplaceAll(script, "\\n", "\n")
	for index, raw := range strings.Split(script, "\n") {
		line := strings.TrimSpace(dialogueListMarker.ReplaceAllString(strings.TrimSpace(raw), ""))
		if line == "" {
			continue
		}
		colon := strings.IndexAny(line, ":：")
		if colon <= 0 || strings.TrimSpace(line[colon+1:]) == "" {
			problems = append(problems, fmt.Sprintf("line %d has no turn — write one turn per line as %s, the voice before the first colon (e.g. \"Aria: Good evening.\")", index+1, dialogueLineFormat))
			continue
		}
		// IndexAny answers in bytes and the full-width colon is three of them: the
		// words start after the whole rune, not one byte into it.
		_, colonWidth := utf8.DecodeRuneInString(line[colon:])
		turn := DialogueTurn{
			Speaker: strings.TrimSpace(line[:colon]),
			Text:    strings.TrimSpace(line[colon+colonWidth:]),
		}
		// "Voice (style): text" — an optional direction closes the label, and only
		// one parenthesized group does ("Aria (whispering)" is a direction; a label
		// with nested parentheses stays whole).
		if strings.HasSuffix(turn.Speaker, ")") {
			if open := strings.Index(turn.Speaker, "("); open > 0 && !strings.Contains(turn.Speaker[open+1:len(turn.Speaker)-1], "(") {
				turn.Direction = strings.TrimSpace(turn.Speaker[open+1 : len(turn.Speaker)-1])
				turn.Speaker = strings.TrimSpace(turn.Speaker[:open])
			}
		}
		turns = append(turns, turn)
	}
	return turns, problems
}

// dialogueSpeakerProblem reports a speaker label that cannot be a voice: a
// phrase (the planner described the character instead of casting it). Empty
// when the label is plausible — whether the model OFFERS the voice is the
// resolver's check, against the model's own schema, because the same label is
// a valid id on one dialogue model and unknown on another (fishVoiceID).
func dialogueSpeakerProblem(label string) string {
	if strings.ContainsAny(label, " \t,;") {
		return fmt.Sprintf("speaker %q reads as a description, not a voice — label each line with one of the model's voices, spelled as its catalog spells it", label)
	}
	return ""
}

// dialogueSpeakers lists a script's distinct speaker labels in order of first
// appearance — the order the indexed flavors bind (VibeVoice's Speaker N, Fish
// Audio's <|speaker:N|>).
func dialogueSpeakers(turns []DialogueTurn) []string {
	speakers := []string{}
	seen := map[string]bool{}
	for _, turn := range turns {
		if !seen[turn.Speaker] {
			seen[turn.Speaker] = true
			speakers = append(speakers, turn.Speaker)
		}
	}
	return speakers
}

// dialogueSpeakerIndexes maps each speaker label to its index among the
// script's distinct speakers.
func dialogueSpeakerIndexes(speakers []string) map[string]int {
	indexes := make(map[string]int, len(speakers))
	for index, speaker := range speakers {
		indexes[speaker] = index
	}
	return indexes
}

// dialogueDirectionCount counts the turns that carry a direction.
func dialogueDirectionCount(turns []DialogueTurn) int {
	count := 0
	for _, turn := range turns {
		if turn.Direction != "" {
			count++
		}
	}
	return count
}

// dialogueReferencesInSpeakerOrder returns the reference clips for a script's
// speakers, in speaker order — Dia2 binds its first clip to [S1] and its
// second to [S2], so the order is the binding.
func dialogueReferencesInSpeakerOrder(references []DialogueSpeakerReference, speakers []string) []DialogueSpeakerReference {
	ordered := []DialogueSpeakerReference{}
	for _, speaker := range speakers {
		for _, reference := range references {
			if reference.Speaker == speaker {
				ordered = append(ordered, reference)
				break
			}
		}
	}
	return ordered
}

// checkDialogueBounds refuses a script the model cannot take in one request,
// before any money moves. The remedy rides the message so the planner's retry
// can act on it: a cap means splitting the conversation, a missing speaker
// means the wrong tool.
func checkDialogueBounds(model string, turns []DialogueTurn, b dialogueBounds) error {
	count := len(dialogueSpeakers(turns))
	switch {
	case b.minSpeakers > 0 && count < b.minSpeakers:
		if b.minSpeakers == b.maxSpeakers {
			return fmt.Errorf("%s speaks exactly %d speakers in dialogue mode; the script names %d — give both speakers a line, or use generate_speech for a single voice", model, b.minSpeakers, count)
		}
		return fmt.Errorf("%s needs at least %d speakers; the script names %d", model, b.minSpeakers, count)
	case b.maxSpeakers > 0 && count > b.maxSpeakers:
		return fmt.Errorf("%s speaks at most %d speakers; the script names %d. Split the conversation into calls of at most %d speakers and chain join_audios", model, b.maxSpeakers, count, b.maxSpeakers)
	case b.maxVoices > 0 && count > b.maxVoices:
		return fmt.Errorf("%s takes at most %d distinct voices per request; the script names %d. Split the conversation into calls of at most %d voices and chain join_audios", model, b.maxVoices, count, b.maxVoices)
	case b.maxTurns > 0 && len(turns) > b.maxTurns:
		return fmt.Errorf("%s takes at most %d turns per request; the script has %d. Split it at a turn boundary into calls of at most %d turns and chain join_audios", model, b.maxTurns, len(turns), b.maxTurns)
	}
	if b.maxChars > 0 {
		total := 0
		for _, turn := range turns {
			total += len([]rune(turn.Text))
		}
		if total > b.maxChars {
			return fmt.Errorf("%s takes at most %d characters of dialogue per request; the script runs to %d. Split it at a turn boundary into calls under the limit and chain join_audios", model, b.maxChars, total)
		}
	}
	return nil
}

// dialogueCharacterCount is what a character-billed dialogue endpoint is
// metered on: the spoken text as sent, a direction's bracket tag included.
func dialogueCharacterCount(turns []DialogueTurn) int {
	total := 0
	for _, turn := range turns {
		total += len([]rune(dialogueTaggedText(turn)))
	}
	return total
}

// dialogueTaggedText renders a turn with its direction as a bracket tag
// ("[whispering] Come here.") — the cue syntax the ElevenLabs, Mureka, Gemini,
// and Fish Audio packagings document.
func dialogueTaggedText(turn DialogueTurn) string {
	if turn.Direction == "" {
		return turn.Text
	}
	return "[" + turn.Direction + "] " + turn.Text
}

// dialogueParenthesizedText renders the direction in parentheses — Dia's
// non-verbal cue syntax ("(whispers) Come here.").
func dialogueParenthesizedText(turn DialogueTurn) string {
	if turn.Direction == "" {
		return turn.Text
	}
	return "(" + turn.Direction + ") " + turn.Text
}

// dialogueLabeledLine renders Google's per-line spelling: "Name: what they
// say", or "Name (style): what they say" when the turn carries a direction.
func dialogueLabeledLine(label string, turn DialogueTurn) string {
	if turn.Direction == "" {
		return label + ": " + turn.Text
	}
	return fmt.Sprintf("%s (%s): %s", label, turn.Direction, turn.Text)
}

// dialogueSpeakerAlias is the neutral alias the Runware Gemini resolver binds
// voices through, so a voice name never has to satisfy the endpoint's
// alphanumeric-alias rule ("Unique speaker alias. Must appear in the text as
// [Alias]").
func dialogueSpeakerAlias(index int) string {
	return fmt.Sprintf("Speaker%d", index+1)
}

// resolveDialogueVoice maps a planner's speaker label onto the value a voice
// property accepts. The schema's examples are matched first (a catalog spelled
// "Aria" rides as "Aria" even when the planner wrote "aria"); then the
// property's own rules through resolveRunwareVoice — enum and const ids,
// unique labels, declared patterns — and a final name pass over enum members
// that carry decorations ("Alice [EN]", "en-Alice_woman"). An open string with
// illustrative examples passes an unknown name through for the endpoint to
// judge (the change_voice stance); a closed enum refuses it.
func resolveDialogueVoice(prop SchemaProperty, label string) (string, bool) {
	label = strings.TrimSpace(label)
	if label == "" {
		return "", false
	}
	for _, example := range prop.Examples {
		if strings.EqualFold(strings.TrimSpace(example), label) {
			return example, true
		}
	}
	if canonical, ok := resolveRunwareVoice(prop, label); ok {
		return canonical, true
	}
	if canonical, ok := dialogueVoiceLabelMatch(prop.Enum, label); ok {
		return canonical, true
	}
	return "", false
}

// dialogueVoiceLabelMatch matches a label against enum members by the name
// inside them: the member minus a bracketed suffix ("Alice [EN]" ↔ "Alice"),
// or the segment between a language prefix and the first underscore
// ("en-Alice_woman" ↔ "Alice").
func dialogueVoiceLabelMatch(members []string, label string) (string, bool) {
	for _, member := range members {
		if bracket := strings.Index(member, " ["); bracket > 0 && strings.EqualFold(strings.TrimSpace(member[:bracket]), label) {
			return member, true
		}
	}
	for _, member := range members {
		rest := member
		if dash := strings.Index(rest, "-"); dash >= 0 {
			rest = rest[dash+1:]
		}
		if underscore := strings.Index(rest, "_"); underscore >= 0 {
			rest = rest[:underscore]
		}
		if rest != "" && strings.EqualFold(rest, label) {
			return member, true
		}
	}
	return "", false
}

// dialogueVoicesForError lists a voice property's catalog for a refusal.
func dialogueVoicesForError(prop SchemaProperty) string {
	voices, _ := voiceOptionsFromProperty(prop)
	if len(voices) == 0 {
		return "its schema publishes no voice list — pass the id the provider's own voice catalog uses"
	}
	names := make([]string, 0, len(voices))
	for _, voice := range voices {
		names = append(names, formatVoiceOption(voice))
	}
	return strings.Join(names, ", ")
}

// dialogueUnknownVoiceHint adds, for a 32-hex label the model's catalog does not
// carry, the one reading the check can give it: a voice generate_voice designed
// speaks through generate_speech, never through a dialogue model.
func dialogueUnknownVoiceHint(label string) string {
	if !fishVoiceID.MatchString(label) {
		return ""
	}
	return " (a 32-character voice id speaks here only when it is in this model's own catalog — a voice generate_voice designed speaks through generate_speech)"
}

// isDialogueTurnList reports an array property whose items declare a voice and
// a text — the turn-list shape — and returns both property names as the
// endpoint spells them.
func isDialogueTurnList(prop SchemaProperty) (voiceName, textName string, ok bool) {
	if prop.Kind != schemaArray || prop.Items == nil || prop.Items.Kind != schemaObject {
		return "", "", false
	}
	for _, candidate := range []string{"voice", "voice_id"} {
		if _, found := prop.Items.Nested[candidate]; found {
			voiceName = candidate
			break
		}
	}
	if voiceName == "" {
		return "", "", false
	}
	if text, found := prop.Items.Nested["text"]; found && text.Kind == schemaScalar {
		return voiceName, "text", true
	}
	return "", "", false
}

// falDialogueFlavor classifies a fal endpoint's dialogue shape and names the
// property the turns ride on.
func falDialogueFlavor(schema *ModelInputSchema) (flavor, path string) {
	if schema == nil {
		return "", ""
	}
	for _, name := range schema.order {
		prop, ok := schema.property(name)
		if !ok {
			continue
		}
		if _, _, turns := isDialogueTurnList(prop); turns {
			return dialogueFlavorTurnList, name
		}
	}
	if script, ok := schema.property("script"); ok && script.Kind == schemaScalar && script.Type == "string" {
		if speakers, ok := schema.property("speakers"); ok && speakers.Kind == schemaArray {
			return dialogueFlavorScriptSpeakers, "script"
		}
	}
	if _, ok := falSpeakerTurnsShape(schema); ok {
		return dialogueFlavorSpeakerTurns, "turns"
	}
	return "", ""
}

// falSpeakerTurnsShape recognizes the speaker-turns shape — a speakers[] array
// whose entries carry a speaker id and a voice, beside a turns[] array whose
// entries carry the same id and the text — and returns the key both spell the
// id as.
func falSpeakerTurnsShape(schema *ModelInputSchema) (string, bool) {
	speakers, ok := schema.property("speakers")
	if !ok || speakers.Kind != schemaArray || speakers.Items == nil || speakers.Items.Kind != schemaObject {
		return "", false
	}
	turns, ok := schema.property("turns")
	if !ok || turns.Kind != schemaArray || turns.Items == nil || turns.Items.Kind != schemaObject {
		return "", false
	}
	if text, ok := turns.Items.Nested["text"]; !ok || text.Kind != schemaScalar {
		return "", false
	}
	if voice, ok := speakers.Items.Nested["voice"]; !ok || voice.Kind != schemaScalar {
		return "", false
	}
	for _, key := range []string{"speaker_id", "speaker", "speakerId", "id"} {
		id, hasID := speakers.Items.Nested[key]
		turnID, turnHasID := turns.Items.Nested[key]
		if hasID && turnHasID && id.Kind == schemaScalar && turnID.Kind == schemaScalar {
			return key, true
		}
	}
	return "", false
}

// runwareDialogueFlavor classifies a Runware task's dialogue shape from its
// nested speech object.
func runwareDialogueFlavor(schema *ModelInputSchema) string {
	if schema == nil {
		return ""
	}
	speech, ok := schema.property("speech")
	if !ok || speech.Kind != schemaObject {
		return ""
	}
	if voices, ok := speech.Nested["voices"]; ok && voices.Kind == schemaArray {
		if voices.Items != nil && voices.Items.Kind == schemaObject {
			return dialogueFlavorSpeechVoices
		}
		return dialogueFlavorSpeechVoiceIDs
	}
	// Dia2 declares no voice control at all: only the reference-audio input's
	// description says the text is tagged [S1]/[S2].
	if inputs, ok := schema.property("inputs"); ok && inputs.Kind == schemaObject {
		if audios, ok := inputs.Nested["audios"]; ok && strings.Contains(audios.Description, "[S1]") {
			return dialogueFlavorS1S2
		}
	}
	return ""
}

// replicateDialogueFlavor classifies a Replicate model's dialogue shape. The
// Gemini packaging is recognized by second_voice alone — its text input looks
// like any single-voice TTS endpoint, and that one input is what switches
// two-speaker mode on.
func replicateDialogueFlavor(schema *ModelInputSchema) string {
	if schema == nil {
		return ""
	}
	if second, ok := schema.property("second_voice"); ok && second.Kind == schemaScalar {
		if text, ok := schema.property("text"); ok && text.Kind == schemaScalar {
			return dialogueFlavorSecondVoice
		}
	}
	if script, ok := schema.property("script"); ok && script.Kind == schemaScalar {
		if _, ok := schema.property("speaker_1"); ok {
			return dialogueFlavorSpeakerSlots
		}
	}
	if text, ok := schema.property("text"); ok && strings.Contains(text.Description, "[S1]") {
		return dialogueFlavorS1S2
	}
	return ""
}

// falDialogueBounds reads what the endpoint takes in one request: the turn
// array's declared cap, the speaker window a speakers[] array declares, plus
// the limits its documentation states.
func falDialogueBounds(schema *ModelInputSchema, flavor, path, model string) dialogueBounds {
	bounds := dialogueBounds{minSpeakers: 1}
	if prop, ok := schema.property(path); ok && prop.MaxItems > 0 {
		bounds.maxTurns = prop.MaxItems
	}
	if flavor == dialogueFlavorSpeakerTurns {
		if speakers, ok := schema.property("speakers"); ok {
			bounds.minSpeakers, bounds.maxSpeakers = speakers.MinItems, speakers.MaxItems
		}
	}
	if limit, ok := dialogueDocumentedLimits[model]; ok {
		bounds.maxVoices = limit.maxVoices
		bounds.maxChars = limit.maxChars
	}
	return bounds
}

// runwareDialogueBounds reads the speaker window from the schema: Gemini's and
// Fish Audio's voices[] arrays declare it, and Dia2's two reference clips
// bound it.
func runwareDialogueBounds(schema *ModelInputSchema, flavor string) dialogueBounds {
	switch flavor {
	case dialogueFlavorSpeechVoices, dialogueFlavorSpeechVoiceIDs:
		speech, _ := schema.property("speech")
		if voices, ok := speech.Nested["voices"]; ok {
			return dialogueBounds{minSpeakers: voices.MinItems, maxSpeakers: voices.MaxItems}
		}
	case dialogueFlavorS1S2:
		max := 2
		if inputs, ok := schema.property("inputs"); ok {
			if audios, ok := inputs.Nested["audios"]; ok && audios.MaxItems > 0 {
				max = audios.MaxItems
			}
		}
		return dialogueBounds{minSpeakers: 1, maxSpeakers: max}
	}
	return dialogueBounds{minSpeakers: 1}
}

// replicateDialogueBounds: Gemini's two-speaker mode wants exactly two names,
// VibeVoice's speaker slots cap it at the slots the schema declares, and Dia
// tags two.
func replicateDialogueBounds(schema *ModelInputSchema, flavor string) dialogueBounds {
	switch flavor {
	case dialogueFlavorSecondVoice:
		return dialogueBounds{minSpeakers: 2, maxSpeakers: 2}
	case dialogueFlavorSpeakerSlots:
		slots := 0
		for _, name := range schema.order {
			if strings.HasPrefix(name, "speaker_") {
				slots++
			}
		}
		if slots == 0 {
			slots = 1
		}
		return dialogueBounds{minSpeakers: 1, maxSpeakers: slots}
	case dialogueFlavorS1S2:
		return dialogueBounds{minSpeakers: 1, maxSpeakers: 2}
	}
	return dialogueBounds{minSpeakers: 1}
}

// dialogueFlavorFor names the flavor a provider's resolver reads a schema as.
func dialogueFlavorFor(provider string, schema *ModelInputSchema) string {
	switch provider {
	case "runware":
		return runwareDialogueFlavor(schema)
	case "replicate":
		return replicateDialogueFlavor(schema)
	}
	flavor, _ := falDialogueFlavor(schema)
	return flavor
}

// dialogueVoiceProperty returns the property a dialogue model publishes its
// voices on, by provider and flavor — the catalog the tool description embeds
// and list_voices reports. ok is false for a model that casts by other means
// (Fish Audio's library ids, Dia's reference clips).
func dialogueVoiceProperty(schema *ModelInputSchema, provider string) (SchemaProperty, bool) {
	if schema == nil {
		return SchemaProperty{}, false
	}
	switch provider {
	case "runware":
		if runwareDialogueFlavor(schema) == dialogueFlavorSpeechVoices {
			speech, _ := schema.property("speech")
			voices := speech.Nested["voices"]
			prop, ok := voices.Items.Nested["voice"]
			return prop, ok
		}
	case "replicate":
		switch replicateDialogueFlavor(schema) {
		case dialogueFlavorSecondVoice:
			return schema.property("voice")
		case dialogueFlavorSpeakerSlots:
			return schema.property("speaker_1")
		}
	default:
		flavor, path := falDialogueFlavor(schema)
		switch flavor {
		case dialogueFlavorTurnList:
			prop, _ := schema.property(path)
			voiceName, _, _ := isDialogueTurnList(prop)
			voice, ok := prop.Items.Nested[voiceName]
			return voice, ok
		case dialogueFlavorScriptSpeakers:
			speakers, _ := schema.property("speakers")
			if speakers.Items == nil {
				return SchemaProperty{}, false
			}
			preset, ok := speakers.Items.Nested["preset"]
			return preset, ok
		case dialogueFlavorSpeakerTurns:
			speakers, _ := schema.property("speakers")
			if speakers.Items == nil {
				return SchemaProperty{}, false
			}
			voice, ok := speakers.Items.Nested["voice"]
			return voice, ok
		}
	}
	return SchemaProperty{}, false
}

// falDialogueOnly reports whether a dialogue-shaped fal endpoint has no
// single-voice text input the speech resolver can fill — so a generate_speech
// call on it could only fail (ElevenLabs text-to-dialogue requires a turn list
// and declares no text input; VibeVoice names its one text input `script`, no
// speech synonym). fal's Gemini TTS is the dual-use exception: its dialogue
// shape sits beside the prompt + voice that speak a single narrator, so it
// stays a legitimate speech model.
func falDialogueOnly(schema *ModelInputSchema, ov Overrides, model string) bool {
	if flavor, _ := falDialogueFlavor(schema); flavor == "" {
		return false
	}
	_, _, ok := findNative(schema, ov, "audio", model, "prompt")
	return !ok
}

// falEndpointRetired reports a fal refusal that says the endpoint itself is
// gone — HTTP 410 with "deprecated" in the body. fal's catalog can still list
// such an endpoint as active: VibeVoice 1.5B answered "This endpoint is
// deprecated and no longer available" on 2026-12-15 while listed "active",
// after accepting the submit, so the call is the only place it shows.
func falEndpointRetired(err error) bool {
	if err == nil {
		return false
	}
	message := err.Error()
	return strings.Contains(message, "410 Gone") && strings.Contains(strings.ToLower(message), "deprecated")
}

// runwareDialogueReferenceMaxBytes caps one reference clip sent inline on
// Runware's Dia2: the bytes ride the JSON body as base64 (about 4/3 larger)
// and no storage fallback exists for the model. Ten MiB is about a minute of
// CD-quality mono WAV, far past the few seconds a voice reference needs.
const runwareDialogueReferenceMaxBytes = 10 << 20

// dialogueOversizeReferences counts the reference clips too large to send
// inline. A URL or a stored UUID is 0 — nothing rides the body for those.
func dialogueOversizeReferences(references []DialogueSpeakerReference) int {
	count := 0
	for _, reference := range references {
		if size := runwareInlineSize(reference.Audio); size > runwareDialogueReferenceMaxBytes {
			count++
		}
	}
	return count
}

// dialogueReferencesIgnoredNotice explains attached clips on a model that casts
// from its voice catalog rather than cloning.
func dialogueReferencesIgnoredNotice(model string, count int) string {
	return fmt.Sprintf("%s casts its speakers from a voice catalog, so the %d attached reference clip(s) were not used", model, count)
}

// resolveFalDialogueBody maps the canonical turns onto a fal dialogue
// endpoint's native body. It refuses — before any money moves — a retired
// endpoint, a model that is not dialogue-shaped, a script past the endpoint's
// limits, and a voice the endpoint's own enum does not offer; the
// required-list backstop then catches a body that would still 422 (the
// extend_audio rule).
func resolveFalDialogueBody(schema *ModelInputSchema, req DialogueGenerateRequest) (map[string]any, []string, error) {
	if falRetiredDialogueEndpoints[req.Model] {
		return nil, nil, falRetiredDialogueError(req.Model)
	}
	if schema == nil {
		return nil, nil, fmt.Errorf("%w (model %q): retry the call", errDialogueNoSchema, req.Model)
	}
	flavor, path := falDialogueFlavor(schema)
	if flavor == "" {
		return nil, nil, fmt.Errorf("the fal.ai model %q takes no dialogue turns — pick a dialogue model in Settings → Models (the default is %s)", req.Model, defaultFalDialogueModel)
	}
	if err := checkDialogueBounds(req.Model, req.Turns, falDialogueBounds(schema, flavor, path, req.Model)); err != nil {
		return nil, nil, err
	}
	notices := []string{}
	body := map[string]any{}
	var filled []string
	speakers := dialogueSpeakers(req.Turns)
	switch flavor {
	case dialogueFlavorTurnList:
		prop, _ := schema.property(path)
		voiceName, textName, _ := isDialogueTurnList(prop)
		voiceProp := prop.Items.Nested[voiceName]
		turnList := make([]map[string]any, 0, len(req.Turns))
		for _, turn := range req.Turns {
			voice, ok := resolveDialogueVoice(voiceProp, turn.Speaker)
			if !ok {
				return nil, nil, fmt.Errorf("%s doesn't offer a voice named %q — its voices: %s%s", req.Model, turn.Speaker, dialogueVoicesForError(voiceProp), dialogueUnknownVoiceHint(turn.Speaker))
			}
			turnList = append(turnList, map[string]any{voiceName: voice, textName: dialogueTaggedText(turn)})
		}
		body[path] = turnList
		filled = []string{path}
	case dialogueFlavorScriptSpeakers:
		speakersProp, _ := schema.property("speakers")
		if speakersProp.Items == nil {
			return nil, nil, fmt.Errorf("the fal.ai model %q declares no fields on its speakers entries, so Atelier can't bind voices to them; pick another dialogue model in Settings → Models", req.Model)
		}
		presetProp := speakersProp.Items.Nested["preset"]
		bound := make([]map[string]any, 0, len(speakers))
		for _, speaker := range speakers {
			preset, ok := resolveDialogueVoice(presetProp, speaker)
			if !ok {
				return nil, nil, fmt.Errorf("%s doesn't offer a speaker preset named %q — its presets: %s%s", req.Model, speaker, dialogueVoicesForError(presetProp), dialogueUnknownVoiceHint(speaker))
			}
			bound = append(bound, map[string]any{"preset": preset})
		}
		indexes := dialogueSpeakerIndexes(speakers)
		script := make([]string, 0, len(req.Turns))
		for _, turn := range req.Turns {
			script = append(script, dialogueSpeakerAlias(indexes[turn.Speaker])+": "+turn.Text)
		}
		if count := dialogueDirectionCount(req.Turns); count > 0 {
			notices = append(notices, fmt.Sprintf("%s takes no per-line direction, so the %d direction(s) in the script were left out", req.Model, count))
		}
		body["script"] = strings.Join(script, "\n")
		body["speakers"] = bound
		filled = []string{"script", "speakers"}
	case dialogueFlavorSpeakerTurns:
		speakersProp, _ := schema.property("speakers")
		turnsProp, _ := schema.property(path)
		idKey, _ := falSpeakerTurnsShape(schema)
		voiceProp := speakersProp.Items.Nested["voice"]
		configured := make([]map[string]any, 0, len(speakers))
		for index, speaker := range speakers {
			voice, ok := resolveDialogueVoice(voiceProp, speaker)
			if !ok {
				return nil, nil, fmt.Errorf("%s doesn't offer a voice named %q — its voices: %s%s", req.Model, speaker, dialogueVoicesForError(voiceProp), dialogueUnknownVoiceHint(speaker))
			}
			configured = append(configured, map[string]any{idKey: dialogueSpeakerAlias(index), "voice": voice})
		}
		// The endpoint documents a delivery style apart from the spoken
		// transcript, per turn, so a direction rides there instead of as a cue
		// inside the words.
		styleKey := ""
		for _, candidate := range []string{"style_instructions", "style", "instructions"} {
			if style, ok := turnsProp.Items.Nested[candidate]; ok && style.Kind == schemaScalar {
				styleKey = candidate
				break
			}
		}
		indexes := dialogueSpeakerIndexes(speakers)
		turnList := make([]map[string]any, 0, len(req.Turns))
		for _, turn := range req.Turns {
			entry := map[string]any{idKey: dialogueSpeakerAlias(indexes[turn.Speaker]), "text": turn.Text}
			if turn.Direction != "" {
				if styleKey != "" {
					entry[styleKey] = turn.Direction
				} else {
					entry["text"] = dialogueTaggedText(turn)
				}
			}
			turnList = append(turnList, entry)
		}
		body[path] = turnList
		body["speakers"] = configured
		filled = []string{path, "speakers"}
	}
	if unfillable := unfillableRequiredInputs(schema, filled); len(unfillable) > 0 {
		return nil, nil, fmt.Errorf("the fal.ai model %q needs inputs this dialogue call cannot fill (%s) — pick another dialogue model in Settings → Models", req.Model, strings.Join(unfillable, ", "))
	}
	if len(req.References) > 0 {
		notices = append(notices, dialogueReferencesIgnoredNotice(req.Model, len(req.References)))
	}
	return body, notices, nil
}

// resolveRunwareDialogueTask maps the canonical turns onto one audioInference
// task for Runware's dialogue models. Gemini TTS and Fish Audio cast through
// speech.voices (the schema's own enum on Gemini, library ids on Fish); Dia2
// takes reference clips on inputs.audios and chooses voices itself without
// them. The same pre-money refusals as the fal resolver apply, and the task
// is checked against the schema's cross-field rules before it leaves.
func resolveRunwareDialogueTask(schema *ModelInputSchema, req DialogueGenerateRequest) (map[string]any, []string, error) {
	if schema == nil {
		return nil, nil, fmt.Errorf("%w (model %q): retry the call", errDialogueNoSchema, req.Model)
	}
	flavor := runwareDialogueFlavor(schema)
	if flavor == "" {
		return nil, nil, fmt.Errorf("Runware model %q takes no dialogue turns — pick a Runware dialogue model in Settings → Models (the default is %s)", req.Model, defaultRunwareDialogueModel)
	}
	if err := checkDialogueBounds(req.Model, req.Turns, runwareDialogueBounds(schema, flavor)); err != nil {
		return nil, nil, err
	}
	notices := []string{}
	task := runwareTaskBase("audioInference", req.Model)
	speakers := dialogueSpeakers(req.Turns)
	indexes := dialogueSpeakerIndexes(speakers)
	lines := make([]string, 0, len(req.Turns))
	switch flavor {
	case dialogueFlavorSpeechVoices, dialogueFlavorSpeechVoiceIDs:
		speechProp, _ := schema.property("speech")
		voices := make([]any, 0, len(speakers))
		if flavor == dialogueFlavorSpeechVoices {
			voicesProp := speechProp.Nested["voices"]
			if voicesProp.Items == nil {
				return nil, nil, fmt.Errorf("Runware model %q declares no fields on its speech.voices entries, so Atelier can't bind voices to them; pick another dialogue model in Settings → Models", req.Model)
			}
			voiceProp := voicesProp.Items.Nested["voice"]
			for index, speaker := range speakers {
				voice, ok := resolveDialogueVoice(voiceProp, speaker)
				if !ok {
					return nil, nil, fmt.Errorf("%s doesn't offer a voice named %q — its voices: %s%s", req.Model, speaker, dialogueVoicesForError(voiceProp), dialogueUnknownVoiceHint(speaker))
				}
				voices = append(voices, map[string]any{"speaker": dialogueSpeakerAlias(index), "voice": voice})
			}
			for _, turn := range req.Turns {
				lines = append(lines, "["+dialogueSpeakerAlias(indexes[turn.Speaker])+"] "+dialogueTaggedText(turn))
			}
		} else {
			for _, speaker := range speakers {
				if !fishVoiceID.MatchString(speaker) {
					return nil, nil, fmt.Errorf("%s casts its speakers by Fish Audio library voice id — the 32-character id at the end of a voice's page URL on fish.audio — and %q is not one; ask the user for the voice ids", req.Model, speaker)
				}
				voices = append(voices, speaker)
			}
			for _, turn := range req.Turns {
				lines = append(lines, fmt.Sprintf("<|speaker:%d|> %s", indexes[turn.Speaker], dialogueTaggedText(turn)))
			}
		}
		task["speech"] = map[string]any{"text": strings.Join(lines, "\n"), "voices": voices}
	case dialogueFlavorS1S2:
		for _, turn := range req.Turns {
			lines = append(lines, "[S"+fmt.Sprint(indexes[turn.Speaker]+1)+"] "+dialogueParenthesizedText(turn))
		}
		task["speech"] = map[string]any{"text": strings.Join(lines, "\n")}
		references := dialogueReferencesInSpeakerOrder(req.References, speakers)
		if oversize := dialogueOversizeReferences(references); oversize > 0 {
			// The clips ride inline (tool_gateway.go — no storage fallback
			// exists for this model), and [S1] takes the FIRST clip, so a clip
			// too large to send cannot simply be dropped without shifting the
			// binding: none ride, and the model picks the voices.
			notices = append(notices, fmt.Sprintf("%d of the %d attached reference clip(s) were too large to send inline (over %d MB), so none were used and %s chose the speakers' voices itself — attach a few seconds of each voice instead", oversize, len(references), runwareDialogueReferenceMaxBytes>>20, req.Model))
		} else if len(references) > 0 {
			clips := make([]any, 0, len(references))
			for _, reference := range references {
				clips = append(clips, runwareAudioRef(reference.Audio))
			}
			runwareSetInput(schema, task, "audios", clips)
			if len(references) < len(speakers) {
				notices = append(notices, fmt.Sprintf("only %d of the script's %d speakers have a reference clip; %s chose the voice of the rest", len(references), len(speakers), req.Model))
			}
		} else {
			notices = append(notices, fmt.Sprintf("no reference clips were attached, so %s chose the speakers' voices itself — attach one clip per speaker to clone them", req.Model))
		}
	}
	if runwareDeclares(schema, "outputType") {
		// Inline delivery: the bytes ride the response, so nothing depends on
		// the ttl window (GenerateAudio still fetches a URL when a model
		// ignores the request).
		if prop, ok := schema.property("outputType"); ok {
			if _, allowed := enumValueFor(prop, "dataURI"); allowed {
				task["outputType"] = "dataURI"
			}
		}
	}
	if !runwareTaskValid(schema, task) {
		return nil, nil, fmt.Errorf("Runware model %q rejects this dialogue task under its own input rules — pick another dialogue model in Settings → Models", req.Model)
	}
	if len(req.References) > 0 && flavor != dialogueFlavorS1S2 {
		notices = append(notices, dialogueReferencesIgnoredNotice(req.Model, len(req.References)))
	}
	return task, notices, nil
}

// resolveReplicateDialogueInput maps the canonical turns onto a Replicate
// dialogue model's prediction input. Google's Gemini packaging takes "Name:
// what they say" lines with voice and second_voice casting the two speakers;
// Microsoft's VibeVoice takes a "Speaker N:" script with speaker_N enum slots;
// the community Dia takes [S1]/[S2] tags and one optional cloning clip.
// Replicate rejects unknown fields, so the pre-money refusals matter more
// here than anywhere: nothing speculative is ever written.
func resolveReplicateDialogueInput(schema *ModelInputSchema, req DialogueGenerateRequest) (map[string]any, []string, error) {
	if schema == nil {
		return nil, nil, fmt.Errorf("%w (model %q): retry the call", errDialogueNoSchema, req.Model)
	}
	flavor := replicateDialogueFlavor(schema)
	if flavor == "" {
		return nil, nil, fmt.Errorf("the Replicate model %q takes no dialogue turns — pick a Replicate dialogue model in Settings → Models (the default is %s)", req.Model, defaultReplicateDialogueModel)
	}
	if err := checkDialogueBounds(req.Model, req.Turns, replicateDialogueBounds(schema, flavor)); err != nil {
		return nil, nil, err
	}
	notices := []string{}
	body := map[string]any{}
	speakers := dialogueSpeakers(req.Turns)
	lines := make([]string, 0, len(req.Turns))
	switch flavor {
	case dialogueFlavorSecondVoice:
		voiceProp, _ := schema.property("voice")
		secondProp, _ := schema.property("second_voice")
		first, ok := resolveDialogueVoice(voiceProp, speakers[0])
		if !ok {
			return nil, nil, fmt.Errorf("%s doesn't offer a voice named %q — its voices: %s%s", req.Model, speakers[0], dialogueVoicesForError(voiceProp), dialogueUnknownVoiceHint(speakers[0]))
		}
		second, ok := resolveDialogueVoice(secondProp, speakers[1])
		if !ok {
			return nil, nil, fmt.Errorf("%s doesn't offer a second voice named %q — its voices: %s%s", req.Model, speakers[1], dialogueVoicesForError(secondProp), dialogueUnknownVoiceHint(speakers[1]))
		}
		if second == "none" {
			return nil, nil, fmt.Errorf("%s's second_voice %q would switch two-speaker mode off — name a real voice for the second speaker", req.Model, speakers[1])
		}
		for _, turn := range req.Turns {
			lines = append(lines, dialogueLabeledLine(turn.Speaker, turn))
		}
		body["text"] = strings.Join(lines, "\n")
		body["voice"] = first
		body["second_voice"] = second
	case dialogueFlavorSpeakerSlots:
		presetProp, _ := schema.property("speaker_1")
		indexes := dialogueSpeakerIndexes(speakers)
		for index, speaker := range speakers {
			preset, ok := resolveDialogueVoice(presetProp, speaker)
			if !ok {
				return nil, nil, fmt.Errorf("%s doesn't offer a speaker preset named %q — its presets: %s%s", req.Model, speaker, dialogueVoicesForError(presetProp), dialogueUnknownVoiceHint(speaker))
			}
			body[fmt.Sprintf("speaker_%d", index+1)] = preset
		}
		for _, turn := range req.Turns {
			lines = append(lines, dialogueSpeakerAlias(indexes[turn.Speaker])+": "+turn.Text)
		}
		if count := dialogueDirectionCount(req.Turns); count > 0 {
			notices = append(notices, fmt.Sprintf("%s takes no per-line direction, so the %d direction(s) in the script were left out", req.Model, count))
		}
		body["script"] = strings.Join(lines, "\n")
	case dialogueFlavorS1S2:
		indexes := dialogueSpeakerIndexes(speakers)
		for _, turn := range req.Turns {
			lines = append(lines, "[S"+fmt.Sprint(indexes[turn.Speaker]+1)+"] "+dialogueParenthesizedText(turn))
		}
		body["text"] = strings.Join(lines, "\n")
		if len(req.References) > 0 {
			// Dia's packaging insists on the reference clip's transcript beside
			// the clip — "Audio Prompt Text input cannot be empty when using
			// audio prompt" (live 2026-12-15) — though its schema calls
			// audio_prompt_text optional, and this call has no transcript to
			// give. So the clip stays home and the model chooses the voices,
			// said plainly rather than sent into that refusal.
			notices = append(notices, fmt.Sprintf("%s needs the transcript of a reference clip beside the clip, which this call cannot supply, so the %d attached reference clip(s) were not used and %s chose the speakers' voices itself", req.Model, len(req.References), req.Model))
		}
	}
	if len(req.References) > 0 && flavor != dialogueFlavorS1S2 {
		notices = append(notices, dialogueReferencesIgnoredNotice(req.Model, len(req.References)))
	}
	return body, notices, nil
}
