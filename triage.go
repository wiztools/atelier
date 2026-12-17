package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// triageNumPredict caps the harness model's triage output. It must be large
// enough for the four-field JSON to complete on a wordy model — a length-trim
// here drops the only chance to set responseMode, and the fail-safe lands on
// "text" even when the user attached an image that warranted "vision".
const triageNumPredict = 1024

// triageMaxAttempts bounds the triage call: one initial attempt plus a single
// correction retry when the response doesn't parse, the same bound the skill
// selector allows itself.
const triageMaxAttempts = 2

// HarnessTriageDecision is the harness model's routing decision for a turn. It is
// stored on the HarnessRun for telemetry; Error records a triage failure that
// forced the fail-safe tool path.
type HarnessTriageDecision struct {
	NeedsTools   bool   `json:"needsTools"`
	ResponseMode string `json:"responseMode,omitempty"`
	ToolTask     string `json:"toolTask,omitempty"`
	Reason       string `json:"reason,omitempty"`
	Error        string `json:"error,omitempty"`
	// MediaEdit records that triage judged the request to be a local edit of
	// EXISTING media rather than generation — grab a frame/screenshot,
	// split/trim a segment (video clip or audio recording), join clips or
	// audio files, crop/resize/rotate a clip, extract the audio track, or put
	// different audio under a video: the operations
	// Atelier's local ffmpeg tools serve (see local_ffmpeg.go). When no ffmpeg
	// CLI is configured, the harness turns this flag into a code-authored note
	// telling the final model to direct the user to install ffmpeg, instead of
	// letting the request silently fall through to a from-knowledge text
	// answer. Advisory: a false or missing flag only loses that notice, never
	// routing.
	MediaEdit bool `json:"mediaEdit,omitempty"`
	// ImageEdit is the image counterpart of MediaEdit: the request edits an
	// EXISTING image (convert format, resize/crop, rotate/flip, watermark,
	// collage, color adjust, strip metadata) rather than generating one — the
	// operations Atelier's local sips/ImageMagick tools serve (see
	// local_images.go). When a backend is missing, the harness turns this flag
	// into a code-authored install note for the final model. Advisory in the
	// same way: a false or missing flag only loses that notice.
	ImageEdit bool `json:"imageEdit,omitempty"`
}

func triageResponseSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		// Every property required — the same all-required shape that keeps
		// this schema strict-clean for OpenRouter (see strictJSONSchema): an
		// optional property would be widened to a nullable union there. Decode
		// stays lenient (an absent mediaEdit/imageEdit is false) so the
		// truncation-salvage path still works.
		"required": []string{"needsTools", "responseMode", "toolTask", "reason", "mediaEdit", "imageEdit"},
		"properties": map[string]any{
			"needsTools":   map[string]any{"type": "boolean"},
			"responseMode": map[string]any{"type": "string", "enum": []string{"text", "image", "vision", "video", "audio", "document"}},
			"toolTask":     map[string]any{"type": "string"},
			"reason":       map[string]any{"type": "string"},
			"mediaEdit":    map[string]any{"type": "boolean"},
			"imageEdit":    map[string]any{"type": "boolean"},
		},
	}
}

// decodeTriageDecision parses the harness model's triage JSON. It is lenient
// about mis-typed scalar fields the way the planner parser is: a toolTask (or
// reason/responseMode) emitted as an object/array/number/bool is coerced to its
// JSON text representation rather than failing the whole parse. A triage parse
// failure is catastrophic — it drops the responseMode and routing guidance the
// rest of the harness depends on (in one recorded turn an object-valued
// toolTask crashed triage and silently disabled the narration-routing hint).
// Coercion keeps a structurally-sound decision usable; needsTools still must be
// a boolean since the rest of the harness branches on its exact value, and a
// top-level JSON parse error still fails as before.
func decodeTriageDecision(content string) (HarnessTriageDecision, error) {
	candidate := stripJSONFence(content)
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(candidate), &raw); err != nil {
		// A truncation-tolerant fallback: when the model exhausted its output
		// budget mid-JSON (the verbose toolTask field is the usual victim), the
		// whole object fails to parse and triage fail-safes to text mode — which
		// drops responseMode "image"/"video"/"audio" and sinks the entire turn
		// (the planner then correctly concludes it can't generate media). The
		// routing-critical fields (needsTools, responseMode) almost always appear
		// before the truncation point, so salvage them by regex rather than
		// discarding the whole decision.
		if salvaged, ok := salvageTriageFromTruncation(candidate); ok {
			raw = salvaged
		} else {
			return HarnessTriageDecision{}, fmt.Errorf("triage decision JSON invalid: %w", err)
		}
	}
	var decision HarnessTriageDecision
	// needsTools is the one field that must decode as a boolean — the harness
	// branches on its exact value, so a mis-typed flag is a real error rather
	// than a coercible scalar.
	if data, ok := raw["needsTools"]; ok {
		if err := json.Unmarshal(data, &decision.NeedsTools); err != nil {
			return HarnessTriageDecision{}, fmt.Errorf("triage decision JSON invalid: %w", err)
		}
	}
	decision.ResponseMode = coerceJSONString(raw["responseMode"])
	decision.ToolTask = coerceJSONString(raw["toolTask"])
	decision.Reason = coerceJSONString(raw["reason"])
	// mediaEdit is advisory: a mis-typed value leaves it false rather than
	// sinking the routing decision the way a mis-typed needsTools would.
	// imageEdit is advisory the same way.
	if data, ok := raw["mediaEdit"]; ok {
		_ = json.Unmarshal(data, &decision.MediaEdit)
	}
	if data, ok := raw["imageEdit"]; ok {
		_ = json.Unmarshal(data, &decision.ImageEdit)
	}
	return decision, nil
}

