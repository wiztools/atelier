package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	harnessChatMaxSteps   = 3
	harnessPlanNumPredict = 4096
)

// harnessChatMaxWallTime bounds one planning-round budget — planning + tool
// calls between deadline checks (the all-failed refresh in prepareChatTurnLoop
// restarts it). A var so tests can pin it; production keeps the two-minute
// budget.
var harnessChatMaxWallTime = 2 * time.Minute

// Context budgeting works in characters with a rough chars-per-token estimate;
// it only needs to be accurate enough to keep requests inside num_ctx so
// Ollama never silently truncates from the front of the conversation.
const (
	contextCharsPerToken      = 4
	minHistoryBudgetChars     = 2048
	toolResultMessageMaxChars = 8 * 1024
	contextOmittedMarker      = "[Earlier conversation was omitted to fit the model's context window.]"
)

// The primary model's system prompt only ever receives these code-authored notes.
// Planner output (briefs, reasons) is telemetry and thinking, never prompt text,
// so a weaker harness model can't cap what the primary model is allowed to know.
//
// The *Note constants below are delivered in the message stream (prepended to
// the tool-evidence user message, or as a trailing user message when no tools
// ran), never appended to the system prompt: a per-turn change in message #0
// would invalidate the entire prefix cache. See toolEvidenceNote.
//
// The plain-prose sentence exists because the observation message ends the
// conversation with a JSON blob, and models with ReAct-style agent data in
// their post-training can parrot the "next protocol step" instead of
// answering: google/gemma-4-31b-it replied {"action": "generate_video",
// "action_input": ...} on 3 of its 13 video turns
// (in three recorded conversations) — an action-record dialect Atelier never
// showed it, with tool params in a shape no Atelier call uses. The instruction
// names the exact shape so pattern-matching models recognize it as forbidden
// rather than infer it as expected.
const toolEvidenceSystemNote = "Atelier ran workspace tools for this turn. Their observations appear at the end of the conversation. Treat them as evidence: report failures honestly and do not claim an action succeeded unless an observation shows it. You cannot call tools yourself, and your reply must be plain prose for the user — never JSON, a tool call, or an action record such as {\"action\": ..., \"action_input\": ...}: the tools have already run, so describe their outcome in words. If the user asked for an action that no observation confirms, say plainly that it was not completed. A tool observation's \"notices\" field holds authoritative caveats that are shown to the user verbatim; account for their meaning (never claim a dropped capability succeeded) but do not quote them."

const invalidPlanSystemNote = "Atelier could not produce a valid tool plan for this turn, so no tools ran. You cannot call tools or execute commands. Do not run commands, paste commands as if executed, or claim any tool action succeeded. If the user asked for a tool action, report plainly that it could not be completed."

const invalidPlanAfterToolsSystemNote = "Atelier ran workspace tools for this turn, but its latest tool plan was invalid, so the most recently requested action did not run. Tool observations appear at the end of the conversation. Treat them as evidence: report failures honestly and do not claim an action succeeded unless an observation shows it. You cannot call tools yourself, and your reply must be plain prose for the user — never JSON, a tool call, or an action record such as {\"action\": ..., \"action_input\": ...}: the tools have already run, so describe their outcome in words. If the user asked for an action that no observation confirms, say plainly that it was not completed."

type HarnessEngine struct {
	config AppConfig
	app    *App
	// registry is the tool registry derived from config, built once on first
	// use. Config is immutable for the engine's lifetime, so rebuilding the
	// registry (and its param-schema maps) on every planning round and tool
	// result is wasted work. Guarded by a mutex for the streaming goroutine.
	registryOnce sync.Once
	registry     HarnessToolRegistry
}

type HarnessPreparedTurn struct {
	Completion           ChatCompletionResult
	SkillDecision        *HarnessSkillDecision
	LoadedSkill          *LoadedSkill
	ToolCalls            []HarnessToolCall
	ToolResults          []HarnessToolResult
	PlanValidationErrors []string
	Rounds               []HarnessToolRound
	// mediaFeeds is the turn's forwarded-media log (mediaFeedLog): the save
	// path filters the reply's attachments through it so an intermediate a
	// later call consumed (extract_audio's .m4a feeding convert_audio) does
	// not ride the reply beside the deliverable. Evidence, activities, and
	// telemetry keep every result.
	mediaFeeds *mediaFeedLog
	// LocalMediaEditUnavailable records that triage flagged the turn as a
	// local media edit (see HarnessTriageDecision.MediaEdit) while no ffmpeg
	// CLI is configured. The harness then delivers a code-authored note
	// telling the final model to direct the user to install ffmpeg (and a
	// deterministic blockquote fallback when the model's answer doesn't),
	// instead of letting the request silently fall through to a from-knowledge
	// text answer. Set by RunChatStream regardless of NeedsTools.
	LocalMediaEditUnavailable bool
	// LocalImageEditNote is the code-authored note for the final model when
	// triage flagged the turn as an image edit (HarnessTriageDecision.
	// ImageEdit) while some local image backend is missing — the note names
	// what is available and what needs installing (see
	// imageEditUnavailableNote in local_images.go). Empty when every image
	// tool backend is configured. Set by RunChatStream regardless of
	// NeedsTools; delivered like LocalMediaEditUnavailable's note.
	LocalImageEditNote string
	// MediaGenUnavailable records that triage routed the turn to a generation
	// mode (video/audio) but no matching generate_* tool is configured, so
	// Atelier cannot produce the media. Like the local-edit gaps, the harness
	// then delivers a code-authored decline note to the final model (and a
	// deterministic blockquote fallback), instead of letting a small model
	// hallucinate a "queued / rendering shortly" confirmation for media that was
	// never generated. MediaGenMode carries the responseMode so the notes can
	// name the media kind.
	MediaGenUnavailable bool
	MediaGenMode        string
	// VoiceChangeUnavailable records that triage routed the turn as a voice
	// change (its toolTask names change_voice) while the tool is not
	// registered — the audio provider is not fal.ai, no fal.ai key is set, the
	// slot is empty, or airplane mode is on. The planner never sees the turn:
	// the registry lacks the one tool the ask needs, and the audio-mode
	// fallbacks would hand it the five generate tools instead, which end in a
	// designed voice or a transcript nobody asked for. The turn is answered
	// toolless with a code-authored note naming the remedy (and a blockquote
	// fallback), the way the generation gaps are.
	VoiceChangeUnavailable bool
	// DocumentAuthored carries the document the responseMode-"document"
	// authoring pass produced (document_authoring.go): nil when the mode
	// wasn't routed, or the pass failed and the turn degrades to a normal
	// text response. The final response's note tells the model the artifact
	// is delivered beneath the reply and must not be re-typed; the save path
	// persists it through the markdown attachment identity
	// (chatTurnMedia.markdowns).
	DocumentAuthored *authoredChatDocument
}

type HarnessToolRound struct {
	Iteration            int
	Brief                string
	NeedsTools           bool
	Reason               string
	Completion           ChatCompletionResult
	SkillDecision        *HarnessSkillDecision
	ToolCalls            []HarnessToolCall
	ToolResults          []HarnessToolResult
	PlanValidationErrors []string
}

type HarnessToolPlan struct {
	Brief      string            `json:"brief"`
	NeedsTools bool              `json:"needsTools"`
	Reason     string            `json:"reason"`
	ToolCalls  []HarnessToolCall `json:"toolCalls"`
}