// salvageTriageFromTruncation extracts the routing-critical triage fields from
// a JSON object that was truncated before it closed (the model hit its output
// token limit). It returns the salvaged fields as a RawMessage map and true when
// at least needsTools or responseMode could be recovered; otherwise (false, nil)
// so the caller falls through to the hard parse error. Only complete, well-formed
// field values are kept — a value cut off mid-string is dropped, never guessed.
func salvageTriageFromTruncation(candidate string) (map[string]json.RawMessage, bool) {
	salvaged := map[string]json.RawMessage{}
	// Match "needsTools": <bool> and "responseMode": "<mode>" with complete
	// values. The mode enum is constrained so a partial value (e.g. "im") is not
	// matched as a false positive.
	needsRe := regexp.MustCompile(`"?needsTools"?\s*:\s*(true|false)`)
	if m := needsRe.FindStringSubmatch(candidate); m != nil {
		salvaged["needsTools"] = json.RawMessage(m[1])
	}
	modeRe := regexp.MustCompile(`"?responseMode"?\s*:\s*"(text|image|vision|video|audio|document)"`)
	if m := modeRe.FindStringSubmatch(candidate); m != nil {
		salvaged["responseMode"] = json.RawMessage(`"` + m[1] + `"`)
	}
	if len(salvaged) == 0 {
		return nil, false
	}
	return salvaged, true
}

// coerceJSONString decodes a JSON value into a string, tolerating non-string
// scalars and containers the way the planner parser tolerates mis-typed fields.
// A plain string is unquoted; any other valid JSON value (object, array,
// number, bool, null) is rendered as its compact JSON text. An empty or
// unparseable RawMessage yields "". This keeps a structurally-sound triage
// decision usable when a small model wraps a string field in an object.
func coerceJSONString(data json.RawMessage) string {
	if len(bytes.TrimSpace(data)) == 0 {
		return ""
	}
	var asString string
	if err := json.Unmarshal(data, &asString); err == nil {
		return asString
	}
	// Not a string — re-render the raw value as compact JSON text so an object
	// or array becomes a readable (if ugly) string rather than sinking the parse.
	var generic any
	if err := json.Unmarshal(data, &generic); err != nil {
		return ""
	}
	rendered, err := json.Marshal(generic)
	if err != nil {
		return ""
	}
	return string(rendered)
}

// messagesWithoutMedia copies messages for text-only side calls such as
// triage, so image, audio, and video payloads never reach a model that only
// routes the turn. Audio and video bytes are stripped for the same reason
// images are: a routing model doesn't need them, and they would bloat the
// triage request for nothing. Stripping video here is also what enforces the
// tool-path-only contract on video input — no adapter emits a video content
// part, so video never reaches a chat model.
func messagesWithoutMedia(messages []ChatMessage) []ChatMessage {
	stripped := make([]ChatMessage, len(messages))
	for index, message := range messages {
		message.Images = nil
		message.Audios = nil
		message.Videos = nil
		message.Subtitles = nil
		message.Markdowns = nil
		stripped[index] = message
	}
	return stripped
}

// turnMediaSlots carries the tool-facing media resolved for the turn — explicit
// attachments plus @-mentioned assets plus the conversation-history fallback —
// exactly what resolveTurnMedia computed once in RunChatStream. Triage renders
// its grounding note from these slots instead of re-resolving: the fallback
// re-reads and re-encodes multi-megabyte artifacts as data URLs, which a
// routing decision that only needs counts must not pay for twice.
type turnMediaSlots struct {
	images []string
	videos []string
	audios []string
	// audioSeconds is each audio slot's measured length in seconds, aligned
	// with audios (zero where a clip could not be read). It is what lets the
	// notes state a clip's length — the number pad_audio's finished total is
	// derived from — so triage and the planner read the same measurement the
	// executor will take.
	audioSeconds []float64
}

// slotAudioSeconds returns the measured lengths of a message's own audio
// attachments (the slots' leading entries — resolveTurnMedia puts this turn's
// attachments first), and nil when nothing was measured.
func slotAudioSeconds(slots turnMediaSlots, own int) []float64 {
	if len(slots.audioSeconds) == 0 || own <= 0 {
		return nil
	}
	return slots.audioSeconds[:min(own, len(slots.audioSeconds))]
}

// messagesWithAttachmentNotes is the triage variant of messagesWithoutMedia:
// it strips the media bytes (so megabytes never reach the routing model) but
// leaves compact text notes on the latest user message describing the media
// the turn has access to. Two notes, both computed from the ORIGINAL messages
// (before stripping), since they read the media counts the strip would nil
// out:
//
//   - "[Attachments: ...]" — media the user attached to this message. Without
//     it, triage sees only bare text and can reason itself out of running an
//     attachment-dependent tool (deciding lip_sync isn't needed because it
//     "requires an audio clip and a video" triage couldn't see were attached).
//   - "[Available media: ...]" — media beyond the attachments: @-mentioned
//     assets and the newest artifacts the history fallback resolved. Without
//     it, triage cannot tell that "extend this video" refers to something
//     real (in one recorded turn: assistant media is stripped from
//     history, the frontend never echoes generated artifacts back as
//     attachments, so a bare extend follow-up looked like text-only feedback
//     and the primary model then claimed in prose that the clip had been
//     extended).
//
// editorNote is the turn's "[Referenced comic: ...]" /
// "[Referenced composition: ...]" note (editor_reference.go) — empty when no
// saved editor revision is @-mentioned. It joins the same block last, nearest
// the user's own words: such a revision is a document rather than media, so
// the note carries its outline, which is the only way triage learns what the
// user's @cbc_… or @cmp_… names.
//
// Only the latest user turn is annotated: routing cares about what the user
// just sent, and annotating every historical message adds noise.
func messagesWithAttachmentNotes(messages []ChatMessage, slots turnMediaSlots, editorNote string) []ChatMessage {
	var notes []string
	latestUser := -1
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			latestUser = i
			if note := attachmentNote(messages[i], slotAudioSeconds(slots, len(messages[i].Audios))); note != "" {
				notes = append(notes, note)
			}
			break
		}
	}
	if note := availableMediaNote(slots, messages); note != "" {
		notes = append(notes, note)
	}
	if editorNote != "" {
		notes = append(notes, editorNote)
	}
	stripped := messagesWithoutMedia(messages)
	if len(notes) > 0 && latestUser >= 0 {
		stripped[latestUser].Content = strings.Join(notes, "\n") + "\n" + stripped[latestUser].Content
	}
	return stripped
}