type HarnessToolCall struct {
	Name        string            `json:"name"`
	Command     string            `json:"command,omitempty"`
	Args        []string          `json:"args,omitempty"`
	Cwd         string            `json:"cwd,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	TimeoutMS   int               `json:"timeoutMs,omitempty"`
	Path        string            `json:"path,omitempty"`
	Content     string            `json:"content,omitempty"`
	Model       string            `json:"model,omitempty"`
	Append      bool              `json:"append,omitempty"`
	Overwrite   bool              `json:"overwrite,omitempty"`
	MaxBytes    int               `json:"maxBytes,omitempty"`
	AllowBinary bool              `json:"allowBinary,omitempty"`
	// NegativePrompt and GenerateAudio are generate_video inputs. GenerateAudio
	// is a pointer so an omitted flag (nil) is distinguishable from an explicit
	// false — see VideoGenerateRequest.GenerateAudio.
	NegativePrompt string `json:"negativePrompt,omitempty"`
	GenerateAudio  *bool  `json:"generateAudio,omitempty"`
	// UseVideoAs is an optional generate_video input choosing how an attached
	// video is used: "motion" (the default) extends a video-only attachment and
	// transfers motion from it onto an attached image's subject, while
	// "reference" sends every attached image and video as reference media for a
	// new clip. Planner-only, like NegativePrompt — see
	// generateVideoParamSchema and the generate_video routing.
	UseVideoAs string `json:"useVideoAs,omitempty"`
	// Source is an optional generate_video input choosing which attached media
	// drives the clip — "image" (animate the attached image; an attached video
	// is not used), "video" (operate on the attached video; attached images are
	// not used), or "motion" (transfer the video's motion onto the image; needs
	// both) — overriding the attachment-count default when the planner judges
	// that the user's words point at one kind ("animate the image" on a turn
	// whose fallback slot carries a video, say). When the named kind is absent
	// from the turn's slots, the newest artifact of that kind is re-read from
	// conversation history. Planner-only, like UseVideoAs — see
	// generateVideoParamSchema and the generate_video routing.
	Source string `json:"source,omitempty"`
	// ImageRole is an optional generate_video input. "keyframes" turns two
	// attached images into a start→end transition (first = opening frame, last =
	// closing frame); the empty default keeps today's image-to-video / reference
	// behavior. Planner-only, like UseVideoAs.
	ImageRole string `json:"imageRole,omitempty"`
	// OpeningFrame is an optional generate_video input for imageRole:"keyframes"
	// turns choosing which of the two images opens the transition: "first" (the
	// default) or "second". The image slots resolve in a fixed order — this
	// turn's attached files, then @-mentioned assets — which need not match the
	// order the user's words name the frames: "start @img_x … end keyframe
	// @img_y" puts the mention second even though the words call it the start.
	// The planner, which sees the @-spelling in the message but not the slot
	// bytes, names the opening frame here instead of letting slot order decide
	// (the end frame rode the attachment slot and the generated clip ran the
	// transformation backwards). Planner-only, like ImageRole.
	OpeningFrame string `json:"openingFrame,omitempty"`
	// FaceFrom is an optional lip_sync input choosing which attached face
	// drives the sync when both an image and a video are attached: "video"
	// (the default) re-lip-syncs the clip, "image" produces a talking head
	// from the frame. Planner-only, like UseVideoAs — see
	// lipsyncParamSchema and the lip_sync routing.
	FaceFrom string `json:"faceFrom,omitempty"`
	// AspectRatio is an optional generate_image input naming the output shape
	// (e.g. "16:9"). When set, the handler derives width/height from it; when
	// omitted, the configured default dimensions are used. See
	// generateImageParamSchema and imageSizeForAspectRatio.
	AspectRatio string `json:"aspectRatio,omitempty"`
	// Duration is an optional generate_sound, generate_video, and extend_audio
	// input (a fal enum/seconds string, e.g. "10") and pad_audio's required
	// target total length in seconds (e.g. "5"). For sound it is the target
	// music/sound-effect length; generate_speech has no duration input (length
	// follows the spoken text). For video it is forwarded only when the model
	// exposes a duration input; for an extend (an attached video or audio) the
	// value is the length of the extension, not the total output length. For
	// pad_audio it is the finished total length after silence padding. Forwarded
	// only when set — see generateSoundParamSchema / generateVideoParamSchema /
	// padAudioParamSchema.
	Duration string `json:"duration,omitempty"`
	// Resolution is an optional generate_video input naming the output resolution
	// tier (a fal enum string, e.g. "720p", "1080p", "4k"). Tiers vary by model —
	// resolveVideoBody drops a tier the selected model's enum doesn't list with a
	// notice rather than 422ing at fal. Omit to let the model use its own default.
	// Forwarded only when set — see generateVideoParamSchema.
	Resolution string `json:"resolution,omitempty"`
	// FPS is an optional generate_video input naming the output frame rate
	// (e.g. "24", "30", "60"). Some video models expose an fps/frame_rate input;
	// resolveVideoBody drops a value the selected model doesn't accept (no such
	// input, or an enum that doesn't list it) with a notice rather than 422ing at
	// fal. Omit to let the model use its own default. Planner-only, like
	// Resolution — there is no persisted config default. Forwarded only when set
	// — see generateVideoParamSchema.
	FPS string `json:"fps,omitempty"`
	// Loop is an optional generate_sound input requesting a seamless loop; Voice
	// is an optional generate_speech input selecting the speaking voice; Style
	// is an optional generate_sound input naming the genre/mood (e.g. "jazz")
	// for music models with a style control — it keeps content as pure
	// lyrics/description. All three are resolved against the model's schema and
	// dropped-with-notice when the configured model has no matching parameter.
	Loop  bool   `json:"loop,omitempty"`
	Voice string `json:"voice,omitempty"`
	Style string `json:"style,omitempty"`
	// Emotion is an optional generate_speech input naming the delivery tone
	// ("happy", "sad", "angry", ...) for models with an emotion control — the
	// MiniMax speech-2.5/2.8 endpoints. Planner-only, like Voice — resolved
	// against the model's schema and dropped-with-notice when it has none. See
	// generateSpeechParamSchema.
	Emotion string `json:"emotion,omitempty"`
	// Filter is an optional list_voices input: a case-insensitive substring
	// narrowing the reported catalog (a language, gender, or style word) — the
	// only way to see past voiceListMaxVoices in a large catalog. Planner-only,
	// like Voice — see listVoicesParamSchema.
	Filter string `json:"filter,omitempty"`
	// Direction and Lyrics are optional extend_audio inputs. Direction selects
	// "after" (the default — append to the clip's end) or "before" (prepend to
	// its start); Lyrics carries song words for music extenders (ace-step
	// lyrics, sonauto lyrics_prompt) the way Style carries genre. Planner-only,
	// like Style — see extendAudioParamSchema.
	Direction string `json:"direction,omitempty"`
	Lyrics    string `json:"lyrics,omitempty"`
	// CloneVoice is the generate_speech voice-cloning override. Nil (absent)
	// keeps the default: clone automatically when the user attached a clip.
	// True forces the cloning path; false keeps the regular speech voice even
	// with a clip attached. A pointer because a plain bool cannot distinguish
	// "unset" from "false" under omitempty, and strict-mode planners emit null
	// for absent optionals (strictJSONSchema widens them to nullable unions).
	CloneVoice *bool `json:"cloneVoice,omitempty"`
	// PreserveSpeech is an optional add_sound_effects input. Nil (absent) keeps
	// the model's default (on where dialogue exists — sound is generated around
	// it); false asks for sound effects only, suppressing speech. A pointer for
	// the same reason CloneVoice is. Planner-only, like CloneVoice — resolved
	// against the model's schema and dropped-with-notice when the configured
	// endpoint has no speech-preservation control. See soundEffectsVideoParamSchema.
	PreserveSpeech *bool `json:"preserveSpeech,omitempty"`
	// CharacterImageCounts is an optional replace_character input: how many of
	// the attached images belong to each person being replaced, in left-to-right
	// order (e.g. [2,1]). Empty means every image is one character's sheet.
	CharacterImageCounts []int `json:"characterImageCounts,omitempty"`
	// KeepAudio is an optional replace_character input. Nil keeps the clip's
	// soundtrack wherever the model has the toggle; false drops it. A pointer
	// for the same reason CloneVoice is.
	KeepAudio *bool `json:"keepAudio,omitempty"`
	// PreviewText is an optional generate_voice input: the line the designed
	// voice's preview clip speaks (MiniMax voice-design requires one). Empty
	// applies the tool's default preview line. Planner-only, like Voice — see
	// generateVoiceParamSchema.
	PreviewText string `json:"previewText,omitempty"`
	// ArtifactID is an optional input naming a specific artifact in the
	// conversation: for convert_subtitles (and burn_subtitles) the transcript
	// artifact to read (e.g. "trc_ab12cd34") — omit to use the newest
	// .vtt/.srt artifact, or the subtitle file an earlier call in this same
	// turn produced; for compare_documents the BEFORE document. The planner
	// may pass the composer's @-mention form ("@md_1a2b3c4d5"); each tool
	// resolves it as an exact id or a unique prefix. Planner-only — declared
	// in harnessToolPlanSchema and validated per-tool.
	ArtifactID string `json:"artifactId,omitempty"`
	// CompareArtifactID is compare_documents' AFTER document, in the same
	// forms as ArtifactID. Omit (with ArtifactID) to compare the two
	// documents the turn attaches or @-mentions, in the order given.
	CompareArtifactID string `json:"compareArtifactId,omitempty"`
	// Scale is an optional upscale_image input naming the upscale factor
	// ("2x" or "4x"). Omit for the default 2x. See imageUpscaleParamSchema.
	Scale string `json:"scale,omitempty"`
	// Task and Language are optional transcribe_audio inputs. Task selects
	// "transcribe" (default) or "translate"; Language is an optional hint
	// (empty lets the model auto-detect). Timestamps requests a time-stamped
	// transcript — "words" or "segments" (empty returns plain text). Subtitle
	// is the intent-shaped form of the same ask: true whenever the user wants
	// a subtitle/caption file (vtt, srt, captions), folding to segment
	// timestamps when Timestamps is empty so the .vtt artifact rides the
	// reply. See transcribeAudioParamSchema.
	Task       string `json:"task,omitempty"`
	Language   string `json:"language,omitempty"`
	Timestamps string `json:"timestamps,omitempty"`
	Subtitle   bool   `json:"subtitle,omitempty"`
	// At is the optional screenshot_video input naming the timestamp(s) of the
	// frame(s) to capture — one timestamp ("42") or a comma-separated list
	// ("0,9.08,18.17"), each in seconds or clock ("00:01:30") form. Count is
	// screenshot_video's batch form: when At is empty, capture Count frames at
	// equal intervals across the whole clip (the tool reads the duration
	// itself). At wins when both are set. Start and End
	// are the optional split_video segment bounds in the same timestamp
	// formats; an omitted Start means the beginning of the clip, an omitted
	// End means through the end. Mode is the per-tool strategy selector:
	// split_video takes "fast" (stream copy) or "accurate" (re-encode, the
	// default), join_videos takes "auto" (probe and copy when inputs match,
	// the default), "copy", or "reencode", and compose_images takes
	// "watermark" (the default) or "collage". Columns is contact_sheet_video's
	// optional grid width — frames per row of the montage (rows derive from
	// the frame count); an omitted value picks a near-square grid.
	// Transition is join_videos' optional transition kind (a fade/dissolve/
	// wipe/slide between joined clips; "crossfade" aliases "fade") and
	// join_audios' ("crossfade", audio's one blend; "fade" aliases it); when
	// set, the join re-encodes through xfade/acrossfade and mode "copy" is
	// invalid. TransitionDuration is that transition's length in seconds
	// (omitted = 1s).
	// Planner-only, like the other media inputs — see local_ffmpeg.go and
	// local_images.go.
	At                 string  `json:"at,omitempty"`
	Count              int     `json:"count,omitempty"`
	Start              string  `json:"start,omitempty"`
	End                string  `json:"end,omitempty"`
	Mode               string  `json:"mode,omitempty"`
	Columns            int     `json:"columns,omitempty"`
	Transition         string  `json:"transition,omitempty"`
	TransitionDuration float64 `json:"transitionDuration,omitempty"`
	// Local image-tool inputs (convert_image, transform_image, compose_images,
	// adjust_image, optimize_image; see local_images.go) and the audio sibling
	// convert_audio (local_ffmpeg.go). Format names an output format; Quality
	// is a 1-100 encoding percentage (convert_audio maps it onto a bitrate
	// tier for mp3/m4a/ogg). AspectRatio
	// (reused from generate_image — here the center-crop shape, e.g. "4:5")
	// drives transform_image's crop; Width/Height/Rotate/Flip are
	// transform_image's geometry ops; Position and Opacity place and fade a
	// watermark (Scale, reused from upscale_image, sizes it — a percentage
	// here); Brightness/Contrast/Saturation/Grayscale/Sepia are adjust_image's
	// color controls; Speed is transform_video's playback multiplier (2 plays
	// twice as fast, 0.5 at half speed) and, on generate_speech, the synthesized
	// voice's speaking rate (same "higher is faster" multiplier semantics, the
	// model's own range clamps it — see generateSpeechParamSchema) — a float,
	// unlike the integer geometry
	// params. FadeIn/FadeOut are the single-clip fades, in output seconds:
	// transform_video's picture to/from black with the soundtrack to/from
	// silence, transform_audio's recording to/from silence; FadeTarget narrows
	// transform_video's to the picture ("video") or the sound ("audio") alone
	// (omitted = both). Planner-only, like At — declared in
	// harnessToolPlanSchema and validated per-tool.
	Format     string  `json:"format,omitempty"`
	Quality    int     `json:"quality,omitempty"`
	Width      int     `json:"width,omitempty"`
	Height     int     `json:"height,omitempty"`
	Rotate     int     `json:"rotate,omitempty"`
	Flip       string  `json:"flip,omitempty"`
	Speed      float64 `json:"speed,omitempty"`
	FadeIn     float64 `json:"fadeIn,omitempty"`
	FadeOut    float64 `json:"fadeOut,omitempty"`
	FadeTarget string  `json:"fadeTarget,omitempty"`
	Position   string  `json:"position,omitempty"`
	Opacity    int     `json:"opacity,omitempty"`
	Brightness int     `json:"brightness,omitempty"`
	Contrast   int     `json:"contrast,omitempty"`
	Saturation int     `json:"saturation,omitempty"`
	Grayscale  bool    `json:"grayscale,omitempty"`
	Sepia      bool    `json:"sepia,omitempty"`
	// Params carries a defined tool's OPEN parameters — the ones that are not
	// builtin call fields (see tool_define.go). On the wire and in persisted
	// history they ride the call object flat under their own keys like every
	// other parameter, which is what the custom MarshalJSON/UnmarshalJSON on
	// this type are for: the decoder collects the keys no field answers to
	// here, and the encoder flattens them back. json:"-" keeps the field
	// itself off the wire and out of the generated bindings.
	Params map[string]any `json:"-"`
}

type HarnessToolResult struct {
	Name    string   `json:"name"`
	Status  string   `json:"status"`
	Summary string   `json:"summary"`
	Result  any      `json:"result,omitempty"`
	Error   string   `json:"error,omitempty"`
	Notices []string `json:"notices,omitempty"`
	// Diagnostics records machine-facing resolution decisions that explain how
	// a SUCCESSFUL call's sources were mapped onto the model's inputs (e.g. a
	// multi-reference rebind). Unlike Notices they never render in the chat
	// reply: the json tag carries them into the tool-evidence messages, the
	// thinking panel's tool-results dump, and the persisted run — the models
	// and the audit trail, never the user.
	Diagnostics []string `json:"diagnostics,omitempty"`
	// Permission records how the permission gate resolved for this call. It is
	// telemetry only — json:"-" keeps it out of planner evidence (role:"tool"
	// messages) and generated bindings; toolActivities zips it onto the
	// persisted HarnessToolActivity fields instead.
	Permission *ToolPermissionDecision `json:"-"`
}

type finalResponseAttempt struct {
	Content      string
	Thinking     string
	Model        string
	Reason       string
	Tokens       int
	PromptTokens int
	CostMicros   int64
	Emitted      bool
}

func newHarnessEngine(config AppConfig, app ...*App) *HarnessEngine {
	engine := &HarnessEngine{config: config}
	if len(app) > 0 {
		engine.app = app[0]
	}
	return engine
}

// RunChatStream drives one full chat turn through the harness. turnStarted is
// true when the caller has already persisted the user turn (StreamChat does
// this before invoking the stream goroutine); false means RunChatStream must
// start the turn itself (the test helper path).
func (h *HarnessEngine) RunChatStream(ctx context.Context, requestID string, req ChatRequest, turnStarted bool) {
	if h.app == nil {
		return
	}
	if strings.TrimSpace(req.Model) == "" {
		defaultModel, defaultProvider := h.app.resolvedPrimaryModelAndProvider(h.config)
		req.Model = defaultModel
		if strings.TrimSpace(req.Provider) == "" {
			req.Provider = defaultProvider
		}
	}
	conversationID := strings.TrimSpace(req.ConversationID)
	if !turnStarted {
		var err error
		// The pre-started path (App.StreamChat) carries the user-turn video
		// URLs out through ChatStreamStart; this fallback start belongs to
		// callers with no live transcript to swap, so the URLs are dropped.
		conversationID, _, _, _, err = h.StartChatTurn(req)
		if err != nil {
			h.app.emitChatEvent(ChatStreamEvent{RequestID: requestID, Error: fmt.Sprintf("history start failed: %v", err), Done: true})
			return
		}
	}
	req.ConversationID = conversationID
	h.app.emitChatEvent(ChatStreamEvent{RequestID: requestID, ConversationID: conversationID})

	primaryModel := h.primaryModelForRequest(req)
	primaryProvider := resolvedProvider(req)
	harness := h.resolveHarnessTarget(primaryModel, primaryProvider)
	// Resolve the turn's media slots once, for the tool execution context and
	// the final response alike (a vision-capable primary model sees a
	// previously generated image when the user asks about it). resolveTurnMedia
	// puts explicit media — this turn's attachments plus @-mentioned assets —
	// first and gates the history fallback across kinds, so a stale artifact
	// of one kind cannot pair with "the image" and flip generate_video to
	// motion control.
	attachedImages, attachedVideos, attachedAudios := resolveTurnMedia(req, h.config.Storage)
	// Measured once, so triage and the planner read the same lengths in their
	// attachment notes that the executor will take.
	audioSeconds := measureAudioSlots(ctx, h.config, attachedAudios)
	// An @-mentioned saved revision — a comic book or a video composition —
	// resolves once here: no model can open the project file, so its outline
	// rides req to the triage, planner, and final-response prompts
	// (editor_reference.go). Nil — and free — when none is mentioned.
	req.editorReference = resolveEditorReference(h.config.Storage, conversationID, req)
	run := newHarnessRun(requestID, conversationID)
	// Stream every step transition to the UI: the live harness panel renders
	// these snapshots instead of fabricating in-flight state. The closure
	// copies the run by value at emit time — same goroutine as the mutators,
	// so the snapshot is always a consistent point-in-time state.
	run.onUpdate = func() {
		h.app.emitHarnessRunEvent(HarnessRunEvent{RequestID: requestID, ConversationID: conversationID, Run: run})
	}
	queued := run.appendStep("queued", 1, "", "", "turn accepted by harness")
	run.completeStep(queued, "completed", "", 0, "")

	// Airplane mode refuses the turn up front when either chat role would
	// have to leave the machine, before the harness-provider check below —
	// the same deterministic-failure posture: retrying cannot succeed until
	// the config changes, so burning triage on it would tell the user
	// nothing they could not have been told immediately.
	if err := airplaneChatProviderError(h.config, primaryProvider, req.BaseURL); err != nil {
		run.complete("failed", "airplane_mode_blocked")
		h.saveFailedAssistantTurn(conversationID, err.Error(), req.Model, primaryProvider, run)
		h.app.emitChatEvent(ChatStreamEvent{RequestID: requestID, Error: err.Error(), Done: true})
		return
	}
	if err := airplaneChatProviderError(h.config, harness.provider, req.BaseURL); err != nil {
		run.complete("failed", "airplane_mode_blocked")
		h.saveFailedAssistantTurn(conversationID, err.Error(), harness.model, harness.provider, run)
		h.app.emitChatEvent(ChatStreamEvent{RequestID: requestID, Error: err.Error(), Done: true})
		return
	}

	// A misconfigured harness provider fails every call for the same reason, so
	// report it now rather than degrading through triage and the planner first.
	if err := h.harnessProviderUnavailable(harness, req.BaseURL); err != nil {
		run.complete("failed", "harness_provider_unavailable")
		h.saveFailedAssistantTurn(conversationID, err.Error(), harness.model, harness.provider, run)
		h.app.emitChatEvent(ChatStreamEvent{RequestID: requestID, Error: err.Error(), Done: true})
		return
	}

	// Attached audio is a tool-consumable resource on any provider, exactly like
	// an attached image: the planner may run transcribe_audio (whichever
	// backend Models.TranscriptionProvider resolves to — fal.ai or the local
	// whisper CLI; see local_tools.go) to turn it into text evidence, or — on
	// OpenRouter — send it as chat input via an input_audio content part. There
	// is no provider guard here: Ollama's lack of a native audio input API only
	// matters if the planner chooses not to transcribe, in which case the
	// Ollama adapter simply drops the Audios field (it doesn't recognize it).

	skillIndex, skillIndexErr := loadSkillIndex(skillRootsFor(h.config.Tools.Filesystem.Root))
	var explicitSkill *SkillIndexEntry
	explicitReason := ""
	if skillIndexErr == nil {
		if entry, reason, ok := explicitSkillSelection(skillIndex, lastUserMessage(req.Messages).Content); ok {
			explicitSkill = &entry
			explicitReason = reason
		}
	}

	decision := HarnessTriageDecision{NeedsTools: true, ResponseMode: "text", Reason: "user explicitly referenced a skill"}
	if explicitSkill == nil {
		// triageChatTurn records its own "triage" steps — one per attempt,
		// including the correction retry — the way selectSkillForTurn does.
		// The resolved media slots ground the available-media note so routing
		// sees the same history fallback the tools will consume.
		decision, _, _ = h.triageChatTurn(ctx, req, harness, skillIndex, &run, turnMediaSlots{
			images:       attachedImages,
			videos:       attachedVideos,
			audios:       attachedAudios,
			audioSeconds: audioSeconds,
		})
	}
	run.Triage = &decision

	// A voice-change ask must reach the planner only when change_voice is in
	// the registry. Absent, the registry lacks the one tool the ask needs and
	// the force-tool fallback below would hand the planner the five generate
	// tools, so the turn would end in a designed voice or a transcript nobody
	// asked for; it is answered toolless instead, and VoiceChangeUnavailable
	// carries the note that names the remedy. The ask is recognized by the
	// tool name in triage's toolTask — the contract word its audio rule
	// teaches it to write whether or not the tool is listed — so both of
	// triage's needsTools spellings converge here.
	voiceChangeAsk := decision.ResponseMode == "audio" &&
		containsToolNameWord(decision.ToolTask, voiceChangerToolName)
	_, voiceChangeRegistered := h.toolRegistry().Get(voiceChangerToolName)
	voiceChangeUnavailable := voiceChangeAsk && !voiceChangeRegistered
	if voiceChangeUnavailable {
		decision.NeedsTools = false
	} else if voiceChangeAsk && !decision.NeedsTools {
		// The tool IS registered and triage named it: the registry is the
		// deterministic source (the force-tool rule below), so run the planner
		// — but keep triage's task, which already names the right tool.
		decision.NeedsTools = true
	}

	// Image mode requires tools (generate_image). Force it so the planner runs.
	if decision.ResponseMode == "image" && !decision.NeedsTools {
		decision.NeedsTools = true
		decision.ToolTask = "Generate the requested image using the generate_image tool."
	}
	// Video/audio generation has no text-only path either: the media can only
	// come from a generate_* tool call. When triage leaves tools off but the
	// registry carries the matching tool, that is a mis-read of the toolset, not
	// a capability gap (triage claimed "the specific tool for extending a video
	// clip is not available" while generate_video sat in the registry, and the
	// final model then narrated a 2-second extension that never ran). The
	// registry is the deterministic source, so force the planner on and let the
	// media actually get made. When the tool is genuinely absent the decision
	// stands and the MediaGenUnavailable note below carries the decline
	// instead.
	if !voiceChangeUnavailable && isGenerationMode(decision.ResponseMode) && decision.ResponseMode != "image" && !decision.NeedsTools &&
		generationToolAvailable(h.toolRegistry(), decision.ResponseMode) {
		decision.NeedsTools = true
		decision.ToolTask = generationForceToolTask(decision.ResponseMode)
	}

	var preparation HarnessPreparedTurn
	preparationThinking := ""
	if decision.NeedsTools {
		// Resolve native tool-calling support. Native tools are an enhancement:
		// any failure to confirm the capability falls back to the format-schema
		// planner path, so a wrong fallback costs latency, never correctness.
		useNativeTools := h.supportsNativeTools(ctx, req.BaseURL, harness)
		toolReq := req
		toolReq.Model = harness.model
		toolReq.Provider = harness.provider
		var err error
		preparation, err = h.prepareChatTurnLoop(ctx, requestID, conversationID, toolReq, harnessTurnContext{
			SkillIndex:      skillIndex,
			SkillIndexErr:   skillIndexErr,
			ExplicitSkill:   explicitSkill,
			ExplicitReason:  explicitReason,
			ToolTask:        decision.ToolTask,
			UserRequest:     lastUserMessage(req.Messages).Content,
			PrimaryModel:    primaryModel,
			PrimaryProvider: primaryProvider,
			ResponseMode:    decision.ResponseMode,
			UseNativeTools:  useNativeTools,
			TriageFailed:    decision.Error != "",
			Harness:         harness,
			AttachedImages:  attachedImages,
			AttachedAudios:  attachedAudios,
			AudioSeconds:    audioSeconds,
			VoiceReference:  firstAttachedAudio(attachedAudios),
			AttachedVideos:  attachedVideos,
		}, &run)
		if err != nil {
			run.complete("failed", "harness_prepare_error")
			h.saveFailedAssistantTurn(conversationID, err.Error(), harness.model, harness.provider, run)
			h.app.emitChatEvent(ChatStreamEvent{RequestID: requestID, Error: err.Error(), Done: true})
			return
		}
		preparationThinking = formatHarnessPreparationThinking(preparation)
		if preparationThinking != "" {
			h.app.emitChatEvent(ChatStreamEvent{
				RequestID:      requestID,
				Thinking:       preparationThinking,
				ConversationID: conversationID,
			})
		}
	}
	// A triage-flagged local media edit with no ffmpeg CLI configured can
	// never be served by the LOCAL tools; the flag routes the install guidance
	// into the final model's messages (and a deterministic fallback onto the
	// reply). The flag stands down when the turn's tools actually delivered a
	// video: the fal video-to-video tools (reframe_video, restyle_video,
	// upscale_video) run without ffmpeg, and "local video editing isn't
	// available" is factually wrong beside a freshly delivered clip — the
	// same stand-down mediaEditFallbackNotice applies when the reply already
	// named ffmpeg. A half-served turn (a local edit failed, a fal transform
	// succeeded) loses the blockquote but keeps the failure in tool evidence,
	// where the final model already sees it.
	preparation.LocalMediaEditUnavailable = decision.MediaEdit && !ffmpegToolsConfigured(h.config) && !turnDeliveredVideo(preparation.ToolResults)
	// Same first-run UX for image edits: the note names whichever backend is
	// missing (ImageMagick for watermark/collage/adjust/optimize — and every
	// image tool on non-macOS platforms, where it also serves the basic
	// edits).
	if decision.ImageEdit {
		preparation.LocalImageEditNote = imageEditUnavailableNote(basicImageToolsConfigured(h.config), imageMagickToolsConfigured(h.config))
	}
	// A generation-mode turn that triage could not tool (needsTools false) and
	// for which the registry carries no matching generate_* tool can never
	// produce media this turn. Route a decline note to the final model so it
	// doesn't fabricate a confirmation. Image mode never reaches here — it is
	// force-tooled just above, so it falls through the planner-exhausted path
	// instead; in practice this guards video and audio.
	preparation.MediaGenMode = decision.ResponseMode
	preparation.VoiceChangeUnavailable = voiceChangeUnavailable
	// The voice-change decline owns its turn: the generic audio gap would name
	// a sound model or another provider's key, neither of which is the remedy.
	preparation.MediaGenUnavailable = !voiceChangeUnavailable && isGenerationMode(decision.ResponseMode) &&
		!decision.NeedsTools &&
		!generationToolAvailable(h.toolRegistry(), decision.ResponseMode)

	// Resolve the response model: when the primary model is an image generation
	// model, it cannot produce text or analyze images, so fall back to the
	// harness model for the final response.
	responseModel := h.responseModelFor(decision.ResponseMode, primaryModel, harness)
	responseProvider := h.responseProviderFor(decision.ResponseMode, primaryProvider, primaryProvider, harness)
	// responseMode "document": the primary model authors the requested
	// document in a dedicated side call before the final response streams
	// (document_authoring.go). Pure document asks route here with needsTools
	// false — no tools, keys, or CLI are involved — so preparation stays
	// empty and the branch is the whole turn's work; a misrouted
	// document+needsTools turn keeps the planner (no forced override: the
	// tools the model asked for are real work that must not be dropped, and
	// the authoring pass simply doesn't fire). A failed pass degrades the
	// turn to a normal text response; the empty-response notices below name
	// the delivered artifact when the pass succeeded but the reply didn't.
	var authoredDocument *authoredChatDocument
	if decision.ResponseMode == "document" && !decision.NeedsTools {
		authoredDocument = h.authorChatDocument(ctx, req, responseModel, responseProvider, decision.ToolTask, &run)
		if authoredDocument != nil {
			preparation.DocumentAuthored = authoredDocument
		}
	}
	// Vision chat forwards every attached image so users can reference several
	// at once (e.g. "compare @a.png and @b.png"). Some chat models reject more
	// than one image; those surface a provider error on multi-image turns rather
	// than silently dropping the extras. This mirrors the tool path, which
	// already passes the full slice to generate_image (tools_registry.go).
	attachedImagesForVision := attachedImages
	// A generation-mode turn (image/video/audio) that exhausted the planner
	// without ever emitting a valid tool call produces no media. A chat model
	// cannot stand in for the missing artifact, and a weak one may hallucinate
	// executable-looking content (e.g. a dalle.text2im JSON stub); bypass the
	// final model and emit a deterministic harness-voiced notice instead. This
	// only fires when no tool ran at all — once media exists, the normal
	// caption path takes over. The reason propagates via result.Reason onto the
	// saved turn and evaluation step (run.Loop.StopReason is set to "final"
	// downstream, like every completed turn).
	var result finalResponseAttempt
	var err error
	if isGenerationMode(decision.ResponseMode) && len(preparation.ToolResults) == 0 && len(preparation.PlanValidationErrors) > 0 {
		result = finalResponseAttempt{
			Content: generationPlanningExhaustedNotice(decision.ResponseMode),
			Model:   responseModel,
			Reason:  "generation_planning_exhausted",
		}
	} else {
		responseReq, responseTruncated := h.preparedResponseRequest(ctx, req, responseModel, responseProvider, preparation, attachedImagesForVision)
		result, err = h.runFinalResponseAttempt(ctx, requestID, conversationID, responseReq, &run, responseTruncated)
	}

	// Even if the text response stream failed, deliver any media the tool path
	// produced rather than silently dropping it. A chained pipeline's
	// intermediates are excluded: a later call consumed them, so only the
	// deliverable rides the reply (the .wav of an extract→convert chain, not
	// also the .m4a it came from). Evidence and activities keep every result.
	// The document authoring pass rides the same rule: the artifact is
	// persisted with the turn even when the reply stream died, and the
	// empty-response notices below say so.
	authoredDocuments := []chatTurnMarkdown(nil)
	if authoredDocument != nil {
		authoredDocuments = []chatTurnMarkdown{{data: []byte(authoredDocument.Body), extension: markdownFormatExtension(authoredDocument.Format)}}
	}
	attachableResults := preparation.mediaFeeds.attachableResults(preparation.ToolResults)
	images, imageReq := imagesFromToolResults(attachableResults)
	videos, videoReq := videosFromToolResults(attachableResults)
	audios, audioReq := audiosFromToolResults(attachableResults)
	transcripts, transcriptModel, transcriptTimestamps := transcriptsFromToolResults(preparation.ToolResults)
	// Consumed intermediates are never persisted as artifacts; remove their
	// temp files alongside the collected ones so a 100MB+ stepping stone
	// doesn't linger in the OS temp dir.
	defer cleanupConsumedMediaTempFiles(preparation.ToolResults, preparation.mediaFeeds)
	// Video/audio/transcript temp files are moved into the artifacts directory
	// at persist time; remove any that survive (e.g. a save error, or a media
	// combination the save switch doesn't extend) so they don't leak.
	defer cleanupVideoTempFiles(videos)
	defer cleanupAudioTempFiles(audios)
	defer cleanupTranscriptTempFiles(transcripts)
	if err != nil {
		if len(images) > 0 || len(videos) > 0 || len(audios) > 0 || len(authoredDocuments) > 0 {
			result = finalResponseAttempt{
				Content: harnessEmptyResponseNotice(preparation.ToolResults) + documentDeliveredNotice(authoredDocuments),
				Model:   responseModel,
				Reason:  "response_stream_failed_media_delivered",
			}
			run.complete("completed", "response_stream_failed_media_delivered")
		} else {
			run.complete("failed", result.Reason)
			h.saveFailedAssistantTurn(conversationID, err.Error(), responseModel, responseProvider, run)
			h.app.emitChatEvent(ChatStreamEvent{RequestID: requestID, Error: err.Error(), Done: true})
			return
		}
	}
	assistantThinking := preparationThinking + result.Thinking
	assistantContent := result.Content
	finalModel := result.Model
	finalReason := result.Reason
	finalTokens := result.Tokens
	finalContentEmitted := result.Emitted

	if strings.TrimSpace(assistantContent) == "" {
		assistantContent = harnessEmptyResponseNotice(preparation.ToolResults) + documentDeliveredNotice(authoredDocuments)
		finalContentEmitted = false
		if strings.TrimSpace(finalReason) == "" {
			finalReason = "empty_response_notice"
		}
	}
	// Deterministic tool caveats (e.g. a requested loop the model can't honor)
	// are appended verbatim so the user always sees them, regardless of whether
	// the model chose to mention them in its prose. The ffmpeg fallback rides
	// the same channel: appended only when the model's own answer didn't
	// already tell the user about ffmpeg, so the remedy is always visible
	// without duplicating itself. Error remediations (a billing lock's top-up
	// URL, a rejected key) ride it too — the model saw the raw error as
	// evidence and may still paraphrase the remedy away.
	toolNotices := collectToolNotices(preparation.ToolResults)
	if ffmpegNotice := mediaEditFallbackNotice(preparation.LocalMediaEditUnavailable, assistantContent); ffmpegNotice != "" {
		if toolNotices != "" {
			toolNotices += "\n" + ffmpegNotice
		} else {
			toolNotices = ffmpegNotice
		}
	}
	if imageNotice := imageEditFallbackNotice(preparation.LocalImageEditNote != "", assistantContent); imageNotice != "" {
		if toolNotices != "" {
			toolNotices += "\n" + imageNotice
		} else {
			toolNotices = imageNotice
		}
	}
	if genNotice := mediaGenFallbackNotice(preparation.MediaGenUnavailable, preparation.MediaGenMode, assistantContent, airplaneModeActive(h.config), resolveSpeechProvider(h.config), resolveAudioProvider(h.config)); genNotice != "" {
		if toolNotices != "" {
			toolNotices += "\n" + genNotice
		} else {
			toolNotices = genNotice
		}
	}
	if voiceNotice := voiceChangeFallbackNotice(preparation.VoiceChangeUnavailable, airplaneModeActive(h.config), assistantContent); voiceNotice != "" {
		if toolNotices != "" {
			toolNotices += "\n" + voiceNotice
		} else {
			toolNotices = voiceNotice
		}
	}
	if remediationNotice := toolErrorRemediationNotice(preparation.ToolResults, assistantContent); remediationNotice != "" {
		if toolNotices != "" {
			toolNotices += "\n" + remediationNotice
		} else {
			toolNotices = remediationNotice
		}
	}
	if toolNotices != "" {
		if strings.TrimSpace(assistantContent) != "" {
			assistantContent += "\n\n" + toolNotices
		} else {
			assistantContent = toolNotices
		}
	}
	if strings.TrimSpace(finalModel) == "" {
		finalModel = responseModel
	}
	h.evaluateChatRun(&run, assistantContent, finalReason)
	// The run is serialized into the saved turn, so the saved step is marked
	// completed optimistically and flipped to failed if the write errors.
	// No token count here: the streaming step already carries the model-call
	// usage and the turn total lives in providerResponse.tokens — repeating
	// it here would double-count in per-model usage aggregation.
	saved := run.appendStep("saved", 1, "", "", "assistant turn and harness run stored in history")
	run.completeStep(saved, "completed", finalReason, 0, "")
	run.complete("completed", "final")
	var saveErr error
	var mediaURLs chatTurnMediaURLs
	// One appender writes every media kind the turn produced into a single
	// turn. Combinations beyond videos+images only became reachable with the
	// local ffmpeg tools (a screenshot plus an extracted audio track, say);
	// before that, the save switch persisted exactly one kind per turn.
	if len(videos) > 0 || len(audios) > 0 || len(images) > 0 || len(transcripts) > 0 || len(authoredDocuments) > 0 {
		mediaURLs, saveErr = appendChatAssistantTurnWithTurnMedia(h.config, conversationID, assistantContent, assistantThinking, finalModel, responseProvider, finalReason, chatTurnMedia{
			images:               images,
			imageReq:             imageReq,
			videos:               videos,
			videoReq:             videoReq,
			audios:               audios,
			audioReq:             audioReq,
			transcripts:          transcripts,
			transcriptModel:      transcriptModel,
			transcriptTimestamps: transcriptTimestamps,
			markdowns:            authoredDocuments,
		}, run)
	} else {
		saveErr = h.SaveAssistantTurn(conversationID, assistantContent, assistantThinking, finalModel, responseProvider, finalReason, finalTokens, run)
	}
	if saveErr != nil {
		run.completeStep(saved, "failed", finalReason, finalTokens, saveErr.Error())
		run.complete("failed", "history_save_error")
		h.app.emitChatEvent(ChatStreamEvent{RequestID: requestID, Error: fmt.Sprintf("history save failed: %v", saveErr), Done: true})
		return
	}
	videoURLs := mediaURLs.videos
	audioURLs := mediaURLs.audios
	transcriptURLs := mediaURLs.transcripts
	terminalContent := assistantContent
	if finalContentEmitted {
		// The model's streamed prose already reached the UI; only the appended
		// notice block (if any) still needs to be delivered live.
		terminalContent = ""
		if toolNotices != "" {
			terminalContent = "\n\n" + toolNotices
		}
	}
	h.app.emitChatEvent(ChatStreamEvent{
		RequestID:      requestID,
		Content:        terminalContent,
		Images:         images,
		Videos:         videoURLs,
		Audios:         audioURLs,
		Transcripts:    transcriptURLs,
		Markdowns:      mediaURLs.markdowns,
		Done:           true,
		Model:          finalModel,
		Reason:         finalReason,
		Tokens:         finalTokens,
		ConversationID: conversationID,
	})
}

// documentDeliveredNotice is the deterministic line appended to an
// empty/failed-response notice when the authoring pass produced a document
// the save path will still deliver: the artifact exists below the reply even
// though the prose never streamed.
func documentDeliveredNotice(docs []chatTurnMarkdown) string {
	if len(docs) == 0 {
		return ""
	}
	return "\n\nThe document authored this turn was saved into the conversation and is delivered below the reply."
}

// collectToolNotices gathers deterministic, user-facing caveats across all tool
// results, formatted as blockquote lines for appending to the chat reply.
func collectToolNotices(results []HarnessToolResult) string {
	var lines []string
	for _, r := range results {
		for _, n := range r.Notices {
			if s := strings.TrimSpace(n); s != "" {
				lines = append(lines, "> ⚠️ "+s)
			}
		}
	}
	return strings.Join(lines, "\n")
}

// toolErrorRemediationRule pairs a matcher over a failed tool result's error
// text (already lowercased) with the deterministic remedy to surface. coveredBy
// lists substrings that mean the model's own answer already relayed the remedy,
// so the appended notice doesn't duplicate the prose.
type toolErrorRemediationRule struct {
	match     func(errLower string) bool
	notice    string
	coveredBy []string
}

// toolErrorRemediationRules maps provider error shapes onto their remedy. The
// billing rule matches fal's verbatim lock phrase ("Exhausted balance. Top up
// your balance at fal.ai/dashboard/billing") rather than the HTTP status, so a
// lock for any other reason keeps its raw error instead of a wrong remedy. The
// auth/key/rate-limit shapes are fal_client.go's own error prefixes.
var toolErrorRemediationRules = []toolErrorRemediationRule{
	{
		match: func(errLower string) bool {
			return strings.Contains(errLower, "fal") && strings.Contains(errLower, "exhausted balance")
		},
		notice:    "fal.ai declined the request — the account balance is exhausted. Top up at fal.ai/dashboard/billing, then try again.",
		coveredBy: []string{"fal.ai/dashboard/billing", "balance"},
	},
	{
		match:     func(errLower string) bool { return strings.Contains(errLower, "fal authentication failed") },
		notice:    "fal.ai rejected the API key — re-enter it in Settings → Providers.",
		coveredBy: []string{"api key"},
	},
	{
		match:     func(errLower string) bool { return strings.Contains(errLower, "fal api key is not configured") },
		notice:    "No fal.ai API key is configured — add one in Settings → Providers to use cloud generation.",
		coveredBy: []string{"api key"},
	},
	{
		match:     func(errLower string) bool { return strings.Contains(errLower, "fal rate limited") },
		notice:    "fal.ai is rate-limiting this account — wait a moment and try again.",
		coveredBy: []string{"rate limit"},
	},
	// The Replicate rules mirror the fal shapes onto the replicate client's
	// own error prefixes (replicate_client.go do()), including the prepaid
	// credit lock (402) fal expresses as "exhausted balance".
	{
		match:     func(errLower string) bool { return strings.Contains(errLower, "replicate api key is not configured") },
		notice:    "No Replicate API token is configured — add one in Settings → Providers to use the Replicate backend.",
		coveredBy: []string{"api token", "api key"},
	},
	{
		match:     func(errLower string) bool { return strings.Contains(errLower, "replicate authentication failed") },
		notice:    "Replicate rejected the API token — re-enter it in Settings → Providers.",
		coveredBy: []string{"api token", "api key"},
	},
	{
		match:     func(errLower string) bool { return strings.Contains(errLower, "replicate credit exhausted") },
		notice:    "Replicate declined the request — the account is out of prepaid credit. Top up at replicate.com/account/billing, then try again.",
		coveredBy: []string{"replicate.com/account/billing", "credit"},
	},
	{
		match:     func(errLower string) bool { return strings.Contains(errLower, "replicate rate limited") },
		notice:    "Replicate is rate-limiting this account — wait a moment and try again.",
		coveredBy: []string{"rate limit"},
	},
}

// toolErrorRemediationNotice extracts actionable remedies from failed tool
// errors and formats them as blockquote lines. The final model already sees the
// raw error as evidence, but it may paraphrase the remedy into something vague
// — one recorded reply turned fal's "Exhausted balance. Top up your balance at
// fal.ai/dashboard/billing" into "account limitations" — so the remedy is also
// appended verbatim. A remedy the model's answer already carries is skipped,
// and repeated identical failures yield one line.
func toolErrorRemediationNotice(results []HarnessToolResult, assistantContent string) string {
	answer := strings.ToLower(assistantContent)
	emitted := map[string]bool{}
	var lines []string
	for _, r := range results {
		if r.Status != "failed" {
			continue
		}
		errLower := strings.ToLower(r.Error)
		for _, rule := range toolErrorRemediationRules {
			if !rule.match(errLower) || emitted[rule.notice] {
				continue
			}
			emitted[rule.notice] = true
			if anySubstring(answer, rule.coveredBy...) {
				continue
			}
			lines = append(lines, "> ⚠️ "+rule.notice)
		}
	}
	return strings.Join(lines, "\n")
}

func anySubstring(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// cleanupVideoTempFiles removes any generated-video temp files that still exist.
// After a successful persist the files have been moved (renamed) away, so this
// is a no-op then; it only matters when the turn errored before persistence.
func cleanupVideoTempFiles(videos []ToolVideoFile) {
	for _, video := range videos {
		if path := strings.TrimSpace(video.TempPath); path != "" {
			os.Remove(path)
		}
	}
}

// turnDeliveredVideo reports whether any of the turn's tool results completed
// with a video payload — generate_video, extend via generate_video, or the fal
// video-to-video transforms (upscale_video, reframe_video, restyle_video).
// The ffmpeg-unavailable edit note and its deterministic blockquote stand down
// on such turns: those fal tools need no ffmpeg, so a delivered clip disproves
// "no tool can perform it" regardless of which tool the user's words described.
func turnDeliveredVideo(results []HarnessToolResult) bool {
	for _, result := range results {
		if result.Status != "completed" {
			continue
		}
		if typed, ok := result.Result.(ToolVideoResult); ok && typed.Count > 0 {
			return true
		}
	}
	return false
}

func cleanupAudioTempFiles(audios []ToolAudioFile) {
	for _, audio := range audios {
		if path := strings.TrimSpace(audio.TempPath); path != "" {
			os.Remove(path)
		}
	}
}

// cleanupTranscriptTempFiles removes timestamped-transcript temp files that
// still exist — a no-op after a successful persist moved them into artifacts.
func cleanupTranscriptTempFiles(transcripts []ToolTranscriptFile) {
	for _, transcript := range transcripts {
		if path := strings.TrimSpace(transcript.TempPath); path != "" {
			os.Remove(path)
		}
	}
}

// cleanupConsumedMediaTempFiles removes the audio/video temp files of calls
// whose output a later call consumed. Those intermediates never reach the
// attachment collection, so the regular persist-or-cleanup lifecycle never
// touches them — without this, a chained extract→convert turn would leave the
// 100MB+ intermediate .m4a in the OS temp dir. Best-effort, nil-safe.
func cleanupConsumedMediaTempFiles(results []HarnessToolResult, feeds *mediaFeedLog) {
	if feeds == nil {
		return
	}
	for index, result := range results {
		if !feeds.isConsumed(index) {
			continue
		}
		switch typed := result.Result.(type) {
		case ToolAudioResult:
			for _, audio := range typed.Audios {
				if path := strings.TrimSpace(audio.TempPath); path != "" {
					os.Remove(path)
				}
			}
		case ToolVideoResult:
			for _, video := range typed.Videos {
				if path := strings.TrimSpace(video.TempPath); path != "" {
					os.Remove(path)
				}
			}
		}
	}
}

// imagesFromToolResults collects images generated by generate_image tool calls
// this turn, plus the request metadata used to store them as artifacts.
func imagesFromToolResults(results []HarnessToolResult) ([]string, ImageGenerateRequest) {
	var images []string
	var imageReq ImageGenerateRequest
	for _, result := range results {
		typed, ok := result.Result.(ToolImageResult)
		if !ok || result.Status != "completed" {
			continue
		}
		if imageReq.Model == "" {
			imageReq = ImageGenerateRequest{Model: typed.Model, Prompt: typed.Prompt}
		}
		images = append(images, typed.Images...)
	}
	return dedupeStrings(images), imageReq
}

// videosFromToolResults collects videos generated by generate_video tool calls
// this turn, plus the request metadata used to store them as artifacts. Each
// entry references a temp file on disk (not bytes), which the persistence step
// moves into the conversation's artifacts directory.
func videosFromToolResults(results []HarnessToolResult) ([]ToolVideoFile, VideoGenerateRequest) {
	var videos []ToolVideoFile
	var videoReq VideoGenerateRequest
	for _, result := range results {
		typed, ok := result.Result.(ToolVideoResult)
		if !ok || result.Status != "completed" {
			continue
		}
		if videoReq.Model == "" {
			videoReq = VideoGenerateRequest{Model: typed.Model, Prompt: typed.Prompt}
		}
		videos = append(videos, typed.Videos...)
	}
	return videos, videoReq
}

// audiosFromToolResults collects audio produced by generate_speech/generate_sound
// tool calls this turn, plus the request metadata used to store them as artifacts.
func audiosFromToolResults(results []HarnessToolResult) ([]ToolAudioFile, AudioGenerateRequest) {
	var audios []ToolAudioFile
	var audioReq AudioGenerateRequest
	for _, result := range results {
		typed, ok := result.Result.(ToolAudioResult)
		if !ok || result.Status != "completed" {
			continue
		}
		if audioReq.Model == "" {
			audioReq = AudioGenerateRequest{Model: typed.Model, Prompt: typed.Prompt}
		}
		audios = append(audios, typed.Audios...)
	}
	return audios, audioReq
}

// transcriptsFromToolResults collects the timestamped-transcript artifacts
// produced by transcribe_audio tool calls this turn — and the converted
// subtitle files convert_subtitles staged — plus the metadata used to record
// them on the saved turn. The temp files hold the FULL transcript — evidence
// only carries a preview (see transcribeAudioOutput). Only transcribe results
// set the transcription metadata; a conversion contributes files alone.
func transcriptsFromToolResults(results []HarnessToolResult) ([]ToolTranscriptFile, string, string) {
	var transcripts []ToolTranscriptFile
	transcriptModel := ""
	timestamps := ""
	for _, result := range results {
		typed, ok := result.Result.(ToolTranscribeResult)
		if ok && result.Status == "completed" {
			if transcriptModel == "" {
				transcriptModel = typed.Model
				timestamps = typed.Timestamps
			}
			transcripts = append(transcripts, typed.Transcripts...)
			continue
		}
		converted, ok := result.Result.(ToolConvertSubtitlesResult)
		if ok && result.Status == "completed" {
			transcripts = append(transcripts, converted.Transcripts...)
		}
	}
	return transcripts, transcriptModel, timestamps
}

// transcriptFilesFromResults extracts just the subtitle-bearing temp files
// completed transcribe/convert calls produced — the in-turn forward-feed the
// per-batch seeding and the round fold both read. transcriptsFromToolResults
// is the persistence-facing collector; this is its file-only view.
func transcriptFilesFromResults(results []HarnessToolResult) []ToolTranscriptFile {
	files, _, _ := transcriptsFromToolResults(results)
	return files
}

// latestUserImages returns all non-empty images attached to the most recent
// user message (base64 data URLs), or nil if the current turn has none. They
// are the source frames generate_video consumes for image-to-video or multi-
// image reference-to-video. The walk is newest-first at the message level and
// in-order within the message, preserving the user's attach order.
//
// Entries are normalized to data URLs via normalizeAttachedImage: the
// frontend sends the current turn's images as bare base64 (Ollama's wire
// shape), but the AttachedImages consumers — the local CLI tools'
// decodeMediaDataURL, fal's data-URL upload paths — need the data: header,
// and the header's media type decides the staged file's extension (a HEIF
// attachment must stage as .heic so sips trusts the container).
func latestUserImages(messages []ChatMessage) []string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != "user" {
			continue
		}
		var out []string
		for _, image := range messages[i].Images {
			if normalized := normalizeAttachedImage(image); normalized != "" {
				out = append(out, normalized)
			}
		}
		return out
	}
	return nil
}

// normalizeAttachedImage coerces one ChatMessage.Images entry into the data
// URL form AttachedImages consumers require: a data: URL passes through
// unchanged, bare base64 is wrapped with its sniffed media type, and anything
// else (a display-only /atelier-artifact path, garbage) is dropped so it
// cannot fail a tool's staging step. This is the mirror of the provider
// adapters' tolerance (normalizeOllamaImage strips the wrapper again,
// openRouterImageURL accepts either form) — normalization happens at the
// attachment-slot seam, never by mutating the request's messages.
func normalizeAttachedImage(image string) string {
	image = strings.TrimSpace(image)
	if image == "" {
		return ""
	}
	if strings.HasPrefix(image, "data:") {
		return image
	}
	data, err := base64.StdEncoding.DecodeString(image)
	if err != nil {
		return ""
	}
	extension := imageExtensionForBytes(data)
	if extension == "" {
		return ""
	}
	return "data:" + mediaTypeForExtension(extension) + ";base64," + image
}

// latestUserAudioURLs returns the audio attachments on the most recent user
// message (data URLs, in attachment order), or nil if the current turn has
// none. It is the audio sibling of latestUserVideoURLs; the single-clip
// consumers (transcribe_audio, lip sync, the voice-cloning reference) take the
// first element via firstAttachedAudio.
func latestUserAudioURLs(messages []ChatMessage) []string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != "user" {
			continue
		}
		var out []string
		for _, audio := range messages[i].Audios {
			if trimmed := strings.TrimSpace(audio); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out
	}
	return nil
}

// latestUserVideoURLs returns the video attachments on the most recent user
// message (data URLs, in attachment order), or nil if the current turn has
// none. Reference-mode generate_video sends every attached video, not just the
// first; the single-clip consumers (extend, motion control, lip sync) take the
// first element.
func latestUserVideoURLs(messages []ChatMessage) []string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != "user" {
			continue
		}
		var out []string
		for _, video := range messages[i].Videos {
			if trimmed := strings.TrimSpace(video); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out
	}
	return nil
}

// latestAttachedImagesForTurn returns the images attached to the current turn
// if any are present (base64 data URLs), else falls back to a single-element
// slice with the most recent image in conversation history, whether user-
// attached or model-generated. The fallback lets image-dependent tools
// (upscale_image, image-to-image, image-to-video) operate across turns without
// forcing the user to re-attach on every message — "the image" is expected to
// persist across a conversation, including an image the model just produced
// (e.g. generate an image, then "make a video of it" in the next turn). The
// history fallback returns at most one image: multi-image state across turns
// isn't meaningful (history artifacts are single images), and image-dependent
// tools that aren't multi-image-aware (upscale, image-to-image edit) still get
// their one source frame. The walk is newest-first and role-agnostic, so a
// later-generated image correctly shadows an earlier user-attached one. Returns
// nil if there is no current attachment and no image in history (e.g. turn 1 of
// a brand-new conversation, or a conversation with no images). Errors reading
// history are swallowed: a stale history file must not break the current turn —
// the caller falls back to the empty-AttachedImages path and the tool surfaces
// its usual "attach an image" error.
func latestAttachedImagesForTurn(req ChatRequest, storage ConfigStorage) []string {
	if images := latestUserImages(req.Messages); len(images) > 0 {
		return images
	}
	if strings.TrimSpace(req.ConversationID) == "" {
		return nil
	}
	detail, err := getConversation(storage, req.ConversationID)
	if err != nil {
		return nil
	}
	// Walk backwards to find the most recent turn (any role) with an image
	// content entry. Both user-attached and model-generated images land as
	// image artifacts, so no role filter is applied.
	for i := len(detail.Turns) - 1; i >= 0; i-- {
		turn := detail.Turns[i]
		for _, content := range turn.Content {
			if content.Type != "image" || strings.TrimSpace(content.Path) == "" {
				continue
			}
			dataURL, err := readArtifactAsDataURL(storage, req.ConversationID, content)
			if err != nil {
				return nil // don't try older images — one read failure is enough to bail
			}
			return []string{dataURL}
		}
	}
	return nil
}

// latestAttachedAudiosForTurn is the audio sibling of
// latestAttachedImagesForTurn: it returns the current turn's audio attachments
// (data URLs, in attachment order) if any are present, else falls back to a
// single-element slice with the most recent audio in conversation history,
// whether user-attached or model-generated (e.g. TTS output). The fallback lets
// transcribe_audio operate across turns without forcing the user to re-attach
// on every message. Like the video side it returns at most one clip from
// history, since only the current turn's attachments are meaningfully plural.
// History audio is persisted as artifacts on disk on both user and assistant
// turns; they're re-read and re-encoded as data URLs to match the shape
// AttachedAudios consumers (fal) expect. Errors are swallowed so a stale
// history file can't break the current turn — the caller falls back to the
// empty-AttachedAudios path and transcribe_audio surfaces its "attach an
// audio clip" error.
func latestAttachedAudiosForTurn(req ChatRequest, storage ConfigStorage) []string {
	if audios := latestUserAudioURLs(req.Messages); len(audios) > 0 {
		return audios
	}
	if strings.TrimSpace(req.ConversationID) == "" {
		return nil
	}
	detail, err := getConversation(storage, req.ConversationID)
	if err != nil {
		return nil
	}
	for i := len(detail.Turns) - 1; i >= 0; i-- {
		turn := detail.Turns[i]
		for _, content := range turn.Content {
			if content.Type != "audio" || strings.TrimSpace(content.Path) == "" {
				continue
			}
			dataURL, err := readAudioArtifactAsDataURL(storage, req.ConversationID, content)
			if err != nil {
				return nil
			}
			return []string{dataURL}
		}
	}
	return nil
}

// latestAttachedVideosForTurn is the video sibling of
// latestAttachedAudiosForTurn: it returns the current turn's video attachments
// (data URLs, in attachment order) if any are present, else falls back to the
// most recent single video in conversation history, whether user-attached or
// model-generated. The fallback lets video-dependent tools (Veo extend,
// video-to-video lip sync, reference mode) operate across turns without
// forcing the user to re-attach on every message; like the image side it
// returns at most one video from history, since multi-video state across turns
// isn't meaningful. History video is persisted as artifacts on disk on both
// user and assistant turns; they're re-read and re-encoded as data URLs to
// match the shape AttachedVideos consumers (fal) expect. Errors are swallowed
// so a stale history file can't break the current turn — the caller falls back
// to the empty-AttachedVideos path and the tool surfaces its "attach a video"
// error.
func latestAttachedVideosForTurn(req ChatRequest, storage ConfigStorage) []string {
	if videos := latestUserVideoURLs(req.Messages); len(videos) > 0 {
		return videos
	}
	if strings.TrimSpace(req.ConversationID) == "" {
		return nil
	}
	detail, err := getConversation(storage, req.ConversationID)
	if err != nil {
		return nil
	}
	for i := len(detail.Turns) - 1; i >= 0; i-- {
		turn := detail.Turns[i]
		for _, content := range turn.Content {
			if content.Type != "video" || strings.TrimSpace(content.Path) == "" {
				continue
			}
			dataURL, err := readVideoArtifactAsDataURL(storage, req.ConversationID, content)
			if err != nil {
				return nil
			}
			return []string{dataURL}
		}
	}
	return nil
}

// resolveTurnMedia decides the tool-facing media slots for one turn: explicit
// media first — this turn's attachments, then @-mentioned assets (direct
// attachments before mentions, in mention order) — with the history fallback
// gated across kinds. Two rules keep a stale artifact from changing the
// generate_video mode ("Animate the image" silently picked up a model-generated
// video from four turns earlier and routed to motion control instead of
// image-to-video):
//
//   - When neither an image nor a video is explicit, history backfills
//     exactly one of the two — the kind of the most recent image-or-video
//     artifact. A bare follow-up ("animate it", "extend the clip") refers to
//     the conversation's latest media, not one of every kind ever made.
//   - When one of the two is explicit, the other is never backfilled: the
//     image+video combination selects motion control, so it must be fully
//     user-provided (attached or mentioned), never half-assembled from an
//     uninvited old artifact.
//
// Audio sits outside the gate — it never flips the video mode — so it keeps
// the per-kind latest-wins fallback (transcribe_audio, lip-sync sources).
func resolveTurnMedia(req ChatRequest, storage ConfigStorage) (images, videos, audios []string) {
	referenced := referencedMedia{}
	if len(req.ReferencedAssetIDs) > 0 {
		// No fallback project here: by run time the user turn is persisted and
		// the conversation record carries its own ProjectID, which
		// resolveReferencedAssets reads from the loaded detail.
		referenced = resolveReferencedAssets(storage, req.ConversationID, "", req.ReferencedAssetIDs)
	}
	images = append(latestUserImages(req.Messages), referenced.images...)
	videos = append(latestUserVideoURLs(req.Messages), referenced.videos...)
	audios = append(latestUserAudioURLs(req.Messages), referenced.audios...)
	if len(images) == 0 && len(videos) == 0 {
		switch newestVisualMediaKind(req, storage) {
		case "image":
			images = latestAttachedImagesForTurn(req, storage)
		case "video":
			videos = latestAttachedVideosForTurn(req, storage)
		}
	}
	if len(audios) == 0 {
		audios = latestAttachedAudiosForTurn(req, storage)
	}
	return images, videos, audios
}

// newestVisualMediaKind reports the type of the conversation's most recent
// image-or-video artifact — the media a bare "it" / "the image" / "the clip"
// follow-up most plausibly refers to. Audio entries don't compete for the
// image/video mode slots, so they are skipped. Empty when the conversation
// has neither kind or history can't be read (the fallback then stays off,
// matching the per-kind walkers' swallow-errors behavior).
func newestVisualMediaKind(req ChatRequest, storage ConfigStorage) string {
	if strings.TrimSpace(req.ConversationID) == "" {
		return ""
	}
	detail, err := getConversation(storage, req.ConversationID)
	if err != nil {
		return ""
	}
	for i := len(detail.Turns) - 1; i >= 0; i-- {
		for _, content := range detail.Turns[i].Content {
			if content.Type == "image" && strings.TrimSpace(content.Path) != "" {
				return "image"
			}
			if content.Type == "video" && strings.TrimSpace(content.Path) != "" {
				return "video"
			}
		}
	}
	return ""
}

func (h *HarnessEngine) primaryModelForRequest(req ChatRequest) string {
	model := strings.TrimSpace(req.SelectedModel)
	if model == "" {
		model = strings.TrimSpace(req.Model)
	}
	return model
}

func triageDecisionLabel(decision HarnessTriageDecision) string {
	mode := decision.ResponseMode
	if mode == "" {
		mode = "text"
	}
	if decision.NeedsTools {
		return mode + "+tools"
	}
	return mode
}

// completeWithHarnessModel runs one harness call (triage, skill selection, or
// planning) against whichever provider the harness model lives on. All three go
// through the ChatProvider registry rather than reaching for an Ollama client
// directly, so the harness model is not pinned to a single backend.
func (h *HarnessEngine) completeWithHarnessModel(ctx context.Context, harness harnessTarget, req ChatRequest) (ChatCompletionResult, error) {
	provider, err := h.app.providerFor(harness.provider, req.BaseURL)
	if err != nil {
		return ChatCompletionResult{}, err
	}
	return provider.CompleteChat(ctx, req)
}

// harnessProviderUnavailable reports a harness provider that cannot be reached
// for a configuration reason — an OpenRouter harness with no API key, say.
//
// Such a failure is deterministic: it will never succeed on retry. The harness
// fail-safe rails (triage defers to the planner, an invalid plan feeds back a
// correction) exist for probabilistic model failures, and running a whole turn
// through them to arrive at a config error wastes the turn and tells the user
// nothing. Surface it once, up front, instead.
func (h *HarnessEngine) harnessProviderUnavailable(harness harnessTarget, baseURL string) error {
	if _, err := h.app.providerFor(harness.provider, baseURL); err != nil {
		return fmt.Errorf("harness model %q cannot run on %s: %w", harness.model, harness.provider, err)
	}
	return nil
}

// harnessTarget is where the harness model runs. Model and provider travel
// together so they cannot be resolved separately and drift — pairing one
// provider's model name with another provider's endpoint is a silent 404.
type harnessTarget struct {
	model    string
	provider string
}

// resolveHarnessTarget resolves the model and provider for the three harness
// calls (triage, skill selection, planning). An unset harness model falls back
// to the primary model on the primary provider, so a one-model setup still
// works — including a cloud-only one, which an Ollama-pinned fallback could not
// express.
func (h *HarnessEngine) resolveHarnessTarget(primaryModel, primaryProvider string) harnessTarget {
	fallback := harnessTarget{model: primaryModel, provider: primaryProvider}

	// mergeAppConfig normalizes this to "ollama", "openrouter", or
	// "openai-compatible", but resolve defensively: engines are also
	// constructed straight from test configs.
	if strings.TrimSpace(h.config.Models.HarnessProvider) == "openrouter" {
		if model := strings.TrimSpace(h.config.Providers.OpenRouter.Harness); model != "" {
			return harnessTarget{model: model, provider: "openrouter"}
		}
		return fallback
	}
	if strings.TrimSpace(h.config.Models.HarnessProvider) == "openai-compatible" {
		if model := strings.TrimSpace(h.config.Providers.OpenAICompatible.Harness); model != "" {
			return harnessTarget{model: model, provider: "openai-compatible"}
		}
		return fallback
	}
	if model := strings.TrimSpace(h.config.Providers.Ollama.Models.Harness); model != "" {
		return harnessTarget{model: model, provider: "ollama"}
	}
	return fallback
}

// supportsNativeTools reports whether the harness model advertises native
// function-calling. Any error or absent capability returns false, falling back
// to the format-schema planner path. Native tools are an enhancement, never a
// requirement.
//
// Capability detection is provider-specific: Ollama via /api/show's
// capabilities array, OpenRouter via supported_parameters containing "tools".
// A harness model on any other provider (the local OpenAI-compatible server
// plans via the format schema, translated to response_format by the wire
// adapter) reports false and plans via the format schema. Both lookups are
// single network calls, made once per turn.
func (h *HarnessEngine) supportsNativeTools(ctx context.Context, baseURL string, harness harnessTarget) bool {
	model := strings.TrimSpace(harness.model)
	if model == "" || h.app == nil {
		return false
	}
	switch harness.provider {
	case "ollama":
		show, err := h.app.ollamaClient(baseURL).ShowModel(ctx, model)
		if err != nil {
			return false
		}
		return hasToolsCapability(show.Capabilities)
	case "openrouter":
		// Native tool-calling is not wired through the OpenRouter client:
		// openRouterChatBody sends no "tools" and CompleteChat reads no
		// tool_calls. Claiming native support here would take the planner down a
		// path that sends neither tool specs nor a response_format schema, so the
		// model free-forms the call in content (a tools-capable Gemma emitted
		// `call:generate_video{…}`). Returning false routes OpenRouter through
		// the strict json_schema format path instead, which the client does
		// send and which OpenRouter honors (require_parameters pins routing to
		// an endpoint that supports it).
		return false
	default:
		return false
	}
}

// responseModelFor resolves which model should produce the final response,
// based on the triage response mode and the configured models.
//
// For responseMode "image": the image was already generated by the tool path,
// so the final response is just a text caption. An image generation model
// cannot produce text, so always use the harness model.
//
// For responseMode "text" and "vision": use the primary model, unless it is
// the configured image generation model (which can't do text or vision), in
// which case fall back to the harness model.
func (h *HarnessEngine) responseModelFor(mode, primaryModel string, harness harnessTarget) string {
	if h.respondsWithHarnessModel(mode, primaryModel) {
		return harness.model
	}
	return primaryModel
}

// responseProviderFor mirrors responseModelFor's fallback logic: whenever the
// final response falls back to the harness model (image captioning, or
// primaryModel being the configured Ollama image model), it must also fall back
// to the provider that model actually lives on.
//
// It takes the resolved harnessTarget rather than reading HarnessProvider from
// config: the two can differ. An unset harness model resolves to the primary
// model on the primary provider, and a raw config read would pair that model
// with the configured harness provider instead — a wrong-model 404.
func (h *HarnessEngine) responseProviderFor(mode, primaryModel, primaryProvider string, harness harnessTarget) string {
	if h.respondsWithHarnessModel(mode, primaryModel) {
		return harness.provider
	}
	return primaryProvider
}

// respondsWithHarnessModel reports whether the final response must fall back to
// the harness model. Image mode captions an already-generated image, and an
// image generation model can produce neither text nor vision. The comparison
// uses resolveDefaultImageModel so it tracks the configured image provider —
// the image model may live on Ollama, fal, or the local OpenAI-compatible
// server, not just Ollama.
func (h *HarnessEngine) respondsWithHarnessModel(mode, primaryModel string) bool {
	if mode == "image" {
		return true
	}
	imageModel := resolveDefaultImageModel(h.config)
	return imageModel != "" && primaryModel == imageModel
}

func (h *HarnessEngine) runFinalResponseAttempt(ctx context.Context, requestID, conversationID string, req ChatRequest, run *HarnessRun, truncatedMessages int) (finalResponseAttempt, error) {
	result := finalResponseAttempt{Model: req.Model}
	providerID := resolvedProvider(req)

	modelCall := run.appendStep("model_call", 1, providerID, req.Model, "provider stream opened")
	run.Steps[modelCall].Request = requestSnapshot(req, h.numCtx(), truncatedMessages)
	provider, err := h.app.providerFor(providerID, req.BaseURL)
	if err != nil {
		run.completeStep(modelCall, "failed", "", 0, err.Error())
		return result, err
	}
	events, err := provider.StreamChat(ctx, req)
	if err != nil {
		run.completeStep(modelCall, "failed", "", 0, err.Error())
		return result, err
	}
	run.completeStep(modelCall, "completed", "", 0, "")
	streaming := run.appendStep("streaming", 1, providerID, req.Model, "assistant response streamed to UI")
	streamOpened := time.Now()
	firstTokenRecorded := false

	var content strings.Builder
	var thinking strings.Builder
	for event := range events {
		if event.Err != nil {
			run.completeStep(streaming, "failed", result.Reason, result.Tokens, event.Err.Error())
			return result, event.Err
		}

		content.WriteString(event.ContentDelta)
		thinking.WriteString(event.Thinking)
		if event.Model != "" {
			result.Model = event.Model
		}
		if event.DoneReason != "" {
			result.Reason = event.DoneReason
		}
		tokens := 0
		if event.Usage != nil && event.Usage.CompletionTokens > 0 {
			result.Tokens = event.Usage.CompletionTokens
			tokens = event.Usage.CompletionTokens
		}
		if event.Usage != nil && event.Usage.PromptTokens > 0 {
			result.PromptTokens = event.Usage.PromptTokens
			run.Steps[streaming].PromptTokens = event.Usage.PromptTokens
		}
		// OpenRouter reports cost once, on the usage-carrying final chunk.
		if event.Usage != nil && event.Usage.CostMicros > 0 {
			result.CostMicros = event.Usage.CostMicros
			run.Steps[streaming].CostMicros = event.Usage.CostMicros
		}
		if !firstTokenRecorded && (event.ContentDelta != "" || event.Thinking != "") {
			firstTokenRecorded = true
			run.Steps[streaming].FirstTokenMS = time.Since(streamOpened).Milliseconds()
		}

		h.app.emitChatEvent(ChatStreamEvent{
			RequestID:      requestID,
			Content:        event.ContentDelta,
			Thinking:       event.Thinking,
			Model:          event.Model,
			Provider:       providerID,
			Reason:         event.DoneReason,
			Tokens:         tokens,
			ConversationID: conversationID,
		})
		if event.ContentDelta != "" || event.Thinking != "" {
			result.Emitted = true
		}

		if event.Done {
			result.Content = content.String()
			result.Thinking = thinking.String()
			run.completeStep(streaming, "completed", result.Reason, result.Tokens, "")
			return result, nil
		}
	}
	result.Reason = "stream_ended"
	result.Content = content.String()
	result.Thinking = thinking.String()
	run.completeStep(streaming, "completed", result.Reason, result.Tokens, "")
	return result, nil
}

// toolRegistry returns the tool registry for this engine's config, building it
// once and caching it. The registry is a pure function of config, which is
// immutable for the engine's lifetime, so the param-schema maps are not rebuilt
// on every planning round and tool-result activity lookup.
func (h *HarnessEngine) toolRegistry() HarnessToolRegistry {
	h.registryOnce.Do(func() {
		// context.Background() is correct here: the registry is built once per
		// engine (sync.Once), and the only network work is the disk-backed
		// schema cache lookup for video audio capability (warm = no network,
		// cold = one public OpenAPI fetch per model id). A real request context
		// isn't in scope at first access; a background ctx keeps a cancelled
		// request from poisoning the cached registry for the engine's lifetime.
		h.registry = defaultHarnessToolRegistry(context.Background(), h.config, h.app)
	})
	return h.registry
}

func ollamaNumCtx(config AppConfig) int {
	if config.Providers.Ollama.NumCtx > 0 {
		return config.Providers.Ollama.NumCtx
	}
	return defaultOllamaNumCtx
}

func (h *HarnessEngine) numCtx() int {
	return ollamaNumCtx(h.config)
}

// harnessCloudContextTokens is the context window a harness model on
// OpenRouter is budgeted against. A conservative floor for that catalog: any
// model there that can carry the harness prompts at all (the tool catalog
// alone runs past 13K tokens) has at least this much.
const harnessCloudContextTokens = 32768

// harnessContextTokens is the context window a harness call's conversation is
// budgeted against. num_ctx is the Ollama setting — it describes a local
// model's window — so budgeting an OpenRouter harness model against it
// truncated to a window the model does not have (a ~53K-character planner
// prompt against the 16,384 default left the history budget on its
// 2,048-character floor while the model sat on a million-token window). The
// openai-compatible provider keeps the num_ctx budget: it is usually a local
// server, and the setting is the user's own statement of that model's window.
func (h *HarnessEngine) harnessContextTokens(provider string) int {
	if strings.TrimSpace(provider) == "openrouter" {
		return harnessCloudContextTokens
	}
	return h.numCtx()
}

// withNumCtx returns a copy of options with num_ctx set unless the caller
// already chose one.
func withNumCtx(options map[string]any, numCtx int) map[string]any {
	merged := make(map[string]any, len(options)+1)
	for key, value := range options {
		merged[key] = value
	}
	if _, ok := merged["num_ctx"]; !ok {
		merged["num_ctx"] = numCtx
	}
	return merged
}

// historyBudgetChars is the character budget left for conversation messages
// after reserving room for the system prompt and the model's response.
func historyBudgetChars(numCtx int, system string, reserveTokens int) int {
	budget := numCtx*contextCharsPerToken - len(system) - reserveTokens*contextCharsPerToken
	if budget < minHistoryBudgetChars {
		budget = minHistoryBudgetChars
	}
	return budget
}

// requestSnapshot fingerprints one model request for the step ledger — the
// prefix-cache-sensitive prompt prefix (system prompt + first message), the
// tool schema the model saw, and rough sizes — without persisting raw
// prompts. Consecutive same-model steps that share PromptHash kept the
// Ollama prefix cache warm; a change between them invalidated it.
func requestSnapshot(req ChatRequest, numCtx, truncatedMessages int) *HarnessRequestSnapshot {
	snapshot := &HarnessRequestSnapshot{
		PromptChars:       len(req.System),
		NumCtx:            numCtx,
		TruncatedMessages: truncatedMessages,
	}
	for _, message := range req.Messages {
		snapshot.PromptChars += len(message.Content)
	}
	prefix := sha256.New()
	prefix.Write([]byte(req.System))
	prefix.Write([]byte{0x1f})
	if len(req.Messages) > 0 {
		prefix.Write([]byte(req.Messages[0].Role))
		prefix.Write([]byte{0x1f})
		prefix.Write([]byte(req.Messages[0].Content))
	}
	snapshot.PromptHash = fmt.Sprintf("%x", prefix.Sum(nil))[:12]
	switch {
	case len(req.Tools) > 0:
		snapshot.ToolMode = "native"
		snapshot.ToolsHash = hashRequestSchema(req.Tools)
	case req.Format != nil:
		snapshot.ToolMode = "format"
		snapshot.ToolsHash = hashRequestSchema(req.Format)
	}
	return snapshot
}

func hashRequestSchema(schema any) string {
	raw, err := json.Marshal(schema)
	if err != nil {
		return ""
	}
	digest := sha256.Sum256(raw)
	return fmt.Sprintf("%x", digest)[:12]
}

// truncateChatHistory drops the oldest messages until the rest fit the budget,
// marking the cut so the model knows earlier turns are missing. The newest
// message is always kept, even when it alone exceeds the budget — and so is
// the latest user message with everything after it (see
// truncateChatHistoryKeeping).
func truncateChatHistory(messages []ChatMessage, budgetChars int) []ChatMessage {
	return truncateChatHistoryKeeping(messages, budgetChars, lastUserMessageIndex(messages))
}

// truncateChatHistoryKeeping is truncateChatHistory with the request pinned:
// requestIndex is the user message the model is answering (or replanning), and
// the kept window never starts after it — the request and everything since it
// ride along even past the budget. Callers that append role:"user" notes or a
// planning round's messages pass the request's own index; the role alone
// cannot find it there.
//
// The planner's newest messages are its own plan echo and the tool results,
// so a budget too small for both cut the request first. With a ~53K-character
// catalog against the 16,384-token num_ctx the history budget sat on its
// 2,048-character floor and the 600-token plan echo filled it: in one recorded
// conversation every round-2 planning call saw one tool result and nothing
// else. That is harmless when the tool succeeded, and blinding when it failed:
// a refused pad_audio call ended the turn, because the planner could no longer
// see that the user had asked to add silence rather than to trim.
func truncateChatHistoryKeeping(messages []ChatMessage, budgetChars, requestIndex int) []ChatMessage {
	total := 0
	for _, message := range messages {
		total += len(message.Content)
	}
	if len(messages) == 0 || total <= budgetChars {
		return messages
	}
	start := len(messages) - 1
	used := len(messages[start].Content)
	for start > 0 && used+len(messages[start-1].Content) <= budgetChars {
		start--
		used += len(messages[start].Content)
	}
	if requestIndex >= 0 && requestIndex < start {
		start = requestIndex
	}
	if start == 0 {
		return messages
	}
	truncated := append([]ChatMessage{}, messages[start:]...)
	truncated[0] = ChatMessage{
		Role:    truncated[0].Role,
		Content: contextOmittedMarker + "\n\n" + truncated[0].Content,
		Images:  truncated[0].Images,
		Audios:  truncated[0].Audios,
		Videos:  truncated[0].Videos,
	}
	return truncated
}

// harnessTurnContext carries what RunChatStream resolved before entering the
// tool path: the skill index (loaded once per turn), any explicit skill the
// user named, the primary model's triage task for the planner, and whether the
// harness model supports native tool-calling.
type harnessTurnContext struct {
	SkillIndex     []SkillIndexEntry
	SkillIndexErr  error
	ExplicitSkill  *SkillIndexEntry
	ExplicitReason string
	ToolTask       string
	// UserRequest is the latest user message's text — generate_video's
	// record of the brief when the planner's prompt drops it.
	UserRequest     string
	PrimaryModel    string
	PrimaryProvider string
	ResponseMode    string
	UseNativeTools  bool
	// TriageFailed marks a turn that reached the planner through the triage
	// fail-safe (the routing decision carries an Error) rather than a
	// successful triage. The planner still runs — filesystem and media tools
	// are deterministic capabilities — but the skill selector is skipped:
	// selection is another harness-model JSON judgment, and trusting the same
	// model that just failed a simpler one compounds the failure instead of
	// informing the planner (a failed triage let the selector match the
	// knowledged skill, whose kc instructions produced a spurious permission
	// prompt for a poem explanation). An explicitly referenced skill is
	// unaffected — it short-circuits triage entirely, so TriageFailed is never
	// set alongside ExplicitSkill.
	TriageFailed bool
	// Harness is the resolved model+provider for the skill-selection and
	// planning calls, carried as a unit so neither can drift from the other.
	Harness harnessTarget
	// AttachedImages are the source frames (base64 data URLs) the user attached
	// to this turn, if any — used by generate_video for image-to-video or multi-
	// image reference-to-video. May be empty.
	AttachedImages []string
	// AttachedAudios are the audio clips (data URLs) the user attached to this
	// turn, in attachment order, if any — the single-clip consumers
	// (transcribe_audio, lip sync) take the first. Provider-agnostic, like
	// AttachedImages.
	AttachedAudios []string
	// AudioSeconds is each AttachedAudios entry's measured length in seconds
	// (zero where unreadable) — what the planner's attachment note states, so
	// a length derived from a clip (pad_audio's finished total) starts from the
	// real one.
	AudioSeconds []float64
	// VoiceReference mirrors the first of AttachedAudios but is pinned at turn
	// start and never touched by the generated-audio carry-forward —
	// generate_speech uses it as the zero-shot cloning reference, so only the
	// user's own clip ever selects the cloning path, never an earlier call's
	// generated audio.
	VoiceReference string
	// AttachedVideos are the video clips (data URLs) the user attached to this
	// turn, in attachment order, if any — used by generate_video (Veo extend,
	// motion control, or reference mode) and the lip sync tool. Tool-only:
	// unlike audio they never reach a chat model.
	AttachedVideos []string
	// MediaFeeds tracks media this turn's tools produced and forwarded into
	// the attachment slots, so a later call's consumption of an earlier call's
	// output can hide the intermediate from the reply's attachments (the
	// extract_audio → convert_audio chain, generate_speech → lip_sync).
	// Shared by pointer across the per-round value copies of the turn context.
	MediaFeeds *mediaFeedLog
	// TranscriptFiles accumulates the subtitle-bearing files this turn's tools
	// produced (transcribe_audio's .vtt, convert_subtitles' output), across
	// planning rounds — the forward-feed that lets convert_subtitles chain off
	// a transcribe_audio in the same turn. The files persist as artifacts when
	// the turn saves regardless; this only makes them addressable mid-turn.
	TranscriptFiles []ToolTranscriptFile
}

// selectSkillForTurn picks (and loads) the skill guiding this turn. It runs a
// harness-model call only when an index exists and no skill was explicitly
// referenced; the model-call path records a "skill" step on the run (nil run
// is tolerated for direct/unit callers) so the call is visible in telemetry
// like triage and planning.
func (h *HarnessEngine) selectSkillForTurn(ctx context.Context, req ChatRequest, turn harnessTurnContext, run *HarnessRun) (*HarnessSkillDecision, *LoadedSkill) {
	if turn.SkillIndexErr != nil {
		return &HarnessSkillDecision{AvailableCount: 0, Error: turn.SkillIndexErr.Error()}, nil
	}
	index := turn.SkillIndex
	if len(index) == 0 {
		return nil, nil
	}

	if turn.ExplicitSkill != nil {
		return h.loadSelectedSkill(*turn.ExplicitSkill, turn.ExplicitReason, len(index))
	}
	if h.app == nil {
		return &HarnessSkillDecision{AvailableCount: len(index), Reason: "skill index loaded; no app client available for selection"}, nil
	}

	indexJSON, _ := json.MarshalIndent(index, "", "  ")
	system := strings.TrimSpace(`You are Atelier's private skill selector. Choose at most one SKILL.md that should guide the current user turn.
Use only the skill index metadata. Do not answer the user.
Respond only with a JSON object matching the response schema:
{
  "skillName": "selected skill name, or empty string when no skill applies",
  "reason": "brief selection reason"
}
Select a skill only when its name or description clearly matches the user's request. If no skill clearly applies, use an empty skillName.`)
	selectionReq := ChatRequest{
		BaseURL: req.BaseURL,
		Model:   req.Model,
		System:  system,
		Messages: []ChatMessage{
			{Role: "user", Content: "Skill index:\n```json\n" + string(indexJSON) + "\n```\n\nCurrent user turn:\n" + lastUserMessage(req.Messages).Content},
		},
		Format: skillSelectionSchema(),
		Options: map[string]any{
			"temperature": 0,
			"num_predict": skillSelectionNumPredict,
			"num_ctx":     h.numCtx(),
		},
	}
	// One provider call per attempt, one "skill" step per attempt — the retry
	// records itself the way the planner's truncation correction rounds do, so
	// the telemetry convention (a step per intercepted model call) holds.
	var (
		completion ChatCompletionResult
		plan       skillSelectionPlan
		salvaged   bool
		skillStep  = -1
	)
	for attempt := 1; attempt <= skillSelectionMaxAttempts; attempt++ {
		if attempt > 1 {
			selectionReq.Options["num_predict"] = skillSelectionRetryNumPredict
		}
		if run != nil {
			skillStep = run.appendStep("skill", attempt, turn.Harness.provider, turn.Harness.model, "harness model selecting a skill for the turn")
			run.Steps[skillStep].Request = requestSnapshot(selectionReq, h.numCtx(), 0)
		}
		var err error
		completion, err = h.completeWithHarnessModel(ctx, turn.Harness, selectionReq)
		if run != nil {
			run.Steps[skillStep].PromptTokens = completion.PromptTokens
			run.Steps[skillStep].CostMicros = completion.CostMicros
		}
		if err != nil {
			if run != nil {
				run.completeStep(skillStep, "failed", "", 0, err.Error())
			}
			return &HarnessSkillDecision{AvailableCount: len(index), Error: err.Error()}, nil
		}
		var decodeErr error
		plan, salvaged, decodeErr = decodeSkillSelectionPlan(completion.Content)
		if decodeErr == nil {
			break
		}
		// A length-truncated selection the salvage could not recover: the call
		// finished but its JSON was cut short, so record the attempt as a
		// correction round (not a failure) and retry once at a larger cap.
		if strings.TrimSpace(completion.Reason) == "length" && attempt < skillSelectionMaxAttempts {
			if run != nil {
				run.Steps[skillStep].Summary = "selection hit the output token limit; retrying with a larger cap"
				run.completeStep(skillStep, "completed", completion.Reason, completion.EvalTokens, "")
			}
			continue
		}
		if run != nil {
			run.completeStep(skillStep, "failed", completion.Reason, completion.EvalTokens, decodeErr.Error())
		}
		return &HarnessSkillDecision{AvailableCount: len(index), Error: decodeErr.Error()}, nil
	}
	if salvaged && run != nil {
		run.Steps[skillStep].Summary = "skill selection salvaged from truncated JSON"
	}
	if strings.TrimSpace(plan.SkillName) == "" {
		if run != nil {
			run.Steps[skillStep].Decision = "no skill selected"
			run.completeStep(skillStep, "completed", completion.Reason, completion.EvalTokens, "")
		}
		return &HarnessSkillDecision{AvailableCount: len(index), Reason: strings.TrimSpace(plan.Reason)}, nil
	}
	entry, ok := findSkillByName(index, plan.SkillName)
	if !ok {
		if run != nil {
			run.completeStep(skillStep, "failed", completion.Reason, completion.EvalTokens, "selected skill was not found in index")
		}
		return &HarnessSkillDecision{AvailableCount: len(index), Name: strings.TrimSpace(plan.SkillName), Reason: strings.TrimSpace(plan.Reason), Error: "selected skill was not found in index"}, nil
	}
	if run != nil {
		run.Steps[skillStep].Decision = "selected: " + entry.Name
		run.completeStep(skillStep, "completed", completion.Reason, completion.EvalTokens, "")
	}
	return h.loadSelectedSkill(entry, strings.TrimSpace(plan.Reason), len(index))
}

func (h *HarnessEngine) loadSelectedSkill(entry SkillIndexEntry, reason string, availableCount int) (*HarnessSkillDecision, *LoadedSkill) {
	decision := &HarnessSkillDecision{
		Selected:       true,
		Name:           entry.Name,
		Description:    entry.Description,
		Path:           entry.Path,
		Reason:         strings.TrimSpace(reason),
		AvailableCount: availableCount,
	}
	loaded, err := loadFullSkill(entry)
	if err != nil {
		decision.Error = err.Error()
		return decision, nil
	}
	return decision, &loaded
}

func explicitSkillSelection(index []SkillIndexEntry, prompt string) (SkillIndexEntry, string, bool) {
	lower := strings.ToLower(prompt)
	for _, entry := range index {
		name := strings.ToLower(strings.TrimSpace(entry.Name))
		if name == "" {
			continue
		}
		if containsSkillName(prompt, name) {
			return entry, "user mentioned " + entry.Name, true
		}
		candidates := []string{"$" + name, "use " + name, "using " + name}
		for _, candidate := range candidates {
			if strings.Contains(lower, candidate) {
				return entry, "user explicitly referenced " + entry.Name, true
			}
		}
	}
	return SkillIndexEntry{}, "", false
}

// triageFailedSkillSkipReason is the recorded skill-decision reason when a turn
// reaches the planner through the triage fail-safe: selection is skipped so an
// already-unreliable harness model cannot seed the planner with skill
// instructions (see harnessTurnContext.TriageFailed).
const triageFailedSkillSkipReason = "skill selection skipped: triage failed this turn, so the harness model's skill judgment is not trusted to guide the planner"