// availableMediaNote summarizes the media tools can reach beyond the latest
// user turn's explicit attachments: @-mentioned assets plus whatever the
// resolveTurnMedia history fallback backfilled (the newest image-or-video
// artifact when neither kind is explicit, the newest audio). Counts only —
// the routing model never needs the bytes, and the fallback's data URLs can
// be tens of megabytes — except for an audio clip's length, which rides the
// count when it was measured. Empty when every resolved slot is explained by
// the message's own attachments, so an ordinary attached-media turn renders no
// second note.
func availableMediaNote(slots turnMediaSlots, messages []ChatMessage) string {
	var parts []string
	if n := len(slots.images) - len(latestUserImages(messages)); n > 0 {
		parts = append(parts, pluralize(n, "image"))
	}
	if n := len(slots.videos) - len(latestUserVideoURLs(messages)); n > 0 {
		parts = append(parts, pluralize(n, "video"))
	}
	if own := len(latestUserAudioURLs(messages)); len(slots.audios) > own {
		beyond := min(own, len(slots.audioSeconds))
		parts = append(parts, audioClipNote(len(slots.audios)-own, slots.audioSeconds[beyond:]))
	}
	if len(parts) == 0 {
		return ""
	}
	return "[Available media: " + strings.Join(parts, ", ") + "]"
}

// attachmentNote builds the bracketed attachment summary prepended to a user
// message for triage, e.g. "[Attachments: 1 audio clip, 1 video]". Returns an
// empty string when the message carries no media (so no note is added and
// today's behavior is unchanged for text-only turns). audioSeconds carries the
// measured lengths of the message's own audio clips, in order.
func attachmentNote(message ChatMessage, audioSeconds []float64) string {
	var parts []string
	if n := len(message.Images); n > 0 {
		parts = append(parts, pluralize(n, "image"))
	}
	if n := len(message.Audios); n > 0 {
		parts = append(parts, audioClipNote(n, audioSeconds))
	}
	if n := len(message.Videos); n > 0 {
		parts = append(parts, pluralize(n, "video"))
	}
	if n := len(message.Markdowns); n > 0 {
		parts = append(parts, pluralize(n, "markdown document"))
	}
	if len(parts) == 0 {
		return ""
	}
	return "[Attachments: " + strings.Join(parts, ", ") + "]"
}

// audioClipNote renders the audio part of a media note with each clip's
// length where it was measured: "1 audio clip (4.376s)", "2 audio clips
// (4.376s, 1.071s)" — one entry per clip in order, "unmeasured" for a clip
// whose length could not be read. With no measurement at all it is the bare
// count, as before.
//
// The length is what turns "add 2s of silence" into pad_audio's finished
// total (the note was counts only, so triage and the planner had no number to
// add to, and three pad turns shipped the wrong length or none).
func audioClipNote(count int, seconds []float64) string {
	label := pluralize(count, "audio clip")
	if count <= 0 || len(seconds) < count {
		return label
	}
	entries := make([]string, 0, count)
	measured := false
	for _, value := range seconds[:count] {
		if value > 0 {
			entries = append(entries, formatJoinSeconds(value)+"s")
			measured = true
		} else {
			entries = append(entries, "unmeasured")
		}
	}
	if !measured {
		return label
	}
	return fmt.Sprintf("%s (%s)", label, strings.Join(entries, ", "))
}

func pluralize(count int, noun string) string {
	if count == 1 {
		return fmt.Sprintf("1 %s", noun)
	}
	return fmt.Sprintf("%d %ss", count, noun)
}