// prepareChatTurnLoop is the harness planning loop: the planner model is called
// with the conversation so far, every requested tool call is executed, and each
// result — including failures and denials — is appended back as a tool message
// for the next planning round. The loop is bounded by harnessChatMaxSteps
// planning rounds and harnessChatMaxWallTime of wall time.
func (h *HarnessEngine) prepareChatTurnLoop(ctx context.Context, requestID, conversationID string, req ChatRequest, turn harnessTurnContext, run *HarnessRun) (HarnessPreparedTurn, error) {
	// One feed log per turn, shared by pointer across the per-round turn
	// copies: runHarnessToolCalls records and consumes-flags against it, and
	// the save path filters the reply's attachments through it.
	if turn.MediaFeeds == nil {
		turn.MediaFeeds = newMediaFeedLog()
	}
	var skillDecision *HarnessSkillDecision
	var loadedSkill *LoadedSkill
	if turn.TriageFailed {
		// The fail-safe path (see harnessTurnContext.TriageFailed): the
		// planner keeps its deterministic tools, but no skill body enters its
		// prompt and no "skill" step burns a provider call.
		skillDecision = &HarnessSkillDecision{AvailableCount: len(turn.SkillIndex), Reason: triageFailedSkillSkipReason}
	} else {
		skillDecision, loadedSkill = h.selectSkillForTurn(ctx, req, turn, run)
	}
	// A skill selected for a generation turn (image/video/audio) is workflow
	// guidance that cannot help a built-in generation tool call and can derail
	// the planner. Its body is suppressed for the planner prompt in that case,
	// but the selection is still recorded above so the choice is visible in
	// telemetry. Annotate the reason so the suppression is diagnosable rather
	// than silent.
	if skillDecision != nil && skillDecision.Selected && loadedSkill != nil &&
		!skillGuidesPlanner(loadedSkill, turn.ResponseMode, turn.ExplicitSkill != nil) {
		note := fmt.Sprintf("skill body suppressed for %q mode: generation is a built-in tool, not a workflow", turn.ResponseMode)
		if reason := strings.TrimSpace(skillDecision.Reason); reason != "" {
			skillDecision.Reason = reason + " [" + note + "]"
		} else {
			skillDecision.Reason = note
		}
	}
	run.Skill = skillDecision
	registry := h.toolRegistry()
	// The planner prompt and plan-parsing differ between the two paths, but the
	// bounded loop, telemetry recording, tool execution, and result feedback
	// are shared.
	var system string
	if turn.UseNativeTools {
		system = h.plannerSystemPromptNative(registry, req, loadedSkill, turn.ToolTask, turn.ResponseMode, turn.ExplicitSkill != nil)
	} else {
		system = h.plannerSystemPrompt(registry, req, loadedSkill, turn.ToolTask, turn.ResponseMode, turn.ExplicitSkill != nil)
	}
	numCtx := h.numCtx()
	// The history budget follows the window the harness model has, not the
	// Ollama setting (harnessContextTokens); num_ctx itself still rides the
	// options for the providers that read it.
	window := h.harnessContextTokens(turn.Harness.provider)
	budget := historyBudgetChars(window, system, harnessPlanNumPredict)
	// Annotate the latest user message with its attachment summary, the same
	// transform triage uses. Without this the planner sees only the bare text
	// (media bytes never enter model context by design) and can reason itself
	// out of calling an attachment-dependent tool — e.g. deciding lip_sync's
	// required audio+video "weren't provided" even though the user attached
	// both. In one recorded turn, triage routed to lip_sync, but the planner
	// made no call because it couldn't see the attachments. The turn's resolved
	// media slots ride along too — the available-media note grounds bare
	// "extend this video" follow-ups on the fail-safe path where triage never
	// ran, with the same slots the executed tools will consume.
	messages := messagesWithAttachmentNotes(req.Messages, turnMediaSlots{
		images:       turn.AttachedImages,
		videos:       turn.AttachedVideos,
		audios:       turn.AttachedAudios,
		audioSeconds: turn.AudioSeconds,
	}, editorRoutingNote(req))
	// The request's own index: the rounds below append plan echoes and tool
	// results after it, and no truncation may cut it out of the replan rounds.
	requestIndex := lastUserMessageIndex(messages)
	deadline := time.Now().Add(harnessChatMaxWallTime)
	// triageTaskCorrected tracks whether the triage-toolTask routing
	// correction has already been issued this turn — it fires once, so a
	// planner that declines again after being told the routing stands ends
	// the turn honestly instead of being forced every round.
	triageTaskCorrected := false

	prepared := HarnessPreparedTurn{SkillDecision: skillDecision, LoadedSkill: loadedSkill, mediaFeeds: turn.MediaFeeds}
	for iteration := 1; iteration <= harnessChatMaxSteps; iteration++ {
		planning := run.appendStep("planning", iteration, turn.Harness.provider, req.Model, fmt.Sprintf("harness planning round %d", iteration))
		prepReq := ChatRequest{
			BaseURL:  req.BaseURL,
			Model:    req.Model,
			Provider: turn.Harness.provider,
			System:   system,
			Messages: truncateChatHistoryKeeping(messages, budget, requestIndex),
			Options: map[string]any{
				"temperature": 0,
				"num_predict": harnessPlanNumPredict,
				"num_ctx":     numCtx,
			},
		}
		if turn.UseNativeTools {
			prepReq.Tools = ollamaToolSpecs(registry)
		} else {
			prepReq.Format = harnessToolPlanSchema(registry)
		}
		run.Steps[planning].Request = requestSnapshot(prepReq, window, len(messages)-len(prepReq.Messages))
		completion, err := h.completeWithHarnessModel(ctx, turn.Harness, prepReq)
		if err != nil {
			run.completeStep(planning, "failed", "", 0, err.Error())
			return HarnessPreparedTurn{}, err
		}
		run.Steps[planning].PromptTokens = completion.PromptTokens
		run.Steps[planning].CostMicros = completion.CostMicros

		// Parse the planner response into a common plan shape. Both paths
		// produce {brief, needsTools, reason, toolCalls, validationErrors}.
		var plan HarnessToolPlan
		var validationErrors []string
		if turn.UseNativeTools {
			plan, validationErrors = parseNativePlannerResponse(completion, registry)
		} else {
			plan, validationErrors = parseHarnessToolPlanWithRegistry(completion.Content, registry)
			if len(validationErrors) > 0 && strings.TrimSpace(completion.Reason) == "length" {
				validationErrors = append([]string{"the plan response hit the output token limit and was cut off; return a shorter plan"}, validationErrors...)
			}
		}
		// Generation modes (image/video/audio) are built-in tool tasks: triage
		// only routes to them when a generate_image/generate_video/generate_speech/
		// generate_sound call is the whole point. A planner plan that sets needsTools false or
		// emits no tool calls in these modes is contradicting the routing, not
		// legitimately declining tools — feeding it back as a correction (like
		// any other validation error) gives the planner a chance to emit the
		// required call instead of silently breaking the loop with zero output.
		// This only applies before any tool has run: once a generation tool has
		// produced output, the planner may legitimately close the loop. In one
		// recorded turn, the planner returned needsTools:false for an image
		// turn, the loop broke, and no image was generated.
		if msg := generationModeRequiresToolCall(turn.ResponseMode, plan, prepared.ToolResults); msg != "" {
			validationErrors = append(validationErrors, msg)
		} else if msg := triageTaskRequiresToolCall(turn.ToolTask, plan, prepared.ToolResults, registry); msg != "" && !triageTaskCorrected {
			// Fired once per turn: a genuine decline (triage over-routed an
			// advice question into an edit) must still be able to end the
			// loop toolless after being told the routing stands.
			triageTaskCorrected = true
			validationErrors = append(validationErrors, msg)
		}
		round := HarnessToolRound{
			Iteration:            iteration,
			Brief:                strings.TrimSpace(plan.Brief),
			NeedsTools:           plan.NeedsTools,
			Reason:               strings.TrimSpace(plan.Reason),
			Completion:           completion,
			PlanValidationErrors: validationErrors,
		}
		prepared.Completion = completion
		prepared.PlanValidationErrors = validationErrors

		if len(validationErrors) > 0 {
			run.Steps[planning].Summary = "invalid plan, correction requested: " + validationErrors[0]
			run.completeStep(planning, "completed", completion.Reason, completion.EvalTokens, "")
			prepared.Rounds = append(prepared.Rounds, round)
			prepared.ToolCalls = nil
			messages = append(messages, h.plannerCorrectionMessages(turn.UseNativeTools, completion, validationErrors)...)
			continue
		}
		run.completeStep(planning, "completed", completion.Reason, completion.EvalTokens, "")

		prepared.ToolCalls = plan.ToolCalls
		if !plan.NeedsTools || len(plan.ToolCalls) == 0 {
			prepared.Rounds = append(prepared.Rounds, round)
			break
		}

		// The step's Tools activities only land after the batch finishes, so
		// the summary carries the planned tool names — it is the only live
		// signal naming what a running round is executing (the harness panel
		// and the in-chat streaming activity line both render it).
		toolNames := make([]string, 0, len(plan.ToolCalls))
		for _, call := range plan.ToolCalls {
			if name := strings.TrimSpace(call.Name); name != "" {
				toolNames = append(toolNames, name)
			}
		}
		toolSummary := "tool calls requested by harness planning"
		if len(toolNames) > 0 {
			toolSummary = "running " + strings.Join(toolNames, ", ")
		}
		toolStep := run.appendStep("tool_call", iteration, "tools", "", toolSummary)
		batch := h.runHarnessToolCalls(ctx, requestID, conversationID, plan.ToolCalls, turn)
		results := batch.Results
		round.ToolResults = results
		prepared.Rounds = append(prepared.Rounds, round)
		prepared.ToolResults = append(prepared.ToolResults, results...)
		run.Steps[toolStep].Tools = h.toolActivities(results, plan.ToolCalls)
		run.completeStep(toolStep, "completed", "tool_call", 0, "")
		// Forward-feed Part B: fold this round's generated media into the turn
		// so the next round's runHarnessToolCalls inherits it. User-attached
		// media on the original turn takes precedence — generated media only
		// fills an empty slot, so an attached clip is never shadowed. This
		// makes generate_speech (round 1) → lip_sync (round 2) work, the exact
		// composition that failed in one recorded turn. turn.VoiceReference is
		// deliberately excluded: the cloning path must stay pinned to the
		// user's own clip, never a generated one.
		if len(turn.AttachedAudios) == 0 && strings.TrimSpace(batch.GeneratedAudio) != "" {
			turn.AttachedAudios = []string{batch.GeneratedAudio}
		}
		if len(turn.AttachedVideos) == 0 && strings.TrimSpace(batch.GeneratedVideo) != "" {
			turn.AttachedVideos = []string{batch.GeneratedVideo}
		}
		if len(turn.AttachedImages) == 0 {
			turn.AttachedImages = batch.GeneratedImages
		}
		// Subtitle files ride the turn context so the NEXT round's
		// runHarnessToolCalls inherits them (the transcript-slot sibling of the
		// attachment folds above).
		turn.TranscriptFiles = append(turn.TranscriptFiles, transcriptFilesFromResults(results)...)

		// Refresh the budget when the round itself spent it: an all-failed
		// round needs the planner's retry (as one recorded turn showed), and a
		// round whose generation ran longer than the whole budget leaves the
		// same shape — the loop would stop right here, and a chained call
		// (replace_audio under the new clip, lip_sync, a screenshot of it)
		// would never run. The final model cannot call tools, so the assembly
		// lands on the user as homework (a six-minute video generation spent
		// the budget, the loop closed after round 1, and the reply told the
		// user to combine the video and the voice themselves). The forward-feed
		// slots are the signal: generated media is exactly what a later round
		// consumes. harnessChatMaxSteps still bounds the loop, and a round that
		// delivered plain evidence keeps today's semantics (stop; the final
		// model answers from it).
		if allToolCallsFailed(results) || batch.deliveredGeneratedMedia() {
			deadline = time.Now().Add(harnessChatMaxWallTime)
		}
		if time.Now().After(deadline) {
			break
		}
		messages = append(messages, h.plannerAssistantMessage(turn.UseNativeTools, completion))
		messages = append(messages, buildToolResultMessages(results, plannerEvidenceBudgetChars(h.numCtx()))...)
	}
	run.Loop.Iterations = len(prepared.Rounds)
	return prepared, nil
}

// plannerAssistantMessage renders the assistant turn to append back into the
// planner's message history after a tool round. Native tool-calls must be
// echoed as tool_calls on the assistant message so Ollama's native loop keeps
// role ordering valid; the format-schema path echoes only the JSON content.
func (h *HarnessEngine) plannerAssistantMessage(useNativeTools bool, completion ChatCompletionResult) ChatMessage {
	if useNativeTools && len(completion.ToolCalls) > 0 {
		return ChatMessage{Role: "assistant", Content: completion.Content, ToolCalls: completion.ToolCalls}
	}
	return ChatMessage{Role: "assistant", Content: completion.Content}
}

// allToolCallsFailed reports whether every result in a tool round failed — the
// round delivered no evidence beyond the failures themselves, so the planner's
// next round is the turn's only recovery path (the wall-time refresh in
// prepareChatTurnLoop keys on it). An empty round is not "all failed": nothing
// ran, so there is no recovery to grant.
func allToolCallsFailed(results []HarnessToolResult) bool {
	if len(results) == 0 {
		return false
	}
	for _, result := range results {
		if result.Status != "failed" {
			return false
		}
	}
	return true
}

// deliveredGeneratedMedia reports whether a tool batch produced media the
// next planning round can consume — the same slots the forward-feed folds
// back into the turn. It is the refresh signal for the wall-time budget: a
// generation that outlives the budget must not close the loop before the
// planner gets its chaining round.
func (batch harnessToolBatchResult) deliveredGeneratedMedia() bool {
	return strings.TrimSpace(batch.GeneratedAudio) != "" ||
		strings.TrimSpace(batch.GeneratedVideo) != "" ||
		len(batch.GeneratedImages) > 0
}

// planParseFailed reports whether the validation errors include a JSON parse
// failure — i.e. the planner's response was not a JSON object at all (it
// emitted code/call syntax, prose, or another dialect). This is distinct from a
// well-formed JSON object that simply has wrong/missing fields.
func planParseFailed(validationErrors []string) bool {
	for _, e := range validationErrors {
		if strings.HasPrefix(e, "plan JSON could not be parsed") {
			return true
		}
	}
	return false
}

// plannerCorrectionPrompt renders the format-schema correction a planner round
// receives when its plan was invalid. When the response was not JSON at all
// (the model emitted tool_code / print() / call syntax, often seeded by a
// toolTask written as call syntax), the correction is emphatic about format:
// name the observed wrong dialects and demand only the JSON object. A vague
// "not a valid plan" leaves a weak model free to repeat the same dialect, so
// the parse-failure path forbids it explicitly. In one recorded turn, the
// planner emitted `tool_code` + `print(generate_image(...))` for three rounds
// despite corrections, because the correction never said "no code, only JSON".
//
// A truncation indicator (the response hit the output token limit) takes
// precedence over the format message: a truncated response may have started as
// valid JSON and simply run out of tokens, so "return a shorter plan" is the
// more actionable cause and is already prepended to the errors by the caller.
func plannerCorrectionPrompt(validationErrors []string) string {
	if planTruncated(validationErrors) {
		return "Your previous response was not a valid tool plan:\n" + validationErrorsMarkdown(validationErrors) +
			"\n\nReturn a corrected, shorter plan that fits within the output limit and matches the response schema."
	}
	if planParseFailed(validationErrors) {
		return "Your previous response was not JSON, so no tool plan could be read. " +
			"Do NOT emit code, tool_code, print(...), function-call syntax, markdown, or prose. " +
			"Respond with ONLY the JSON object matching the response schema " +
			"({\"brief\":..., \"needsTools\":..., \"reason\":..., \"toolCalls\":[{...}]}), " +
			"with each requested call as an element of the \"toolCalls\" array. " +
			"For example: {\"brief\":\"generate the image\",\"needsTools\":true,\"reason\":\"...\",\"toolCalls\":[{\"name\":\"generate_image\",\"content\":\"...\"}]}"
	}
	return "Your previous response was not a valid tool plan:\n" + validationErrorsMarkdown(validationErrors) +
		"\n\nReturn a corrected plan that matches the response schema."
}

// planTruncated reports whether the validation errors carry the truncation
// indicator the planning loop prepends when the response hit the output token
// limit (done_reason "length").
func planTruncated(validationErrors []string) bool {
	for _, e := range validationErrors {
		if strings.HasPrefix(e, "the plan response hit the output token limit") {
			return true
		}
	}
	return false
}

// plannerCorrectionMessages renders the feedback for an invalid plan. The
// format-schema path uses a user-role correction request (the model emits a
// corrected JSON plan). The native path reports the failure as a tool-role
// message — the idiomatic channel for a tool that rejected its arguments — so
// the model's native tool-calling loop can recover in the next round.
func (h *HarnessEngine) plannerCorrectionMessages(useNativeTools bool, completion ChatCompletionResult, validationErrors []string) []ChatMessage {
	if !useNativeTools {
		return []ChatMessage{
			{Role: "assistant", Content: completion.Content},
			{Role: "user", Content: plannerCorrectionPrompt(validationErrors)},
		}
	}
	assistant := ChatMessage{Role: "assistant", Content: completion.Content}
	if len(completion.ToolCalls) > 0 {
		assistant.ToolCalls = completion.ToolCalls
	}
	failed := HarnessToolResult{
		Name:    "planner",
		Status:  "failed",
		Error:   "the tool plan was rejected: " + strings.Join(validationErrors, "; "),
		Summary: "plan validation failed",
	}
	return []ChatMessage{assistant, ChatMessage{Role: "tool", Content: fmt.Sprintf(`{"name":"planner","status":"failed","error":%q}`, failed.Error)}}
}

// parseNativePlannerResponse converts a native tool-calling completion into the
// common plan shape. The model's content becomes the brief (telemetry only),
// needsTools is inferred from whether any tool calls were emitted, and each
// call is validated against the registry the same way the format-schema path
// validates its JSON plan — minus the envelope constraints (required brief/
// reason, needsTools consistency) that only make sense for the schema envelope.
func parseNativePlannerResponse(completion ChatCompletionResult, registry HarnessToolRegistry) (HarnessToolPlan, []string) {
	calls, validationErrors := mapNativeToolCalls(completion.ToolCalls)
	// Dialect recovery: when a model that nominally supports native tools
	// nonetheless emits zero tool_calls — because it wrote its calls in the
	// content as a "code execution" dialect (Gemini's ```tool_code /
	// print(default_api.generate_image(...))```) instead of populating the
	// tool_calls field — recover them from the content. Without this the native
	// path sees "no tools needed" and the turn produces nothing. In two
	// recorded conversations, gemini-2.5-flash (which advertises the "tools"
	// capability, so the harness uses native tool-calling) emitted tool_code in
	// content for every planning round.
	if len(calls) == 0 {
		if recovered := toolCodeDialectToToolCalls(completion.Content, registry); len(recovered) > 0 {
			calls = recovered
		}
	}
	if len(calls) > 3 {
		validationErrors = append(validationErrors, "toolCalls may contain at most 3 calls")
	}
	for index, call := range calls {
		validationErrors = append(validationErrors, validateHarnessToolCall(index, call, registry)...)
	}
	// Truncation guard: a native response that hit the output limit with no
	// surviving tool calls is indistinguishable from "decided no tools are
	// needed", but here it almost always means the model spent its token budget
	// on thinking and the tool_calls were cut off. Treat that as a validation
	// error so the loop retries (mirroring the format-schema path's length
	// handling) instead of silently concluding the turn needs no tools.
	if strings.TrimSpace(completion.Reason) == "length" && len(calls) == 0 {
		validationErrors = append([]string{"the tool plan hit the output token limit before any tool call was emitted; emit tool calls first and keep reasoning short"}, validationErrors...)
	}
	return HarnessToolPlan{
		Brief:      completion.Content,
		NeedsTools: len(calls) > 0,
		Reason:     "",
		ToolCalls:  calls,
	}, validationErrors
}

// mapNativeToolCalls converts Ollama's native tool_calls into the flat
// HarnessToolCall shape the gateway expects. Each call's arguments JSON object
// is unmarshalled directly onto a HarnessToolCall, whose fields match the tool
// parameter names. A per-call decode error is reported rather than failing the
// whole round, mirroring decodeHarnessToolCalls.
func mapNativeToolCalls(calls []ToolCall) ([]HarnessToolCall, []string) {
	if len(calls) == 0 {
		return nil, nil
	}
	mapped := make([]HarnessToolCall, 0, len(calls))
	var problems []string
	for index, call := range calls {
		name := canonicalToolName(strings.TrimSpace(call.Function.Name))
		var harnessCall HarnessToolCall
		harnessCall.Name = name
		args := bytes.TrimSpace(call.Function.Arguments)
		if len(args) > 0 && string(args) != "null" {
			if err := json.Unmarshal(args, &harnessCall); err != nil {
				problems = append(problems, fmt.Sprintf("toolCalls[%d].arguments could not be parsed: %v", index, err))
				continue
			}
		}
		harnessCall.Name = name
		mapped = append(mapped, harnessCall)
	}
	return mapped, problems
}

// plannerMediaRoutingGuidance is the capability-conditional paragraph appended
// to both planner prompt variants. It mirrors the triage narration-routing hint
// (triage.go) but is addressed to the planner — the model that actually selects
// tools. The triage hint alone is insufficient because toolTask is non-binding
// guidance a weak planner can override (triage routed to generate_video, the
// planner ran generate_speech + lip_sync anyway). Restating the rule at the
// planning layer, where the tool choice is made, closes that gap. It also tells
// the planner to fall back to the audio-capable generate_video path if a
// lip_sync call fails, so a single tool failure does not sink the turn when an
// alternative exists. The narration note is empty when the configured video
// model cannot produce audio — in that case the generate_speech + lip_sync
// chain is the correct path and no rule is needed. The extend note mirrors the
// triage prompt's "there is no separate extend_video tool" teaching and rides
// whenever generate_video is offered, audio-capable or not: in one recorded
// conversation triage routed correctly, but the planner (native tool mode, so
// names are not enum-locked) hallucinated extend_video three times — the
// audio-sibling extend_audio in the catalog primes that name — and the turn
// exhausted its planning attempts without any tool running. The duration note
// rides whenever any length-taking generation tool is offered: a user-stated
// length is a structured parameter, not prompt prose, and one that the planner
// drops entirely is silently replaced by the configured default.
func plannerMediaRoutingGuidance(registry HarnessToolRegistry) string {
	notes := make([]string, 0, 3)
	if registry.VideoAudioCapable() {
		notes = append(notes, "Media routing: when the user wants speech, narration, a voice-over, or a speaking character in a video, call generate_video ONCE with the spoken text in the prompt — the configured video model generates the audio in the same call. Do NOT chain generate_speech + lip_sync for narration; lip_sync is only for dubbing or re-syncing an existing attached audio clip to a face. If a lip_sync call fails, retry the narration as a single generate_video call before reporting failure.")
	}
	if _, ok := registry.Get("generate_video"); ok {
		notes = append(notes, "Video extends: when the user asks to extend, continue, or lengthen an attached or recent video, call generate_video — content describes the ADDED segment, duration is the seconds to add, and the attached or most recent video is continued automatically (there is no separate extend_video tool). Never emit a tool name outside the ones listed for you: a plan corrected for an unknown tool name is invalid input, not a failed execution — re-emit the call with the listed tool instead of reporting failure.")
	}
	// In one recorded conversation, triage routed the turn as a two-frame
	// transition, but the planner authored the generate_video call without
	// imageRole — only prompt prose and an aspect ratio — and the executor's
	// default diagnosis sent both frames as loose reference media, so the paid
	// clip's ending was never anchored to the frame the user named as the end.
	// The transition is a structured role like the duration above: it must ride
	// the call or it does not reach the model.
	if _, ok := registry.Get("generate_video"); ok {
		notes = append(notes, "A start→end transition is a parameter, not prose: when the user supplies or names two images as the clip's first and last frames (\"start frame … end frame\", \"animate from @x to @y\"), pass imageRole:\"keyframes\" on the generate_video call — and openingFrame:\"second\" when the @-mentioned start frame resolves second (images resolve attached files first, then @-mentions). Without the flag both images ride as loose style/character references and the clip's ending is not anchored to the end frame.")
	}
	// In one recorded conversation, a generate_image 422 naming the model's
	// output-area window ("Output area must be 655360 to 20000000 pixels ...
	// Got 1024x576") came back with a retry still available, and the planner
	// gave up and apologized instead of resending with explicit width/height
	// inside the named range. A constraint 422 is fixable in-flight — the error
	// text itself states the window; teach the one adjusted retry.
	_, hasImage := registry.Get("generate_image")
	_, hasVideo := registry.Get("generate_video")
	if hasImage || hasVideo {
		notes = append(notes, "Generation constraint failures: when generate_image or generate_video fails with an error naming a parameter window — output pixel area, aspect ratio, width/height, or duration — resend the SAME call once with its parameters adjusted inside the stated window (an output-area error is fixed by explicit width and height inside the named range, e.g. 1280x720 for a 16:9 shape) before reporting failure. Report the failure to the final model only if the adjusted retry fails too.")
	}
	// In one recorded conversation, the user asked for "no lip movement", the
	// planner read it as a reason to skip lip_sync, and the generate_video
	// prompt it wrote never mentioned lips — the constraint died in the
	// rewrite, on a $1.30 clip. The rule is stated once for every tool whose
	// prompt the planner authors, because the loss is the same everywhere: the
	// generation model sees the call and nothing else.
	for _, name := range promptAuthoredGenerationTools {
		if _, ok := registry.Get(name); ok {
			notes = append(notes, "Generation prompts are the model's whole world: the model behind a generation tool cannot see this conversation — only the content and parameters of your call. Every requirement the user stated for the result must be written into that call or it does not exist for the model: subject, style, camera, timing, spoken words, and above all the NEGATIVE ones (\"no lip movement\", \"no text\", \"don't change the background\"). A constraint that only shaped which tool you chose has not been passed on — state it in the prompt as well. Keep the user's own wording for anything they quoted or specified exactly.")
			break
		}
	}
	// In one recorded conversation, the user asked for "a 3s video", the
	// planner expressed every camera direction in the prompt but dropped the
	// length entirely — no duration param, not even prose — and the executor
	// filled the gap with the configured default (10s), so the clip rendered
	// three times the requested length. A stated length is not prompt prose:
	// generation models take it only as the structured duration input, so the
	// prompt-completeness rule needs this companion sentence.
	for _, name := range []string{"generate_video", "generate_sound", "extend_audio"} {
		if _, ok := registry.Get(name); ok {
			notes = append(notes, "Clip length is a parameter, not prose: when the user states a length for the result (\"3s\", \"a 10-second clip\", \"half a minute\"), pass it as the call's duration (e.g. duration:\"3\") — a length left out of the call falls to the configured default and the user's number never reaches the model. When the user states no length, omit duration so the configured default applies.")
			break
		}
	}
	// The note above tells the planner to pass the user's stated length as
	// duration, and triage's toolTask repeated it ("pad_audio with duration 2
	// seconds"), so "Add 2s silent padding to the end" reached the executor as
	// duration:"2" on a 4.376s clip and was refused. pad_audio is the one
	// length-taking tool whose duration is a finished total rather than the
	// stated length, and the conversion needs the clip's length — which the
	// attachment note now states. The rule is restated at the slot the generic
	// one occupies, the way the narration hint is.
	if _, ok := registry.Get("pad_audio"); ok {
		notes = append(notes, "pad_audio's duration is a TOTAL, not the stated length: it is the finished length after padding. When the user asks to ADD silence (\"add 2s of silence at the end\", \"add 3 more seconds\"), duration is the attached recording's current length plus the amount — the attachment note states that length (\"1 audio clip (4.376s)\") — so \"add 2s\" on a 4.376s recording is duration:\"6.376\", never duration:\"2\". Only a request that names the total (\"pad this to 5 seconds\") passes its number through unchanged.")
	}
	if len(notes) == 0 {
		return ""
	}
	return "\n" + strings.Join(notes, "\n")
}

// promptAuthoredGenerationTools are the tools whose call carries a free-text
// prompt the planner writes for a generative model — the calls where a
// user-stated requirement can be lost in the rewrite. The local ffmpeg, image,
// and file tools are absent on purpose: their parameters are exact.
var promptAuthoredGenerationTools = []string{
	"generate_image", "generate_video", "generate_speech", "generate_sound",
	"generate_voice", "extend_audio", "add_sound_effects", "restyle_video",
	"generate_dialogue",
}

// skillGuidesPlanner decides whether a selected SKILL.md's body should steer the
// planner. A skill is workflow guidance for command/filesystem tasks the planner
// executes via run_command/write_file/read_file. When triage routed the turn to
// a generation mode (image/video/audio), the entire task is a single built-in
// tool call (generate_image/generate_video/generate_speech/generate_sound) — a
// SKILL.md cannot
// help and can only confuse the planner, since its workflow steps are
// irrelevant to generation. In one recorded turn, the skill selector picked
// `mediabunny` (a browser audio/video metadata library) for an image-generation
// turn; its body was injected into the planner, which then decided no tool call
// was needed and produced zero images. Suppressing the body for generation
// modes keeps the planner on the tool path while still recording that a skill
// was considered. A skill explicitly named by the user (userRequested) always
// guides the planner — the user overrode the routing on purpose.
func skillGuidesPlanner(skill *LoadedSkill, responseMode string, userRequested bool) bool {
	if skill == nil {
		return false
	}
	if userRequested {
		return true
	}
	return !isGenerationMode(responseMode)
}

// isGenerationMode reports whether responseMode names a built-in media
// generation task (image/video/audio). These are first-class tool calls, not
// workflows, and are the single source of truth for the mode set the planner
// treats specially (skill-body suppression, mandatory-tool-call validation).
func isGenerationMode(responseMode string) bool {
	switch responseMode {
	case "image", "video", "audio":
		return true
	default:
		return false
	}
}

// generationModeRequiresToolCall returns a non-empty correction message when the
// turn was routed to a generation mode (image/video/audio) but the planner's
// plan would produce no tool call (needsTools false, or empty toolCalls) AND no
// tool has succeeded yet this turn. It returns "" for non-generation modes, for
// plans that include a call, and once a generation tool has already produced
// output (the planner may then legitimately close the loop). The message is
// appended to the plan's validation errors so the planning loop feeds it back to
// the planner as a correction rather than silently breaking with zero output.
//
// It requires *a* tool call, not specifically a generate_* call: video mode can
// be satisfied by generate_video OR lip_sync, and audio mode by
// generate_speech/generate_sound OR transcribe_audio. The point is only that a
// media-mode turn triaged to tools
// must not be declined outright before anything has run — the planner
// contradicting that routing is a defect. In one recorded turn, the planner
// returned needsTools:false for an image turn, the loop broke, and no image was
// generated.
func generationModeRequiresToolCall(responseMode string, plan HarnessToolPlan, priorResults []HarnessToolResult) string {
	if !isGenerationMode(responseMode) {
		return ""
	}
	if len(plan.ToolCalls) > 0 {
		return ""
	}
	// A generation tool already ran and (presumably) produced the artifact this
	// turn; the planner may now legitimately conclude no further call is needed.
	if len(priorResults) > 0 {
		return ""
	}
	return fmt.Sprintf("responseMode %q was routed to tools, but the plan emits no tool call. A media turn cannot be completed without a tool call (e.g. generate_image/generate_video/generate_speech/generate_dialogue/generate_sound/extend_audio, lip_sync, or transcribe_audio). Set needsTools true and emit the relevant call.", responseMode)
}

// triageTaskRequiresToolCall is the text-mode sibling of
// generationModeRequiresToolCall: when triage routed the turn to tools and its
// toolTask names a registry tool, a plan that emits no tool call is
// contradicting the routing, not legitimately declining it.
// In one recorded conversation, triage wrote toolTask "extract_audio" for an
// "Extract audio from this." ask, and the planner closed the loop with zero
// calls — its brief claimed "the tool call extract_audio was already requested
// by the triage and is being executed", misreading the routing REQUEST as an
// executed call. The loop broke silently, and the final model — which never
// sees the attachment (videos are stripped for text models) or the planner's
// brief — answered the bare message with a DIY ffmpeg tutorial. Generation
// modes keep their own guard and exhaustion path (the caller only reaches this
// when that guard stayed silent); fail-safe triage and explicit-skill turns
// carry no toolTask, so their empty task never matches. Like the generation
// guard, a plan that already carries calls needs no correction, and once a tool
// has run this turn the planner may legitimately close the loop.
func triageTaskRequiresToolCall(toolTask string, plan HarnessToolPlan, priorResults []HarnessToolResult, registry HarnessToolRegistry) string {
	task := strings.ToLower(strings.TrimSpace(toolTask))
	if task == "" || len(plan.ToolCalls) > 0 || len(priorResults) > 0 {
		return ""
	}
	var named []string
	for _, definition := range registry.definitions {
		if containsToolNameWord(task, strings.ToLower(definition.Name)) {
			named = append(named, definition.Name)
		}
	}
	if len(named) == 0 {
		return ""
	}
	return fmt.Sprintf("Triage routed this turn to the %s tool, but the plan emits no tool call. Triage's toolTask is a routing instruction, not a record of an executed call — no tool has run yet this turn. Set needsTools true and emit that call now; a failed call is still evidence, silence is not.", strings.Join(named, ", "))
}

// containsToolNameWord reports whether text names tool verbatim as a whole
// word. Letters, digits, and underscores bind a tool name (they are its own
// vocabulary), so "extract_audio" matches "the extract_audio tool" and
// "extract_audio." but not "use_extract_audio_first".
func containsToolNameWord(text, name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i+len(name) <= len(text); i++ {
		if text[i:i+len(name)] != name {
			continue
		}
		if !toolNameBoundary(text, i-1) || !toolNameBoundary(text, i+len(name)) {
			continue
		}
		return true
	}
	return false
}

// toolNameBoundary reports whether the byte at index is outside a tool name —
// the string edge or a character that cannot appear inside a name.
func toolNameBoundary(text string, index int) bool {
	if index < 0 || index >= len(text) {
		return true
	}
	c := text[index]
	return !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_')
}

func (h *HarnessEngine) plannerSystemPrompt(registry HarnessToolRegistry, req ChatRequest, loadedSkill *LoadedSkill, toolTask, responseMode string, userRequested bool) string {
	system := strings.TrimSpace(fmt.Sprintf(`You are Atelier's private harness model. You gather evidence for the final model that will answer the user.
Do not answer the user directly. Do not include hidden chain-of-thought. Respond only with a JSON tool plan matching the response schema:
{
  "brief": "concise guidance for the primary model",
  "needsTools": false,
  "reason": "why tools are or are not needed",
  "toolCalls": []
}
You plan in rounds, at most %d in total. Each round may request up to 3 tool calls. The harness executes them and returns each result, including failures, as a tool message; read the results and plan the next round.
When you have enough evidence, or none is needed, set "needsTools" false with empty "toolCalls" and write the brief: intent, constraints, relevant evidence, response shape, and cautions for the final model.
A failed or denied tool call is information, not a dead end: adapt the plan or tell the final model to report the failure plainly. Never claim an action succeeded unless a tool result shows it.
The primary model that answers the user cannot call tools or execute commands. If a user request or active SKILL.md requires a command, include it as a tool call now. Do not put instructions like "run this command" in the brief.
Allowed tool calls:
%s
When "needsTools" is false, "toolCalls" must be []. Prefer read-only calls unless the user clearly asks to modify files or run a specific write-capable command. The filesystem tools and run_command operate on real files on this machine; paths and command working directories are confined to (but fully real within) %s.%s`, harnessChatMaxSteps, registry.PromptCatalog(), workspaceRootPhrase(h.config.Tools.Filesystem), plannerMediaRoutingGuidance(registry)))
	if strings.TrimSpace(req.System) != "" {
		system += "\n\nUser-facing system prompt to preserve:\n" + strings.TrimSpace(req.System)
	}
	if skillGuidesPlanner(loadedSkill, responseMode, userRequested) {
		system += "\n\nActive SKILL.md selected for this turn. Follow these instructions when planning tools and writing the brief, including any workflow or command guidance that applies. Do not quote the skill unless the user asks about process.\n\n" + loadedSkill.Body
	}
	if strings.TrimSpace(toolTask) != "" {
		system += "\n\nThe primary model triaged this turn and requested tool evidence:\n" + strings.TrimSpace(toolTask) + "\nTriage runs no tools itself — that request is a routing instruction, not an executed call. Emit the requested tool call yourself unless the user's message is a question about the edit rather than a request for it."
	}
	system += projectInstructionsSection(req.ProjectNotes)
	return system
}

// projectInstructionsSection renders the conversation's project instruction
// block for the planner prompt — the one place standing project conventions
// ("render all video requests at 9:16 in pixar style 3D animation") become
// tool-call shaping: the planner authors generate_image/generate_video calls,
// so it is the model that must fold the note into the call's prompt text and
// structural params (aspectRatio). The precedence rule is stated explicitly so
// a project-wide default never overrides a turn that asks for something else.
// Appended last for recency — the planner is the weakest model in the loop and
// the block must not be buried under the tool catalog. Empty notes render no
// section, keeping the prompt byte-identical for un-noted projects.
func projectInstructionsSection(notes string) string {
	notes = strings.TrimSpace(notes)
	if notes == "" {
		return ""
	}
	return "\n\nProject instructions, set by the user for every conversation in this project. Apply them to every tool call they are relevant to (for generation calls: style and subject guidance belongs in the prompt, shape guidance in aspectRatio) and reflect them in the brief. An explicit instruction in the user's message this turn always overrides them.\n\n" + notes
}

// projectInstructionsEvidenceNote is the final-model twin of
// projectInstructionsSection: it tells the primary model, in the message
// stream (never the system prompt — message #0 must stay byte-identical so
// the prefix cache survives), which project-wide conventions shaped this
// turn's tool calls, so its narration matches the delivered media ("rendered
// vertical per your project standard") instead of contradicting it. Delivered
// only on tooled turns — a pure text answer has nothing the conventions
// shaped, and the note would be standing noise in every project conversation.
func projectInstructionsEvidenceNote(notes string) string {
	notes = strings.TrimSpace(notes)
	if notes == "" {
		return ""
	}
	return "[Project instructions applied to this turn's tool calls]\n" + notes
}