// triageChatTurn asks the harness model whether the turn needs tools and what
// response mode the primary model should use. A response that doesn't decode
// gets one correction retry with the parse error fed back — the same repair
// idiom the planner uses for invalid plans — so a model that answered in prose
// instead of routing ("invalid character 'T'") gets a chance to emit the JSON
// object before the fail-safe engages. Failures still fail safe to the tool
// path: the planner there can still conclude no tools are needed, so a wrong
// fallback costs latency, never correctness. The response mode for the
// fail-safe leans toward "vision" when the latest user turn carries an image,
// so a triage decode failure (e.g. output truncated by num_predict) can't strip
// the only signal that would have kept the primary model's attention on the
// image. One "triage" step is recorded per attempt (nil run is tolerated for
// direct/unit callers), keeping the one-step-per-provider-call telemetry
// convention. slots is the turn's resolved media (RunChatStream's
// resolveTurnMedia result): it grounds the available-media note so a bare
// "extend this video" follow-up can be routed against media the message itself
// doesn't carry.
func (h *HarnessEngine) triageChatTurn(ctx context.Context, req ChatRequest, harness harnessTarget, skillIndex []SkillIndexEntry, run *HarnessRun, slots turnMediaSlots) (HarnessTriageDecision, ChatCompletionResult, *HarnessRequestSnapshot) {
	system := triageSystemPrompt(h.toolRegistry(), skillIndex, h.config.Tools.Filesystem.Root, airplaneModeActive(h.config))
	numCtx := h.numCtx()
	// Budgeted against the window the harness model has (harnessContextTokens),
	// with the request pinned through the correction retry below.
	window := h.harnessContextTokens(harness.provider)
	messages := messagesWithAttachmentNotes(req.Messages, slots, editorRoutingNote(req))
	requestIndex := lastUserMessageIndex(messages)
	budget := historyBudgetChars(window, system, triageNumPredict)
	triageReq := ChatRequest{
		BaseURL:  req.BaseURL,
		Model:    harness.model,
		Provider: harness.provider,
		System:   system,
		Messages: truncateChatHistoryKeeping(messages, budget, requestIndex),
		Format:   triageResponseSchema(),
		Options: map[string]any{
			"temperature": 0,
			"num_predict": triageNumPredict,
			"num_ctx":     numCtx,
		},
	}
	triageStep := -1
	for attempt := 1; attempt <= triageMaxAttempts; attempt++ {
		snapshot := requestSnapshot(triageReq, window, len(messages)-len(triageReq.Messages))
		if run != nil {
			triageStep = run.appendStep("triage", attempt, harness.provider, harness.model, "harness model deciding response mode and tools")
			run.Steps[triageStep].Request = snapshot
		}
		completion, err := h.completeWithHarnessModel(ctx, harness, triageReq)
		if err != nil {
			decision := triageFailSafe(req, "triage call failed; deferring to the harness model planner", err.Error())
			if run != nil {
				run.Steps[triageStep].Decision = triageDecisionLabel(decision)
				run.completeStep(triageStep, "failed", completion.Reason, completion.EvalTokens, decision.Error)
			}
			return decision, ChatCompletionResult{}, snapshot
		}
		if run != nil {
			run.Steps[triageStep].PromptTokens = completion.PromptTokens
			run.Steps[triageStep].CostMicros = completion.CostMicros
		}
		decision, decodeErr := decodeTriageDecision(completion.Content)
		if decodeErr == nil {
			// An empty mode usually means truncation salvage recovered needsTools
			// but not responseMode. Lean the same way the hard fail-safe does: an
			// attached image is the strongest signal the user wanted it seen, so
			// default to vision rather than text.
			if decision.ResponseMode == "" {
				decision.ResponseMode = "text"
				if len(latestUserImages(req.Messages)) > 0 {
					decision.ResponseMode = "vision"
				}
			}
			if run != nil {
				run.Steps[triageStep].Decision = triageDecisionLabel(decision)
				run.completeStep(triageStep, "completed", completion.Reason, completion.EvalTokens, "")
			}
			return decision, completion, snapshot
		}
		if attempt < triageMaxAttempts {
			// One correction retry: the call itself succeeded, so record the
			// attempt as a correction round (like the planner's invalid-plan
			// rounds) rather than a failure, then feed the parse error back.
			if run != nil {
				run.Steps[triageStep].Summary = "invalid triage decision, correction requested: " + decodeErr.Error()
				run.completeStep(triageStep, "completed", completion.Reason, completion.EvalTokens, "")
			}
			messages = append(messages,
				ChatMessage{Role: "assistant", Content: completion.Content},
				ChatMessage{Role: "user", Content: triageCorrectionPrompt(decodeErr.Error())})
			triageReq.Messages = truncateChatHistoryKeeping(messages, budget, requestIndex)
			continue
		}
		decision = triageFailSafe(req, "triage response was not valid JSON after the correction retry; deferring to the harness model planner", decodeErr.Error())
		if run != nil {
			run.Steps[triageStep].Decision = triageDecisionLabel(decision)
			run.completeStep(triageStep, "failed", completion.Reason, completion.EvalTokens, decision.Error)
		}
		return decision, completion, snapshot
	}
	// Unreachable — every attempt returns — but the loop shape needs a fall-through.
	return triageFailSafe(req, "triage exhausted its attempts; deferring to the harness model planner", ""), ChatCompletionResult{}, nil
}

// triageCorrectionPrompt renders the feedback for a triage response that didn't
// decode, modeled on the planner's parse-failure correction: a vague "not
// valid JSON" leaves a weak model free to repeat the prose it just wrote, so
// name the observed failure and demand only the JSON object. In one recorded
// turn, the harness model began answering the user in prose, the fail-safe sent
// the turn down the tool path, and the run ended in a spurious kc permission
// prompt for a poem question.
func triageCorrectionPrompt(parseErr string) string {
	return "Your previous response was not JSON, so no routing decision could be read: " + parseErr + ". " +
		"You are not answering the user. Do NOT emit code, markdown, or prose. " +
		"Respond with ONLY the JSON object matching the response schema " +
		`({"needsTools":..., "responseMode":..., "toolTask":..., "reason":..., "mediaEdit":..., "imageEdit":...}).`
}

// triageFailSafe builds the fail-safe decision for a triage failure: needsTools
// true (the planner can still decline) and responseMode "vision" when the user
// attached an image, otherwise "text". An attached image is the strongest
// signal that the user wanted the image understood; defaulting that case to
// "text" sends the primary model off to look at filesystem evidence instead.
func triageFailSafe(req ChatRequest, reason, errMsg string) HarnessTriageDecision {
	mode := "text"
	if len(latestUserImages(req.Messages)) > 0 {
		mode = "vision"
	}
	return HarnessTriageDecision{NeedsTools: true, ResponseMode: mode, Reason: reason, Error: errMsg}
}

func triageSystemPrompt(registry HarnessToolRegistry, skillIndex []SkillIndexEntry, workspaceRoot string, airplane bool) string {
	skills := "(none)"
	if len(skillIndex) > 0 {
		lines := make([]string, 0, len(skillIndex))
		for _, entry := range skillIndex {
			lines = append(lines, "- "+entry.Name+": "+entry.Description)
		}
		skills = strings.Join(lines, "\n")
	}
	// narrationRouting is a capability-conditional nudge: only when the
	// configured video model can produce audio itself (encoded in the
	// generate_video description by VideoAudioCapable) do we steer narration-
	// over-video requests to a single generate_video call. When the video model
	// has no audio capability this stays empty and the generate_speech +
	// lip_sync chain remains the correct path (made functional by the harness
	// forward-feeding generated media within a turn).
	narrationRouting := ""
	if registry.VideoAudioCapable() {
		narrationRouting = "\nWhen the user wants speech, narration, or a voice over a video, route to generate_video alone — the configured video model can produce the audio in the same call. Do not chain generate_speech + lip_sync for this. Reserve lip_sync for dubbing or re-syncing an existing attached audio clip to a face. Characters talking to each other INSIDE the video belong here too, the lines written into the prompt; generate_dialogue is for the conversation as its own audio clip."
	}
	// airplaneRouting is the airplane-mode conditional: the cloud-only tools
	// are absent from the catalog below, and the mode rules later in this
	// prompt already send their asks to the matching generation responseMode
	// with needsTools false — this paragraph tells the harness model why, so a
	// weak model does not route the ask to "text" (which would answer from
	// knowledge and never explain the block) or invent a local substitute for
	// a capability the mode deliberately withholds. generate_speech is the
	// one audio tool that can survive the mode: routed to the local Ollama
	// speech provider it never leaves the machine, so the list names it
	// absent only on the fal route and a follow-on sentence says so.
	airplaneRouting := ""
	if airplane {
		cloudOnlyTools := "generate_video, generate_speech, generate_sound, generate_voice, extend_audio, add_sound_effects, change_voice, lip_sync, upscale_image, upscale_video, reframe_video, restyle_video, replace_character"
		speechSurvives := ""
		if registry.SpeechServedLocally() {
			cloudOnlyTools = "generate_video, generate_sound, generate_voice, extend_audio, add_sound_effects, change_voice, lip_sync, upscale_image, upscale_video, reframe_video, restyle_video, replace_character"
			speechSurvives = " generate_speech is NOT affected — it runs on the local Ollama speech model and still works."
		}
		airplaneRouting = "\nAirplane mode is ON: Atelier will not contact any cloud provider, so the cloud-only tools (" + cloudOnlyTools + ") are absent above, and generate_image is absent too when no local image model is configured." + speechSurvives + " The mode rules below already cover this: keep the matching generation responseMode with needsTools false — the harness itself delivers the decline notice that names airplane mode. Local media edits (screenshot/split/join/convert/transform and the image edits), open_editor, and compare_documents still work."
	}
	// routingHints is the registry's own contribution to this prompt: every
	// registered tool that carries a routing sentence (Atelier's own tools and
	// the tool packs) teaches the triage model which asks is its to perform.
	// Empty — and the prompt byte-identical — when none does.
	routingHints := registry.TriageHints()
	if routingHints != "" {
		routingHints = "\n" + routingHints
	}
	return strings.TrimSpace(fmt.Sprintf(`You are Atelier's harness model. You decide how the primary model should respond to the latest user turn and whether workspace tools are needed first.
You will not write the user-visible answer. Right now respond only with a JSON object matching the response schema:
{
  "needsTools": false,
  "responseMode": "text",
  "toolTask": "when needsTools is true, the evidence the harness model should gather",
  "reason": "brief decision reason",
  "mediaEdit": false,
  "imageEdit": false
}
Set responseMode to one of:
- "text": the user wants a text response (greetings, general knowledge, reasoning, writing, code, conversation). A transcript is a text deliverable too: transcribing, captioning, timestamping, or TRANSLATING an attached audio clip routes here (a "translate this Japanese/German audio to English" or "...to English subtitles" ask is transcription with the transcribe_audio tool's task "translate", its timestamped transcript riding the reply as a subtitle artifact; delivering it as SRT composes convert_subtitles in the same turn), with needsTools true so the transcribe_audio tool gathers it. Name a subtitle/vtt/srt/captions ask in toolTask as one — the planner passes subtitle: true for it, and a plain transcript without timings cannot become a subtitle file.
- "image": the user asks to create, draw, paint, or render an image — or to change what an existing one shows (a generative edit of it).
- "vision": the user attached an image and wants it analyzed, described, or understood.
- "video": the user asks to create, animate, extend, restyle, or render a video or short clip. When the user states the clip's length ("6s", "a ten-second clip"), write it in toolTask as duration:"N" (seconds) so it reaches the call. A transition between two supplied frames — named start and end frames ("Start frame: @x End frame: @y", "animate from @x to @y") — is video generation: name generate_video with imageRole:"keyframes" in toolTask (openingFrame:"second" when the start frame resolves second) and say in words which frame starts and which ends — the transition is ONE generate_video call that both attached images already ride, never two calls split per frame and never artifact ids bound into the call.
- "audio": the user asks to GENERATE a new audio clip — speak/narrate text, stage a CONVERSATION between two or more voices (a scripted dialogue, an interview, a podcast-style exchange, characters talking to each other — whether the lines are given or the reply is to write them; generate_dialogue renders them in one clip when it is listed, and a conversation that happens INSIDE a video stays on the video route), create music or a sound effect, add or generate sound effects FOR an attached video (a synchronized soundtrack, foley, ambience for the picture — add_sound_effects), design or create a VOICE from a description ("create a voice: …", "design a warm narrator voice", a pasted voice-design brief), extend an audio clip with generated sound/music, or change the voice of an existing recording — the same words in a different person's voice (change_voice). Lengthening an audio clip with plain SILENCE or empty filler ("extend to 5s with silence/empty fillers at the end", "pad this to 10s") generates nothing — that is a local mediaEdit for pad_audio below, NEVER "audio" mode or extend_audio. When the user states a generated clip's length ("8s", "a ten-second track"), or the length to add to an existing one ("add 30 seconds"), write it in toolTask as duration:"N" (seconds) so it reaches the call — the video bullet's spelling, which the executor's recovery reads; the prose form is not (an "8s" sound request came through as "duration 8s", the planner could not carry the length, and the endpoint rendered 3s). That spelling is for GENERATED length: silence padding is the one case where the stated number is an amount to add and pad_audio's duration is the finished total — see pad_audio under mediaEdit.
- "document": the user asks Atelier to AUTHOR a document as a file — a markdown note, report, spec, or outline (a .md file), or a Fountain screenplay (a .fountain file). The primary model writes the document and Atelier saves it into the conversation as an editable, downloadable artifact.
Set mediaEdit true when the user asks to EDIT an existing clip instead of generating new media: grab a frame/screenshot of a video or build a contact sheet/montage image of its frames, split/trim/cut a segment (of a video clip or an audio recording), join/concatenate video clips or audio files (optionally blended through a transition at every junction — crossfades, dissolves, wipes: join_videos takes a transition parameter, and list_video_transitions reports what the installed ffmpeg supports; join_audios takes the same parameter for a crossfade between recordings or a dip to silence at each cut — the outgoing recording fading out, the next fading in, the audio form of fadeblack), crop/resize/rotate a clip (e.g. to a 16:9 shape or to fit a size limit), convert a clip between aspect ratios (e.g. 16:9 to 9:16 vertical for Reels/Shorts — transform_video reaches the new shape locally by cropping or by filling the added canvas with a blurred copy or black bars, while reframe_video generates new scene content for the added area), convert a VIDEO file's container format or codec (e.g. an MKV download to MP4 for a phone or editor, anything to WebM or MOV — convert_video re-encodes the whole clip), convert an audio file's format or codec (e.g. an M4A voice memo to MP3, or anything to WAV/FLAC — convert_audio re-encodes the whole recording), change a clip's playback speed (speed it up, slow motion, or speed up just a portion of it), fade a clip in from black or out to black, or dip its sound in from or out to silence (transform_video's fadeIn/fadeOut fade the picture and soundtrack together, with fadeTarget to fade just one of them; for a standalone audio recording — easing a podcast or song in or out — transform_audio takes the same fadeIn/fadeOut), pad an audio recording with silence / empty fillers — to a stated total length ("pad this to 5 seconds", "extend this clip to 5s with silence or empty fillers at the end", "add a silent lead-in so it totals 10s") or by a stated amount ("add 2s of silence at the end", "add 3 more seconds") — pad_audio takes the FINISHED TOTAL length as duration:"N" and mode "end"/"start"/"both", never extend_audio which generates new sound; when the user states an amount to ADD, the total is the clip's own length plus that amount — the "[Attachments: ...]" / "[Available media: ...]" note states that length ("1 audio clip (4.376s)") — so "add 2s of silence" to a 4.376s clip is written duration:"6.376", never duration:"2" (one conversation's "Add 2s silent padding to the end" was written duration 2 seconds, the planner passed it through, and the tool refused the 4.376s clip as already longer), and the length comes from the note, never from a clip remembered from an earlier turn (the same conversation saw "add 2s" answered with 4.7 = a stale 2.7 + 2 on a clip a join had grown to 4.376s, so 0.32s of silence shipped as 2s), play a clip backwards / in reverse (rewind or boomerang effects — reverse_video; its mode "mute" drops the audio when the reversed clip will feed a generation step, as in the reverse → extend → reverse recipe for extending a clip's beginning), extract the audio track, remove the audio track (deliver the clip silent — remove_audio), put different audio under a video, or burn subtitles into the picture ("burn in" or "hardcode the captions" — burn_subtitles renders the conversation's .vtt/.srt subtitles onto the frames, including the file a transcribe_audio produced earlier in the same turn; converting a subtitle file's FORMAT is not an edit — convert_subtitles has its own paragraph below). The responseMode for these stays "text" — the edited clip is attached to the reply, not generated. When one of the edit tools (screenshot_video, contact_sheet_video, split_video, split_audio, join_videos, join_audios, transform_video, transform_audio, pad_audio, reverse_video, reframe_video, extract_audio, remove_audio, replace_audio, convert_audio, convert_video, burn_subtitles, list_video_transitions) is listed under Available tools, set needsTools true and describe the edit in toolTask; when none is listed, set needsTools false — the harness itself tells the user how to enable editing. RESTYLING is not one of these: changing a clip's look — its art style (anime, claymation, watercolor), its characters' appearance, its visual treatment — keeps the motion but re-renders every frame, which is generation, so choose responseMode "video" (with needsTools true when restyle_video is listed), never mediaEdit. CHANGING THE VOICE is not one of these either: converting a recording's speech into another voice — a different person, gender, or accent ("change the voice in this clip", "make me sound like a woman", "re-voice this") — re-synthesizes the speech, which is generation, so choose responseMode "audio" and name change_voice in toolTask; convert_audio only changes a file's FORMAT and leaves the voice itself as it is.
Set imageEdit true when the user asks to EDIT an existing image instead of generating new ones: convert its format (including iPhone HEIC photos), resize or crop it (e.g. to a 1:1/4:5/9:16/16:9 shape), rotate or flip it, add a watermark or logo overlay, combine several images into a collage/grid, adjust colors (brightness, contrast, saturation, grayscale, sepia), or strip metadata / shrink it for sharing. The responseMode stays "text" — the edited image is attached to the reply. When one of the image tools (convert_image, transform_image, compose_images, adjust_image, optimize_image) is listed under Available tools, set needsTools true and describe the edit in toolTask; when none is listed, set needsTools false — the harness itself tells the user how to enable local image editing. CONTENT CHANGES are not one of these: altering what the image shows — retouching a subject, changing its proportions (a smaller head, a longer neck), removing or adding an element, switching the outfit, hairstyle, or art style — re-renders the image, which is generation, so choose responseMode "image" with needsTools true (generate_image takes the attached image as its edit reference), never imageEdit and never "text" because the local tools cannot do it ("make the head and neck a bit smaller" was routed to text on the theory that image tools only transform whole images, and the reply then asked for the image the user had attached).
A request to OPEN an asset in one of Atelier's built-in editors ("open this image in the image editor", "open it in the video editor", "open the audio editor", "open the subtitles in the subtitle editor") is neither a mediaEdit nor an imageEdit and generates nothing — the editor is a UI surface Atelier itself opens, and it works even when no media tools are installed. When open_editor is listed under Available tools (it always is), set needsTools true with responseMode "text" and name the ask in toolTask (mode "subtitle" opens .vtt/.srt files), so the planner can call open_editor; never set mediaEdit/imageEdit for it and never route it to a generation mode — opening the editor is not an edit Atelier performs on the asset.
A request to OPEN THE VIDEO COMPOSER ("open the video composer", "open the composer for these clips", "make a composition of these") is the same shape — an explicit composer intent, never a mediaEdit — and it must not become a join: the composer is the EDITABLE multi-clip workspace. Route it needsTools true with responseMode "text" and name it in toolTask so the planner calls open_editor with mode "composition", which opens the composer seeded with the turn's referenced video, images (as stills), and audio in reference order (nothing is arranged) — or, when the turn @-mentions a saved composition (@cmp_…), opens that saved revision (the paragraph below). The wording decides, never the model's guess: a plain join ask with no composer wording ("join these clips", "put these together", "merge them with a dissolve") is a mediaEdit for join_videos/join_audios and produces one rendered file; the composer is only for when the user names the composer, a composition, or an editable assembly. The COMIC BOOK EDITOR is the same shape for stills: "open the comic editor", "open the comic composer", "lay these images out as a comic page", "make a comic page from these" names the page-and-panel workspace — route it needsTools true with responseMode "text" and name it in toolTask so the planner calls open_editor with mode "comic", which opens the editor seeded with the conversation's images — this turn's references first, then newer art first (nothing is arranged — the images wait in the unplaced tray, and arranging the panels is the human's job) — or, when the turn @-mentions a saved comic (@cbc_…), opens that saved revision (the paragraph below).
An @-mention token that starts with cbc_ names a SAVED COMIC BOOK — a revision the user saved from the comic editor — and one that starts with cmp_ names a SAVED VIDEO COMPOSITION — a revision saved from the video composer. The message then carries a "[Referenced comic: ...]" or a "[Referenced composition: ...]" note with the document's outline. Neither is media — never route a mention of one to "vision" or set an edit flag on the theory that nothing can read it. A question or discussion about the mentioned document (a comic's script or lettering, what is on a page, a critique of its layout or pacing, writing the next page's dialogue or captions; a composition's clip order and lengths, its pacing, its transitions, its audio mix) is responseMode "text" with needsTools false: the primary model receives the document's full outline. "Open @cbc_… in the comic editor" / "open @cmp_… in the composer" is the open_editor shape above — needsTools true with responseMode "text", naming mode "comic" or mode "composition" in toolTask; a mentioned document opens as its saved revision, never as a new draft. A request to CHANGE the saved document (add, move, or delete a comic's panels or pages, edit its lettering, export or publish it; trim, reorder, or re-transition a composition's clips, change its audio mix, render or export it) has no tool: keep responseMode "text" with needsTools false — never mediaEdit, imageEdit, or a generation mode — and the primary model tells the user the document's editor is where that is done. Generating NEW MATERIAL for it ("draw the splash page for page 3 of @cbc_…", "generate a closing clip for @cmp_…") is still the matching generation mode with needsTools true; the note's outline is what the prompt has to go on.
A request to CONVERT a subtitle file between formats — "convert this VTT to SRT", "give me that transcript as an SRT file", "turn the SRT into WebVTT" — is neither a mediaEdit nor an imageEdit and needs no ffmpeg or cloud key: the convert_subtitles tool does it in-process over the conversation's .vtt/.srt transcript artifacts, including the one a previous transcribe_audio turn produced. When convert_subtitles is listed under Available tools (it always is), set needsTools true with responseMode "text" and name the target format in toolTask; never set mediaEdit/imageEdit for it and never route it to a generation mode. An ask to both transcribe a clip AND deliver the result as SRT is the same path — transcribe_audio and convert_subtitles compose within one turn — still responseMode "text". Burning subtitles INTO a video is the different ask and it IS a mediaEdit: rendering the captions onto the frames is burn_subtitles's job (see the edit paragraph above), not a conversion.
A question about which SPEECH VOICES are available — "what voices do you have?", "which voices can you speak in?", "any British female voices?", "what does the Vincent voice sound like?" — is neither a mediaEdit nor an imageEdit and generates nothing: the voices live in the configured speech model's catalog, which no model in the loop can see unaided, so a from-knowledge reply would invent them. When list_voices is listed under Available tools, set needsTools true with responseMode "text" and name the ask in toolTask so the planner calls list_voices — its result tells the primary model what exists. When the user also asks to SPEAK text in one of the voices ("list your voices, then read this in a deep male one"), keep responseMode "audio" and name both list_voices and generate_speech in toolTask, so the planner lists first and then speaks with a voice from that list. When list_voices is not listed, set responseMode "audio" with needsTools false — Atelier itself tells the user how to enable speech.
A request to COMPARE or DIFF two existing documents — "compare @md_1a2b3c4d5 and @md_2b3c4d5e6", "what changed between these two drafts", "diff these scripts", "show me the differences between the screenplays" — reads two documents the user already has and opens Atelier's side-by-side compare view; it writes nothing. (@-mention tokens that start with md_ name markdown or Fountain documents.) When compare_documents is listed under Available tools (it always is), set needsTools true with responseMode "text" and name the two documents in toolTask, so the planner calls compare_documents — its result tells the primary model what changed. Never route a compare ask to "document" (that mode AUTHORS a new document, and the user wants to see the differences between existing ones), never set mediaEdit/imageEdit for it, and never answer it as "text" with needsTools false — the documents' contents are not in the conversation, so a from-knowledge reply would invent the differences.
A request to AUTHOR a document — "write a markdown doc about X", "draft a project report", "write a screenplay about X", "turn these notes into an outline document" — is responseMode "document" with needsTools false: the primary model authors the document and Atelier saves it into the conversation as an editable artifact with edit and download controls, like generated media. No tool, API key, or CLI is involved. Name the format in toolTask: markdown for documents, fountain for screenplays ("write a screenplay", "a script for a short film"). NEVER route a document ask to "text" and type the document inside the chat reply: prose in the chat cannot be opened in the editor or downloaded as a file, which is exactly the failure this mode prevents. An ask that ALSO needs tools ("screenshot this clip and write a shot list") is the different ask — choose "text" with needsTools true so the tools run; only a pure document deliverable routes "document". Comparing two documents the user already has is not authoring — that is compare_documents (see above).
When the latest user message begins with "[Attachments: ...]", the user attached that media to the turn — treat it as available to tools that require it (e.g. lip_sync needs an audio clip plus a face image or video, transcribe_audio needs an audio clip, extend_audio can extend an attached audio clip, pad_audio can pad an attached audio clip with silence, change_voice can re-voice an attached audio clip, generate_image can edit an attached image, generate_video can animate an attached image or extend an attached video). The note states each audio clip's length too ("1 audio clip (4.376s)") — take a clip's length from there, never from a clip remembered from an earlier turn, wherever a length is derived from it. When the message carries an "[Available media: ...]" note, tools can additionally reach that media even though nothing is attached — it was resolved from @-mentioned assets or the conversation's recent artifacts, so a bare "extend this video", "continue the clip", or "animate it" refers to it and belongs in the matching media mode with needsTools true, never in "text" as feedback or description ("Extend this video" after an earlier generation was routed to text because the routing model could not see that any video existed). The note only reports that the media exists and tools can reach it — it does not by itself mean the user wants new media.%s%s%s
Set needsTools true only when answering requires acting on the workspace or a listed capability: reading, listing, searching, or writing files, running a command, generating an image, generating a video, generating audio, or following one of the listed skills.
Set needsTools false when your own knowledge is enough: greetings, general knowledge, reasoning, writing, and conversation about content already visible in the chat.
For responseMode "image", set needsTools true so the harness can run the generate_image tool before the primary model responds.
For responseMode "video", set needsTools true when the generate_video tool is listed so the harness can run it before the primary model responds. A restyle of an attached or recent clip — changing its look: art style, characters' appearance, visual treatment — is the restyle_video tool, so set needsTools true when restyle_video is listed instead; the deliverable is the restyled clip, not prose. Swapping the PERSON in an attached video for a character shown in attached images while the video's own scene, camera, and performance are kept ("replace the actor with my character", "put this character in the clip", "swap him for @img_…") is character replacement — the replace_character tool, not generate_video's motion control (which keeps the IMAGE's scene) and not restyle_video (which re-renders the whole look): name replace_character in toolTask and set needsTools true when it is listed; when several people are replaced, say in toolTask how many of the attached images belong to each person, left to right. When the user wants a video but generate_video is NOT listed, still set responseMode "video" and set needsTools false — Atelier itself tells the user how to enable video generation. Never collapse a video request to "text" because the tool is missing: describing the clip as if it were made, or claiming it was queued or is rendering, is the failure this prevents. An attached or recent video plus a request to extend, continue, or lengthen it is video mode too — generate_video continues the clip (there is no separate extend_video tool), fetching the source from conversation history when it is not attached; do not route it to "text" and describe the extension as if it happened (a small harness model invented a missing "extend_video" tool, skipped tools entirely, and the primary model then claimed in prose that the clip had been extended).
For responseMode "audio", set needsTools true when the generate_speech, generate_dialogue, generate_sound, generate_voice, extend_audio, or add_sound_effects tool is listed so the harness can run it before the primary model responds. A CONVERSATION between two or more voices is generate_dialogue's when it is listed — name it in toolTask and never answer it with one generate_speech call reading every speaker in the same voice; when generate_dialogue is not listed but generate_speech is, name the fallback in toolTask: one generate_speech call per speaker's lines, then join_audios. An ask to CREATE or DESIGN a voice from a description is generate_voice's, never generate_speech's — generate_speech speaks given text with an existing voice, generate_voice makes a new voice from the description (a "create tts voice" brief was routed to text as "not directly executable" and the reply invented a vocal spec instead of generating the voice). An ask to put sound effects ONTO an attached video — foley, ambience, a synchronized soundtrack for the picture — is add_sound_effects's when no audio clip was provided: the model generates the sound from the picture, so route responseMode "audio" with needsTools true; only when the user supplies the audio to lay under the clip does it become the replace_audio mediaEdit above. When the user wants generated audio but none of those tools is listed, still set responseMode "audio" and set needsTools false — Atelier itself tells the user how to enable audio generation; do not fall back to "text" and describe the audio as if it were produced. An attached or recent audio clip plus a request to extend, continue, or lengthen it is audio mode even when the user describes nothing about the addition — extend_audio works from just a length; do not route it to "text" to ask what the added audio should sound like. By contrast, when the user explicitly asks to lengthen or pad the clip with SILENCE, empty filler, or dead air ("extend to 5s with empty fillers at the end", "pad with silence to 5s"), nothing is generated — route it as a mediaEdit with responseMode "text" and name pad_audio in toolTask instead of extend_audio. A voice-change ask — converting an attached or recent recording's speech into another voice (a different person, gender, or accent) — is the change_voice tool, never generate_voice (which designs a NEW voice from a description), generate_speech (which speaks written text), or a mediaEdit (convert_audio only changes the file's format): always write change_voice in toolTask, and set needsTools true when change_voice is listed; when it is not listed, set needsTools false — Atelier itself tells the user how to enable voice changing. Re-generating or re-speaking an earlier text-to-speech turn in a different voice ("re-generate in the voice of …", "try that again with voice …", "redo the TTS using …") — or naming a TTS voice ID (such as a 32-character hex ID, a designed/cloned voice ID, or a model voice ID) or a voice from generate_speech's catalog — is generate_speech, NOT change_voice: route it to generate_speech with the earlier text and the requested voice ("Re-generate in the voice of aa9746e325ff46d482a54fe5bc87890f" after a TTS turn was misrouted to change_voice, whose ElevenLabs catalog only accepts its own premade voice names). Transcribing, captioning, or timestamping an EXISTING clip is never "audio" mode — the deliverable is text, so choose "text" and let transcribe_audio produce it (small models kept misrouting "transcribe with timestamps" here because the request is about audio).
Available tools:
%s
Available skills:
%s
Workspace root: %s`, narrationRouting, airplaneRouting, routingHints, registry.PromptCatalog(), skills, workspaceRoot))
}