// plannerSystemPromptNative is the native tool-calling variant: it keeps the
// role, skill, workspace-root, and tool-task guidance, but drops the JSON
// envelope description and instead instructs the model to call its tools for
// evidence and, when done, write a one-line plan summary in content with no
// tool calls. That content becomes the round's brief (telemetry only).
func (h *HarnessEngine) plannerSystemPromptNative(registry HarnessToolRegistry, req ChatRequest, loadedSkill *LoadedSkill, toolTask, responseMode string, userRequested bool) string {
	system := strings.TrimSpace(fmt.Sprintf(`You are Atelier's private harness model. You gather evidence for the final model that will answer the user.
Do not answer the user directly. Do not include hidden chain-of-thought.
You have tools available. Call them to gather evidence for the final model. You plan in rounds, at most %d in total; each round may request up to 3 tool calls. The harness executes them and returns each result, including failures, as a tool message; read the results and plan the next round.
When you have enough evidence, or none is needed, make no tool calls and write a one-line summary of your plan in your content: intent, relevant evidence, and cautions for the final model. The final model cannot call tools, so include any required command as a tool call now, not in your summary.
A failed or denied tool call is information, not a dead end: adapt the plan or tell the final model to report the failure plainly. Never claim an action succeeded unless a tool result shows it.
The filesystem tools and run_command operate on real files on this machine; paths and command working directories are confined to (but fully real within) %s. Prefer read-only calls unless the user clearly asks to modify files or run a specific write-capable command.%s`, harnessChatMaxSteps, workspaceRootPhrase(h.config.Tools.Filesystem), plannerMediaRoutingGuidance(registry)))
	if strings.TrimSpace(req.System) != "" {
		system += "\n\nUser-facing system prompt to preserve:\n" + strings.TrimSpace(req.System)
	}
	if skillGuidesPlanner(loadedSkill, responseMode, userRequested) {
		system += "\n\nActive SKILL.md selected for this turn. Follow these instructions when planning tools and writing the summary, including any workflow or command guidance that applies. Do not quote the skill unless the user asks about process.\n\n" + loadedSkill.Body
	}
	if strings.TrimSpace(toolTask) != "" {
		system += "\n\nThe primary model triaged this turn and requested tool evidence:\n" + strings.TrimSpace(toolTask) + "\nTriage runs no tools itself — that request is a routing instruction, not an executed call. Emit the requested tool call yourself unless the user's message is a question about the edit rather than a request for it."
	}
	system += projectInstructionsSection(req.ProjectNotes)
	return system
}

// harnessToolPlanSchema is sent as the Ollama structured-output format for
// planner calls, so plan responses are grammar-constrained to valid JSON.
// A defined tool's open parameters join the builtin call fields here — see
// declareOpenPlanParams.
func harnessToolPlanSchema(registry HarnessToolRegistry) map[string]any {
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"brief", "needsTools", "reason", "toolCalls"},
		"properties": map[string]any{
			"brief":      map[string]any{"type": "string"},
			"needsTools": map[string]any{"type": "boolean"},
			"reason":     map[string]any{"type": "string"},
			"toolCalls": map[string]any{
				"type":     "array",
				"maxItems": 3,
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"name"},
					"properties": map[string]any{
						"name":        map[string]any{"type": "string", "enum": registry.Names()},
						"command":     map[string]any{"type": "string"},
						"args":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"cwd":         map[string]any{"type": "string"},
						"timeoutMs":   map[string]any{"type": "integer"},
						"path":        map[string]any{"type": "string"},
						"content":     map[string]any{"type": "string"},
						"append":      map[string]any{"type": "boolean"},
						"overwrite":   map[string]any{"type": "boolean"},
						"maxBytes":    map[string]any{"type": "integer"},
						"allowBinary": map[string]any{"type": "boolean"},
						// ffmpeg tool inputs (screenshot/split/join, both the
						// video and audio tools; start/end also scope
						// transform_video's speed to a portion; count is
						// screenshot_video's equal-interval batch size and
						// contact_sheet_video's frame count; columns is
						// contact_sheet_video's grid width; transition and
						// transitionDuration are join_videos' crossfade/
						// dissolve/wipe between clips and join_audios'
						// crossfade between recordings). The values are
						// validated per-tool; the schema only frees the
						// grammar to emit them.
						"at":                 map[string]any{"type": "string"},
						"count":              map[string]any{"type": "integer"},
						"start":              map[string]any{"type": "string"},
						"end":                map[string]any{"type": "string"},
						"mode":               map[string]any{"type": "string"},
						"columns":            map[string]any{"type": "integer"},
						"transition":         map[string]any{"type": "string"},
						"transitionDuration": map[string]any{"type": "number"},
						// Local image tool inputs (convert/transform/compose/
						// adjust/optimize — see local_images.go) shared with
						// convert_audio, the format-converting audio sibling
						// (local_ffmpeg.go). Same
						// contract: per-tool validation, grammar freedom here.
						// aspectRatio and scale are shared with generate_image
						// and upscale_image (string shapes there); the geometry
						// params are shared with transform_video, speed is
						// transform_video's playback multiplier (a float), and
						// fadeIn/fadeOut are the single-clip fades transform_video
						// and transform_audio share (fadeTarget narrows
						// transform_video's to the picture or the sound).
						"format":      map[string]any{"type": "string"},
						"quality":     map[string]any{"type": "integer"},
						"aspectRatio": map[string]any{"type": "string"},
						"scale":       map[string]any{"type": "string"},
						"width":       map[string]any{"type": "integer"},
						"height":      map[string]any{"type": "integer"},
						"rotate":      map[string]any{"type": "integer"},
						"flip":        map[string]any{"type": "string"},
						"speed":       map[string]any{"type": "number"},
						"fadeIn":      map[string]any{"type": "number"},
						"fadeOut":     map[string]any{"type": "number"},
						"fadeTarget":  map[string]any{"type": "string"},
						"position":    map[string]any{"type": "string"},
						"opacity":     map[string]any{"type": "integer"},
						"brightness":  map[string]any{"type": "integer"},
						"contrast":    map[string]any{"type": "integer"},
						"saturation":  map[string]any{"type": "integer"},
						"grayscale":   map[string]any{"type": "boolean"},
						"sepia":       map[string]any{"type": "boolean"},
						// convert_subtitles inputs (subtitle.go): the target
						// format rides the shared `format` string above; the
						// optional artifact id names a specific transcript
						// artifact when the newest one isn't the source.
						// compare_documents (document_compare.go) reuses it
						// for the BEFORE document and takes the AFTER one in
						// compareArtifactId.
						"artifactId":        map[string]any{"type": "string"},
						"compareArtifactId": map[string]any{"type": "string"},
						// transcribe_audio inputs: the spoken-language task
						// and hint, the timestamp granularity, and the
						// intent-shaped subtitle flag (a subtitle/caption ask
						// — folds to segment timestamps). Per-tool validated;
						// the schema only frees the grammar to emit them.
						"task":       map[string]any{"type": "string"},
						"language":   map[string]any{"type": "string"},
						"timestamps": map[string]any{"type": "string"},
						"subtitle":   map[string]any{"type": "boolean"},
						// generate_voice input (voice design): the line the
						// designed voice's preview clip speaks; omitted for the
						// tool's default preview line.
						"previewText": map[string]any{"type": "string"},
						// generate_speech input: the delivery tone for models
						// with an emotion control (the MiniMax speech models —
						// the model's own schema enum-checks the value);
						// omitted for the model's default tone.
						"emotion": map[string]any{"type": "string"},
						// voice selects the speaking voice for generate_speech
						// and the target voice for change_voice (a catalog
						// name — the elevenlabs voice-changer takes no prompt,
						// so without this key a format-schema planner could
						// not name a voice at all). HarnessToolCall.Voice
						// always carried it; only the grammar lacked it.
						"voice": map[string]any{"type": "string"},
						// list_voices input: the catalog substring filter.
						"filter": map[string]any{"type": "string"},
						// The generation inputs the per-tool param schemas always
						// declared but this grammar never freed: only the call
						// struct and the kwarg dialect carried them, so a
						// format-schema planner could not express any of them.
						// In one recorded conversation, the user asked for an
						// 8s sound clip, the planner wrote "duration 8s" into
						// the prompt prose because duration had no slot here,
						// the configured "auto" sent nothing, and the endpoint
						// chose 3s. Across the recorded history a format-schema
						// planner put a duration on 0 of 94 length-taking calls
						// against 123 of 149 in native mode, and every
						// duration-loss turn behind the planner note and
						// generate_video's executor recovery was format mode.
						// duration/resolution/fps are the generation dials
						// (generate_video, generate_sound, extend_audio;
						// resolution also generate_image and the video
						// transforms); negativePrompt/style/lyrics/direction
						// the prompt-adjacent steering; loop the seamless-loop
						// request;
						// imageRole/openingFrame/useVideoAs/source/faceFrom the
						// source-role selectors; generateAudio and cloneVoice
						// the pointer toggles (a strict-mode null is "unset",
						// which is why both are pointers); model the per-call
						// endpoint override the tool descriptions name
						// (extend_audio's vocal models). Per-tool validated
						// like every entry here — the grammar only frees them.
						// env is the one call field deliberately left out: see
						// TestHarnessPlanSchemaDeclaresCallFields.
						"model":          map[string]any{"type": "string"},
						"negativePrompt": map[string]any{"type": "string"},
						"generateAudio":  map[string]any{"type": "boolean"},
						"useVideoAs":     map[string]any{"type": "string"},
						"source":         map[string]any{"type": "string"},
						"imageRole":      map[string]any{"type": "string"},
						"openingFrame":   map[string]any{"type": "string"},
						"faceFrom":       map[string]any{"type": "string"},
						"duration":       map[string]any{"type": "string"},
						"resolution":     map[string]any{"type": "string"},
						"fps":            map[string]any{"type": "string"},
						"loop":           map[string]any{"type": "boolean"},
						"style":          map[string]any{"type": "string"},
						"direction":      map[string]any{"type": "string"},
						"lyrics":         map[string]any{"type": "string"},
						"cloneVoice":     map[string]any{"type": "boolean"},
						// add_sound_effects input: the dialogue-preservation
						// toggle (Mirelo SFX). Omitted for the model's own
						// default; false asks for sound effects only.
						"preserveSpeech": map[string]any{"type": "boolean"},
						// replace_character inputs: how many attached images
						// belong to each person being replaced (left to right),
						// and the soundtrack toggle.
						"characterImageCounts": map[string]any{"type": "array", "items": map[string]any{"type": "integer"}},
						"keepAudio":            map[string]any{"type": "boolean"},
					},
				},
			},
		},
	}
	return declareOpenPlanParams(schema, registry)
}

// declareOpenPlanParams frees the registry's open parameters in the plan
// grammar: every parameter a defined tool declares rides the call object flat
// like the builtin fields above, under one shared slot per name (see
// HarnessToolRegistry.openParams). With no defined tool registered the union
// is empty and the grammar is byte-identical to the builtin one.
func declareOpenPlanParams(schema map[string]any, registry HarnessToolRegistry) map[string]any {
	if len(registry.openParams) == 0 {
		return schema
	}
	properties, ok := planSchemaCallItemProperties(schema)
	if !ok {
		return schema
	}
	for name, paramSchema := range registry.openParams {
		properties[name] = paramSchema
	}
	return schema
}

// planSchemaCallItemProperties returns the plan grammar's toolCalls item
// properties — the map a call's flat parameter keys are declared in.
func planSchemaCallItemProperties(schema map[string]any) (map[string]any, bool) {
	root, ok := schema["properties"].(map[string]any)
	if !ok {
		return nil, false
	}
	toolCalls, ok := root["toolCalls"].(map[string]any)
	if !ok {
		return nil, false
	}
	items, ok := toolCalls["items"].(map[string]any)
	if !ok {
		return nil, false
	}
	properties, ok := items["properties"].(map[string]any)
	return properties, ok
}

// preparedResponseRequest builds the ChatRequest sent to the final response
// model. attachedImage is the turn's resolved source image (current-turn
// attachment or the most recent image in history, including model-generated
// ones); when the last user message carries no image of its own, it is injected
// there so a vision-capable primary model can see — and be asked about — an
// image the model produced in an earlier turn (e.g. "describe the image you
// just generated"). It is injected as an Images entry on the last user message
// to match the shape adapters expect, and before stripUnsupportedMedia so the
// same capability logic that governs user-attached images governs it.
func (h *HarnessEngine) preparedResponseRequest(ctx context.Context, req ChatRequest, responseModel, responseProvider string, preparation HarnessPreparedTurn, attachedImages []string) (ChatRequest, int) {
	responseReq := req
	responseReq.Model = responseModel
	responseReq.Provider = responseProvider
	responseReq.System = req.System
	messages := append([]ChatMessage{}, req.Messages...)
	// The request's index, before the code-authored notes below join the
	// stream as role:"user" messages: the history truncation pins it.
	requestIndex := lastUserMessageIndex(messages)
	// If the turn resolved source images from history (e.g. a model-generated
	// image from an earlier turn) but the last user message has none, attach
	// them so a vision-capable response model can answer questions about them.
	// A genuinely-attached current-turn image already rides on the last user
	// message, so the len()==0 guard avoids duplicating it. All images are
	// forwarded; nothing is dropped to [0].
	if i := lastUserMessageIndex(messages); i >= 0 && len(messages[i].Images) == 0 {
		for _, img := range attachedImages {
			if img = strings.TrimSpace(img); img != "" {
				messages[i].Images = append(messages[i].Images, img)
			}
		}
	}
	// Strip user-attached media the response model cannot accept, so a request
	// is never rejected with a modality error (e.g. sending input_audio to
	// mistral-large on OpenRouter, whose input_modalities are text+image+file,
	// or sending an attached image to a text-only Ollama model, which rejects
	// it with 400 "this model does not support image input" rather than
	// silently dropping the bytes — one recorded conversation lost an entire
	// motion-control turn's reply that way). Both checks are capability-based
	// and permissive on a lookup miss (avoid breaking a working path on a
	// lookup failure); see stripUnsupportedMedia for the provider-specific
	// rules.
	h.stripUnsupportedMedia(messages, responseModel, responseProvider, req.BaseURL)
	// Convert image formats the response model cannot decode (model_image_
	// compat.go) AFTER the strip, so images a text-only model never sees don't
	// pay for a sips conversion. This is the vision boundary: a HEIC/AVIF/
	// TIFF/BMP/JP2 attachment — accepted and persisted as-is because sips and
	// the local tools read it — is re-encoded to JPEG just for this call.
	for i := range messages {
		if len(messages[i].Images) > 0 {
			messages[i].Images = ensureModelSafeImages(ctx, h.config, messages[i].Images)
		}
	}
	// The tool-evidence note is delivered in the message stream rather than
	// appended to the system prompt: a per-turn note in message #0 would
	// invalidate the entire prefix cache on every tooled turn. The evidence
	// message is the natural carrier; when tools ran but the plan was invalid,
	// or no tools ran at all, the note still needs to reach the model, so it
	// gets its own trailing user message in those cases.
	note := toolEvidenceNote(preparation)
	if len(preparation.ToolResults) > 0 {
		messages = append(messages, toolEvidenceUserMessage(preparation.ToolResults))
		if note != "" {
			messages[len(messages)-1].Content = note + "\n\n" + messages[len(messages)-1].Content
		}
	} else if note != "" {
		messages = append(messages, ChatMessage{Role: "user", Content: note})
	}
	// The project's instruction block rides the same trailing-note channel
	// when tools ran: the primary model learns the conventions the planner
	// applied (shape, style) so its answer acknowledges them rather than
	// contradicting the delivered media. See projectInstructionsEvidenceNote
	// for why un-tooled turns stay note-free.
	if evidenceNote := projectInstructionsEvidenceNote(req.ProjectNotes); evidenceNote != "" && len(preparation.ToolResults) > 0 {
		messages = append(messages, ChatMessage{Role: "user", Content: evidenceNote})
	}
	// An @-mentioned saved revision rides the same trailing-note channel: the
	// primary model cannot open the project file, so its outline — and what
	// the model can and cannot do with it — is delivered as a note
	// (editor_reference.go).
	if note := editorEvidenceNote(req); note != "" {
		messages = append(messages, ChatMessage{Role: "user", Content: note})
	}
	// A local media edit with no ffmpeg CLI rides its own trailing user
	// message, mirroring the no-tools note path: the final model learns why the
	// edit cannot happen and what to tell the user. The image-edit note (a
	// missing sips/ImageMagick backend) rides the same channel.
	if preparation.LocalMediaEditUnavailable {
		messages = append(messages, ChatMessage{Role: "user", Content: localMediaEditUnavailableNote})
	}
	if preparation.LocalImageEditNote != "" {
		messages = append(messages, ChatMessage{Role: "user", Content: preparation.LocalImageEditNote})
	}
	// A generation request with no configured generate_* tool rides the same
	// trailing-note channel: the final model learns the media cannot be produced
	// and what to tell the user, instead of inventing a queued-render reply.
	if preparation.MediaGenUnavailable {
		if note := mediaGenUnavailableNote(preparation.MediaGenMode, airplaneModeActive(h.config), resolveSpeechProvider(h.config), resolveAudioProvider(h.config)); note != "" {
			messages = append(messages, ChatMessage{Role: "user", Content: note})
		}
	}
	// A voice-change ask with no voice changer registered rides the same
	// channel: the final model learns why the clip cannot be re-voiced here
	// and what to tell the user, instead of narrating a conversion that never
	// ran.
	if preparation.VoiceChangeUnavailable {
		messages = append(messages, ChatMessage{Role: "user", Content: voiceChangeUnavailableNote(airplaneModeActive(h.config))})
	}
	// A document-mode turn whose authoring pass produced the document rides
	// the same trailing-note channel: the final model learns the artifact is
	// delivered beneath the reply and summarizes rather than re-types it.
	if note := documentAuthoredEvidenceNote(preparation.DocumentAuthored); note != "" {
		messages = append(messages, ChatMessage{Role: "user", Content: note})
	}
	numCtx := h.numCtx()
	truncatedMessages := truncateChatHistoryKeeping(messages, historyBudgetChars(numCtx, responseReq.System, numCtx/4), requestIndex)
	responseReq.Messages = truncatedMessages
	responseReq.Options = withNumCtx(req.Options, numCtx)
	return responseReq, len(messages) - len(truncatedMessages)
}

// stripUnsupportedMedia removes user-attached media bytes from messages in
// place when the response model cannot accept them, so the final call is never
// rejected with a modality error:
//
//   - OpenRouter: audio/video bytes are stripped when the model's published
//     input_modalities (architecture) lack them. Images are never stripped
//     there — chat models on OpenRouter are near-universally multimodal, and a
//     false-negative strip would silently break image-input turns.
//   - Ollama: images are stripped when /api/show reports no "vision"
//     capability. Ollama does NOT silently drop image input for text-only
//     models — it rejects the whole request with 400 "this model does not
//     support image input" (a motion-control turn with an attached PNG died at
//     the final-response call on text-only gemma4, taking the tool-failure
//     explanation with it).
//
// Both lookups are permissive on failure — a lookup miss leaves media intact,
// preferring a possible rejection over dropping media a model could have
// handled. Audio and video need no Ollama handling here: audio attachments are
// rejected before the turn runs on non-OpenRouter providers, and video is
// tool-only (no adapter ever emits it as model input).
func (h *HarnessEngine) stripUnsupportedMedia(messages []ChatMessage, model, provider, baseURL string) {
	if h.app == nil {
		return
	}
	switch provider {
	case "openrouter":
		client, ok := h.app.openRouterClient()
		if !ok {
			return
		}
		caps, err := client.ModelCapabilities(context.Background(), strings.TrimSpace(model))
		if err != nil {
			return // lookup miss — leave media intact (permissive)
		}
		if !caps.acceptsInputModality("audio") {
			for i := range messages {
				messages[i].Audios = nil
			}
		}
		if !caps.acceptsInputModality("video") {
			for i := range messages {
				messages[i].Videos = nil
			}
		}
	case "ollama":
		model = strings.TrimSpace(model)
		if model == "" || !messagesHaveImages(messages) {
			return
		}
		if baseURL == "" {
			baseURL = h.config.Providers.Ollama.BaseURL
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		show, err := h.app.ollamaClient(baseURL).ShowModel(ctx, model)
		if err != nil {
			return // lookup miss — leave images intact (permissive)
		}
		if !show.SupportsVision() {
			for i := range messages {
				messages[i].Images = nil
			}
		}
	}
}

// messagesHaveImages reports whether any message carries image bytes, so the
// Ollama vision lookup (one /api/show roundtrip) only runs when there is an
// image to gate.
func messagesHaveImages(messages []ChatMessage) bool {
	for _, msg := range messages {
		if len(msg.Images) > 0 {
			return true
		}
	}
	return false
}

// toolObservationsPrefix labels tool results carried in a user-role message.
// Shared with the OpenRouter adapter (openRouterMessages), which rewrites
// tool-role messages the OpenAI wire format cannot express, so both paths
// present observations to a model in the same vocabulary.
const toolObservationsPrefix = "[Tool observations]\n"

// toolEvidenceUserMessage renders tool results as a single user-role message
// so that providers enforcing strict role ordering (e.g. Mistral via
// OpenRouter) never see a bare "tool" role after a "user" role. The primary
// model is not doing native tool-calling — it receives observations as
// evidence — so a user message is the semantically correct container.
func toolEvidenceUserMessage(results []HarnessToolResult) ChatMessage {
	observations := toolResultMessages(results)
	parts := make([]string, 0, len(observations))
	for _, msg := range observations {
		parts = append(parts, msg.Content)
	}
	return ChatMessage{
		Role:    "user",
		Content: toolObservationsPrefix + strings.Join(parts, "\n\n"),
	}
}

// toolEvidenceNote returns the per-turn note describing what the harness did
// (ran tools, produced an invalid plan, or both). It is delivered in the
// message stream — prepended to the tool-evidence user message when tools ran,
// or as its own trailing user message otherwise — never appended to the system
// prompt, because a per-turn change in message #0 invalidates the entire
// prefix cache.
func toolEvidenceNote(preparation HarnessPreparedTurn) string {
	switch {
	case len(preparation.PlanValidationErrors) > 0 && len(preparation.ToolResults) > 0:
		return invalidPlanAfterToolsSystemNote
	case len(preparation.PlanValidationErrors) > 0:
		return invalidPlanSystemNote
	case len(preparation.ToolResults) > 0:
		return toolEvidenceSystemNote
	default:
		return ""
	}
}

// toolResultMessages renders tool results as role:"tool" messages so models
// receive observations in the message stream rather than the system prompt.
// Oversized results are cut down for the message only; history and telemetry
// keep the full result.
func toolResultMessages(results []HarnessToolResult) []ChatMessage {
	return buildToolResultMessages(results, 0)
}

// plannerEvidenceReservedTokens is the prompt overhead a planning round pays
// before any conversation or evidence: the tool catalog (native tool-calling
// expands the schemas into the template — ~5K tokens) plus system framing,
// the user turn, and the prior round's plan echo. The evidence budget below
// subtracts it so a replan round cannot crowd the planner's instructions out
// of the window.
const plannerEvidenceReservedTokens = 6144

// plannerEvidenceMinBudgetChars is the floor for the evidence budget — a very
// small num_ctx still carries this much evidence rather than none.
const plannerEvidenceMinBudgetChars = 4 * 1024

// plannerEvidenceBudgetChars converts the context window into a total
// character budget for one planning round's tool evidence (~4 chars/token).
// With the old 8,192 default this is ~8KB; at the 16,384 default it is ~40KB
// — enough that ordinary turns never touch it, while a pathological stack of
// huge results still gets compacted instead of overflowing.
func plannerEvidenceBudgetChars(numCtx int) int {
	budget := (numCtx - plannerEvidenceReservedTokens) * 4
	if budget < plannerEvidenceMinBudgetChars {
		return plannerEvidenceMinBudgetChars
	}
	return budget
}

// buildToolResultMessages renders tool results as role:"tool" messages (see
// toolResultMessages) under an optional cross-result budget. Individual
// results are capped at toolResultMessageMaxChars; when totalBudget > 0 and
// the marshaled results together exceed it, the largest result is compacted
// to ever-smaller sizes until the sum fits (or everything reaches the floor —
// overflowing is still better than erasing evidence entirely). Ollama's
// overflow behavior is front truncation, which silently drops the planner's
// instructions (10,857 prompt tokens against an 8,192 num_ctx), so the only
// safe direction is to keep evidence inside the window.
func buildToolResultMessages(results []HarnessToolResult, totalBudget int) []ChatMessage {
	contents := make([][]byte, len(results))
	total := 0
	for i, result := range results {
		content, err := json.Marshal(toolResultMessageView(result))
		if err != nil {
			content = []byte(fmt.Sprintf(`{"name":%q,"status":"failed","error":"tool result could not be serialized"}`, result.Name))
		}
		if len(content) > toolResultMessageMaxChars {
			content = compactToolResultMessageTo(toolResultMessageView(result), string(content), toolResultMessageMaxChars)
		}
		contents[i] = content
		total += len(content)
	}
	for totalBudget > 0 && total > totalBudget {
		largest := -1
		for i := range contents {
			if largest < 0 || len(contents[i]) > len(contents[largest]) {
				largest = i
			}
		}
		target := len(contents[largest]) / 2
		if largest < 0 || target < 1024 {
			break // every result is at the floor; keep the evidence rather than erase it
		}
		compacted := compactToolResultMessageTo(toolResultMessageView(results[largest]), string(contents[largest]), target)
		if len(compacted) >= len(contents[largest]) {
			break // no progress possible
		}
		total += len(compacted) - len(contents[largest])
		contents[largest] = compacted
	}
	messages := make([]ChatMessage, 0, len(results))
	for _, content := range contents {
		messages = append(messages, ChatMessage{Role: "tool", Content: string(content)})
	}
	return messages
}

// toolResultMessageView copies a result with media slices stripped (temp-file
// refs and base64 payloads never enter model context) and the error sanitized
// (a failed media tool can carry a raw downstream error that embeds a
// megabyte of base64 — e.g. fal echoing back the submitted data URI in a 422.
// Left intact it both bloats the model's context and invites the final model
// to over-read the raw field name as a user instruction
// ("video_url: Field required" became "you need to attach a video").
func toolResultMessageView(result HarnessToolResult) HarnessToolResult {
	messageResult := result
	if typed, ok := result.Result.(ToolImageResult); ok {
		typed.Images = nil
		messageResult.Result = typed
	}
	if typed, ok := result.Result.(ToolVideoResult); ok {
		typed.Videos = nil
		messageResult.Result = typed
	}
	if typed, ok := result.Result.(ToolAudioResult); ok {
		typed.Audios = nil
		messageResult.Result = typed
	}
	if typed, ok := result.Result.(ToolTranscribeResult); ok {
		typed.Transcripts = nil
		messageResult.Result = typed
	}
	if typed, ok := result.Result.(ToolConvertSubtitlesResult); ok {
		typed.Transcripts = nil
		messageResult.Result = typed
	}
	messageResult.Error = sanitizeToolErrorForModel(result.Error)
	return messageResult
}

// toolErrorMaxChars caps a tool error string before it enters model context.
// Downstream errors (fal, HTTP) are diagnostic, not instructions — the model
// only needs enough to report the failure honestly, not a full request echo.
const toolErrorMaxChars = 600

// dataURIPattern matches inline data URIs (data:<mime>;base64,...) so they can
// be collapsed before a tool error reaches the model. fal echoes submitted
// media back inside its error bodies, so an unsanitized error can carry the
// entire attached media payload as base64.
var dataURIPattern = regexp.MustCompile(`data:[a-zA-Z0-9.+-]+/[a-zA-Z0-9.+-]+;base64,[A-Za-z0-9+/=]+`)

// sanitizeToolErrorForModel strips inline data URIs from a tool error and caps
// its length, returning a model-safe diagnostic. The original error is still
// recorded verbatim on the harness step (HarnessStep.Error) for debugging; this
// only governs what the final model sees as evidence.
func sanitizeToolErrorForModel(errorText string) string {
	errorText = strings.TrimSpace(errorText)
	if errorText == "" {
		return ""
	}
	errorText = dataURIPattern.ReplaceAllString(errorText, "<inline-media-omitted>")
	return truncateRunes(errorText, toolErrorMaxChars)
}

func compactToolResultMessage(result HarnessToolResult, fullJSON string) []byte {
	return compactToolResultMessageTo(result, fullJSON, toolResultMessageMaxChars)
}

// compactToolResultMessageTo truncates a marshaled tool result to maxChars
// (with headroom for the wrapper) and marks the summary so the model knows
// the observation was cut down. compactToolResultMessage is the standard
// per-result cap; the evidence budget calls this with smaller targets.
func compactToolResultMessageTo(result HarnessToolResult, fullJSON string, maxChars int) []byte {
	preview := truncateRunes(fullJSON, maxChars-512)
	compact := HarnessToolResult{
		Name:    result.Name,
		Status:  result.Status,
		Summary: strings.TrimSpace(result.Summary + " (result truncated to fit the model context)"),
		Result:  preview,
		Error:   result.Error,
	}
	content, err := json.Marshal(compact)
	if err != nil {
		return []byte(fmt.Sprintf(`{"name":%q,"status":%q,"summary":"tool result was too large to include"}`, result.Name, result.Status))
	}
	return content
}

func formatHarnessPreparationThinking(preparation HarnessPreparedTurn) string {
	var parts []string
	for _, round := range preparation.Rounds {
		prefix := fmt.Sprintf("Harness preparation %d", round.Iteration)
		if text := strings.TrimSpace(round.Brief); text != "" {
			parts = append(parts, "### "+prefix+"\n\n"+text)
		}
		if strings.TrimSpace(round.Reason) != "" {
			parts = append(parts, fmt.Sprintf("### Tool decision %d\n\n%s", round.Iteration, round.Reason))
		}
		if len(round.PlanValidationErrors) > 0 {
			parts = append(parts, fmt.Sprintf("### Harness plan validation %d\n\n%s", round.Iteration, validationErrorsMarkdown(round.PlanValidationErrors)))
		}
		if len(round.ToolCalls) > 0 {
			if data, err := json.MarshalIndent(round.ToolCalls, "", "  "); err == nil {
				parts = append(parts, fmt.Sprintf("### Tool plan %d\n\n```json\n%s\n```", round.Iteration, string(data)))
			}
		}
		if len(round.ToolResults) > 0 {
			// Sanitize each result's error before it enters the model-facing
			// thinking note. round.ToolResults carries the verbatim error (kept
			// for harness telemetry on run.Steps[].Tools), but a failed media
			// tool's downstream error can embed a megabyte of base64 — e.g. fal
			// echoing the submitted data URI back in a 422. The role:"tool"
			// message path already sanitizes (harness.go ~line 1793); this
			// closes the parallel leak through the thinking note, which
			// re-marshals the raw results verbatim.
			sanitized := make([]HarnessToolResult, len(round.ToolResults))
			for i, r := range round.ToolResults {
				sanitized[i] = r
				sanitized[i].Error = sanitizeToolErrorForModel(r.Error)
			}
			if data, err := json.MarshalIndent(sanitized, "", "  "); err == nil {
				parts = append(parts, fmt.Sprintf("### Tool results %d\n\n```json\n%s\n```", round.Iteration, string(data)))
			}
		}
		if text := strings.TrimSpace(round.Completion.Thinking); text != "" {
			parts = append(parts, fmt.Sprintf("### Harness model thinking %d\n\n%s", round.Iteration, text))
		}
	}
	return strings.Join(parts, "\n\n")
}

func validationErrorsMarkdown(errors []string) string {
	lines := make([]string, 0, len(errors))
	for _, err := range errors {
		if text := strings.TrimSpace(err); text != "" {
			lines = append(lines, "- "+text)
		}
	}
	return strings.Join(lines, "\n")
}

func parseHarnessToolPlanWithRegistry(content string, registry HarnessToolRegistry) (HarnessToolPlan, []string) {
	return decodeAndValidateHarnessToolPlan(stripJSONFence(content), registry)
}

// stripJSONFence tolerates a single markdown code fence around an otherwise
// structured-output JSON response.
func stripJSONFence(content string) string {
	trimmed := strings.TrimSpace(content)
	if !strings.HasPrefix(trimmed, "```") {
		return trimmed
	}
	withoutOpen := trimmed[3:]
	if newline := strings.Index(withoutOpen, "\n"); newline >= 0 {
		withoutOpen = withoutOpen[newline+1:]
	}
	if end := strings.LastIndex(withoutOpen, "```"); end >= 0 {
		withoutOpen = withoutOpen[:end]
	}
	return strings.TrimSpace(withoutOpen)
}

// toolCodeDialectToToolCalls extracts tool calls from the "code execution"
// dialect some models emit instead of the JSON plan schema — notably Gemini via
// OpenRouter. The dialect appears as a JSON array of
// {"tool_code": "print(atelier_tools.generate_image(prompt='...', aspect_ratio='16:9'))"}
// or as bare print(generate_image(...)) in prose. Only calls naming a tool in the
// registry are recovered; unknown names (print, len, etc.) are ignored. Returns
// nil when no recoverable calls are found, so the caller falls through to the
// normal parse-failure path.
func toolCodeDialectToToolCalls(content string, registry HarnessToolRegistry) []HarnessToolCall {
	calls := bracketedDialectToToolCalls(content, registry, '(', ')', matchParen)
	// Brace shorthand: some models emit `generate_video{content: "...", duration: 3}`
	// (optionally prefixed `call:`) instead of paren kwargs. In one recorded
	// turn, a tools-capable Gemma on OpenRouter returned no native tool_calls
	// and wrote the call as this shorthand in content. kwargPattern accepts
	// both ':' and '=' separators, so the same arg parser handles the body.
	calls = append(calls, bracketedDialectToToolCalls(content, registry, '{', '}', matchBrace)...)
	// Anthropic XML tool blocks: <invoke name="NAME"><parameter name="k">v</parameter>…
	// In one recorded turn the planner emitted the correct call in this markup
	// instead of the plan JSON.
	calls = append(calls, xmlToolBlockToToolCalls(content, registry)...)
	if len(calls) == 0 {
		return nil
	}
	return calls
}

// bracketedDialectToToolCalls recovers `name(<args>)` or `name{<args>}` call
// forms whose name is a registered tool. A namespace prefix (default_api.,
// atelier_tools.) is naturally skipped because the name is anchored to the
// opening bracket. matchClose finds the balanced closing bracket so nested
// brackets and quoted strings inside the args don't cut the body short.
func bracketedDialectToToolCalls(content string, registry HarnessToolRegistry, open, close byte, matchClose func(string, int) int) []HarnessToolCall {
	callRe := regexp.MustCompile(`(?im)([A-Za-z_]+)\s*` + regexp.QuoteMeta(string(open)))
	indices := callRe.FindAllStringSubmatchIndex(content, -1)
	if len(indices) == 0 {
		return nil
	}
	var calls []HarnessToolCall
	for _, idx := range indices {
		name := canonicalToolName(content[idx[2]:idx[3]])
		if _, ok := registry.Get(name); !ok {
			continue
		}
		argsEnd := matchClose(content, idx[1]-1)
		if argsEnd < 0 {
			continue
		}
		call := HarnessToolCall{Name: name}
		applyKwargs(&call, content[idx[1]:argsEnd])
		calls = append(calls, call)
	}
	return calls
}

var xmlInvokeRe = regexp.MustCompile(`(?is)<invoke\s+name="([^"]+)"\s*>(.*?)</invoke>`)
var xmlParameterRe = regexp.MustCompile(`(?is)<parameter\s+name="([^"]+)"\s*>(.*?)</parameter>`)

// xmlToolBlockToToolCalls recovers Anthropic-style tool markup —
// <invoke name="NAME"><parameter name="k">v</parameter>…</invoke> — into tool
// calls whose name is registered. Parameter values are used verbatim (trimmed),
// since this dialect does not quote them.
func xmlToolBlockToToolCalls(content string, registry HarnessToolRegistry) []HarnessToolCall {
	var calls []HarnessToolCall
	for _, invoke := range xmlInvokeRe.FindAllStringSubmatch(content, -1) {
		name := canonicalToolName(strings.TrimSpace(invoke[1]))
		if _, ok := registry.Get(name); !ok {
			continue
		}
		call := HarnessToolCall{Name: name}
		for _, param := range xmlParameterRe.FindAllStringSubmatch(invoke[2], -1) {
			setToolCallField(&call, strings.TrimSpace(param[1]), strings.TrimSpace(param[2]))
		}
		calls = append(calls, call)
	}
	return calls
}

// matchBrace is the {} counterpart of matchParen: it returns the index of the
// balanced closing brace for the brace at openIdx, honoring quoted strings so a
// "}" inside a string value does not close the block early. -1 when unbalanced.
func matchBrace(s string, openIdx int) int {
	depth := 0
	inSingle, inDouble := false, false
	for i := openIdx; i < len(s); i++ {
		switch {
		case inSingle:
			if s[i] == '\'' {
				inSingle = false
			}
		case inDouble:
			if s[i] == '"' {
				inDouble = false
			}
		case s[i] == '\'':
			inSingle = true
		case s[i] == '"':
			inDouble = true
		case s[i] == '{':
			depth++
		case s[i] == '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// matchParen returns the index of the ")" that closes the "(" at openIdx,
// honoring single/double-quoted strings and nested parentheses. Returns -1 if no
// match is found (unbalanced).
func matchParen(s string, openIdx int) int {
	depth := 0
	inSingle, inDouble := false, false
	for i := openIdx; i < len(s); i++ {
		switch {
		case inSingle:
			if s[i] == '\'' {
				inSingle = false
			}
		case inDouble:
			if s[i] == '"' {
				inDouble = false
			}
		case s[i] == '\'':
			inSingle = true
		case s[i] == '"':
			inDouble = true
		case s[i] == '(':
			depth++
		case s[i] == ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

var kwargPattern = regexp.MustCompile(`([A-Za-z_]+)\s*[:=]\s*('([^']*)'|"([^"]*)"|(-?[0-9.]+)|(true|false|null))`)

// applyKwargs parses key=value pairs from a call's argument string (Python-style
// kwargs) and maps them onto the HarnessToolCall fields. Both the JSON field
// names (content, aspectRatio) and Python-style names (prompt, aspect_ratio) are
// accepted, since observed dialects use both. A key none of the builtin fields
// answer to becomes an open parameter (call.Params), so the dialects fill a
// defined tool's parameters the way a JSON plan would.
func applyKwargs(call *HarnessToolCall, args string) {
	for _, m := range kwargPattern.FindAllStringSubmatch(args, -1) {
		// The regex captures the value four ways (single-quoted, double-quoted,
		// numeric, boolean/null); take the first non-empty one. A bare null
		// means the planner omitted the value — leave the field untouched.
		raw := ""
		for _, group := range m[3:7] {
			if group != "" {
				raw = group
				break
			}
		}
		if raw == "null" {
			continue
		}
		setToolCallField(call, m[1], raw)
	}
}

// setToolCallField maps a single key/value pair onto the HarnessToolCall,
// accepting both JSON field names (content, aspectRatio) and Python-style names
// (prompt, aspect_ratio). Shared by applyKwargs (paren/brace kwarg dialects) and
// the XML tool-block recovery so all dialects fill the same fields identically.
// A key no builtin field answers to lands in call.Params as an open parameter.
func setToolCallField(call *HarnessToolCall, key, raw string) {
	switch key {
	case "content", "prompt":
		call.Content = raw
	case "negative_prompt", "negativePrompt":
		call.NegativePrompt = raw
	case "aspect_ratio", "aspectRatio":
		call.AspectRatio = raw
	case "duration":
		call.Duration = raw
	case "resolution":
		call.Resolution = raw
	case "voice":
		call.Voice = raw
	case "filter":
		call.Filter = raw
	case "emotion":
		call.Emotion = raw
	case "preview_text", "previewText":
		call.PreviewText = raw
	case "language":
		call.Language = raw
	case "task":
		call.Task = raw
	case "timestamps":
		call.Timestamps = raw
	case "subtitle":
		call.Subtitle = raw == "true"
	case "scale":
		call.Scale = raw
	case "artifact_id", "artifactId":
		call.ArtifactID = raw
	case "compare_artifact_id", "compareArtifactId":
		call.CompareArtifactID = raw
	case "command":
		call.Command = raw
	case "path":
		call.Path = raw
	case "model":
		call.Model = raw
	case "cwd":
		call.Cwd = raw
	case "loop":
		call.Loop = raw == "true"
	case "preserve_speech", "preserveSpeech":
		preserve := raw == "true"
		call.PreserveSpeech = &preserve
	case "keep_audio", "keepAudio":
		keep := raw == "true"
		call.KeepAudio = &keep
	case "character_image_counts", "characterImageCounts":
		call.CharacterImageCounts = parseCharacterImageCounts(raw)
	case "append":
		call.Append = raw == "true"
	case "overwrite":
		call.Overwrite = raw == "true"
	case "allow_binary", "allowBinary":
		call.AllowBinary = raw == "true"
	case "at":
		call.At = raw
	case "start":
		call.Start = raw
	case "end":
		call.End = raw
	case "mode":
		call.Mode = raw
	case "format":
		call.Format = raw
	case "flip":
		call.Flip = raw
	case "position":
		call.Position = raw
	case "quality":
		call.Quality = kwargInt(raw)
	case "width":
		call.Width = kwargInt(raw)
	case "height":
		call.Height = kwargInt(raw)
	case "rotate":
		call.Rotate = kwargInt(raw)
	case "speed":
		call.Speed = kwargFloat(raw)
	case "fade_in", "fadeIn":
		call.FadeIn = kwargFloat(raw)
	case "fade_out", "fadeOut":
		call.FadeOut = kwargFloat(raw)
	case "fade_target", "fadeTarget":
		call.FadeTarget = raw
	case "opacity":
		call.Opacity = kwargInt(raw)
	case "brightness":
		call.Brightness = kwargInt(raw)
	case "contrast":
		call.Contrast = kwargInt(raw)
	case "saturation":
		call.Saturation = kwargInt(raw)
	case "grayscale":
		call.Grayscale = raw == "true"
	case "sepia":
		call.Sepia = raw == "true"
	case "count":
		call.Count = kwargInt(raw)
	case "columns":
		call.Columns = kwargInt(raw)
	default:
		setUnrecognizedParam(call, key, raw)
	}
}

// kwargInt reads a kwargs integer value; an unparseable value yields 0 so
// per-tool validation (not the parser) produces the correction message.
func kwargInt(raw string) int {
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0
	}
	return value
}

// kwargFloat reads a kwargs float value. A trailing "x" (as in speed='3x') is
// tolerated; an unparseable value yields 0 so per-tool validation (not the
// parser) produces the correction message.
func kwargFloat(raw string) float64 {
	trimmed := strings.TrimSpace(raw)
	trimmed = strings.TrimSuffix(strings.TrimSuffix(trimmed, "x"), "X")
	value, err := strconv.ParseFloat(trimmed, 64)
	if err != nil {
		return 0
	}
	return value
}

func decodeAndValidateHarnessToolPlan(candidate string, registry HarnessToolRegistry) (HarnessToolPlan, []string) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(candidate), &raw); err != nil {
		// JSON parse failed. Some models (notably Gemini via OpenRouter) persist
		// in their native "code execution" dialect — a JSON array of
		// {"tool_code": "print(atelier_tools.generate_image(prompt='...', aspect_ratio='16:9'))"}
		// or bare print(generate_image(...)) — regardless of the strict
		// json_schema and the correction messages. Rather than fail the turn,
		// recover by extracting the calls from that dialect into the harness's
		// toolCalls shape. In one recorded turn, gemini-2.5-flash emitted
		// tool_code for all three planning rounds and produced zero images.
		if calls := toolCodeDialectToToolCalls(candidate, registry); len(calls) > 0 {
			plan := HarnessToolPlan{
				Brief:      "recovered from tool_code dialect",
				NeedsTools: true,
				Reason:     "planner emitted tool_code dialect; calls recovered",
				ToolCalls:  calls,
			}
			return plan, validateHarnessToolPlan(plan, registry)
		}
		return HarnessToolPlan{}, []string{"plan JSON could not be parsed: " + err.Error()}
	}
	errors := validateHarnessPlanKeys(raw)
	var plan HarnessToolPlan
	if data, ok := raw["brief"]; ok {
		if err := json.Unmarshal(data, &plan.Brief); err != nil {
			errors = append(errors, "brief must be a string")
		}
	}
	if data, ok := raw["needsTools"]; ok {
		if err := json.Unmarshal(data, &plan.NeedsTools); err != nil {
			errors = append(errors, "needsTools must be a boolean")
		}
	}
	if data, ok := raw["reason"]; ok {
		if err := json.Unmarshal(data, &plan.Reason); err != nil {
			errors = append(errors, "reason must be a string")
		}
	}
	if data, ok := raw["toolCalls"]; ok {
		errors = append(errors, decodeHarnessToolCalls(data, &plan.ToolCalls)...)
	}
	// Empty-but-valid recovery: some models (notably Ollama's grammar-enforced
	// structured output) return schema-valid JSON with an empty toolCalls array
	// while the real call sits in a text field as a dialect. Rather than exhaust
	// on "emits no tool call", salvage it from the raw candidate the same way the
	// parse-failure branch above does (two recorded turns emitted the correct
	// call in a non-JSON dialect).
	if plan.NeedsTools && len(plan.ToolCalls) == 0 {
		if recovered := toolCodeDialectToToolCalls(candidate, registry); len(recovered) > 0 {
			plan.ToolCalls = recovered
		}
	}
	errors = append(errors, validateHarnessToolPlan(plan, registry)...)
	return plan, errors
}

// decodeHarnessToolCalls reports per-element errors when toolCalls is a valid
// array whose elements fail to decode, so the planner model learns which field
// was wrong instead of a blanket "must be an array" message.
func decodeHarnessToolCalls(data json.RawMessage, calls *[]HarnessToolCall) []string {
	if err := json.Unmarshal(data, calls); err == nil {
		canonicalizeToolCallNames(*calls)
		return nil
	}
	var elements []json.RawMessage
	if json.Unmarshal(data, &elements) != nil {
		return []string{"toolCalls must be an array of tool call objects"}
	}
	var problems []string
	// json fills the fields it can before reporting a type error, so
	// partially-decoded calls stay in the plan and downstream validation
	// keeps the original indexes.
	decoded := make([]HarnessToolCall, len(elements))
	for index, element := range elements {
		if err := json.Unmarshal(element, &decoded[index]); err != nil {
			problems = append(problems, describeHarnessToolCallDecodeError(index, err))
		}
	}
	*calls = decoded
	return problems
}

func describeHarnessToolCallDecodeError(index int, err error) string {
	prefix := fmt.Sprintf("toolCalls[%d]", index)
	var typeErr *json.UnmarshalTypeError
	if !errors.As(err, &typeErr) || typeErr.Field == "" {
		return prefix + " must be a tool call object"
	}
	message := fmt.Sprintf("%s.%s must be %s, got %s", prefix, typeErr.Field, friendlyJSONFieldType(typeErr.Type.String()), typeErr.Value)
	if typeErr.Field == "args" && typeErr.Value == "object" {
		message += "; tool parameters like path go directly on the call object, not nested under args"
	}
	return message
}

func friendlyJSONFieldType(goType string) string {
	switch goType {
	case "string":
		return "a string"
	case "bool":
		return "a boolean"
	case "int":
		return "a number"
	case "[]string":
		return "an array of strings"
	case "map[string]string":
		return "an object with string values"
	}
	return "a " + goType + " value"
}

func validateHarnessPlanKeys(raw map[string]json.RawMessage) []string {
	allowed := map[string]bool{
		"brief":      true,
		"needsTools": true,
		"reason":     true,
		"toolCalls":  true,
	}
	required := []string{"brief", "needsTools", "reason", "toolCalls"}
	var errors []string
	for _, key := range required {
		if _, ok := raw[key]; !ok {
			errors = append(errors, key+" is required")
		}
	}
	for key := range raw {
		if !allowed[key] {
			errors = append(errors, "unknown field "+key)
		}
	}
	return errors
}

func validateHarnessToolPlan(plan HarnessToolPlan, registry HarnessToolRegistry) []string {
	var errors []string
	if strings.TrimSpace(plan.Brief) == "" {
		errors = append(errors, "brief is required")
	}
	if strings.TrimSpace(plan.Reason) == "" {
		errors = append(errors, "reason is required")
	}
	if !plan.NeedsTools && len(plan.ToolCalls) > 0 {
		errors = append(errors, "toolCalls must be empty when needsTools is false")
	}
	if plan.NeedsTools && len(plan.ToolCalls) == 0 {
		errors = append(errors, "toolCalls must include at least one call when needsTools is true")
	}
	if len(plan.ToolCalls) > 3 {
		errors = append(errors, "toolCalls may contain at most 3 calls")
	}
	for index, call := range plan.ToolCalls {
		errors = append(errors, validateHarnessToolCall(index, call, registry)...)
	}
	return errors
}

// toolNameAliases maps tool names small models commonly hallucinate onto the
// real tool. extend_video is the recurring one: models invent it from the
// extend_audio sibling in the catalog, but generate_video handles video
// extension (there is no extend_video tool). Rewriting the name lets the plan
// validate and run instead of exhausting the planning loop on an unknown-tool
// rejection (gemma-4 named extend_video three times despite the planner
// guidance saying the tool does not exist).
var toolNameAliases = map[string]string{
	"extend_video": "generate_video",
}

// canonicalToolName resolves a known hallucinated tool name to its real tool;
// any other name (registered or not) passes through unchanged so validation
// still reports genuinely-unknown names.
func canonicalToolName(name string) string {
	if alias, ok := toolNameAliases[strings.TrimSpace(name)]; ok {
		return alias
	}
	return name
}

// canonicalizeToolCallNames rewrites hallucinated tool names in place so every
// planner path (native, format, dialect recovery) resolves aliases identically
// before validation and execution.
func canonicalizeToolCallNames(calls []HarnessToolCall) {
	for i := range calls {
		calls[i].Name = canonicalToolName(calls[i].Name)
	}
}

func validateHarnessToolCall(index int, call HarnessToolCall, registry HarnessToolRegistry) []string {
	prefix := fmt.Sprintf("toolCalls[%d]", index)
	name := strings.TrimSpace(call.Name)
	if name == "" {
		return []string{prefix + ".name is required"}
	}
	definition, ok := registry.Get(name)
	if !ok {
		return []string{prefix + ".name must be one of " + registry.NamesCSV()}
	}
	if definition.Validate == nil {
		return nil
	}
	return definition.Validate(prefix, call)
}

// harnessToolBatchResult bundles a round's tool results with any media the
// calls generated that should carry forward to later calls in the same turn.
// The fields mirror harnessTurnContext's attachment slots so the planning loop
// can fold them back into the turn before the next round (Part B of the
// generated-media forward-feed). Only media generated THIS round is reported
// here; the caller merges it with the turn's existing attachments respecting
// user-attachment precedence.
type harnessToolBatchResult struct {
	Results         []HarnessToolResult
	GeneratedAudio  string
	GeneratedVideo  string
	GeneratedImages []string
}

func (h *HarnessEngine) runHarnessToolCalls(ctx context.Context, requestID, conversationID string, calls []HarnessToolCall, turn harnessTurnContext) harnessToolBatchResult {
	// Pass the engine's cached registry so the gateway doesn't rebuild the
	// param-schema maps on every planning round.
	gateway := newToolGateway(h.app, h.config, h.toolRegistry())
	// Hand the turn's attached images and audio to the tool context so generate_video
	// can animate or reference-combine the images (image-to-video / reference-to-
	// video) and transcribe_audio can transcribe the audio. Empty for turns without
	// the corresponding attachment.
	gateway.tools.AttachedImages = turn.AttachedImages
	gateway.tools.AttachedAudios = turn.AttachedAudios
	gateway.tools.VoiceReference = turn.VoiceReference
	gateway.tools.AttachedVideos = turn.AttachedVideos
	// The triage pass's routing note, for generate_video's keyframe-intent
	// recovery: when the planner drops imageRole from a two-image transition
	// call, the executor binds the role triage named.
	gateway.tools.TriageTask = turn.ToolTask
	// The user's own request, for generate_video's dropped-brief floor.
	gateway.tools.UserRequest = turn.UserRequest
	// History access for the planner's explicit source: generate_video re-reads
	// the newest artifact of the named kind when the turn's slots lack it.
	gateway.tools.Storage = h.config.Storage
	gateway.tools.ConversationID = conversationID
	// Subtitle files earlier rounds produced (transcribe_audio, convert_subtitles)
	// seed convert_subtitles' in-turn source — the transcribe → convert chain.
	gateway.tools.TranscriptFiles = turn.TranscriptFiles
	batch := harnessToolBatchResult{Results: make([]HarnessToolResult, 0, len(calls))}
	for _, call := range calls {
		// When the user selected a model that is not the harness model as the
		// primary model and the turn is in image mode, use that model for
		// generate_image instead of the configured default. This lets the user
		// pick a different image model per turn. When the primary model IS the
		// harness model (a text model), the configured image model is correct.
		// This override only applies when the primary model lives on the same
		// provider as the image backend: a single-provider (all-Ollama) setup
		// where the user picked a different Ollama model for the turn. When the
		// chat provider differs from the image provider (e.g. OpenRouter chat
		// with Ollama images), the primary model is unrelated to image
		// generation — sending it to the image endpoint is a wrong-model 404.
		// fal.ai as the image provider is likewise excluded: the primary (chat)
		// model is unrelated to fal's image endpoints. So is the local
		// OpenAI-compatible image server: it is now also a chat provider, so
		// turn.PrimaryProvider CAN match its provider id — but a chat model id
		// is not an image-model pick there. The configured image model governs;
		// this override stays Ollama-only, where picking a different local
		// image model per turn is meaningful.
		imageProvider := strings.TrimSpace(h.config.Models.ImageProvider)
		primaryOnImageProvider := turn.PrimaryProvider != "" && turn.PrimaryProvider == imageProvider
		if call.Name == "generate_image" && turn.ResponseMode == "image" &&
			imageProvider == "ollama" && primaryOnImageProvider &&
			turn.PrimaryModel != "" && turn.PrimaryModel != h.config.Providers.Ollama.Models.Harness {
			if strings.TrimSpace(call.Model) == "" {
				call.Model = turn.PrimaryModel
			}
		}
		// Consume-flagging runs BEFORE the call executes: a feed whose output
		// still seats the slot this tool reads is about to be consumed as the
		// call's source, so it must not also ride the reply as an attachment.
		turn.MediaFeeds.flagConsumed(call.Name, gateway.tools.AttachedAudios, gateway.tools.AttachedVideos, gateway.tools.AttachedImages)
		seq := turn.MediaFeeds.nextExecution()
		result := gateway.Execute(ctx, ToolExecutionRequest{
			Name:           call.Name,
			Call:           call,
			RequestID:      requestID,
			ConversationID: conversationID,
			Source:         "harness",
		})
		results := []HarnessToolResult{result}
		batch.Results = append(batch.Results, result)
		// Subtitle forward-feed: a transcript/conversion result this batch just
		// produced seeds the next call's in-turn source (transcribe_audio →
		// convert_subtitles in one round), the transcript-slot sibling of the
		// generated-media feed below.
		gateway.tools.TranscriptFiles = append(gateway.tools.TranscriptFiles, transcriptFilesFromResults(results)...)
		// Forward-feed Part A: a media-generating call seeds the attachment
		// slots for the NEXT call in this same batch, so a planner can chain
		// generate_speech → lip_sync in one round. We only fill empty slots — a
		// user-attached clip (set above from turn.Attached*) or an earlier
		// call's output takes precedence over a later call's. Generated media
		// lives in the tool execution context only; it never reaches a model
		// message (image base64 stays out of context; audio/video ride the
		// attachment field straight to the consuming tool).
		if generated := forwardableMediaFromResults(results); generated != nil {
			turn.MediaFeeds.record(generated, seq)
			if batch.GeneratedAudio == "" {
				batch.GeneratedAudio = generated.Audio
			}
			if batch.GeneratedVideo == "" {
				batch.GeneratedVideo = generated.Video
			}
			if len(batch.GeneratedImages) == 0 {
				batch.GeneratedImages = generated.Images
			}
			if len(gateway.tools.AttachedAudios) == 0 && strings.TrimSpace(generated.Audio) != "" {
				gateway.tools.AttachedAudios = []string{generated.Audio}
			}
			if len(gateway.tools.AttachedVideos) == 0 && generated.Video != "" {
				gateway.tools.AttachedVideos = []string{generated.Video}
			}
			if len(gateway.tools.AttachedImages) == 0 && len(generated.Images) > 0 {
				gateway.tools.AttachedImages = generated.Images
			}
		}
	}
	return batch
}

// forwardableMedia collects media a tool result produced that is eligible to
// carry forward to a later tool call in the same turn (the generate_speech →
// lip_sync composition, or generate_video → a Veo extend / video-to-video lip
// sync, or generate_image → image-to-video). Each field is the data URL the
// corresponding Attached* slot expects.
type forwardableMedia struct {
	Audio  string
	Video  string
	Images []string
}

// forwardableMediaFromResults extracts the most recent forwardable media from a
// batch of tool results. It walks newest-first so a later call's output shadows
// an earlier one within the same batch (matching latestAttached*ForTurn's
// newest-first precedence). Only completed results contribute; a failed
// generate_speech/generate_sound contributes no audio, so lip_sync surfaces its
// usual attachment error rather than consuming partial output. Audio and video are
// read from their temp files and re-encoded as data URLs (tempAudioFileAsDataURL
// / tempVideoFileAsDataURL); images are already data URLs in ToolImageResult.
// Returns nil when no result produced any forwardable media.
func forwardableMediaFromResults(results []HarnessToolResult) *forwardableMedia {
	var media forwardableMedia
	found := false
	for i := len(results) - 1; i >= 0; i-- {
		result := results[i]
		if result.Status != "completed" {
			continue
		}
		switch typed := result.Result.(type) {
		case ToolAudioResult:
			if media.Audio == "" {
				for _, file := range typed.Audios {
					if dataURL, _ := tempAudioFileAsDataURL(file.TempPath, file.MimeType); dataURL != "" {
						media.Audio = dataURL
						found = true
						break
					}
				}
			}
		case ToolVideoResult:
			if media.Video == "" {
				for _, file := range typed.Videos {
					if dataURL, _ := tempVideoFileAsDataURL(file.TempPath, file.MimeType); dataURL != "" {
						media.Video = dataURL
						found = true
						break
					}
				}
			}
		case ToolImageResult:
			if len(media.Images) == 0 && len(typed.Images) > 0 {
				media.Images = append([]string(nil), typed.Images...)
				found = true
			}
		}
	}
	if !found {
		return nil
	}
	return &media
}

// mediaFeed is one media output that forward-feed seeded into the turn's
// attachment slots — a candidate intermediate. kind is "audio", "video", or
// "image"; dataURL is the slot value the feed seeded (the output's first
// file, matching forwardableMediaFromResults' newest-first pick); produced is
// the global execution index of the producing call.
type mediaFeed struct {
	kind     string
	dataURL  string
	produced int
}

// mediaFeedLog tracks a turn's forwarded media so a chained pipeline's
// intermediates can be told apart from its deliverables. When a later call in
// the SAME turn consumes a forwarded output (extract_audio feeding
// convert_audio, generate_speech feeding lip_sync), the consumed output is a
// stepping stone — it must not also ride the reply as an attachment
// (an extract→convert chain attached both the intermediate .m4a and the
// requested .wav). The log is nil-safe: every method tolerates a nil receiver
// so turns planned without media forwarding are no-ops.
type mediaFeedLog struct {
	executions int         // one per executed tool call, in execution order
	feeds      []mediaFeed // chronological across all rounds
	consumed   map[int]bool
}

func newMediaFeedLog() *mediaFeedLog {
	return &mediaFeedLog{consumed: map[int]bool{}}
}

// toolConsumedMediaKinds names the planner tools that read a turn attachment
// slot as their source, per kind. A feed is consumed when a LATER call for one
// of these tools executes while the feed's output still holds the slot — the
// exact condition under which the consuming tool stages that media. A call
// that merely shares the turn (probe_media after extract_audio, say) does not
// read the audio slot and leaves the feed attached. VoiceReference is absent
// by design: the cloning path is pinned to the user's own clip and is never a
// feed (see harnessTurnContext.VoiceReference).
var toolConsumedMediaKinds = map[string]map[string]bool{
	"transcribe_audio":    {"audio": true},
	"convert_audio":       {"audio": true},
	"split_audio":         {"audio": true},
	"join_audios":         {"audio": true},
	"transform_audio":     {"audio": true},
	"pad_audio":           {"audio": true},
	"extend_audio":        {"audio": true},
	voiceChangerToolName:  {"audio": true},
	"replace_audio":       {"audio": true, "video": true},
	"lip_sync":            {"audio": true, "video": true, "image": true},
	"screenshot_video":    {"video": true},
	"contact_sheet_video": {"video": true},
	"split_video":         {"video": true},
	"join_videos":         {"video": true},
	"extract_audio":       {"video": true},
	"remove_audio":        {"video": true},
	"transform_video":     {"video": true},
	"reverse_video":       {"video": true},
	"probe_media":         {"video": true},
	"upscale_video":       {"video": true},
	"reframe_video":       {"video": true},
	"restyle_video":       {"video": true},
	"generate_video":      {"video": true, "image": true},
	"generate_image":      {"image": true},
	"upscale_image":       {"image": true},
	"convert_image":       {"image": true},
	"transform_image":     {"image": true},
	"adjust_image":        {"image": true},
	"optimize_image":      {"image": true},
	"compose_images":      {"image": true},
	"probe_image":         {"image": true},
}

// nextExecution reserves the next global execution index for a call about to
// run. The index doubles as the result's position in
// HarnessPreparedTurn.ToolResults (one result per call, appended in execution
// order), which is how the save path filters consumed outputs.
func (l *mediaFeedLog) nextExecution() int {
	if l == nil {
		return -1
	}
	index := l.executions
	l.executions++
	return index
}

// record notes a completed call's forwardable output as a feed candidate.
func (l *mediaFeedLog) record(generated *forwardableMedia, produced int) {
	if l == nil || generated == nil || produced < 0 {
		return
	}
	if strings.TrimSpace(generated.Audio) != "" {
		l.feeds = append(l.feeds, mediaFeed{kind: "audio", dataURL: generated.Audio, produced: produced})
	}
	if strings.TrimSpace(generated.Video) != "" {
		l.feeds = append(l.feeds, mediaFeed{kind: "video", dataURL: generated.Video, produced: produced})
	}
	if len(generated.Images) > 0 {
		l.feeds = append(l.feeds, mediaFeed{kind: "image", dataURL: generated.Images[0], produced: produced})
	}
}

// flagConsumed marks feeds the named call consumed: for each kind the tool
// reads, a still-seated feed (its output IS the current slot value) is a
// consumed intermediate. Flagging a feed also flags every earlier feed of the
// same kind — a chain's earlier outputs fed the lineage that was just
// consumed (extract → convert → split leaves only the split parts). The slot
// comparison is what keeps user-attached media safe: a feed never displaced a
// user attachment (forward-feed fills empty slots only), so its data URL never
// matches the slot and it can never be flagged.
func (l *mediaFeedLog) flagConsumed(toolName string, attachedAudios, attachedVideos, attachedImages []string) {
	if l == nil {
		return
	}
	kinds := toolConsumedMediaKinds[toolName]
	if len(kinds) == 0 {
		return
	}
	slots := map[string][]string{
		"audio": attachedAudios,
		"video": attachedVideos,
		"image": attachedImages,
	}
	for _, feed := range l.feeds {
		if !kinds[feed.kind] || l.consumed[feed.produced] {
			continue
		}
		slot := slots[feed.kind]
		if len(slot) == 0 || slot[0] != feed.dataURL {
			continue
		}
		// The feed's output is about to be consumed; every same-kind feed
		// produced before it rode the same lineage.
		for _, earlier := range l.feeds {
			if earlier.kind == feed.kind && earlier.produced <= feed.produced {
				l.consumed[earlier.produced] = true
			}
		}
	}
}

// isConsumed reports whether the call at a global execution index produced
// media that a later call consumed.
func (l *mediaFeedLog) isConsumed(index int) bool {
	if l == nil || index < 0 {
		return false
	}
	return l.consumed[index]
}

// attachableResults drops consumed calls' results from the attachment
// collection — consumed indexes positionally match results (nextExecution's
// contract). Evidence, activities, and telemetry keep every result; only the
// reply's media attachments skip intermediates.
func (l *mediaFeedLog) attachableResults(results []HarnessToolResult) []HarnessToolResult {
	if l == nil {
		return results
	}
	attachable := make([]HarnessToolResult, 0, len(results))
	for index, result := range results {
		if l.isConsumed(index) {
			continue
		}
		attachable = append(attachable, result)
	}
	return attachable
}

func (h *HarnessEngine) toolActivities(results []HarnessToolResult, calls []HarnessToolCall) []HarnessToolActivity {
	activities := make([]HarnessToolActivity, 0, len(results))
	// runHarnessToolCalls emits one result per call, so results and calls are
	// 1:1. Bound the zip by the shorter slice defensively — a future caller that
	// splits or drops results should not panic, it should simply leave the
	// activity's Call at its zero value.
	for i, result := range results {
		activity := h.toolActivityFromResult(result)
		if i < len(calls) {
			activity.Call = calls[i]
		}
		if result.Permission != nil {
			activity.Permission = result.Permission.Outcome
			activity.PermissionWaitMS = result.Permission.WaitMS
		}
		activities = append(activities, activity)
	}
	return activities
}

func (h *HarnessEngine) toolActivityFromResult(result HarnessToolResult) HarnessToolActivity {
	var activity HarnessToolActivity
	if definition, ok := h.toolRegistry().Get(result.Name); ok && definition.Activity != nil {
		activity = definition.Activity(result)
	} else {
		activity = defaultHarnessToolActivity(result)
	}
	// The executed argv outranks the builder's display stub: a local CLI
	// run's record should be the command that actually executed — the VAD
	// flags, -otxt vs -ovtt, the resolved binary — not its label. The
	// CommandProvider check rides the typed result (json:"-" keeps the argv
	// and its staged temp paths out of model evidence), so a cloud result
	// without one simply keeps the stub.
	if cp, ok := result.Result.(CommandProvider); ok {
		if argv := cp.ToolCommand(); len(argv) > 0 {
			activity.Command = argv
		}
	}
	// Media provider attribution rides the engine layer, not the per-tool
	// builders: generate_video routes by config.Models.VideoProvider — the
	// same field the tool gateway reads, via videoGenerationProvider — while
	// audio defaults to fal (the fal-era belt for generate_speech on the fal
	// route, extend_audio, and generate_voice — the tools that stay
	// fal-only), and generate_image routes by config.Models.ImageProvider;
	// the builders don't receive config. generate_speech is the audio
	// exception: its builder stamps its own provider (captured from the
	// config the definition was built against — the transcribe_audio
	// pattern), because speech routes by Models.SpeechProvider and the
	// ollama route must not bill to fal. generate_sound and
	// add_sound_effects stamp the same way now that the non-voice pair
	// routes by Models.AudioProvider. The lipsync builder stamps the same
	// way, which then wins below. A failed call has no result payload, so no
	// case matches and Provider stays empty. A builder that already named
	// its provider (the ffmpeg tools stamp "ffmpeg") wins — the engine layer
	// cannot know which backend a local tool ran on.
	if activity.Provider == "" {
		switch result.Result.(type) {
		case ToolVideoResult:
			activity.Provider = videoGenerationProvider(h.config)
		case ToolAudioResult:
			activity.Provider = "fal"
		case ToolImageResult:
			activity.Provider = imageGenerationProvider(h.config)
		}
	}
	// Runware reports the actual charge (includeCost), so a zero there means
	// the result carried no cost field — unknown, not free.
	// Replicate media generation is paid but unpriceable here — no pricing
	// API, no cost on the prediction — so mark the row unknown rather than
	// letting it render as a free call. CostMicros stays 0 and the turn total
	// keeps summing only known costs. A fal media call that priced to zero is
	// the same story one layer down: the estimate is fail-soft (pricing cache
	// miss, a billing unit the request can't state, source durations never
	// locally readable), so it marks unknown too — the row renders "est. ?"
	// and the total gets the "~" prefix instead of reading as free. Local
	// providers (ollama, openai-compatible) generate no dollar cost by nature
	// and stay unmarked.
	if activity.MediaKind != "" && activity.CostMicros == 0 &&
		(activity.Provider == "replicate" || activity.Provider == "fal" || activity.Provider == "runware") {
		activity.CostUnknown = true
	}
	return activity
}

// harnessEmptyResponseNotice speaks in the harness's own voice when the
// response model produced no content. It reports tool outcomes verbatim and
// never phrases anything as if the model had answered.
func harnessEmptyResponseNotice(results []HarnessToolResult) string {
	lines := []string{"Atelier harness notice: the response model returned no content for this turn."}
	if len(results) > 0 {
		lines = append(lines, "Tool activity this turn:")
		for _, result := range results {
			name := strings.TrimSpace(result.Name)
			if name == "" {
				name = "tool"
			}
			var line string
			switch result.Status {
			case "completed":
				line = fmt.Sprintf("- `%s` completed.", name)
				if detail := fallbackToolResultDetail(result); detail != "" {
					line += " " + detail
				}
			case "denied":
				line = fmt.Sprintf("- `%s` was denied: %s", name, toolResultErrorDetail(result))
			default:
				line = fmt.Sprintf("- `%s` failed: %s", name, toolResultErrorDetail(result))
			}
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// generationMediaType names the user-facing artifact kind for a built-in
// generation mode. It returns "" for non-generation modes.
func generationMediaType(responseMode string) string {
	switch responseMode {
	case "image":
		return "image"
	case "video":
		return "video"
	case "audio":
		return "audio clip"
	default:
		return ""
	}
}

// generationPlanningExhaustedNotice speaks in the harness's own voice when a
// generation-mode turn (image/video/audio) exhausted the planning loop without
// ever emitting a valid tool call, so no media was produced. A chat model
// cannot usefully stand in for the missing artifact, and a weak one may
// hallucinate executable-looking content (e.g. a dalle.text2im JSON stub);
// instead of streaming the final model, the harness emits this deterministic
// notice and skips the model call entirely.
func generationPlanningExhaustedNotice(responseMode string) string {
	media := generationMediaType(responseMode)
	if media == "" {
		media = "media"
	}
	return fmt.Sprintf("Atelier harness notice: the planner could not produce a valid tool plan for this %s request after %d attempts, so no %s was generated. Please retry; if it keeps failing, try a different or more capable harness model.", media, harnessChatMaxSteps, media)
}

func toolResultErrorDetail(result HarnessToolResult) string {
	if errorText := strings.TrimSpace(result.Error); errorText != "" {
		// This surfaces in user-facing fallback notices (harnessEmptyResponseNotice),
		// so apply the same media-stripping/length cap as the model-facing path —
		// a failed media tool can carry a megabyte of base64 in its error. The raw
		// error is preserved on the harness step (HarnessStep.Error) for debugging.
		return sanitizeToolErrorForModel(errorText)
	}
	if summary := strings.TrimSpace(result.Summary); summary != "" {
		return summary
	}
	return "no detail available"
}

func fallbackToolResultDetail(result HarnessToolResult) string {
	switch typed := result.Result.(type) {
	case ToolCommandResult:
		return fallbackCommandResultDetail(typed)
	case ToolFileReadResult:
		if typed.Path != "" {
			return fmt.Sprintf("Read `%s`.", shortenLocalPath(typed.Path))
		}
	case ToolFileListResult:
		if typed.Path != "" {
			return fmt.Sprintf("Listed `%s` with %d entr%s.", shortenLocalPath(typed.Path), len(typed.Entries), pluralY(len(typed.Entries)))
		}
	case ToolFileWriteResult:
		if typed.Path != "" {
			return fmt.Sprintf("Wrote `%s`.", shortenLocalPath(typed.Path))
		}
	}
	summary := strings.TrimSpace(result.Summary)
	if summary == "" {
		return ""
	}
	return summary + "."
}

func fallbackCommandResultDetail(result ToolCommandResult) string {
	var parts []string
	if len(result.Command) > 0 {
		parts = append(parts, "Command: `"+formatCommandSummary(result.Command)+"`.")
	}
	if stdout := strings.TrimSpace(result.Stdout); stdout != "" {
		parts = append(parts, "Output: `"+previewInline(stdout)+"`.")
	}
	if stderr := strings.TrimSpace(result.Stderr); stderr != "" {
		parts = append(parts, "Details: `"+previewInline(stderr)+"`.")
	}
	return strings.Join(parts, " ")
}

func previewInline(text string) string {
	text = strings.Join(strings.Fields(strings.TrimSpace(text)), " ")
	return truncateRunes(text, 220)
}

func shortenLocalPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	if path == home {
		return "~"
	}
	if strings.HasPrefix(path, home+"/") {
		return "~" + strings.TrimPrefix(path, home)
	}
	return path
}

func pluralY(count int) string {
	if count == 1 {
		return "y"
	}
	return "ies"
}

func harnessToolOutputError(output any) string {
	switch typed := output.(type) {
	case ToolCommandResult:
		return typed.Error
	}
	return ""
}

func previewToolContent(content string) string {
	content = strings.TrimSpace(content)
	return truncateRunesEllipsis(content, 500, "\n...")
}

// truncateRunes returns s truncated to at most max runes, appending the given
// ellipsis when it shortens. It works in runes (not bytes) so a multi-byte
// UTF-8 sequence is never split, which would leave invalid UTF-8 in tool-result
// messages and stdout previews shown to models. A non-positive max returns s
// unchanged.
func truncateRunes(s string, max int) string {
	return truncateRunesEllipsis(s, max, "...")
}

func truncateRunesEllipsis(s string, max int, ellipsis string) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + ellipsis
}

func newHarnessRun(requestID, conversationID string) HarnessRun {
	return HarnessRun{
		ID:             randomID("run"),
		Mode:           "chat",
		Status:         "running",
		StartedAt:      time.Now().Format(time.RFC3339Nano),
		RequestID:      requestID,
		ConversationID: conversationID,
		Loop: HarnessLoop{
			MaxSteps:      harnessChatMaxSteps,
			MaxWallTimeMS: harnessChatMaxWallTime.Milliseconds(),
			Iterations:    0,
		},
	}
}

// fallbackHarnessRun records a turn that was written to history without live
// harness telemetry. It claims only what actually happened: the turn was saved.
func fallbackHarnessRun(model, reason string, tokens int) HarnessRun {
	now := time.Now().Format(time.RFC3339Nano)
	return HarnessRun{
		ID:          randomID("run"),
		Mode:        "chat",
		Status:      "completed",
		StartedAt:   now,
		CompletedAt: now,
		Loop: HarnessLoop{
			MaxSteps:      harnessChatMaxSteps,
			MaxWallTimeMS: harnessChatMaxWallTime.Milliseconds(),
			Iterations:    1,
			StopReason:    "final",
		},
		Steps: []HarnessStep{
			{
				ID:          "step_000001",
				Kind:        "saved",
				Iteration:   1,
				Provider:    "ollama",
				Model:       model,
				Status:      "completed",
				StartedAt:   now,
				CompletedAt: now,
				DoneReason:  reason,
				Tokens:      tokens,
				Summary:     "assistant turn stored without live harness telemetry",
			},
		},
	}
}

// appendStep records a step the moment it starts and returns its index for
// completion. Steps are only ever appended, in the order they actually happen.
// Timestamps are RFC3339Nano so sub-second durations survive the string
// round-trip in completeStep (plain RFC3339 quantizes them away).
func (run *HarnessRun) appendStep(kind string, iteration int, provider, model, summary string) int {
	run.Steps = append(run.Steps, HarnessStep{
		ID:        fmt.Sprintf("step_%06d", len(run.Steps)+1),
		Kind:      kind,
		Iteration: iteration,
		Provider:  provider,
		Model:     model,
		Status:    "running",
		StartedAt: time.Now().Format(time.RFC3339Nano),
		Summary:   summary,
	})
	run.notifyUpdate()
	return len(run.Steps) - 1
}

func (run *HarnessRun) completeStep(index int, status, reason string, tokens int, errorText string) {
	if index < 0 || index >= len(run.Steps) {
		return
	}
	step := &run.Steps[index]
	step.Status = status
	step.CompletedAt = time.Now().Format(time.RFC3339Nano)
	step.DoneReason = reason
	step.Tokens = tokens
	step.Error = errorText
	if startedAt, err := time.Parse(time.RFC3339, step.StartedAt); err == nil {
		step.DurationMS = time.Since(startedAt).Milliseconds()
	}
	run.notifyUpdate()
}

func (run *HarnessRun) complete(status, stopReason string) {
	run.Status = status
	completedAt := time.Now()
	run.CompletedAt = completedAt.Format(time.RFC3339Nano)
	if startedAt, err := time.Parse(time.RFC3339, run.StartedAt); err == nil {
		run.DurationMS = completedAt.Sub(startedAt).Milliseconds()
	}
	run.Loop.StopReason = stopReason
	run.notifyUpdate()
}

// notifyUpdate fans a step transition out to the live-run event when the
// engine wired one; runs built without a hook (tests, fallback records) stay
// silent.
func (run *HarnessRun) notifyUpdate() {
	if run.onUpdate != nil {
		run.onUpdate()
	}
}

func (h *HarnessEngine) evaluateChatRun(run *HarnessRun, assistantContent, doneReason string) {
	decision := "final"
	summary := "assistant response is user-visible final output"
	if strings.TrimSpace(assistantContent) == "" && strings.TrimSpace(doneReason) == "" {
		decision = "stop"
		summary = "no assistant content to continue from"
	}
	index := run.appendStep("evaluation", 1, "", "", summary)
	run.Steps[index].Decision = decision
	run.completeStep(index, "completed", doneReason, 0, "")
	run.Loop.StopReason = decision
}

func (h *HarnessEngine) SaveChatTurn(req ChatRequest, assistantContent, assistantThinking, model, provider, reason string, tokens int, title string, run HarnessRun) (string, error) {
	if strings.TrimSpace(req.ConversationID) == "" {
		return writeChatConversation(h.config, req, assistantContent, assistantThinking, model, provider, reason, tokens, title, run)
	}
	return appendChatConversation(h.config, req, assistantContent, assistantThinking, model, provider, reason, tokens, run)
}

// StartChatTurn also returns the persisted video attachments' hydrated
// "/atelier-artifact" URLs so the streaming start result can swap the live
// transcript's composer data: URLs for artifact srcs (poster derivation and
// memory: the multi-MB base64 payload leaves the UI state). The subtitle and
// markdown slices do the same for their attachments (the Save bindings read
// artifact paths only).
func (h *HarnessEngine) StartChatTurn(req ChatRequest) (string, []string, []string, []string, error) {
	if strings.TrimSpace(req.ConversationID) == "" {
		return writePendingChatConversation(h.config, req)
	}
	return appendChatUserTurn(h.config, req)
}

func (h *HarnessEngine) SaveAssistantTurn(conversationID, assistantContent, assistantThinking, model, provider, reason string, tokens int, run HarnessRun) error {
	if strings.TrimSpace(assistantContent) == "" && strings.TrimSpace(assistantThinking) == "" {
		return nil
	}
	return appendChatAssistantTurn(h.config, conversationID, assistantContent, assistantThinking, model, provider, reason, tokens, run, "")
}

// saveFailedAssistantTurn persists a failed turn's telemetry so a turn that
// errored still leaves its run in history (the user turn is already on disk
// from StartChatTurn). The error text becomes the turn's content — the run's
// steps carry the structured diagnostics. Best-effort by design: a failure
// here must not mask the stream error the user is about to see.
func (h *HarnessEngine) saveFailedAssistantTurn(conversationID, errorText, model, provider string, run HarnessRun) {
	if strings.TrimSpace(conversationID) == "" {
		return
	}
	_ = appendChatAssistantTurn(h.config, conversationID, errorText, "", model, provider, run.Loop.StopReason, 0, run, errorText)
}
