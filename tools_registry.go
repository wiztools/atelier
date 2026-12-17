package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"atelier/internal/mediasniff"
)

type HarnessToolRisk string

const (
	HarnessToolRiskRead  HarnessToolRisk = "read"
	HarnessToolRiskWrite HarnessToolRisk = "write"
	HarnessToolRiskExec  HarnessToolRisk = "exec"
)

type HarnessToolDefinition struct {
	Name        string
	Title       string
	Description string
	Example     string
	Risk        HarnessToolRisk
	// ParamSchema is the JSON Schema for the tool's arguments, used to declare
	// the tool to Ollama's native function-calling API. It mirrors the rules
	// enforced procedurally by Validate, which stays as a runtime backstop.
	ParamSchema     map[string]any
	Validate        func(prefix string, call HarnessToolCall) []string
	Execute         func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error)
	NeedsPermission func(call HarnessToolCall) bool
	Permission      func(call HarnessToolCall) ToolPermissionRequestEvent
	Activity        func(result HarnessToolResult) HarnessToolActivity
	// OpenParams lists the parameters that ride call.Params — the ones the
	// format plan grammar frees under their own keys and the call decoder
	// collects (see tool_define.go). Empty for the builtin tools, whose
	// parameters are all call-struct fields.
	OpenParams []ToolParam
	// Triage is the tool's routing sentence for the triage prompt, carried
	// only while the tool is registered (HarnessToolRegistry.TriageHints).
	Triage string
	// Source names where the definition came from — "Atelier", a tool pack's
	// path — for load errors and listings.
	Source string
	// PermissionDetail optionally renders a call's approval card with the
	// execution context in hand: the one-line summary and a detail line (a
	// delete's blast radius, the content a save writes). The gateway applies
	// it after Permission.
	PermissionDetail func(tools HarnessToolExecutionContext, call HarnessToolCall) (summary, detail string)
}

type HarnessToolExecutionContext struct {
	Config     AppConfig
	Filesystem *FilesystemToolLayer
	// AttachedImages are the source frames (base64 data URLs) the user attached
	// to the current turn, if any. generate_video uses them to animate or
	// reference-combine via an image-to-video or reference-to-video model; a
	// multi-image request against a single-image model fails the call. Empty for
	// the direct/UI tool path.
	AttachedImages []string
	// AttachedAudios are the audio clips (data URLs) the user attached to the
	// current turn, in attachment order, if any. Every clip is carried so a
	// multi-mention turn loses nothing at resolution time; the single-clip
	// consumers (transcribe_audio, lip sync, the voice-cloning reference) take
	// the first via firstAttachedAudio, mirroring AttachedVideos. Like
	// AttachedImages it is provider-agnostic: the planner decides whether to
	// transcribe a clip (any provider) or, on OpenRouter, send it as chat input.
	AttachedAudios []string
	// VoiceReference is the clip held aside as a voice-cloning reference for
	// generate_speech: the first turn audio, which the history fallback may
	// have backfilled rather than the user attaching this turn. Unlike
	// AttachedAudios it is pinned at turn start and never overwritten by the
	// generated-audio carry-forward, so a later generate_speech in the same
	// turn cannot clone from an earlier call's output (or a sound effect).
	// generate_speech weighs it against a named voice: without an explicit
	// cloneVoice the voice wins (see speechGenerationToolDefinition). Empty
	// for the direct/UI tool path, where no user attachment exists.
	VoiceReference string
	// AttachedVideos are the video clips (data URLs) the user attached to the
	// current turn, in attachment order, if any. generate_video uses them as
	// source clips for Veo extend or motion control, or — with
	// useVideoAs:"reference" — as reference media alongside AttachedImages for
	// a reference-to-video model; the lip sync and upscale tools use the first
	// clip. Tool-only: they never reach a chat model.
	AttachedVideos []string
	// TriageTask is the triage pass's toolTask prose — the harness model's own
	// routing note for this turn ("generate_video with imageRole:'keyframes'
	// using @x as the opening frame …"). generate_video reads it to recover a
	// keyframe intent the planner dropped from its call (toolTask is
	// non-binding guidance a weak planner can override, but it is still the
	// harness's routing decision, and a two-image call that expresses no role
	// of its own cannot carry the ambiguity resolution. Empty on the direct/UI
	// tool path, where the caller's own params are the whole contract.
	TriageTask string
	// UserRequest is the text of the turn's latest user message. generate_video
	// reads it to restore a brief the planner's prompt dropped
	// (restoredUserBrief): the paid model sees only the call, so a generic
	// sentence in place of a beat-by-beat brief bills a clip the user never
	// described. Empty on the direct/UI tool path.
	UserRequest string
	// Storage and ConversationID let generate_video re-read the conversation's
	// most recent artifact of a kind when the planner's explicit source names
	// one the slots don't carry (a bare follow-up whose fallback resolved to a
	// video, while the user asked to animate "the image"). open_editor reads
	// them the same way — its whole job is naming a persisted artifact. Empty
	// on the direct/UI tool path, where there is no conversation to consult.
	Storage        ConfigStorage
	ConversationID string
	// TranscriptFiles are the subtitle-bearing files produced by earlier calls
	// THIS turn (transcribe_audio's .vtt, convert_subtitles' output), newest
	// last. convert_subtitles reads the last one so "transcribe this and give
	// me an SRT" chains in a single turn — the files are not persisted, and
	// thus invisible to the conversation record, until the turn saves. Empty
	// until a call produces one; never carries user attachments.
	TranscriptFiles []ToolTranscriptFile
	GenerateImage   func(ctx context.Context, req ImageGenerateRequest) (ollamaGenerateResponse, []byte, []string, error)
	GenerateVideo   func(ctx context.Context, req VideoGenerateRequest) (GeneratedVideo, error)
	GenerateAudio   func(ctx context.Context, req AudioGenerateRequest) (GeneratedAudio, error)
	// SpeechVoices reads a speech model's voice catalog for list_voices — the
	// provider's schema cache for the cloud backends, the local server's
	// manifest for Ollama. It generates nothing.
	SpeechVoices func(ctx context.Context, provider, model string) (VoiceCatalog, error)
	// GenerateVoiceDesign designs a NEW voice from a written description — the
	// generate_voice tool's backend (MiniMax voice-design by default). It
	// returns the preview clip plus the designed voice's reusable id (see
	// VoiceDesignRequest), same transport shape as GenerateAudio.
	GenerateVoiceDesign func(ctx context.Context, req VoiceDesignRequest) (GeneratedAudio, error)
	// GenerateDialogue renders a multi-speaker script as one conversation clip
	// — the generate_dialogue tool's backend. It takes the provider-neutral
	// canonical request (parsed turns, plus reference clips for the models
	// that clone their speakers) and routes by Models.SpeechProvider the way
	// GenerateAudio does, returning the clip, same transport shape.
	GenerateDialogue func(ctx context.Context, req DialogueGenerateRequest) (GeneratedAudio, error)
	// ChangeVoice re-voices an attached recording as a named catalog voice —
	// the change_voice tool's backend (ElevenLabs speech-to-speech on fal, the
	// only provider). Same transport shape as GenerateAudio.
	ChangeVoice func(ctx context.Context, req VoiceChangeRequest) (GeneratedAudio, error)
	// GenerateAudioExtend lengthens an existing clip with generated audio —
	// the extend sibling of GenerateAudio. It takes the canonical extend
	// request (source clip, direction, added duration) and returns the longer
	// clip plus resolver notices, same transport shape as GenerateAudio.
	GenerateAudioExtend func(ctx context.Context, req AudioExtendRequest) (GeneratedAudio, error)
	// GenerateLipsync runs a lip sync generation — an audio clip drives a face
	// (image for audio-to-video, video for video-to-video). It returns a video
	// (same transport as GenerateVideo) plus resolver notices.
	GenerateLipsync func(ctx context.Context, req LipsyncGenerateRequest) (GeneratedVideo, error)
	// GenerateSFX runs a video sound-effects generation — the configured fal
	// endpoint watches an attached clip and generates a synchronized soundtrack
	// for it. The result carries whichever media kind the endpoint returned:
	// the video with the sound mixed in, or the standalone soundtrack
	// (SFXGenerateResult; video-to-audio endpoints). Exactly one side is set.
	GenerateSFX func(ctx context.Context, req SFXGenerateRequest) (SFXGenerateResult, error)
	// TranscribeAudio runs fal's speech-to-text endpoint; TranscribeAudioLocal
	// runs the locally installed whisper CLI. Both take the same canonical
	// TranscribeAudioRequest so the tool layer cannot drift between backends;
	// Models.TranscriptionProvider selects which one serves a call (see
	// local_tools.go). The local hook needs no API key, so it wires even
	// without any cloud provider configured, and its second return is the
	// executed argv for the activity record (nil when nothing executed).
	TranscribeAudio      func(ctx context.Context, req TranscribeAudioRequest) (GeneratedTranscript, error)
	TranscribeAudioLocal func(ctx context.Context, req TranscribeAudioRequest) (GeneratedTranscript, []string, error)
	// UpscaleImage raises an attached image's resolution via the configured
	// cloud upscaler — fal by default, Replicate when replicate is the image
	// provider (upscale follows ImageProvider). The notices slot carries the
	// Replicate resolver's caveats (e.g. an out-of-enum scale factor dropped
	// for the model's own default); the fal path returns nil.
	UpscaleImage func(ctx context.Context, req ImageUpscaleRequest) (ollamaGenerateResponse, []string, error)
	// UpscaleVideo raises an attached clip's resolution via the configured
	// cloud video upscaler — fal, or Replicate when replicate is the video
	// provider (video upscale follows VideoProvider). It returns a video (same
	// transport as GenerateVideo) plus resolver notices — the video sibling of
	// UpscaleImage.
	UpscaleVideo func(ctx context.Context, req VideoUpscaleRequest) (GeneratedVideo, error)
	// ReframeVideo converts an attached clip to a new aspect ratio via the
	// configured generative reframer — outpainting the added canvas rather
	// than cropping it — following VideoProvider like UpscaleVideo. It returns
	// a video (same transport as GenerateVideo) plus resolver notices.
	ReframeVideo func(ctx context.Context, req VideoReframeRequest) (GeneratedVideo, error)
	// RestyleVideo re-renders an attached clip under a prompt via the
	// configured video restyler — keeping the motion while changing the look
	// (anime, claymation, a different character) — following VideoProvider
	// like ReframeVideo. It returns a video (same transport as GenerateVideo)
	// plus resolver notices.
	RestyleVideo func(ctx context.Context, req VideoRestyleRequest) (GeneratedVideo, error)
	// ReplaceCharacter swaps the person in an attached clip for the character
	// in attached reference images via the configured fal character-replacement
	// endpoint, keeping the clip's scene and performance (replace_character).
	ReplaceCharacter func(ctx context.Context, req VideoCharacterReplaceRequest) (GeneratedVideo, error)
	// OpenEditor delivers the open_editor tool's UI directive: the named
	// conversation's artifact should open in the built-in editor of the given
	// kind. The gateway wires it to the atelier:editor-launch Wails event (see
	// editor_launch.go); nil in contexts with no UI to launch into, where the
	// tool fails rather than silently claiming an editor it cannot open.
	// seedArtifactIDs carries the video composer's seeding (empty for every
	// other editor, whose artifactID names the opened asset instead).
	OpenEditor func(kind, conversationID, artifactID string, seedArtifactIDs []string) error
	// DeleteLibrary and DeleteProject are delete_library / delete_project's
	// guarded paths: the App's lock and streaming refusal around the hard
	// delete (app_conversations.go). Nil in a context with no App, where the
	// delete tools fail rather than deleting without the guard.
	DeleteLibrary func(storage ConfigStorage, libraryID string) (DeleteLibraryResult, error)
	DeleteProject func(storage ConfigStorage, projectID string) (DeleteProjectResult, error)
	// LibrariesChanged lets the library tools tell the UI the tree changed
	// (the atelier:libraries-changed event). Advisory; nil is a no-op.
	LibrariesChanged func(event LibrariesChangedEvent)
	// ToolNames is the set of tools registered for this turn, for the tool
	// whose job is to add one: save_tool refuses a name the registry already
	// holds, because a tool pack never overrides a compiled tool. The gateway
	// fills it from its registry; empty in a hand-built context, where
	// save_tool falls back to the compiled names alone.
	ToolNames map[string]bool
}

// ToolImageResult carries generated images as data URLs. The Images field is
// stripped before the result is rendered into a tool message so base64 data
// never enters a model context; the harness extracts it for the UI and history.
type ToolImageResult struct {
	Model   string   `json:"model"`
	Prompt  string   `json:"prompt"`
	Count   int      `json:"count"`
	Images  []string `json:"images,omitempty"`
	Notices []string `json:"notices,omitempty"`
	// Diagnostics carries machine-facing resolution decisions recorded on a
	// successful call (the Replicate reference rebind). Unlike Notices they
	// never render in the chat reply; the json tag rides them into tool
	// evidence and the persisted run.
	Diagnostics []string `json:"diagnostics,omitempty"`
	// CostMicros estimates what this generation cost in USD millionths
	// (fal_pricing.go); zero on the local backends.
	CostMicros int64 `json:"costMicros,omitempty"`
	// Command records the executed argv of the local CLI run that produced
	// this result (the CommandProvider contract); empty on the cloud backends.
	Command []string `json:"-"`
}

// ToolCommand names the executed argv of the local CLI run behind this result.
func (r ToolImageResult) ToolCommand() []string { return r.Command }

// bytes — video is a file-path artifact end to end. The Videos slice is stripped
// before the result is rendered into a tool message (the temp path is not useful
// model evidence); the harness moves each temp file into the conversation's
// artifacts directory when it persists the turn. Notices carries deterministic
// caveats surfaced via NoticeProvider, matching ToolImageResult/ToolAudioResult.
type ToolVideoResult struct {
	Model   string          `json:"model"`
	Prompt  string          `json:"prompt"`
	Count   int             `json:"count"`
	Videos  []ToolVideoFile `json:"videos,omitempty"`
	Notices []string        `json:"notices,omitempty"`
	// Diagnostics carries machine-facing resolution decisions recorded on a
	// successful call (the reference rebind that mapped the attached sources
	// onto the model's reference array). Unlike Notices they never render in
	// the chat reply; the json tag rides them into tool evidence and the
	// persisted run.
	Diagnostics []string `json:"diagnostics,omitempty"`
	// Width/Height/AspectRatio are the delivered clip's presentation size as
	// measured from its own bytes (generate_video only; zero/empty when the
	// MP4 can't be read, AspectRatio also when the size matches no preset).
	// They let the final model describe the shape that shipped rather than
	// the one asked for — one recorded reply called a 1920x1080 clip "9:16"
	// because nothing in the evidence said otherwise.
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
	AspectRatio string `json:"aspectRatio,omitempty"`
	// CostMicros estimates what this generation cost in USD millionths
	// (fal_pricing.go); zero for the local ffmpeg tools.
	CostMicros int64 `json:"costMicros,omitempty"`
	// Command records the executed argv of the local ffmpeg run that produced
	// this result (the CommandProvider contract); empty on the cloud backends.
	Command []string `json:"-"`
}

// ToolCommand names the executed argv of the local CLI run behind this result.
func (r ToolVideoResult) ToolCommand() []string { return r.Command }

// measureVideoShape fills the result's delivered-shape fields from the MP4's
// track header. Fail-soft: an unreadable container leaves them unset.
func (r *ToolVideoResult) measureVideoShape(data []byte) {
	w, h, ok := mediasniff.MP4VideoDimensions(data)
	if !ok || w <= 0 || h <= 0 {
		return
	}
	r.Width, r.Height = int(math.Round(w)), int(math.Round(h))
	r.AspectRatio = aspectRatioForPixels(r.Width, r.Height)
}

// aspectRatioNear reports whether a delivered width/height sits within
// runwareAspectNoticeTolerance (natural-log ratio, ~3%) of a requested ratio:
// a preset's normal rounding is not a different shape. An unmeasurable side
// is not a dispute — there is nothing to compare.
func aspectRatioNear(aw, ah, width, height int) bool {
	if aw <= 0 || ah <= 0 || width <= 0 || height <= 0 {
		return true
	}
	return math.Abs(math.Log(float64(width)/float64(height))-math.Log(float64(aw)/float64(ah))) <= runwareAspectNoticeTolerance
}

type ToolVideoFile struct {
	TempPath  string `json:"tempPath,omitempty"`
	MimeType  string `json:"mimeType,omitempty"`
	SourceURL string `json:"sourceUrl,omitempty"`
}

// ToolAudioResult mirrors ToolVideoResult for generated audio: on-disk temp-file
// references, not bytes. The Audios slice is stripped before the result becomes
// a tool message; the harness moves each temp file into the artifacts directory.
type ToolAudioResult struct {
	Model   string          `json:"model"`
	Prompt  string          `json:"prompt"`
	Count   int             `json:"count"`
	Audios  []ToolAudioFile `json:"audios,omitempty"`
	Notices []string        `json:"notices,omitempty"`
	// DurationSeconds is the delivered clip's length as measured from its own
	// file (zero when unmeasurable) — the audio sibling of ToolVideoResult's
	// measured shape. It lets the planner and the reply describe the clip that
	// shipped rather than the length that was asked for
	// (nothing in the evidence said the "8s" clip was 3s, and the reply
	// confirmed an 8-second file).
	DurationSeconds float64 `json:"durationSeconds,omitempty"`
	// Diagnostics carries machine-facing resolution decisions recorded on a
	// successful call (a duration recovered from triage's note). Like the image
	// and video results' it rides tool evidence and the persisted run, never
	// the chat reply.
	Diagnostics []string `json:"diagnostics,omitempty"`
	// CostMicros estimates what this generation cost in USD millionths
	// (fal_pricing.go); zero for the local ffmpeg tools.
	CostMicros int64 `json:"costMicros,omitempty"`
	// Command records the executed argv of the local ffmpeg run that produced
	// this result (the CommandProvider contract); empty on the cloud backends.
	Command []string `json:"-"`
}

// ToolCommand names the executed argv of the local CLI run behind this result.
func (r ToolAudioResult) ToolCommand() []string { return r.Command }

// ToolDiagnostics reports machine-facing resolution decisions recorded on a
// successful audio generation (e.g. a duration recovered from triage's note).
// Mirrors ToolNotices with the same routing split as the image and video
// results.
func (r ToolAudioResult) ToolDiagnostics() []string { return r.Diagnostics }

// measureAudioLength fills the result's delivered-length field the way
// joinAudioClipFactFor measures a staged clip: ffprobe answers exactly when it
// is installed, otherwise the pure-Go byte sniff (mediasniff.AudioDuration —
// WAV, MP3, FLAC, OGG, M4A, ADTS) covers the length, reading an MP3 up to
// about 0.05s long (encoder delay and the padded last frame). Fail-soft: an
// unmeasurable clip leaves it unset.
func (r *ToolAudioResult) measureAudioLength(ctx context.Context, config AppConfig, path string, data []byte) {
	if _, ok := resolveLocalFFprobeBinary(config); ok {
		if probe, err := probeStagedMedia(ctx, config, path, "audio"); err == nil && probe.Duration > 0 {
			r.DurationSeconds = probe.Duration
			return
		}
	}
	if seconds, ok := mediasniff.AudioDuration(data); ok && seconds > 0 {
		r.DurationSeconds = seconds
	}
}

// ToolTranscriptFile mirrors ToolVideoFile/ToolAudioFile: a timestamped
// transcript persisted as an on-disk temp-file reference. The harness moves it
// into the conversation's artifacts directory as trc_<hex>.vtt at save time;
// the slice is stripped from model evidence like the media slices, so the full
// transcript reaches the user as a file rather than the model as context.
type ToolTranscriptFile struct {
	TempPath string `json:"tempPath,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

// transcriptEvidencePreviewLines caps how many timestamped lines ride in tool
// evidence. A word-level transcript of a long clip runs to hundreds of
// token-dense lines — enough to overflow a small model's context and tempt it
// to re-type the whole list (9,445 generated tokens, 8 minutes, for a
// transcript the tool already held). The cap bounds that echo cost, and it is
// deliberately tight: the preview only needs to show the model the format and
// the opening of the audio (a 40-line preview still drew a 3,059-token echo; 15
// lines show the shape at a third of the cost). The full version is persisted
// as a .vtt artifact; evidence carries the preview plus a notice pointing at
// it.
const transcriptEvidencePreviewLines = 15

// plainTranscriptArtifactChars is the size beyond which a PLAIN transcript is
// staged as a .txt artifact instead of riding in full: a long recording (a
// 30-minute meeting is ~25-30KB, ~6-8K tokens) would otherwise overflow a
// small model's context and get blunt-truncated by the generic
// toolResultMessageMaxChars compaction — losing the tail with no file to
// recover it. Timestamped transcripts are always staged (see
// transcriptEvidencePreviewLines); this threshold governs the plain text.
const plainTranscriptArtifactChars = 4 * 1024

// ToolTranscribeResult carries the transcript of an audio clip. Unlike the
// media results it holds plain text (the transcript), which rides the standard
// role:"tool" evidence path verbatim — no media slice to strip. A
// timestamps-requested call additionally carries a capped preview of the
// per-chunk rendering (the full version is a Transcripts artifact file).
// Notices carries deterministic caveats surfaced via NoticeProvider, matching
// ToolAudioResult.
type ToolTranscribeResult struct {
	Model      string `json:"model"`
	Transcript string `json:"transcript"`
	// Timestamps names the produced granularity — "words" or "segments" — and
	// TimestampedTranscript holds the capped evidence preview of the rendering
	// (one chunk per line, "[HH:MM:SS.mmm --> HH:MM:SS.mmm] text"). Both are
	// empty when the call asked for no timestamps or the backend produced
	// none.
	Timestamps            string `json:"timestamps,omitempty"`
	TimestampedTranscript string `json:"timestampedTranscript,omitempty"`
	// Transcripts references the full timestamped transcript as a temp-file
	// artifact (WebVTT). Stripped from evidence; persisted by the harness.
	Transcripts []ToolTranscriptFile `json:"transcripts,omitempty"`
	Notices     []string             `json:"notices,omitempty"`
	// CostMicros estimates what this transcription cost in USD millionths
	// (fal_pricing.go); zero for the local whisper runner.
	CostMicros int64 `json:"costMicros,omitempty"`
	// Command records the executed argv of the local whisper run that produced
	// this transcript (the CommandProvider contract); empty on the cloud
	// backends. This is the post-hoc record of which flags actually reached
	// the CLI — the VAD model, -otxt vs -ovtt, the resolved model path —
	// none of which the planner's Call carries.
	Command []string `json:"-"`
}

// ToolCommand names the executed argv of the local CLI run behind this result.
func (r ToolTranscribeResult) ToolCommand() []string { return r.Command }

// ToolNotices reports deterministic, user-facing caveats produced while
// generating the audio (e.g. a requested loop the model can't honor).
func (r ToolAudioResult) ToolNotices() []string { return r.Notices }

// ToolNotices reports deterministic, user-facing caveats produced while
// resolving the video body (e.g. a model with no source-video input when the
// user attached a video to extend, or an unavailable schema).
func (r ToolVideoResult) ToolNotices() []string { return r.Notices }

// ToolNotices reports deterministic, user-facing caveats produced while
// resolving the image body (e.g. a model with no source-image input when the
// user attached an image, or an unavailable schema).
func (r ToolImageResult) ToolNotices() []string { return r.Notices }

// ToolNotices reports deterministic, user-facing caveats produced while
// transcribing (e.g. an auto-detected language the user may want to confirm).
func (r ToolTranscribeResult) ToolNotices() []string { return r.Notices }

// NoticeProvider lets a tool's output carry deterministic user-facing caveats
// that the harness surfaces verbatim in the chat reply.
type NoticeProvider interface{ ToolNotices() []string }

// CommandProvider lets a tool's output carry the executed argv of the local
// CLI run that produced it — the binary path plus every flag, captured at the
// exec site. The harness zips it onto the persisted activity's command field
// (preferring it over the builder's display stub) exactly the way Permission
// rides the activity; json:"-" on the carrying field keeps it out of
// role:"tool" evidence, so a whisper command line's temp paths never enter a
// model context.
type CommandProvider interface{ ToolCommand() []string }

// ToolDiagnostics reports machine-facing resolution decisions recorded on a
// successful image generation (e.g. the Replicate reference rebind). Mirrors
// ToolNotices, but the harness routes them to tool evidence and telemetry,
// never the chat reply.
func (r ToolImageResult) ToolDiagnostics() []string { return r.Diagnostics }

// ToolDiagnostics reports machine-facing resolution decisions recorded on a
// successful video generation (e.g. a multi-reference rebind onto the model's
// reference array). Mirrors ToolNotices with the same routing split.
func (r ToolVideoResult) ToolDiagnostics() []string { return r.Diagnostics }

// DiagnosticProvider lets a tool's output carry machine-facing resolution
// diagnostics — how the request was mapped onto the model's inputs — that ride
// tool evidence and the persisted run but never the chat reply. The sibling of
// NoticeProvider.
type DiagnosticProvider interface{ ToolDiagnostics() []string }

type ToolAudioFile struct {
	TempPath  string `json:"tempPath,omitempty"`
	MimeType  string `json:"mimeType,omitempty"`
	SourceURL string `json:"sourceUrl,omitempty"`
}

// GeneratedVideo and GeneratedAudio are field-identical (Data/MimeType/
// SourceURL), and ToolVideoFile/ToolAudioFile are too (TempPath/MimeType/
// SourceURL). The media-writer helpers below take the fields they need as
// primitives rather than threading the concrete type through, so one helper
// body serves both media kinds without a per-kind copy.

type HarnessToolRegistry struct {
	definitions []HarnessToolDefinition
	byName      map[string]HarnessToolDefinition
	// openParams maps each open parameter name a registered tool declares to
	// the plan-grammar slot every tool declaring that name shares
	// (toolParamGrammarSchema) — the union harnessToolPlanSchema frees beside
	// the builtin call fields. A name has one shape for the whole registry,
	// which is what lets every parameter stay flat on the call object.
	openParams map[string]any
	// LoadErrors records the tools that failed to register — a broken tool
	// pack file, a name or parameter collision — one sentence each naming the
	// source. Never fatal: a bad extension costs only itself.
	LoadErrors []string
}

// Source labels for load errors and listings.
const (
	toolSourceBuiltin  = "the built-in tools"
	toolSourceAtelier  = "Atelier"
	toolSourceToolPack = "a tool pack"
)

// toolSource is one place the registry's tools come from. build returns its
// definitions plus a load error per definition it could not build; registered
// is the set of tool names the sources before it already registered, which a
// source that reads names from off disk (the tool packs) refuses to reuse.
type toolSource struct {
	label string
	build func(ctx context.Context, config AppConfig, app *App, registered map[string]bool) ([]HarnessToolDefinition, []string)
}

// toolSources lists where tools come from, in registration order: the
// built-in tools, Atelier's own tools (atelier_tools.go, author_tools.go), then
// the tool packs on disk (tool_packs.go). Nothing shadows — see
// registryAssembly.add — so the order only decides which definition a
// collision message names first.
func toolSources() []toolSource {
	return []toolSource{
		{label: toolSourceBuiltin, build: func(ctx context.Context, config AppConfig, app *App, _ map[string]bool) ([]HarnessToolDefinition, []string) {
			return builtinToolDefinitions(ctx, config, app), nil
		}},
		{label: toolSourceAtelier, build: func(context.Context, AppConfig, *App, map[string]bool) ([]HarnessToolDefinition, []string) {
			return appToolDefinitions()
		}},
		{label: toolSourceToolPack, build: func(_ context.Context, config AppConfig, _ *App, registered map[string]bool) ([]HarnessToolDefinition, []string) {
			return toolPackToolDefinitions(config, registered)
		}},
	}
}

// registryAssembly accumulates one registry build. Sources add their
// definitions in order and nothing shadows: a second definition of a tool
// name is a load error, never an override, because a definition that quietly
// replaced another could quietly lower its permission gate too.
type registryAssembly struct {
	definitions []HarnessToolDefinition
	byName      map[string]HarnessToolDefinition
	openParams  map[string]any
	loadErrors  []string
	disabled    map[string]bool
}

func newRegistryAssembly(disabled []string) *registryAssembly {
	assembly := &registryAssembly{
		byName:     map[string]HarnessToolDefinition{},
		openParams: map[string]any{},
		disabled:   map[string]bool{},
	}
	for _, name := range disabled {
		if name = strings.TrimSpace(name); name != "" {
			assembly.disabled[name] = true
		}
	}
	return assembly
}

// add registers one definition, or records why it could not: no name, a name
// already registered, or an open parameter declared in a shape another tool
// already gave that name (the grammar has one slot per parameter name).
func (a *registryAssembly) add(definition HarnessToolDefinition, label string) {
	name := strings.TrimSpace(definition.Name)
	// A definition's own Source (a tool pack's path) is more specific than
	// its source's label; stamped back so later collision messages can name it.
	source := strings.TrimSpace(definition.Source)
	if source == "" {
		source = strings.TrimSpace(label)
	}
	if source == "" {
		source = "an unknown source"
	}
	definition.Source = source
	if name == "" {
		a.loadErrors = append(a.loadErrors, fmt.Sprintf("a tool from %s has no name and was skipped", source))
		return
	}
	if a.disabled[name] {
		return
	}
	if previous, exists := a.byName[name]; exists {
		a.loadErrors = append(a.loadErrors, fmt.Sprintf("tool %q from %s was skipped: it is already registered from %s (tools.disabledTools removes one; nothing overrides it)", name, source, previous.Source))
		return
	}
	for _, param := range definition.OpenParams {
		existing, exists := a.openParams[param.Name]
		if !exists {
			continue
		}
		if !reflect.DeepEqual(existing, toolParamGrammarSchema(param)) {
			a.loadErrors = append(a.loadErrors, fmt.Sprintf("tool %q from %s was skipped: its parameter %q is already declared with another shape — a parameter name has one shape across every tool", name, source, param.Name))
			return
		}
	}
	// Committed only once every parameter passed, so a rejected tool leaves
	// no slot behind.
	for _, param := range definition.OpenParams {
		a.openParams[param.Name] = toolParamGrammarSchema(param)
	}
	a.definitions = append(a.definitions, definition)
	a.byName[name] = definition
}

// registeredNames is the set of tool names registered so far, handed to the
// next source so it can refuse to reuse one.
func (a *registryAssembly) registeredNames() map[string]bool {
	names := make(map[string]bool, len(a.byName))
	for name := range a.byName {
		names[name] = true
	}
	return names
}

func (a *registryAssembly) registry() HarnessToolRegistry {
	return HarnessToolRegistry{
		definitions: a.definitions,
		byName:      a.byName,
		openParams:  a.openParams,
		LoadErrors:  a.loadErrors,
	}
}

func newHarnessToolRegistry(definitions []HarnessToolDefinition) HarnessToolRegistry {
	assembly := newRegistryAssembly(nil)
	for _, definition := range definitions {
		assembly.add(definition, definition.Source)
	}
	return assembly.registry()
}

// TriageHints renders the routing sentences of the registered tools that
// carry one, under a shared preamble: the triage model learns from the
// registry itself which asks are Atelier's own to perform. Empty — and the
// triage prompt byte-identical — when no registered tool carries a hint.
func (r HarnessToolRegistry) TriageHints() string {
	var lines []string
	for _, definition := range r.definitions {
		if hint := strings.TrimSpace(definition.Triage); hint != "" {
			lines = append(lines, "- "+definition.Name+": "+hint)
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return "The tools below act on Atelier itself or extend what it can do, and no model can see or change that unaided. A request to do any of these is never answered from knowledge or by describing where to click: set needsTools true with responseMode \"text\", name the tool in toolTask, and carry the exact names the user stated. Never set mediaEdit or imageEdit for them and never route them to a generation mode.\n" + strings.Join(lines, "\n")
}

// defaultHarnessToolRegistry builds the per-turn tool catalog from every tool
// source (toolSources). ctx and app reach the sources that need capability
// introspection — a nil app or failed schema lookup degrades gracefully to the
// generic tool wording, so callers without an App (tests, the gateway's
// rebuild path) pass nil safely. The registry is built once per engine via
// sync.Once, so the schema reads and the tool-pack directory scans happen at
// most once per stream.
func defaultHarnessToolRegistry(ctx context.Context, config AppConfig, app *App) HarnessToolRegistry {
	assembly := newRegistryAssembly(config.Tools.DisabledTools)
	for _, source := range toolSources() {
		definitions, loadErrors := source.build(ctx, config, app, assembly.registeredNames())
		assembly.loadErrors = append(assembly.loadErrors, loadErrors...)
		for _, definition := range definitions {
			assembly.add(definition, source.label)
		}
	}
	return assembly.registry()
}

// builtinToolDefinitions is the compiled tool set: filesystem, editors, and
// the media families, each behind its capability gate.

func newHarnessToolExecutionContext(config AppConfig) HarnessToolExecutionContext {
	return HarnessToolExecutionContext{
		Config:     config,
		Filesystem: newFilesystemToolLayer(config.Tools.Filesystem),
	}
}

func builtinToolDefinitions(ctx context.Context, config AppConfig, app *App) []HarnessToolDefinition {
	definitions := filesystemToolDefinitions(config.Tools.Filesystem)
	// open_editor is unconditional: the built-in editors are a UI surface with
	// no keys, CLI, or model behind them, so an editor-open ask is always
	// servable (see editor_launch.go).
	definitions = append(definitions, openEditorToolDefinition())
	// compare_documents rides the same unconditional reasoning: it diffs two
	// of the conversation's documents in pure Go and opens the compare
	// workspace — no key, CLI, or model (see document_compare.go).
	definitions = append(definitions, compareDocumentsToolDefinition())
	// convert_subtitles is unconditional for the same reason: pure-Go WebVTT ↔
	// SubRip conversion over the conversation's transcript artifacts (see
	// subtitle.go), with no ffmpeg, key, or model behind it.
	definitions = append(definitions, convertSubtitlesToolDefinition())
	if imageGenerationConfigured(config) {
		definitions = append(definitions, imageGenerationToolDefinition(config))
	}
	videoAudioCapable := false
	if videoGenerationConfigured(config) {
		videoAudioCapable = videoModelSupportsAudio(ctx, config, app)
		definitions = append(definitions, videoGenerationToolDefinition(config, videoAudioCapable))
	}
	if speechGenerationConfigured(config) {
		speechDef := speechGenerationToolDefinition(videoAudioCapable, resolveSpeechProvider(config))
		speechDef.Description += " " + speechVoiceCatalogHint(ctx, config, app)
		definitions = append(definitions, speechDef)
		// list_voices rides the speech gate: its whole value is the model a
		// generate_speech call would speak on, and with speech unconfigured —
		// or dropped by airplane mode on a cloud route — there is none to list.
		definitions = append(definitions, listVoicesToolDefinition())
	}
	if dialogueGenerationConfigured(config) {
		provider := resolveSpeechProvider(config)
		model := resolveDefaultDialogueModel(config)
		// The description teaches the model it will actually call: its
		// flavor, limits, and voice catalog come from the schema at build
		// time (the speechVoiceCatalogHint contract — call only past the
		// gate, since the fetch loads the provider key).
		schema := loadSpeechSchema(ctx, config, app, provider, model)
		definitions = append(definitions, dialogueGenerationToolDefinition(provider,
			dialogueFactsFor(provider, schema, model),
			dialogueVoiceCatalog(provider, model, schema), videoAudioCapable))
		definitions[len(definitions)-1].Description += " " + dialogueVoiceCatalogHint(provider, model, schema)
	}
	if soundEffectsGenerationConfigured(config) {
		definitions = append(definitions, soundEffectsGenerationToolDefinition(resolveAudioProvider(config)))
	}
	if voiceDesignConfigured(config) {
		definitions = append(definitions, voiceGenerationToolDefinition())
	}
	if audioExtendConfigured(config) {
		definitions = append(definitions, extendAudioToolDefinition(resolveAudioProvider(config)))
	}
	if soundEffectsVideoConfigured(config) {
		definitions = append(definitions, soundEffectsVideoToolDefinition(resolveAudioProvider(config)))
	}
	if voiceChangeConfigured(config) {
		definitions = append(definitions, voiceChangeToolDefinition(ctx, config, app))
	}
	if transcribeAudioConfigured(config) {
		definitions = append(definitions, transcribeAudioToolDefinition(config))
	}
	if ffmpegToolsConfigured(config) {
		definitions = append(definitions, ffmpegToolDefinitions(config)...)
	}
	// The basic image tools bind to whichever backend the platform resolved
	// (sips on macOS with ImageMagick fallback, ImageMagick elsewhere) —
	// nil (nothing appended) when neither is available.
	definitions = append(definitions, basicImageToolDefinitions(config)...)
	if imageMagickToolsConfigured(config) {
		definitions = append(definitions, imagemagickImageToolDefinitions()...)
	}
	if lipsyncConfigured(config) {
		definitions = append(definitions, lipsyncToolDefinition(config, videoAudioCapable))
	}
	if imageUpscaleConfigured(config) {
		definitions = append(definitions, imageUpscaleToolDefinition(config))
	}
	if videoUpscaleConfigured(config) {
		definitions = append(definitions, videoUpscaleToolDefinition(config))
	}
	if videoReframeConfigured(config) {
		definitions = append(definitions, videoReframeToolDefinition(config))
	}
	if videoRestyleConfigured(config) {
		definitions = append(definitions, videoRestyleToolDefinition(config))
	}
	if videoCharacterReplaceConfigured(config) {
		definitions = append(definitions, videoCharacterReplaceToolDefinition(config))
	}
	return definitions
}

// videoModelSupportsAudio reports whether any configured video model exposes a
// native generate_audio input — i.e. the model can render a video with
// synchronized audio (speech, music, ambient) from the prompt alone, no
// separate generate_speech + lip_sync chain needed. The check mirrors the
// runtime resolver (findNative "video" "generateAudio") so the planner's tool
// description and the execution-time body building cannot disagree about a
// model's audio capability.
//
// A nil app, an unavailable schema (offline, fetch failed), or a nil schema
// all report false: the description then stays generic and the planner falls
// back to today's behavior. findNative is nil-schema-safe (returns false), so
// the override path still works even when the network is unreachable. The
// lookup is gated by videoGenerationConfigured upstream, so this only runs when
// a fal key is present; the OpenAPI endpoint is public but the shared fetch
// path loads the key the same way generation calls do.
func videoModelSupportsAudio(ctx context.Context, config AppConfig, app *App) bool {
	if app == nil || app.client == nil {
		return false
	}
	// The Replicate backend reports false: the audio-capable introspection
	// below reads fal's schema dialect and fal's model slots, and guessing a
	// Replicate model's audio capability would let the planner promise
	// narration the model can't render. Fail-closed to the generic
	// description, the same posture as an unavailable schema.
	provider := videoGenerationProvider(config)
	if provider != "fal" && provider != "runware" {
		return false
	}
	if provider == "runware" {
		// Runware's video schemas carry no generate_audio toggle (audio is
		// model-fixed, not requested), but the public models index tags the
		// audio-native packagings with the "audio" capability — the
		// provider's own statement that the model renders synchronized audio,
		// speech included, from the prompt alone (MiniMax H3 serves t2v and
		// i2v with it; Kling 4.0's untagged packaging stays silent). The tag
		// drives the same single-call narration guidance a fal generateAudio
		// toggle does.
		if app == nil || app.client == nil {
			return false
		}
		models, err := newRunwareClient(app.client, "").ListModels(ctx)
		if err != nil {
			return false
		}
		audioTagged := make(map[string]bool, len(models))
		for _, model := range models {
			audioTagged[model.ID] = runwareModelHasCapability(model, "audio")
		}
		for _, model := range []string{
			resolveDefaultVideoModel(config),
			resolveDefaultVideoImageModel(config),
			resolveDefaultVideoExtendModel(config),
		} {
			if audioTagged[strings.TrimSpace(model)] {
				return true
			}
		}
		return false
	}
	cache := newFalSchemaCache(app.client, config.Storage.Root)
	overrides := loadFalOverrides(config.Storage.Root)
	for _, model := range []string{
		resolveDefaultVideoModel(config),
		resolveDefaultVideoImageModel(config),
		resolveDefaultVideoExtendModel(config),
		resolveDefaultVideoMotionModel(config),
	} {
		if strings.TrimSpace(model) == "" {
			continue
		}
		schema := cache.Get(ctx, model)
		if _, _, ok := findNative(schema, overrides, "video", model, "generateAudio"); ok {
			return true
		}
	}
	return false
}

// imageGenerationConfigured reports whether any image-generation backend is
// ready to serve a generate_image call: the Ollama image model is set, fal.ai
// or Replicate is the selected image provider with a model configured, or the
// local OpenAI-compatible image server has a model configured.
func imageGenerationConfigured(config AppConfig) bool {
	// Airplane mode keeps local image backends (Ollama, the OpenAI-compatible
	// server) and drops the cloud-routed ones — no silent rerouting to a
	// different backend than the user configured.
	if airplaneModeActive(config) {
		switch imageGenerationProvider(config) {
		case "ollama", "openai-compatible":
		default:
			return false
		}
	}
	if strings.TrimSpace(config.Providers.Ollama.Models.Image) != "" {
		return true
	}
	if strings.TrimSpace(config.Models.ImageProvider) == "fal" &&
		strings.TrimSpace(config.Providers.Fal.Model) != "" {
		return true
	}
	if strings.TrimSpace(config.Models.ImageProvider) == "replicate" &&
		strings.TrimSpace(config.Providers.Replicate.Model) != "" {
		return true
	}
	if strings.TrimSpace(config.Models.ImageProvider) == "runware" &&
		strings.TrimSpace(config.Providers.Runware.Model) != "" {
		return true
	}
	return strings.TrimSpace(config.Models.ImageProvider) == "openai-compatible" &&
		strings.TrimSpace(config.Providers.OpenAICompatible.Model) != ""
}

// resolveDefaultImageModel returns the image model the generate_image tool
// should use when the call doesn't override it, taking the configured image
// provider into account.
func resolveDefaultImageModel(config AppConfig) string {
	if strings.TrimSpace(config.Models.ImageProvider) == "fal" {
		if model := strings.TrimSpace(config.Providers.Fal.Model); model != "" {
			return model
		}
		return defaultFalImageModel
	}
	if strings.TrimSpace(config.Models.ImageProvider) == "replicate" {
		if model := strings.TrimSpace(config.Providers.Replicate.Model); model != "" {
			return model
		}
		return defaultReplicateImageModel
	}
	if strings.TrimSpace(config.Models.ImageProvider) == "runware" {
		if model := strings.TrimSpace(config.Providers.Runware.Model); model != "" {
			return model
		}
		return defaultRunwareImageModel
	}
	if strings.TrimSpace(config.Models.ImageProvider) == "openai-compatible" {
		return strings.TrimSpace(config.Providers.OpenAICompatible.Model)
	}
	return strings.TrimSpace(config.Providers.Ollama.Models.Image)
}

// resolveDefaultImageEditModel returns the image-to-image model the
// generate_image tool uses when the user attached a source image to transform.
// Mirrors resolveDefaultImageModel: fal, Replicate, and Runware expose
// image-to-image as dedicated models, while Ollama reuses its single image
// model (it accepts source images inline via the request's images field). The
// OpenAI-compatible server is ollama-style — one model for both, with source
// images riding the request. Runware's edit resolver falls back to its
// generation slot (ImageEditModel → Model) so a config from the single-slot
// era — or a conversation pin saved before the split, which landed on Model —
// keeps editing with the model it always did.
func resolveDefaultImageEditModel(config AppConfig) string {
	if strings.TrimSpace(config.Models.ImageProvider) == "fal" {
		if model := strings.TrimSpace(config.Providers.Fal.ImageEditModel); model != "" {
			return model
		}
		return defaultFalImageEditModel
	}
	if strings.TrimSpace(config.Models.ImageProvider) == "replicate" {
		if model := strings.TrimSpace(config.Providers.Replicate.ImageEditModel); model != "" {
			return model
		}
		return defaultReplicateImageEditModel
	}
	if strings.TrimSpace(config.Models.ImageProvider) == "runware" {
		if model := strings.TrimSpace(config.Providers.Runware.ImageEditModel); model != "" {
			return model
		}
		if model := strings.TrimSpace(config.Providers.Runware.Model); model != "" {
			return model
		}
		return defaultRunwareImageEditModel
	}
	if strings.TrimSpace(config.Models.ImageProvider) == "openai-compatible" {
		return strings.TrimSpace(config.Providers.OpenAICompatible.Model)
	}
	return strings.TrimSpace(config.Providers.Ollama.Models.Image)
}

// falKeyConfigured reports whether a fal.ai API key is present in the keychain.
// Used by the fal-only tool gates (upscale, video, audio) so a tool is offered
// only when it can actually run — without this, a keyless user sees the tool
// offered and it fails at call time with errFalKeyNotConfigured. The key is read
// from the keychain rather than the stale Fal.Enabled config flag (which is only
// populated when the frontend re-persists config), so the gate reflects the
// moment a key is saved. The registry is built once per stream, so this is one
// keychain read per turn per gate.
func falKeyConfigured() bool {
	key, err := loadFalAPIKey()
	return err == nil && strings.TrimSpace(key) != ""
}

// replicateKeyConfigured is the Replicate sibling of falKeyConfigured, gating
// the Replicate-routed generate_video path on live keychain state.
func replicateKeyConfigured() bool {
	key, err := loadReplicateAPIKey()
	return err == nil && strings.TrimSpace(key) != ""
}

// runwareKeyConfigured is the Runware sibling of the two above, gating every
// runware-routed media path on live keychain state.
func runwareKeyConfigured() bool {
	key, err := loadRunwareAPIKey()
	return err == nil && strings.TrimSpace(key) != ""
}

// imageUpscaleConfigured reports whether the upscale_image tool should be
// offered, routing by imageGenerationProvider: replicate needs its token,
// runware its key, every other provider runs fal and needs a fal.ai key. The
// key check avoids offering a tool guaranteed to fail at call time with a
// key-not-configured error.
func imageUpscaleConfigured(config AppConfig) bool {
	// Cloud-only (fal endpoint, or Replicate/Runware when they route the image
	// provider): airplane mode drops the tool.
	if airplaneModeActive(config) {
		return false
	}
	switch imageGenerationProvider(config) {
	case "replicate":
		return replicateKeyConfigured()
	case "runware":
		return runwareKeyConfigured()
	}
	return falKeyConfigured()
}

// resolveDefaultImageUpscaleModel returns the upscaler model the upscale_image
// tool uses when the call doesn't override it, routing by the image provider —
// fal's endpoint on every provider but replicate and runware. Falls back to
// the const default when the user hasn't picked one in Settings.
func resolveDefaultImageUpscaleModel(config AppConfig) string {
	switch imageGenerationProvider(config) {
	case "replicate":
		if model := strings.TrimSpace(config.Providers.Replicate.UpscaleModel); model != "" {
			return model
		}
		return defaultReplicateUpscaleModel
	case "runware":
		if model := strings.TrimSpace(config.Providers.Runware.UpscaleModel); model != "" {
			return model
		}
		return defaultRunwareImageUpscaleModel
	}
	if model := strings.TrimSpace(config.Providers.Fal.UpscaleModel); model != "" {
		return model
	}
	return defaultFalUpscaleModel
}

// videoUpscaleConfigured mirrors imageUpscaleConfigured's provider-aware
// routing for the upscale_video tool: replicate needs its token, runware its
// key, every other provider runs fal and needs a fal.ai key.
func videoUpscaleConfigured(config AppConfig) bool {
	// Cloud-only: airplane mode drops the tool.
	if airplaneModeActive(config) {
		return false
	}
	switch videoGenerationProvider(config) {
	case "replicate":
		return replicateKeyConfigured()
	case "runware":
		return runwareKeyConfigured()
	}
	return falKeyConfigured()
}

// resolveDefaultVideoUpscaleModel returns the video-upscaler model the
// upscale_video tool uses when the call doesn't override it, routing by the
// video provider — fal's endpoint on every provider but replicate and
// runware. Falls back to the const default when the user hasn't picked one
// in Settings.
func resolveDefaultVideoUpscaleModel(config AppConfig) string {
	switch videoGenerationProvider(config) {
	case "replicate":
		if model := strings.TrimSpace(config.Providers.Replicate.VideoUpscaleModel); model != "" {
			return model
		}
		return defaultReplicateVideoUpscaleModel
	case "runware":
		if model := strings.TrimSpace(config.Providers.Runware.VideoUpscaleModel); model != "" {
			return model
		}
		return defaultRunwareVideoUpscaleModel
	}
	if model := strings.TrimSpace(config.Providers.Fal.VideoUpscaleModel); model != "" {
		return model
	}
	return defaultFalVideoUpscaleModel
}

// videoReframeConfigured mirrors imageUpscaleConfigured's provider-aware
// routing for the reframe_video tool: replicate needs its token, every other
// provider runs fal and needs a fal.ai key. Runware is the exception that
// proves the provider-follows rule: its catalog publishes no video-reframe
// model (the only "reframe" entry is Ideogram's IMAGE reframer), so the gate
// closes under a runware video provider rather than offering a tool that can
// only fail — the local transform_video covers shape changes by crop/blur/pad.
func videoReframeConfigured(config AppConfig) bool {
	// Cloud-only: airplane mode drops the tool (the local transform_video
	// covers shape changes by crop/blur/pad).
	if airplaneModeActive(config) {
		return false
	}
	switch videoGenerationProvider(config) {
	case "replicate":
		return replicateKeyConfigured()
	case "runware":
		return false
	}
	return falKeyConfigured()
}

// resolveDefaultVideoReframeModel returns the reframe model the reframe_video
// tool uses when the call doesn't override it, routing by the video provider —
// fal's endpoint on every provider but replicate. Falls back to the const
// default when the user hasn't picked one in Settings.
func resolveDefaultVideoReframeModel(config AppConfig) string {
	if videoGenerationProvider(config) == "replicate" {
		if model := strings.TrimSpace(config.Providers.Replicate.VideoReframeModel); model != "" {
			return model
		}
		return defaultReplicateVideoReframeModel
	}
	if model := strings.TrimSpace(config.Providers.Fal.VideoReframeModel); model != "" {
		return model
	}
	return defaultFalVideoReframeModel
}

// videoRestyleConfigured mirrors imageUpscaleConfigured's provider-aware
// routing for the restyle_video tool: replicate needs its token, runware its
// key, every other provider runs fal and needs a fal.ai key.
func videoRestyleConfigured(config AppConfig) bool {
	// Cloud-only: airplane mode drops the tool.
	if airplaneModeActive(config) {
		return false
	}
	switch videoGenerationProvider(config) {
	case "replicate":
		return replicateKeyConfigured()
	case "runware":
		return runwareKeyConfigured()
	}
	return falKeyConfigured()
}

// resolveDefaultVideoRestyleModel returns the restyle model the restyle_video
// tool uses when the call doesn't override it, routing by the video provider —
// fal's endpoint on every provider but replicate and runware. Falls back to
// the const default when the user hasn't picked one in Settings.
func resolveDefaultVideoRestyleModel(config AppConfig) string {
	switch videoGenerationProvider(config) {
	case "replicate":
		if model := strings.TrimSpace(config.Providers.Replicate.VideoRestyleModel); model != "" {
			return model
		}
		return defaultReplicateVideoRestyleModel
	case "runware":
		if model := strings.TrimSpace(config.Providers.Runware.VideoRestyleModel); model != "" {
			return model
		}
		return defaultRunwareVideoRestyleModel
	}
	if model := strings.TrimSpace(config.Providers.Fal.VideoRestyleModel); model != "" {
		return model
	}
	return defaultFalVideoRestyleModel
}

// videoGenerationConfigured reports whether the generate_video tool should be
// offered, routing by videoGenerationProvider: the fal path needs a fal video
// model configured AND a fal.ai key present (the historical gate), the
// Replicate path needs a Replicate video model configured AND its key. The key
// checks avoid offering a tool that is guaranteed to fail at call time with a
// key-not-configured error. Audio generation stays fal-only; lip_sync routes
// by its own Models.LipsyncProvider gate (lipsyncConfigured), and the video
// transforms (upscale/reframe/restyle) follow VideoProvider and keep their own
// provider-aware gates.
func videoGenerationConfigured(config AppConfig) bool {
	// Cloud-only: fal, Replicate, and Runware are the video backends, so
	// airplane mode drops the tool outright.
	if airplaneModeActive(config) {
		return false
	}
	switch videoGenerationProvider(config) {
	case "replicate":
		if strings.TrimSpace(config.Providers.Replicate.VideoModel) == "" &&
			strings.TrimSpace(config.Providers.Replicate.VideoImageModel) == "" {
			return false
		}
		return replicateKeyConfigured()
	case "runware":
		// mergeAppConfig seeds the runware slots on provider selection, so the
		// slot half is normally satisfied the moment the provider is picked.
		if strings.TrimSpace(config.Providers.Runware.VideoModel) == "" &&
			strings.TrimSpace(config.Providers.Runware.VideoImageModel) == "" {
			return false
		}
		return runwareKeyConfigured()
	}
	if strings.TrimSpace(config.Providers.Fal.VideoModel) == "" &&
		strings.TrimSpace(config.Providers.Fal.VideoImageModel) == "" {
		return false
	}
	return falKeyConfigured()
}

// resolveDefaultVideoModel returns the text-to-video model the generate_video
// tool uses when the call doesn't override it, routing by
// videoGenerationProvider.
func resolveDefaultVideoModel(config AppConfig) string {
	switch videoGenerationProvider(config) {
	case "replicate":
		if model := strings.TrimSpace(config.Providers.Replicate.VideoModel); model != "" {
			return model
		}
		return defaultReplicateVideoModel
	case "runware":
		if model := strings.TrimSpace(config.Providers.Runware.VideoModel); model != "" {
			return model
		}
		return defaultRunwareVideoModel
	}
	if model := strings.TrimSpace(config.Providers.Fal.VideoModel); model != "" {
		return model
	}
	return defaultFalVideoModel
}

// resolveDefaultVideoImageModel returns the image-to-video model used to animate
// an attached image, routing by videoGenerationProvider like
// resolveDefaultVideoModel.
func resolveDefaultVideoImageModel(config AppConfig) string {
	switch videoGenerationProvider(config) {
	case "replicate":
		if model := strings.TrimSpace(config.Providers.Replicate.VideoImageModel); model != "" {
			return model
		}
		return defaultReplicateVideoImageModel
	case "runware":
		if model := strings.TrimSpace(config.Providers.Runware.VideoImageModel); model != "" {
			return model
		}
		return defaultRunwareVideoImageModel
	}
	if model := strings.TrimSpace(config.Providers.Fal.VideoImageModel); model != "" {
		return model
	}
	return defaultFalVideoImageModel
}

// resolveDefaultVideoExtendModel returns the video-extend model used to continue
// an attached video clip, routing by videoGenerationProvider like the other
// video slots — fal's Veo extend endpoint on fal, Grok Imagine's extension
// endpoint on replicate. Neither backend has a dedicated listing category for
// extend endpoints, so both defaults are known-good ids the user can override
// in Settings.
func resolveDefaultVideoExtendModel(config AppConfig) string {
	switch videoGenerationProvider(config) {
	case "replicate":
		if model := strings.TrimSpace(config.Providers.Replicate.VideoExtendModel); model != "" {
			return model
		}
		return defaultReplicateVideoExtendModel
	case "runware":
		if model := strings.TrimSpace(config.Providers.Runware.VideoExtendModel); model != "" {
			return model
		}
		return defaultRunwareVideoExtendModel
	}
	if model := strings.TrimSpace(config.Providers.Fal.VideoExtendModel); model != "" {
		return model
	}
	return defaultFalVideoExtendModel
}

// resolveDefaultVideoMotionModel returns the motion-control model used to apply
// an attached video's motion to an attached image's subject, selected when the
// turn carries both an image and a video.
func resolveDefaultVideoMotionModel(config AppConfig) string {
	if model := strings.TrimSpace(config.Providers.Fal.VideoMotionModel); model != "" {
		return model
	}
	return defaultFalVideoMotionModel
}

// resolveDefaultVideoKeyframeModel returns the keyframe (start→end transition)
// model used when the planner requests a two-frame transition. Fal keeps a
// dedicated slot (the Seedance endpoint by default); on Runware the pinned
// image-to-video model serves the transition, because the same packaging
// declares text-to-video, image-to-video, and the two-frame inputs.frameImages
// (Kling 4.0, MiniMax H3) — a separate keyframe slot would list the same
// models twice.
func resolveDefaultVideoKeyframeModel(config AppConfig) string {
	if videoGenerationProvider(config) == "runware" {
		return resolveDefaultVideoImageModel(config)
	}
	if model := strings.TrimSpace(config.Providers.Fal.VideoKeyframeModel); model != "" {
		return model
	}
	return defaultFalVideoKeyframeModel
}

// nonEmptyVideos returns the trimmed, non-empty entries of videos — the shape
// the generate_video executor and its siblings consume — treating nil as empty.
func nonEmptyVideos(videos []string) []string {
	out := make([]string, 0, len(videos))
	for _, v := range videos {
		if s := strings.TrimSpace(v); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// nonEmptyAudios is the audio sibling of nonEmptyVideos — the shape
// join_audios consumes (order preserved: attachment order is the sequence).
func nonEmptyAudios(audios []string) []string {
	out := make([]string, 0, len(audios))
	for _, a := range audios {
		if s := strings.TrimSpace(a); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// historyMediaForSource re-reads the conversation's most recent artifact of
// the planner-requested source kind when the turn's slots don't carry it —
// the explicit-source counterpart of the harness's cross-turn fallback. Used
// only on the planned tool path, where Storage and ConversationID are wired;
// the direct/UI tool path has no conversation to consult and gets nil.
func historyMediaForSource(tools HarnessToolExecutionContext, kind string) []string {
	if strings.TrimSpace(tools.ConversationID) == "" {
		return nil
	}
	req := ChatRequest{ConversationID: tools.ConversationID}
	switch kind {
	case "image":
		return latestAttachedImagesForTurn(req, tools.Storage)
	case "video":
		return latestAttachedVideosForTurn(req, tools.Storage)
	}
	return nil
}

// firstAttachedVideo returns the first non-empty attached video, for the
// single-clip consumers of AttachedVideos (lip sync, video upscaling, extend).
func firstAttachedVideo(videos []string) string {
	for _, v := range videos {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

// firstAttachedAudio returns the first non-empty attached audio, for the
// single-clip consumers of AttachedAudios (transcribe_audio, lip sync, the
// voice-cloning reference, extend_audio) — fal's audio endpoints each take one
// audio_url.
func firstAttachedAudio(audios []string) string {
	for _, a := range audios {
		if s := strings.TrimSpace(a); s != "" {
			return s
		}
	}
	return ""
}

// nonEmptyImages returns the trimmed, non-empty entries of images — the shape
// compose_images consumes (a watermark's base+overlay pair, or a collage's
// every image) — treating nil as empty.
func nonEmptyImages(images []string) []string {
	out := make([]string, 0, len(images))
	for _, image := range images {
		if s := strings.TrimSpace(image); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// firstAttachedImage returns the first non-empty attached image, for the
// single-image consumers of AttachedImages (transform_image, probe_image,
// optimize_image, image upscaling — convert_image loops over every attached
// image instead).
func firstAttachedImage(images []string) string {
	for _, image := range images {
		if s := strings.TrimSpace(image); s != "" {
			return s
		}
	}
	return ""
}

// referenceMediaPhrase names the reference media a reference-mode generate_video
// call actually delivered, for its summary: "the attached image and 2 videos",
// "the attached videos", etc. Counts of zero mean that side was dropped by the
// resolver (or never attached) and are omitted.
func referenceMediaPhrase(imagesUsed bool, videosUsed bool, imageCount, videoCount int) string {
	var parts []string
	switch {
	case !imagesUsed:
	case imageCount == 1:
		parts = append(parts, "the attached image")
	default:
		parts = append(parts, fmt.Sprintf("%d attached images", imageCount))
	}
	switch {
	case !videosUsed:
	case videoCount == 1:
		parts = append(parts, "the attached video")
	default:
		parts = append(parts, fmt.Sprintf("%d attached videos", videoCount))
	}
	if len(parts) == 0 {
		return "the attached media"
	}
	return strings.Join(parts, " and ")
}

// videoGenerationDescription assembles the generate_video tool description.
// audioCapable is the resolved capability of the configured video models
// (videoModelSupportsAudio); when true the description steers the planner toward
// a single generate_video call for narration rather than a generate_speech +
// lip_sync chain. The wording is generic — it never names the specific model —
// so it survives a model swap without rewording.
func videoGenerationDescription(audioCapable bool) string {
	base := "Use this when the user asks to create, animate, extend, or render a video or short clip. Works from a text description; when the user attached an image, animates that image (image-to-video); when the user attached a video, extends it into a longer clip (Veo extend); when the user attached both an image and a video, transfers the video's motion onto the image's subject (motion control — the output keeps the IMAGE's scene; when the user instead wants the VIDEO's scene kept and the person in it swapped for the pictured character, use replace_character when it is listed) — describe the desired result in the prompt and do not ask the user which source to use. These defaults interpret the attachments as sources to animate, extend, or copy motion from; pass useVideoAs:\"reference\" instead when the attachments are references — characters, style, or scenes that should guide a brand-new clip rather than serve as its source — and every attached image and video is sent as reference media. When the user's words name one source but the attachments imply another (\"animate the image\" while the newest conversation artifact is a video, or \"extend the clip\" while it is an image), pass source:\"image\", \"video\", or \"motion\" to make the named source drive the clip — it is fetched from conversation history when not attached. The clip is attached to the assistant reply. Generation runs for a minute or more. A length the user states — \"create a 3s video\", \"make it 10 seconds long\" — rides the duration parameter (e.g. duration:\"3\"); prompt prose cannot set the clip's length, and an omitted duration falls to the configured default. Pass negativePrompt to steer content away from unwanted elements, and generateAudio:false when the user wants a silent clip. To make a transition between two images — a start frame morphing into an end frame — attach exactly two images and pass imageRole:\"keyframes\" (the first image is the opening frame, the last is the closing frame; images resolve attached files first, then @-mentioned assets, so when the user's words name the start frame as an @-mention and the end frame as the attached file, pass openingFrame:\"second\" to open on the mention)."
	if audioCapable {
		return base + " This video model can also generate synchronized audio (speech, music, ambient sound) from the prompt. For narration, a voice-over, or a speaking character, prefer a single generate_video call with the spoken text in the prompt over chaining generate_speech + lip_sync. When the voice is a THOUGHT or inner monologue — the user asks for no lip movement — keep the single call and say so in the prompt (the character thinks it as a voice-over, the lips stay still), so the model does not animate the line as on-screen speech."
	}
	return base
}

func videoGenerationToolDefinition(config AppConfig, audioCapable bool) HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "generate_video",
		Title:       "Generate video",
		Description: videoGenerationDescription(audioCapable),
		Example:     `{"name":"generate_video","content":"a drone shot flying over a misty pine forest at sunrise","aspectRatio":"16:9","duration":"5"}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: generateVideoParamSchema(),
		Validate: func(prefix string, call HarnessToolCall) []string {
			if strings.TrimSpace(call.Content) == "" {
				return []string{prefix + ".content is required for generate_video (the video prompt)"}
			}
			if role := strings.TrimSpace(call.UseVideoAs); role != "" && role != "motion" && role != "reference" {
				return []string{prefix + ".useVideoAs must be \"motion\" or \"reference\" for generate_video"}
			}
			if src := strings.TrimSpace(call.Source); src != "" && src != "image" && src != "video" && src != "motion" {
				return []string{prefix + ".source must be \"image\", \"video\", or \"motion\" for generate_video"}
			}
			// Both corrections lead with OMIT: the remedy for a single starting
			// frame is dropping the param, and a message that only names
			// "keyframes" reads as an instruction to set it — which needs two
			// images. In one recorded conversation, the planner passed
			// imageRole:"reference" (useVideoAs's value) for a one-image
			// animate ask, read "imageRole must be \"keyframes\"" literally,
			// concluded the request was impossible with one image, and closed
			// the loop with no video.
			if role := strings.TrimSpace(call.ImageRole); role != "" && role != "keyframes" {
				return []string{fmt.Sprintf("%s.imageRole %q is not valid for generate_video: omit imageRole to animate a single attached image (image-to-video, the default); pass \"keyframes\" only for a start→end transition between exactly two images; for attachments that are references, pass useVideoAs:\"reference\" instead", prefix, role)}
			}
			if opening := strings.ToLower(strings.TrimSpace(call.OpeningFrame)); opening != "" {
				if !strings.EqualFold(strings.TrimSpace(call.ImageRole), "keyframes") {
					return []string{prefix + ".openingFrame is not valid here for generate_video: omit openingFrame — a single attached image is already the clip's starting frame; it only applies with imageRole \"keyframes\" (a transition between exactly two images)"}
				}
				if opening != "first" && opening != "second" {
					return []string{prefix + ".openingFrame must be \"first\" or \"second\" for generate_video"}
				}
			}
			// artifactId and at belong to other tools (convert_subtitles/burn_subtitles,
			// screenshot_video) and generate_video ignores them — but the planner
			// invented both when a triage note named the frame ids
			// (it split the turn into one call per image, binding each id, and
			// the second call's paid duplicate diagnosis collided with the
			// first call's forward-fed clip). The correction re-anchors the
			// shape: the attachments already ride the call, and a transition is
			// ONE call carrying both frames.
			if id := strings.TrimSpace(call.ArtifactID); id != "" {
				return []string{fmt.Sprintf("%s.artifactId is not a generate_video parameter — the turn's attached images already resolve onto the call automatically; do not bind them per call. For a start→end transition pass imageRole:\"keyframes\" and make it ONE call carrying both frames (the first attached image opens the clip, the last closes it)", prefix)}
			}
			if strings.TrimSpace(call.At) != "" {
				return []string{prefix + ".at is not a generate_video parameter (frame grabs at a timestamp belong to screenshot_video) — omit it"}
			}
			return nil
		},
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			if tools.GenerateVideo == nil {
				return nil, "video generation unavailable", errors.New("video generation is not available in this context")
			}
			// Attached media picks the generation mode and model, in priority
			// order: an attached video switches to a Veo extend endpoint
			// (continues the clip), an attached image switches to
			// image-to-video (animates the frame; multiple images switch to
			// reference-to-video when the model supports it), otherwise
			// text-to-video. An image AND a video together switch to motion
			// control (the video's motion applied to the image's subject).
			// useVideoAs:"reference" overrides that diagnosis: the planner
			// judged the attachments to be references — characters, style, or
			// scenes guiding a new clip — rather than sources to extend or
			// copy motion from, so the reference-capable image model gets the
			// turn and every attached video is sent alongside the images
			// (a character sheet plus style reference clips routed to motion
			// control, whose motion analyzer rejected the freeze-frame-heavy
			// references). The planner may still override the model per call.
			attachedImages := tools.AttachedImages
			attachedVideos := nonEmptyVideos(tools.AttachedVideos)
			videoRole := strings.ToLower(strings.TrimSpace(call.UseVideoAs))
			source := strings.ToLower(strings.TrimSpace(call.Source))
			keyframes := strings.EqualFold(strings.TrimSpace(call.ImageRole), "keyframes")
			// Keyframe-intent recovery: triage routed the turn as a two-frame
			// transition but the planner dropped imageRole from its call — the
			// same planner-drop family as the lost durations. Left alone, a
			// bare two-image call degrades to the reference diagnosis: both
			// frames ride as loose style/character guidance and the clip's
			// ending is not anchored to the end frame (the paid clip ignored
			// the frame the user named as the ending, while the reply claimed
			// it settled into it). Triage's toolTask is the harness's own
			// routing note, so when it names keyframes and the call expresses
			// no opinion of its own — no imageRole, no useVideoAs:"reference",
			// no source override — the diagnosis binds it. Exactly two images
			// and no attached video: keyframes needs exactly two, and a video
			// alongside means motion control, not a transition. The planner's
			// explicit choices always win over the prose.
			recoveredKeyframes := false
			if !keyframes && len(attachedImages) == 2 && len(attachedVideos) == 0 &&
				videoRole != "reference" && source == "" && triageNamesKeyframes(tools.TriageTask) {
				keyframes = true
				recoveredKeyframes = true
			}
			if keyframes && len(attachedImages) != 2 {
				return nil, "video generation unavailable", fmt.Errorf(
					"imageRole \"keyframes\" needs exactly two images (the first and last frames); %d were attached",
					len(attachedImages))
			}
			// openingFrame places the transition's opening frame when the slot
			// order disagrees with the user's words — the attachments-then-
			// mentions resolution put the named start frame second. Applied
			// before everything that reads attachedImages so the aspect-ratio
			// inheritance and the resolver's start/end split both follow the
			// named opening frame. The swap allocates rather than mutating
			// tools.AttachedImages in place — the context is shared across a
			// round's calls, and a sibling generate_video call must not
			// inherit the reordered slots. The swap itself carries no notice:
			// nothing is dropped, and the evidence shows the call the planner
			// made.
			if keyframes && strings.EqualFold(strings.TrimSpace(call.OpeningFrame), "second") && len(attachedImages) == 2 {
				attachedImages = []string{attachedImages[1], attachedImages[0]}
			}
			// An explicit source overrides the attachment-count diagnosis when
			// the planner judged the user's words point at one kind — "animate
			// the image" on a turn whose fallback slot resolved to the newest
			// artifact, a video, say. The named kind must exist: it is re-read
			// from conversation history when the slots lack it, other kinds
			// are dropped with a notice, and an unfulfillable source fails the
			// call rather than generating a clip nobody asked for. Reference
			// mode is the stronger, existing override and bypasses this.
			var sourceNotices []string
			if videoRole != "reference" {
				switch source {
				case "image":
					if len(attachedImages) == 0 {
						attachedImages = historyMediaForSource(tools, "image")
					}
					if len(attachedImages) == 0 {
						return nil, "video generation unavailable", errors.New(`source "image" is set but no image is attached or in conversation history`)
					}
					if len(attachedVideos) > 0 {
						attachedVideos = nil
						sourceNotices = append(sourceNotices, `source "image" is set for this clip: the attached video was not used — pass source "motion" to transfer its motion onto the image.`)
					}
				case "video":
					if len(attachedVideos) == 0 {
						attachedVideos = nonEmptyVideos(historyMediaForSource(tools, "video"))
					}
					if len(attachedVideos) == 0 {
						return nil, "video generation unavailable", errors.New(`source "video" is set but no video is attached or in conversation history`)
					}
					if len(attachedImages) > 0 {
						attachedImages = nil
						sourceNotices = append(sourceNotices, `source "video" is set for this clip: the attached image was not used — pass source "motion" to transfer a video's motion onto it.`)
					}
				case "motion":
					// Both sides must be user-provided; a source-named combo is
					// never half-assembled from history.
					if len(attachedImages) == 0 || len(attachedVideos) == 0 {
						return nil, "video generation unavailable", errors.New(`source "motion" is set but needs both an image and a video; attach or @-mention both`)
					}
				}
			}
			// The Replicate backend serves text-to-video, image-to-video, and
			// extend (a video-only, non-reference turn continues the clip on the
			// extend model). Motion control, video-reference turns, and keyframes
			// still fail up front with the remedy in the message
			// (errReplicateVideoSourceUnsupported) rather than selecting a fal
			// slot that would 404 at Replicate — the resolver holds the same
			// line for requests that carry a planner-specified model. The
			// Runware backend refuses only motion control and video-reference
			// turns (errRunwareVideoSourceUnsupported): its models declare
			// inputs.frameImages and two images auto-distribute to the first and
			// last frames (Kling 4.0, the MiniMax H3 family), so a keyframe turn
			// rides the image-to-video slot like any other frame turn, and the
			// resolver holds the schema line — a pinned model that cannot hold
			// the pair (no frameImages, or a one-entry ceiling) fails before any
			// money moves.
			extendTurn := len(attachedVideos) > 0 && len(attachedImages) == 0 && videoRole != "reference"
			if provider := videoGenerationProvider(tools.Config); provider == "runware" {
				if len(attachedVideos) > 0 && !extendTurn {
					return nil, "video generation unavailable", errRunwareVideoSourceUnsupported
				}
			} else if provider == "replicate" && (keyframes || (len(attachedVideos) > 0 && !extendTurn)) {
				return nil, "video generation unavailable", errReplicateVideoSourceUnsupported
			}
			model := strings.TrimSpace(call.Model)
			if model == "" {
				switch {
				case keyframes:
					model = resolveDefaultVideoKeyframeModel(tools.Config)
				case len(attachedVideos) > 0 && videoRole == "reference":
					model = resolveDefaultVideoImageModel(tools.Config)
				case len(attachedVideos) > 0 && len(attachedImages) > 0:
					model = resolveDefaultVideoMotionModel(tools.Config)
				case len(attachedVideos) > 0:
					model = resolveDefaultVideoExtendModel(tools.Config)
				case len(attachedImages) > 0:
					model = resolveDefaultVideoImageModel(tools.Config)
				default:
					model = resolveDefaultVideoModel(tools.Config)
				}
			}
			if model == "" {
				return nil, "video generation unavailable", errors.New("no video model is configured")
			}
			// Source-video selection: reference mode sends every attached
			// video; extend and motion control are single-clip semantics (one
			// clip to continue, one motion source), so extras are dropped with
			// a notice rather than silently.
			requestVideos := attachedVideos
			if videoRole != "reference" && len(attachedVideos) > 1 {
				requestVideos = attachedVideos[:1]
			}
			// Aspect-ratio precedence for video mirrors the image tool's rule
			// (tools_registry.go generate_image): an explicit aspectRatio on the
			// tool call wins over everything. With no explicit ratio, image-to-
			// video inherits the source frame's orientation rather than getting
			// the configured default stamped on it — a 9:16 portrait image used
			// to come back 16:9 because the config default ("16:9") was sent
			// unconditionally. Video-extend (attachedVideos) and text-to-video
			// fall through to the configured default, as detection only applies
			// to a source image.
			ratio := strings.TrimSpace(call.AspectRatio)
			explicit := ratio != ""
			if ratio == "" && len(attachedImages) > 0 && len(attachedVideos) == 0 {
				ratio = aspectRatioFromImage(attachedImages[0])
			}
			if ratio == "" {
				ratio = tools.Config.Generation.Video.AspectRatio
			}
			// Duration precedence mirrors aspectRatio: an explicit duration on the
			// call wins; otherwise the configured default applies. For an extend
			// (attachedVideos), the value is the length of the extension, not the
			// total clip — resolveVideoBody surfaces that distinction to the user
			// via a notice so the planner's intent isn't misread as total length.
			// Between the two sits triage's stated length: a planner that drops
			// the user's "6s" would otherwise bill the configured default
			// (triage wrote duration:"6", the call carried none, and the clip
			// rendered at the configured 10s). The call's own value is
			// re-spelled to a bare decimal first (normalizeDurationSeconds): a
			// planner echoing the user's "8s" must not lose the length to
			// resolvers that read numbers only.
			duration := normalizeDurationSeconds(call.Duration)
			recoveredDuration := ""
			if duration == "" {
				if recoveredDuration = triageDurationSeconds(tools.TriageTask); recoveredDuration != "" {
					duration = recoveredDuration
				} else {
					duration = tools.Config.Generation.Video.Duration
				}
			}
			// The prompt-completeness floor: when the planner's prompt dropped a
			// substantial brief, the user's own words ride instead (restoredUserBrief).
			prompt := strings.TrimSpace(call.Content)
			restoredBrief := restoredUserBrief(prompt, tools.UserRequest)
			if restoredBrief != "" {
				prompt = restoredBrief
			}
			// Resolution precedence mirrors the image tool's tier rule: an
			// explicit resolution on the call wins; otherwise the configured
			// default tier applies. The config value is canonicalized here as
			// well as in mergeAppConfig because per-conversation overrides and
			// tests build configs without that pass; "" (unset) keeps the
			// model's own default, the pre-setting behavior.
			resolution := strings.TrimSpace(call.Resolution)
			if resolution == "" {
				resolution = normalizeVideoResolutionTier(tools.Config.Generation.Video.Resolution)
			}
			// ExtendSource records the extend diagnosis for the resolver: a
			// video-only, non-reference turn continues the clip, so multi-task
			// models (seedance-2.5's task enum) must run their extension task
			// rather than the reference default. Motion control carries an image
			// side, and useVideoAs:"reference" sends guidance — both stay false.
			// It is the same extendTurn flag the Replicate gate above reads, so
			// the executor's diagnosis and the resolver's can't disagree.
			videoReq := VideoGenerateRequest{
				Model:               model,
				Prompt:              prompt,
				Duration:            duration,
				AspectRatio:         ratio,
				AspectRatioExplicit: explicit,
				ConfigAspectRatio:   tools.Config.Generation.Video.AspectRatio,
				VideoRole:           videoRole,
				ExtendSource:        extendTurn,
				Keyframes:           keyframes,
				NegativePrompt:      strings.TrimSpace(call.NegativePrompt),
				Resolution:          resolution,
				FPS:                 strings.TrimSpace(call.FPS),
				Images:              attachedImages,
				Videos:              requestVideos,
				GenerateAudio:       call.GenerateAudio,
			}
			generated, err := tools.GenerateVideo(ctx, videoReq)
			// Keyframe-slot fallback: a transition the configured keyframes
			// model cannot anchor refuses resolver-side before any money moves
			// (errFalKeyframesUnsupported reads the model's schema), and the
			// image-to-video slot configured right beside it is often the
			// frame-capable sibling — minimax/h3-max/reference-to-video
			// declares image_url + end_image_url where h3/reference-to-video
			// declares neither (the recovered transition landed on the
			// frame-less keyframes pin, degraded to loose references, and the
			// clip again ignored the end frame). The retarget runs once, under
			// a notice naming the swap and the Settings remedy. A
			// planner-specified model is respected, a batch sibling that
			// already delivered a clip stands the retry down (its video feeds
			// the slots; a second paid transition is not what the split
			// produced), and a fallback equal to the refused model has nowhere
			// to go.
			keyframesFallbackNotice := ""
			if err != nil && keyframes && len(attachedVideos) == 0 &&
				strings.TrimSpace(call.Model) == "" && errors.Is(err, errFalKeyframesUnsupported) {
				if fallback := resolveDefaultVideoImageModel(tools.Config); fallback != "" && fallback != model {
					retried := videoReq
					retried.Model = fallback
					if retriedGenerated, retryErr := tools.GenerateVideo(ctx, retried); retryErr == nil {
						generated = retriedGenerated
						model = fallback
						err = nil
						keyframesFallbackNotice = fmt.Sprintf(
							"The configured keyframes model %q has no start/end frame inputs, so the transition ran on the image-to-video model %q instead — set the video keyframes model in Settings → Models to a transition endpoint to make this automatic.",
							videoReq.Model, fallback)
					} else {
						return nil, "video generation failed", fmt.Errorf(
							"%v; the image-to-video fallback %q cannot serve the transition either — set the video keyframes model in Settings → Models to a transition endpoint (e.g. fal-ai/bytedance/seedance-2.0/image-to-video)",
							err, fallback)
					}
				}
			}
			if err != nil {
				return nil, "video generation failed", err
			}
			if len(generated.Data) == 0 {
				return nil, "video generation returned no video", errors.New("video model returned no video data")
			}
			tempPath, err := writeTempVideo(generated)
			if err != nil {
				return nil, "video generation failed", err
			}
			output := ToolVideoResult{
				Model:      model,
				Prompt:     videoReq.Prompt,
				Count:      1,
				Videos:     []ToolVideoFile{{TempPath: tempPath, MimeType: generated.MimeType, SourceURL: generated.SourceURL}},
				CostMicros: generated.CostMicros,
			}
			output.measureVideoShape(generated.Data)
			// Resolver notices ride the result; the executor adds its own only
			// after generation succeeded, so a failed call carries nothing but
			// the error (media usage drops failed calls entirely). Diagnostics
			// ride the same success gate — the reference rebind never renders
			// in the reply, so it needs no post-success executor additions.
			output.Notices = generated.Notices
			output.Diagnostics = generated.Diagnostics
			if recoveredKeyframes {
				output.Diagnostics = append(output.Diagnostics,
					"The planned call omitted imageRole, but the turn was triaged as a start→end transition between two frames, so the call ran with imageRole \"keyframes\": the first image opens the clip and the last closes it.")
			}
			if recoveredDuration != "" {
				output.Diagnostics = append(output.Diagnostics, fmt.Sprintf(
					"The planned call omitted duration, but triage named a %ss clip, so the call ran with duration %q instead of the configured default.",
					recoveredDuration, recoveredDuration))
			}
			if restoredBrief != "" {
				output.Diagnostics = append(output.Diagnostics,
					"The planned prompt dropped most of the user's brief, so the call ran with the user's own request as the prompt (mention tokens removed; the attached media ride the call).")
			}
			// A shape the planner asked for by name is checked against the clip
			// that actually shipped. Runware's models differ in whether they
			// honour an output size beside input media, and its endpoints
			// enforce the schemas' rules for some models and not others
			// (2026-11-24: MiniMax H3 Fast refused a width beside a start
			// frame, PixVerse V6 accepted one its schema forbids), so a size
			// that was sent is not yet a shape that was delivered. The measured
			// size already lets the reply describe the real clip; this says the
			// two disagree.
			if videoGenerationProvider(tools.Config) == "runware" && explicit && output.Width > 0 && output.Height > 0 {
				if aw, ah, ok := parseAspectRatio(call.AspectRatio); ok && !aspectRatioNear(aw, ah, output.Width, output.Height) {
					output.Notices = append(output.Notices, fmt.Sprintf(
						"Requested a %s video, but %s delivered %dx%d. Atelier did not reshape the clip.",
						call.AspectRatio, model, output.Width, output.Height))
				}
			}
			output.Notices = append(output.Notices, sourceNotices...)
			if keyframesFallbackNotice != "" {
				output.Notices = append(output.Notices, keyframesFallbackNotice)
			}
			if len(requestVideos) < len(attachedVideos) {
				output.Notices = append(output.Notices, fmt.Sprintf(
					"%d videos were attached but this mode uses only the first; pass useVideoAs:\"reference\" to send every attached video as reference media.",
					len(attachedVideos)))
			}
			// The summary describes what the resolver actually delivered, not
			// just what was attached — and the two can no longer diverge: a
			// model whose schema can't accept an attached side refuses up front
			// in the resolvers (the fal and Replicate siblings hold the same
			// line), so a successful call used everything sent. Before those
			// refusals, a dropped side needed notice-matching here so the
			// summary couldn't claim "transferred the attached video's motion"
			// beside a "the attached video was ignored" caveat.
			videoUsed := len(requestVideos) > 0
			imagesUsed := len(attachedImages) > 0
			summary := fmt.Sprintf("generated a video with %s", model)
			if videoRole == "reference" && (videoUsed || imagesUsed) {
				summary = fmt.Sprintf("used %s as references for a new video with %s",
					referenceMediaPhrase(imagesUsed, videoUsed, len(attachedImages), len(requestVideos)), model)
			} else if videoUsed && imagesUsed {
				summary = fmt.Sprintf("transferred the attached video's motion onto the attached image with %s", model)
			} else if videoUsed {
				summary = fmt.Sprintf("extended the attached video into a longer clip with %s", model)
			} else if keyframes && imagesUsed {
				summary = fmt.Sprintf("rendered a start→end transition from the two attached images with %s", model)
			} else if imageCount := len(attachedImages); imageCount > 1 && imagesUsed {
				summary = fmt.Sprintf("combined %d attached images into a video with %s", imageCount, model)
			} else if imageCount == 1 && imagesUsed {
				summary = fmt.Sprintf("animated the attached image into a video with %s", model)
			}
			return output, summary, nil
		},
		Activity: func(result HarnessToolResult) HarnessToolActivity {
			activity := defaultHarnessToolActivity(result)
			if typed, ok := result.Result.(ToolVideoResult); ok {
				// The command's provider token is the routed backend, not a
				// hardcoded "fal" — video generation runs on either cloud
				// backend now, and the ledger's provider column agrees with
				// the gateway's routing (videoGenerationProvider reads the
				// same config).
				activity.Command = []string{videoGenerationProvider(config), "generate", typed.Model}
			}
			return activity
		},
	}
}

// triageNamesKeyframes reports whether the triage pass's toolTask names a
// two-frame transition. The triage prompt's video bullet teaches the literal
// vocabulary ("name generate_video with imageRole:\"keyframes\" in toolTask"),
// so the sniff reads the contract word, not incidental prose. Lowercase and
// unstemmed: "keyframe" matches "keyframes" and "keyframed".
func triageNamesKeyframes(task string) bool {
	return strings.Contains(strings.ToLower(task), "keyframe")
}

// writeTempMediaBytes writes downloaded media bytes to a temp file named
// prefix+ext and returns its path. The harness moves this file into the
// conversation's artifacts directory when it persists the turn; carrying a path
// (not bytes) keeps multi-MB media out of tool-result telemetry and the JSON
// IPC boundary. Shared by the video and audio temp writers.
func writeTempMediaBytes(data []byte, prefix, ext string) (string, error) {
	file, err := os.CreateTemp("", prefix+ext)
	if err != nil {
		return "", err
	}
	defer file.Close()
	if _, err := file.Write(data); err != nil {
		os.Remove(file.Name())
		return "", err
	}
	return file.Name(), nil
}

// writeTempVideo / writeTempAudio keep each media kind's ext derivation next to
// its caller while sharing one writer body.
func writeTempVideo(video GeneratedVideo) (string, error) {
	return writeTempMediaBytes(video.Data, "atelier-video-*", videoExtensionForMediaType(video.MimeType))
}

// speechGenerationConfigured reports whether the generate_speech tool should
// be offered, routing by resolveSpeechProvider: the fal path needs a speech
// model configured AND a fal.ai key present — the key check avoids offering a
// tool that is guaranteed to fail at call time with errFalKeyNotConfigured;
// the replicate path needs its own slot AND a Replicate token the same way
// (the soundEffectsGenerationConfigured routed-provider rule); the ollama
// path needs only its model slot — no key exists to check and airplane mode
// never blocks loopback Ollama, so speech stays available offline. Both cloud
// routes drop under airplane mode. The other voice tools (design, cloning)
// remain fal-only regardless.
func speechGenerationConfigured(config AppConfig) bool {
	switch resolveSpeechProvider(config) {
	case "ollama":
		return strings.TrimSpace(config.Providers.Ollama.Models.Speech) != ""
	case "replicate":
		if airplaneModeActive(config) {
			return false
		}
		return strings.TrimSpace(config.Providers.Replicate.SpeechModel) != "" && replicateKeyConfigured()
	case "runware":
		if airplaneModeActive(config) {
			return false
		}
		return strings.TrimSpace(config.Providers.Runware.SpeechModel) != "" && runwareKeyConfigured()
	}
	if airplaneModeActive(config) {
		return false
	}
	if strings.TrimSpace(config.Providers.Fal.AudioModel) == "" {
		return false
	}
	return falKeyConfigured()
}

// soundEffectsGenerationConfigured mirrors speechGenerationConfigured for the
// generate_sound tool (music and sound effects). On the fal route
// mergeAppConfig seeds the default once AudioModel is set, so anyone with
// speech configured gets both; on the replicate route the AudioProvider
// selection seeds the default (mergeAppConfig), so the routed provider's key
// is the other half — the imageUpscaleConfigured pattern of checking the
// routed provider's key.
func soundEffectsGenerationConfigured(config AppConfig) bool {
	// Cloud-only (fal, Replicate, or Runware): airplane mode drops the tool.
	if airplaneModeActive(config) {
		return false
	}
	switch resolveAudioProvider(config) {
	case "replicate":
		return strings.TrimSpace(config.Providers.Replicate.SoundEffectsModel) != "" && replicateKeyConfigured()
	case "runware":
		return strings.TrimSpace(config.Providers.Runware.SoundEffectsModel) != "" && runwareKeyConfigured()
	}
	if strings.TrimSpace(config.Providers.Fal.SoundEffectsModel) == "" {
		return false
	}
	return falKeyConfigured()
}

// resolveDefaultAudioModel returns the model the generate_speech tool uses when
// the call doesn't override it.
func resolveDefaultAudioModel(config AppConfig) string {
	if model := strings.TrimSpace(config.Providers.Fal.AudioModel); model != "" {
		return model
	}
	return defaultFalAudioModel
}

// defaultOllamaSpeechModel is the local speech model resolveDefaultSpeechModel
// falls back to when the Ollama slot is empty. The tool gate keeps the slot
// required, so this is a belt for direct callers, and the Settings picker's
// placeholder.
const defaultOllamaSpeechModel = "phonon"

// resolveSpeechProvider returns the backend generate_speech runs on for this
// config: "ollama" or "replicate" when Models.SpeechProvider says so, else
// fal — speech was fal-only before the other providers served it, so an unset
// or unrecognized value keeps routing there. The routing truth for the tool
// gate, the gateway's GenerateAudio wiring, the executor's cloning
// stand-down, and activity attribution. Scope is the voice models alone:
// generate_sound, add_sound_effects, and extend_audio route by
// resolveAudioProvider, and generate_voice and voice cloning stay fal-only
// regardless.
func resolveSpeechProvider(config AppConfig) string {
	switch strings.TrimSpace(config.Models.SpeechProvider) {
	case "ollama":
		return "ollama"
	case "replicate":
		return "replicate"
	case "runware":
		return "runware"
	}
	return "fal"
}

// resolveAudioProvider returns the backend the NON-voice audio tools run on
// for this config: "replicate" or "runware" when Models.AudioProvider says
// so, else fal — audio was fal-only before the other backends served it, so
// an unset or unrecognized value keeps routing there. The routing truth for
// the generate_sound and add_sound_effects gates, the gateway's
// GenerateAudio/GenerateSFX branches, and activity attribution. Scope is the
// non-voice pair alone: speech routes by resolveSpeechProvider, and
// extend_audio, generate_voice, and voice cloning stay fal-only regardless
// (extend_audio's gate closes under runware — Runware publishes no
// input-audio continuation model).
func resolveAudioProvider(config AppConfig) string {
	switch strings.TrimSpace(config.Models.AudioProvider) {
	case "replicate":
		return "replicate"
	case "runware":
		return "runware"
	}
	return "fal"
}

// resolveDefaultSpeechModel returns the model generate_speech uses when the
// call doesn't override it, routed by the effective speech provider — the
// fal slot's AudioModel, the Ollama slot's Speech model, or the Replicate
// slot's SpeechModel.
func resolveDefaultSpeechModel(config AppConfig) string {
	switch resolveSpeechProvider(config) {
	case "ollama":
		if model := strings.TrimSpace(config.Providers.Ollama.Models.Speech); model != "" {
			return model
		}
		return defaultOllamaSpeechModel
	case "replicate":
		if model := strings.TrimSpace(config.Providers.Replicate.SpeechModel); model != "" {
			return model
		}
		return defaultReplicateSpeechModel
	case "runware":
		if model := strings.TrimSpace(config.Providers.Runware.SpeechModel); model != "" {
			return model
		}
		return defaultRunwareSpeechModel
	}
	return resolveDefaultAudioModel(config)
}

// The audio-generation kinds the shared AudioGenerateRequest carries: the
// gateway routes speech by Models.SpeechProvider and sound by
// Models.AudioProvider, though both ride one transport hook.
const (
	audioKindSpeech = "speech"
	audioKindSound  = "sound"
)

// resolveDefaultAudioCloneModel returns the voice-cloning model
// generate_speech switches to when the user attached a reference clip — the
// speech sibling of the lipsync image/video split: one tool, the attachment
// decides the endpoint.
func resolveDefaultAudioCloneModel(config AppConfig) string {
	if model := strings.TrimSpace(config.Providers.Fal.AudioCloneModel); model != "" {
		return model
	}
	return defaultFalAudioCloneModel
}

// resolveDefaultSoundEffectsModel returns the model the generate_sound tool
// uses when the call doesn't override it, routed by the effective audio
// provider — the resolveDefaultSpeechModel recipe one tool over.
func resolveDefaultSoundEffectsModel(config AppConfig) string {
	switch resolveAudioProvider(config) {
	case "replicate":
		if model := strings.TrimSpace(config.Providers.Replicate.SoundEffectsModel); model != "" {
			return model
		}
		return defaultReplicateSoundEffectsModel
	case "runware":
		if model := strings.TrimSpace(config.Providers.Runware.SoundEffectsModel); model != "" {
			return model
		}
		return defaultRunwareSoundEffectsModel
	}
	if model := strings.TrimSpace(config.Providers.Fal.SoundEffectsModel); model != "" {
		return model
	}
	return defaultFalSoundEffectsModel
}

// soundEffectsVideoConfigured reports whether the add_sound_effects tool
// should be offered: the routed audio provider's model must be configured AND
// its key present (fal on the fal route, Replicate on the replicate route —
// the soundEffectsGenerationConfigured pattern). mergeAppConfig seeds the
// defaults on both routes, so anyone with speech configured (fal) or with the
// provider selected (replicate) gets the tool without a Settings visit.
func soundEffectsVideoConfigured(config AppConfig) bool {
	// Cloud-only (fal, Replicate, or Runware): airplane mode drops the tool.
	if airplaneModeActive(config) {
		return false
	}
	switch resolveAudioProvider(config) {
	case "replicate":
		return strings.TrimSpace(config.Providers.Replicate.SoundEffectsVideoModel) != "" && replicateKeyConfigured()
	case "runware":
		return strings.TrimSpace(config.Providers.Runware.SoundEffectsVideoModel) != "" && runwareKeyConfigured()
	}
	if strings.TrimSpace(config.Providers.Fal.SoundEffectsVideoModel) == "" {
		return false
	}
	return falKeyConfigured()
}

// resolveDefaultSoundEffectsVideoModel returns the video sound-effects model
// the add_sound_effects tool uses when the call doesn't override it, routed
// by the effective audio provider like resolveDefaultSoundEffectsModel.
func resolveDefaultSoundEffectsVideoModel(config AppConfig) string {
	switch resolveAudioProvider(config) {
	case "replicate":
		if model := strings.TrimSpace(config.Providers.Replicate.SoundEffectsVideoModel); model != "" {
			return model
		}
		return defaultReplicateSoundEffectsVideoModel
	case "runware":
		if model := strings.TrimSpace(config.Providers.Runware.SoundEffectsVideoModel); model != "" {
			return model
		}
		return defaultRunwareSoundEffectsVideoModel
	}
	if model := strings.TrimSpace(config.Providers.Fal.SoundEffectsVideoModel); model != "" {
		return model
	}
	return defaultFalSoundEffectsVideoModel
}

// audioExtendConfigured reports whether the extend_audio tool should be
// offered, routed by the audio provider like the sound pair: on fal the
// default model always applies (stable-audio-25/inpaint), so the gate is
// purely the fal key — like transcribe_audio and lip_sync, no model needs to
// be configured first; on replicate the same key-only shape holds
// (meta/musicgen is the resolver's default), so the routed provider's key is
// the whole gate.
func audioExtendConfigured(config AppConfig) bool {
	// Cloud-only (fal or Replicate, by Models.AudioProvider): airplane mode
	// drops the tool.
	if airplaneModeActive(config) {
		return false
	}
	// Runware has no input-audio continuation model (MiniMax Music is
	// text/lyrics-only), so extend_audio closes under a runware audio
	// provider — the reframe_video rule: the tool is withdrawn rather than
	// offered with a guaranteed failure.
	if resolveAudioProvider(config) == "runware" {
		return false
	}
	if resolveAudioProvider(config) == "replicate" {
		return replicateKeyConfigured()
	}
	return falKeyConfigured()
}

// resolveDefaultAudioExtendModel returns the audio-extend endpoint the
// extend_audio tool uses when the call doesn't override it, routed by the
// effective audio provider — the resolveDefaultSoundEffectsModel recipe.
func resolveDefaultAudioExtendModel(config AppConfig) string {
	if resolveAudioProvider(config) == "replicate" {
		if model := strings.TrimSpace(config.Providers.Replicate.AudioExtendModel); model != "" {
			return model
		}
		return defaultReplicateAudioExtendModel
	}
	if model := strings.TrimSpace(config.Providers.Fal.AudioExtendModel); model != "" {
		return model
	}
	return defaultFalAudioExtendModel
}

// Transcription provider ids selectable in Settings
// (Models.TranscriptionProvider). "local-whisper" routes transcribe_audio to
// the locally installed whisper CLI (see local_tools.go); "fal" routes to
// fal.ai's speech-to-text endpoints; "replicate" routes to Replicate's
// speech-to-text collection (openai/whisper by default).
const (
	transcriptionProviderFal          = "fal"
	transcriptionProviderLocalWhisper = "local-whisper"
	transcriptionProviderReplicate    = "replicate"
	transcriptionProviderRunware      = "runware"
)

// resolveTranscriptionProvider returns the backend transcribe_audio runs on
// for this config. An explicit Models.TranscriptionProvider wins; otherwise
// auto — fal when its key is configured (the pre-local behavior, so existing
// setups are unchanged), else local whisper when a binary is found, so a
// fal-less machine with whisper installed still transcribes. Replicate is
// never auto-resolved: it only serves when pinned, so a stored replicate
// token doesn't silently replace the fal backend an existing setup resolves
// to. Folds in live state (key presence, PATH detection) so the tool gate,
// the planner-facing description, and the gateway wiring cannot disagree.
func resolveTranscriptionProvider(config AppConfig) string {
	// Airplane mode never leaves the machine for transcription: the cloud
	// backends (pinned or auto-resolved) are ignored and the local whisper
	// CLI is the only backend. With no whisper binary installed this still
	// returns local-whisper — transcribeAudioConfigured then keeps the tool
	// unoffered, and the Settings report names the backend that would run
	// once installed.
	if airplaneModeActive(config) {
		return transcriptionProviderLocalWhisper
	}
	switch strings.TrimSpace(config.Models.TranscriptionProvider) {
	case transcriptionProviderFal, transcriptionProviderLocalWhisper, transcriptionProviderReplicate, transcriptionProviderRunware:
		return strings.TrimSpace(config.Models.TranscriptionProvider)
	}
	if falKeyConfigured() {
		return transcriptionProviderFal
	}
	if _, ok := resolveLocalWhisperBinary(config); ok {
		return transcriptionProviderLocalWhisper
	}
	return transcriptionProviderFal
}

// transcribeAudioConfigured reports whether the transcribe_audio tool should
// be offered: the resolved transcription provider must actually be able to
// serve a call — fal needs its key, replicate its token, the local backend a
// found whisper binary (detected on PATH or overridden in Settings). Like
// extend_audio and lip_sync, no model needs to be configured first: fal
// defaults to fal-ai/wizper, replicate to openai/whisper, and whisper to the
// CLI's own default model.
func transcribeAudioConfigured(config AppConfig) bool {
	switch resolveTranscriptionProvider(config) {
	case transcriptionProviderLocalWhisper:
		_, ok := resolveLocalWhisperBinary(config)
		return ok
	case transcriptionProviderReplicate:
		// Unreachable in airplane mode, which resolveTranscriptionProvider
		// never resolves past the local backend.
		return replicateKeyConfigured()
	case transcriptionProviderRunware:
		// Same pinned-only shape as replicate: the runware backend needs its
		// key AND a model slot (mergeAppConfig seeds the verified default when
		// the provider is pinned).
		return strings.TrimSpace(config.Providers.Runware.TranscribeModel) != "" && runwareKeyConfigured()
	}
	// The fal backend needs its key — and is unreachable in airplane mode,
	// which resolveTranscriptionProvider never resolves to.
	return !airplaneModeActive(config) && falKeyConfigured()
}

// resolveDefaultTranscribeModel returns the speech-to-text model the
// transcribe_audio tool uses on the fal backend when the call doesn't
// override it.
func resolveDefaultTranscribeModel(config AppConfig) string {
	if model := strings.TrimSpace(config.Providers.Fal.TranscribeModel); model != "" {
		return model
	}
	return defaultFalTranscribeModel
}

// resolveDefaultReplicateTranscribeModel returns the speech-to-text model the
// transcribe_audio tool uses on the Replicate backend when the call doesn't
// override it — the Replicate sibling of resolveDefaultTranscribeModel.
func resolveDefaultReplicateTranscribeModel(config AppConfig) string {
	if model := strings.TrimSpace(config.Providers.Replicate.TranscribeModel); model != "" {
		return model
	}
	return defaultReplicateTranscribeModel
}

// resolveDefaultRunwareTranscribeModel returns the speech-to-text model the
// transcribe_audio tool uses on the runware backend when the call doesn't
// override it — the Replicate sibling of resolveDefaultTranscribeModel, over
// the verified Gemini text-inference family.
func resolveDefaultRunwareTranscribeModel(config AppConfig) string {
	if model := strings.TrimSpace(config.Providers.Runware.TranscribeModel); model != "" {
		return model
	}
	return defaultRunwareTranscribeModel
}

// resolveDefaultLocalWhisperModel returns the whisper model the
// transcribe_audio tool uses on the local backend when the call doesn't
// override it — an openai-whisper size ("small", "large-v3", ...) or a
// whisper.cpp ggml path. Empty is meaningful (the CLI's own default, an error
// for whisper.cpp), so unlike the fal resolver there is no fallback constant.
func resolveDefaultLocalWhisperModel(config AppConfig) string {
	return strings.TrimSpace(config.Providers.Local.Whisper.Model)
}

// resolveLipsyncProvider names the backend lip_sync routes to for this config
// — the capability-scoped sibling of videoGenerationProvider. An unset or
// unrecognized provider means fal: lipsync was fal-only before the Replicate
// backend served it, so a config written then must keep routing there. The
// routing truth for the gateway's GenerateLipsync wiring, the model-slot
// resolvers below, the tool gate, and media telemetry attribution.
func resolveLipsyncProvider(config AppConfig) string {
	switch strings.TrimSpace(config.Models.LipsyncProvider) {
	case "replicate":
		return "replicate"
	case "runware":
		return "runware"
	default:
		return "fal"
	}
}

// lipsyncConfigured reports whether the lip_sync tool should be offered,
// routing by resolveLipsyncProvider: the fal path needs a fal.ai key, the
// Replicate path its token, the runware path its key. Like transcribe_audio,
// no model needs to be configured first — all three providers' default lip
// sync models are known-good and resolve at call time.
func lipsyncConfigured(config AppConfig) bool {
	// Cloud-only: fal, Replicate, and Runware are the lipsync backends, so
	// airplane mode drops the tool.
	if airplaneModeActive(config) {
		return false
	}
	switch resolveLipsyncProvider(config) {
	case "replicate":
		return replicateKeyConfigured()
	case "runware":
		return runwareKeyConfigured()
	}
	return falKeyConfigured()
}

// resolveDefaultLipsyncImageModel returns the audio-to-video lip sync model
// used when the user attaches an audio clip plus an image (a talking head),
// routed by the effective lipsync provider.
func resolveDefaultLipsyncImageModel(config AppConfig, provider string) string {
	switch provider {
	case "replicate":
		if model := strings.TrimSpace(config.Providers.Replicate.LipsyncImageModel); model != "" {
			return model
		}
		return defaultReplicateLipsyncImageModel
	case "runware":
		if model := strings.TrimSpace(config.Providers.Runware.LipsyncImageModel); model != "" {
			return model
		}
		return defaultRunwareLipsyncImageModel
	}
	if model := strings.TrimSpace(config.Providers.Fal.LipsyncImageModel); model != "" {
		return model
	}
	return defaultFalLipsyncImageModel
}

// resolveDefaultLipsyncVideoModel returns the video-to-video lip sync model
// used when the user attaches an audio clip plus a video (re-lip-sync a clip),
// routed by the effective lipsync provider.
func resolveDefaultLipsyncVideoModel(config AppConfig, provider string) string {
	switch provider {
	case "replicate":
		if model := strings.TrimSpace(config.Providers.Replicate.LipsyncVideoModel); model != "" {
			return model
		}
		return defaultReplicateLipsyncVideoModel
	case "runware":
		if model := strings.TrimSpace(config.Providers.Runware.LipsyncVideoModel); model != "" {
			return model
		}
		return defaultRunwareLipsyncVideoModel
	}
	if model := strings.TrimSpace(config.Providers.Fal.LipsyncVideoModel); model != "" {
		return model
	}
	return defaultFalLipsyncVideoModel
}

// speechGenerationDescription assembles the generate_speech tool description.
// videoAudioCapable reflects whether the configured video model can produce
// audio on its own; when it cannot, the description tells the planner that
// generated speech carries forward to a later lip_sync in the same turn — the
// correct path for putting narration behind a video on a non-audio video
// model. Provider selects the paragraph's backend facts: the ollama wording
// states the local model's contract (catalog voices, no cloning) instead of
// fal's, and the replicate wording the prediction backend's (the model's own
// voice ids, emotion/speed where declared, no cloning or design).
func speechGenerationDescription(videoAudioCapable bool, provider string) string {
	lipsyncChain := " To put generated speech behind a video, call generate_speech first then lip_sync in the same turn — the generated speech carries forward to lip_sync automatically."
	var base string
	switch provider {
	case "ollama":
		base = "Use this when the user asks to speak, narrate, or read text aloud (text-to-speech). The configured local Ollama speech model generates the clip and it is attached to the assistant reply — it runs locally, needs no API key, and works in airplane mode. Pass voice only when the user names one: the value is a catalog voice from the model (e.g. \"Zoey\"), and an unknown name fails listing the valid ones — retry with one of those. This model cannot clone voices from an attached clip and cannot design new voices."
	case "replicate":
		base = "Use this when the user asks to speak, narrate, or read text aloud (text-to-speech). The configured Replicate speech model generates the clip and it is attached to the assistant reply. Pass voice only when the user names one: the value is a voice id from the model's own catalog (the MiniMax speech models take names like \"Wise_Woman\" or \"English_Wiselady\", or a previously cloned voice id), and an unknown id fails the call. Pass emotion and speed when the user asks for a tone or pace — a model that declares the controls applies them, any other drops them with a notice. Cloning a voice from an attached clip and designing new voices stay on fal.ai: on this provider an attached clip is ignored with a notice."
	case "runware":
		base = "Use this when the user asks to speak, narrate, or read text aloud (text-to-speech). The configured Runware speech model generates the clip and it is attached to the assistant reply. Pass voice when the user names one: the value is a voice from the model's own catalog, spelled as the catalog lists it — the voices follow below when the catalog is small, otherwise call list_voices. An unknown name never reaches the model: the call speaks in a catalog voice instead (the model's default, or its first listed voice when it has none) and the notice says which. A model that declares emotion or speed controls applies them; Runware's speech models mostly publish neither, and an unsupported control drops with a notice. Cloning a voice from an attached clip and designing new voices stay on fal.ai: on this provider an attached clip is ignored with a notice."
	default:
		base = "Use this when the user asks to speak, narrate, or read text aloud (text-to-speech). The configured fal.ai speech model generates the clip and it is attached to the assistant reply. When the user attached an audio clip, the speech is generated in that voice (voice cloning) automatically; pass cloneVoice:false to keep the regular speech voice even though a clip is attached (e.g. the clip holds content to transcribe, not a voice to copy), or cloneVoice:true to require cloning. Naming a voice (voice) speaks in that named voice directly — a clip present in the turn is not cloned from unless cloneVoice:true is also passed."
	}
	// The boundary against generate_dialogue rides every provider: a
	// multi-speaker script read in one voice is the failure it prevents, and
	// the fallback (one call per speaker, joined) stays a real path where the
	// dialogue tool is not offered.
	base += " For a CONVERSATION between two or more voices use generate_dialogue when it is listed; when it is not, speak each speaker's lines in a separate call (one voice per call) and chain join_audios — never read a two-speaker script in one voice."
	if !videoAudioCapable {
		return base + lipsyncChain
	}
	return base
}

const runwareSpeechCatalogHintMaxVoices = 40

// runwareSpeechVoiceCatalogHint appends a compact catalog of human-friendly
// voice names to generate_speech's description when the configured Runware
// speech model publishes its voices as schema const options (e.g. HeyGen
// Voice's 24 named voices, Fish Audio's 8, Gemini TTS's 30). Larger catalogs
// (MiniMax's 332, Inworld's 133) are left out to keep the prompt lean, and
// unreachable or missing schemas fail soft to "".
func runwareSpeechVoiceCatalogHint(ctx context.Context, config AppConfig, app *App) string {
	if resolveSpeechProvider(config) != "runware" || app == nil || app.client == nil {
		return ""
	}
	model := resolveDefaultSpeechModel(config)
	if model == "" {
		return ""
	}
	schema := newRunwareSchemaCache(app.client, config.Storage.Root).Get(ctx, model)
	return formatRunwareSpeechVoiceCatalogHint(model, schema)
}

func formatRunwareSpeechVoiceCatalogHint(model string, schema *ModelInputSchema) string {
	if schema == nil {
		return ""
	}
	speechProp, ok := schema.property("speech")
	if !ok || speechProp.Kind != schemaObject {
		return ""
	}
	voiceProp, ok := speechProp.Nested["voice"]
	if !ok || len(voiceProp.ConstOptions) == 0 || len(voiceProp.ConstOptions) > runwareSpeechCatalogHintMaxVoices {
		return ""
	}
	entries := make([]string, 0, len(voiceProp.ConstOptions))
	example := ""
	for _, opt := range voiceProp.ConstOptions {
		label := uniqueConstOptionLabel(voiceProp.ConstOptions, opt)
		if label != "" && !strings.EqualFold(label, opt.Value) {
			if example == "" {
				example = label
			}
			if detail := schemaOptionDetail(opt.Description, label); detail != "" {
				entries = append(entries, fmt.Sprintf("%s (%s)", label, detail))
			} else {
				entries = append(entries, label)
			}
		} else {
			if example == "" {
				example = opt.Value
			}
			if detail := strings.TrimRight(strings.TrimSpace(opt.Description), "."); detail != "" {
				entries = append(entries, fmt.Sprintf("%s (%s)", opt.Value, detail))
			} else {
				entries = append(entries, opt.Value)
			}
		}
	}
	if len(entries) == 0 {
		return ""
	}
	return fmt.Sprintf("Available voices for %s (pass the voice name, e.g. %q): %s.", model, example, strings.Join(entries, ", "))
}

// schemaOptionDetail extracts the descriptive suffix following label in a
// schema option description ("Bram, calm and gentle." with label "Bram" →
// "calm and gentle").
func schemaOptionDetail(desc, label string) string {
	s := strings.TrimRight(strings.TrimSpace(desc), ".")
	if len(s) < len(label) || !strings.EqualFold(s[:len(label)], label) {
		return s
	}
	rest := strings.TrimSpace(s[len(label):])
	rest = strings.TrimLeft(rest, ",:-–— ")
	if strings.HasPrefix(rest, "(") && strings.HasSuffix(rest, ")") {
		rest = strings.TrimSpace(rest[1 : len(rest)-1])
	}
	return strings.TrimSpace(rest)
}

// speechVoiceCatalogHint is the catalog paragraph generate_speech's
// description carries (the planner had no way to see heygen:voice@1.0's voices,
// copied the description's own example name — a MiniMax voice — and burned
// every planner round on 400s). A small catalog is embedded so the first plan
// can name a valid voice; everything else points at list_voices. Call it only
// past speechGenerationConfigured: the shared fetches load the provider key the
// way generation calls do (the videoModelSupportsAudio contract). The Ollama
// route reads nothing here — its catalog lives on the local server, and
// list_voices reports it.
func speechVoiceCatalogHint(ctx context.Context, config AppConfig, app *App) string {
	provider := resolveSpeechProvider(config)
	model := resolveDefaultSpeechModel(config)
	catalogText, defaultVoice := "", ""
	switch provider {
	case "runware":
		catalogText = runwareSpeechVoiceCatalogHint(ctx, config, app)
	case "fal", "replicate":
		if catalog, err := loadSpeechVoiceCatalog(ctx, config, app, provider, model); err == nil {
			catalogText, defaultVoice = formatVoiceCatalogHint(catalog), catalog.Default
		}
	}
	if catalogText == "" {
		return "The model's voices are not listed here: call list_voices to see them (filter narrows a large catalog) before choosing a voice."
	}
	if defaultVoice == "" && provider == "runware" {
		// The const-option formatter reads the schema, not a catalog; the
		// default voice is the one other fact the tail needs.
		if prop, ok := speechVoiceProperty(loadSpeechSchema(ctx, config, app, provider, model), provider, model, Overrides{}); ok {
			defaultVoice, _ = prop.Default.(string)
		}
	}
	hint := catalogText + " Call list_voices to search the full catalog (a language, gender, or tone)."
	if strings.TrimSpace(defaultVoice) != "" {
		return hint + " Omit voice to use that default."
	}
	// No default: an unnamed call speaks in the catalog's first voice (the
	// resolver's fallback), so the planner chooses deliberately instead.
	return hint + " This model has no default voice: when the user names none, pick a catalog voice that suits the text and say which you chose in the brief."
}

// soundEffectsGenerationDescription assembles the generate_sound tool
// description. It takes no videoAudioCapable hint: lip_sync is a face tool, so
// the generate_speech + lip_sync chain never applies to music or sound effects.
// Provider selects the backend facts the way speechGenerationDescription's
// does — the planner's wording must name the configured backend.
func soundEffectsGenerationDescription(provider string) string {
	backend := "fal.ai sound-effects model"
	if provider == "replicate" {
		backend = "Replicate audio model"
	}
	if provider == "runware" {
		backend = "Runware audio model"
	}
	// The length sentence is generate_video's: a format-schema planner reads
	// only this description and the Example, so the parameter is named here
	// ("duration 8s" rode the prompt as prose).
	return "Use this when the user asks to create music, ambience, or a sound effect from a description. The configured " + backend + " generates the clip and it is attached to the assistant reply. When the request names a genre or mood, pass it as style and keep content as the pure lyrics or sound description. A length the user states — \"an 8-second clip\", \"a 30-second track\" — rides the duration parameter (e.g. duration:\"8\"); prompt prose cannot set the audio's length, and an omitted duration falls to the configured default. To make an existing clip longer (\"extend this\", \"add 30 seconds to this clip\", \"continue this song\") use extend_audio instead."
}

// stageGeneratedAudio writes a downloaded clip to a temp file and wraps it in
// the ToolAudioResult every audio tool shares — carry-forward, artifacts, and
// notice surfacing are keyed on that result type. It also measures the
// delivered length, so the summary states what actually shipped.
func stageGeneratedAudio(ctx context.Context, config AppConfig, model, prompt string, generated GeneratedAudio) (any, string, error) {
	tempPath, err := writeTempAudio(generated)
	if err != nil {
		return nil, "audio generation failed", err
	}
	output := ToolAudioResult{
		Model:      model,
		Prompt:     prompt,
		Count:      1,
		Audios:     []ToolAudioFile{{TempPath: tempPath, MimeType: generated.MimeType, SourceURL: generated.SourceURL}},
		CostMicros: generated.CostMicros,
		Notices:    generated.Notices,
	}
	output.measureAudioLength(ctx, config, tempPath, generated.Data)
	// The summary names the length that shipped. One that named only the
	// model left the planner and the reply to assume the requested length
	// ("generated audio with fal-ai/elevenlabs/sound-effects/v2" beside a 3s
	// clip, and the reply confirmed the 8-second file).
	summary := fmt.Sprintf("generated audio with %s", model)
	if output.DurationSeconds > 0 {
		summary = fmt.Sprintf("generated %s of audio with %s", formatAudioLength(output.DurationSeconds), model)
	}
	return output, summary, nil
}

// formatAudioLength renders a measured clip length for evidence ("3.0s").
func formatAudioLength(seconds float64) string {
	return strconv.FormatFloat(seconds, 'f', 1, 64) + "s"
}

const (
	// soundLengthNoticeShare is the share of a requested clip length the
	// delivered audio may fall short of or run past before the result says so.
	soundLengthNoticeShare = 0.1
	// soundLengthNoticeFloor is the absolute slack for short clips, where a
	// tenth of the request is smaller than an MP3's encoder delay and padded
	// last frame.
	soundLengthNoticeFloor = 0.5
)

// soundLengthNotice compares the delivered clip's measured length with the
// length the call sent and, when they disagree, returns the notice saying so.
// It returns "" when they agree, when no length was sent ("auto" leaves the
// length to the model), or when the clip could not be measured. A resolver
// notice that already concerns the duration — dropped for a model with no
// duration control, clamped to its bounds, ignored as unparseable — owns the
// story: the length that shipped is that notice's consequence. The video
// sibling is the delivered-shape notice on ToolVideoResult
// (a 3s clip answered an 8s ask and nothing in the result said the two
// differed).
func soundLengthNotice(result ToolAudioResult, requestedDuration string) string {
	if result.DurationSeconds <= 0 {
		return ""
	}
	requested, err := strconv.ParseFloat(strings.TrimSpace(requestedDuration), 64)
	if err != nil || requested <= 0 {
		return ""
	}
	for _, notice := range result.Notices {
		if strings.Contains(strings.ToLower(notice), "duration") {
			return ""
		}
	}
	if math.Abs(result.DurationSeconds-requested) <= math.Max(soundLengthNoticeFloor, requested*soundLengthNoticeShare) {
		return ""
	}
	return fmt.Sprintf("Requested %ss of audio, but %s delivered %s. Atelier did not adjust the clip's length.",
		strconv.FormatFloat(requested, 'f', -1, 64), result.Model, formatAudioLength(result.DurationSeconds))
}

// audioGenerationExecute is the shared Execute body for generate_speech and
// generate_sound: both resolve the model (call override, then the tool's
// configured default), run the same fal audio backend, and stage the clip as a
// ToolAudioResult — carry-forward, artifacts, and notice surfacing are keyed on
// that result type, so both tools share the machinery. The caller supplies the
// canonical request with its tool-specific params already set.
func audioGenerationExecute(ctx context.Context, tools HarnessToolExecutionContext, audioReq AudioGenerateRequest, defaultModel func(AppConfig) string) (any, string, error) {
	if tools.GenerateAudio == nil {
		return nil, "audio generation unavailable", errors.New("audio generation is not available in this context")
	}
	if strings.TrimSpace(audioReq.Model) == "" {
		audioReq.Model = defaultModel(tools.Config)
	}
	if strings.TrimSpace(audioReq.Model) == "" {
		return nil, "audio generation unavailable", errors.New("no audio model is configured")
	}
	audioReq.Prompt = strings.TrimSpace(audioReq.Prompt)
	generated, err := tools.GenerateAudio(ctx, audioReq)
	if err != nil {
		return nil, "audio generation failed", err
	}
	if len(generated.Data) == 0 {
		return nil, "audio generation returned no audio", errors.New("audio model returned no audio data")
	}
	return stageGeneratedAudio(ctx, tools.Config, audioReq.Model, audioReq.Prompt, generated)
}

// audioGenerationActivity renders the shared fal generate command for any tool
// that returns a ToolAudioResult.
func audioGenerationActivity(result HarnessToolResult) HarnessToolActivity {
	activity := defaultHarnessToolActivity(result)
	if typed, ok := result.Result.(ToolAudioResult); ok {
		activity.Command = []string{"fal", "generate", typed.Model}
	}
	return activity
}

func speechGenerationToolDefinition(videoAudioCapable bool, provider string) HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "generate_speech",
		Title:       "Generate speech",
		Description: speechGenerationDescription(videoAudioCapable, provider),
		Example:     `{"name":"generate_speech","content":"The quick brown fox jumps over the lazy dog."}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: generateSpeechParamSchema(),
		Validate: func(prefix string, call HarnessToolCall) []string {
			if strings.TrimSpace(call.Content) == "" {
				return []string{prefix + ".content is required for generate_speech (the text to speak)"}
			}
			return nil
		},
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			// Voice cloning defaults to attachment-driven selection, like the
			// lipsync image/video split: the user's own attached clip
			// (VoiceReference — never the generated-audio carry-forward)
			// selects the cloning endpoint as the default. cloneVoice overrides
			// that either way: true forces the cloning path, false keeps the
			// regular speech voice even with a clip attached. call.Model still
			// overrides both paths. A named voice outranks a reference when the
			// planner expresses no cloning opinion: "speak this in THAT voice"
			// is the request, and the clip may be a history-backfilled artifact
			// rather than anything the user attached this turn
			// (the voice-design preview clip backfilled by the audio fallback
			// flipped a speak-with-designed-voice ask onto the voice-clone
			// endpoint, which rejected the 6.8s preview for being under its 10s
			// reference floor).
			reference := strings.TrimSpace(tools.VoiceReference)
			forcedWithoutReference := false
			namedVoiceOverReference := false
			if call.CloneVoice != nil {
				if *call.CloneVoice && reference == "" {
					forcedWithoutReference = true
				}
				if !*call.CloneVoice {
					reference = ""
				}
			} else if strings.TrimSpace(call.Voice) != "" && reference != "" {
				reference = ""
				namedVoiceOverReference = true
			}
			// The ollama and replicate routes cannot clone: stand the
			// reference down with a notice instead of routing the call to
			// fal's clone endpoint — the provider choice is deterministic
			// (local means local; a Replicate-pinned turn must not quietly
			// bill a fal endpoint), and the fal slots' presence must not move
			// the turn onto another network. cloneVoice:true cannot force it;
			// the notice says what happened so the user can switch providers
			// for cloning.
			providerCannotClone := false
			if provider != "fal" && reference != "" {
				reference = ""
				providerCannotClone = true
			}
			out, summary, err := audioGenerationExecute(ctx, tools, AudioGenerateRequest{
				Model:       strings.TrimSpace(call.Model),
				Prompt:      call.Content,
				Kind:        audioKindSpeech,
				Voice:       strings.TrimSpace(call.Voice),
				Emotion:     strings.TrimSpace(call.Emotion),
				Speed:       call.Speed,
				SourceAudio: reference,
			}, func(config AppConfig) string {
				if reference != "" {
					return resolveDefaultAudioCloneModel(config)
				}
				return resolveDefaultSpeechModel(config)
			})
			// Degrade, don't fail: forced cloning without an attached clip still
			// produces useful speech, and the notice tells the user why the voice
			// differs so they can re-ask with an attachment. The named-voice
			// notice documents the same kind of judgment call: the clip stood
			// down because a voice was named.
			if forcedWithoutReference {
				if audio, ok := out.(ToolAudioResult); ok {
					audio.Notices = append(audio.Notices, "No audio clip was attached, so the speech was generated with the regular voice instead of cloning it.")
					out = audio
				}
			}
			if namedVoiceOverReference {
				if audio, ok := out.(ToolAudioResult); ok {
					audio.Notices = append(audio.Notices, "An explicit voice was requested, so the available clip was not used as a cloning reference.")
					out = audio
				}
			}
			if providerCannotClone {
				if audio, ok := out.(ToolAudioResult); ok {
					notice := "The local Ollama speech model can't clone voices, so the clip was ignored and the speech used a catalog voice. Switch the Speech Provider back to fal.ai to clone."
					switch provider {
					case "replicate":
						notice = "The Replicate speech route doesn't clone voices, so the clip was ignored and the speech used the model's own voice. Switch the Speech Provider to fal.ai to clone."
					case "runware":
						notice = "The Runware speech route doesn't clone voices, so the clip was ignored and the speech used a catalog voice. Switch the Speech Provider to fal.ai to clone."
					}
					audio.Notices = append(audio.Notices, notice)
					out = audio
				}
			}
			return out, summary, err
		},
		Activity: func(result HarnessToolResult) HarnessToolActivity {
			activity := audioGenerationActivity(result)
			// The engine layer defaults audio activities to fal (the fal-only
			// era); speech routes by its own provider, so the builder stamps
			// it — the transcribe_audio/lipsync captured-config pattern.
			switch provider {
			case "ollama":
				activity.Provider = "ollama"
				if typed, ok := result.Result.(ToolAudioResult); ok {
					activity.Command = []string{"ollama", "run", typed.Model}
				}
			case "replicate":
				activity.Provider = "replicate"
				if typed, ok := result.Result.(ToolAudioResult); ok {
					activity.Command = []string{"replicate", "generate", typed.Model}
				}
			case "runware":
				activity.Provider = "runware"
				if typed, ok := result.Result.(ToolAudioResult); ok {
					activity.Command = []string{"runware", "generate", typed.Model}
				}
			}
			return activity
		},
	}
}

// voiceDesignConfigured reports whether the generate_voice tool should be
// offered: a fal voice-design model must be configured AND a fal.ai key must
// be present. fal is the only voice-design backend; mergeAppConfig seeds the
// default once AudioModel is set, so anyone with speech configured gets it.
func voiceDesignConfigured(config AppConfig) bool {
	// fal-only: airplane mode drops the tool.
	if airplaneModeActive(config) {
		return false
	}
	if strings.TrimSpace(config.Providers.Fal.VoiceDesignModel) == "" {
		return false
	}
	return falKeyConfigured()
}

// resolveDefaultVoiceDesignModel returns the model the generate_voice tool
// uses when the call doesn't override it.
func resolveDefaultVoiceDesignModel(config AppConfig) string {
	if model := strings.TrimSpace(config.Providers.Fal.VoiceDesignModel); model != "" {
		return model
	}
	return defaultFalVoiceDesignModel
}

// voiceDesignDescription assembles the generate_voice tool description. It
// draws the boundary against generate_speech twice — the lookalike asks — so a
// small planner routes "speak this text" to speech and "create/design a
// voice" to design, and it tells the planner the preview clip plus the
// reusable voice id are the deliverables.
func voiceDesignDescription() string {
	return "Use this when the user asks to CREATE or DESIGN a VOICE from a description — a described persona (age, gender, accent, tone, character) they want as a reusable voice (\"create a voice: …\", \"design a warm narrator voice\", a pasted voice-design brief). The configured fal.ai voice-design endpoint synthesizes a preview clip of the described voice and reports its reusable voice id, both attached to the assistant reply. Pass previewText when the user gave words the voice should say in the preview; otherwise a default preview line is used. To SPEAK given text aloud (\"read this\", \"narrate this paragraph\") use generate_speech instead — that tool also covers cloning an attached clip's voice; voice design makes a NEW voice, not speech from text."
}

// generateVoiceParamSchema is generate_voice's planner-facing schema.
func generateVoiceParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"content":     stringParam("The written description of the voice to design — age, gender, accent, tone, energy, character (e.g. \"A sweet, natural voice of an 8-year-old Indian girl, warm, expressive, with a subtle accent\")."),
			"previewText": stringParam("Optional — the line the preview clip speaks so the designed voice can be heard (up to ~500 characters). Pass it when the user gave words the voice should say; omit to use a default preview line."),
			"model":       stringParam("Optional fal.ai voice-design model override."),
		},
		"required": []string{"content"},
	}
}

// defaultVoiceDesignPreviewText is the preview line generate_voice speaks when
// the planner passes no previewText — MiniMax voice-design requires
// preview_text, and a voice ask need not carry words to say. fal bills the
// design per cloned voice (pricing API unit "cloned voices"), not per preview
// character, so the line's length costs nothing.
const defaultVoiceDesignPreviewText = "Hi! This is the voice you designed — here is a short preview so you can hear how it sounds."

// voiceDesignExecute clamps the two request fields to the fal endpoint's
// documented limits (description ≤2000, preview ≤500 characters) with a
// notice, applies the default preview line, and runs the design.
func voiceDesignExecute(ctx context.Context, tools HarnessToolExecutionContext, req VoiceDesignRequest) (any, string, error) {
	if tools.GenerateVoiceDesign == nil {
		return nil, "voice design unavailable", errors.New("voice design is not available in this context")
	}
	if strings.TrimSpace(req.Model) == "" {
		req.Model = resolveDefaultVoiceDesignModel(tools.Config)
	}
	var notices []string
	description := strings.TrimSpace(req.Description)
	if len([]rune(description)) > 2000 {
		description = string([]rune(description)[:2000])
		notices = append(notices, "The voice description was longer than the 2000 characters the voice-design model accepts; it was truncated.")
	}
	preview := strings.TrimSpace(req.PreviewText)
	if preview == "" {
		preview = defaultVoiceDesignPreviewText
		notices = append(notices, "No preview text was given, so the preview speaks a default line instead of the user's words.")
	} else if len([]rune(preview)) > 500 {
		preview = string([]rune(preview)[:500])
		notices = append(notices, "The preview text was longer than the 500 characters the voice-design model accepts; it was truncated.")
	}
	req.Description, req.PreviewText = description, preview
	generated, err := tools.GenerateVoiceDesign(ctx, req)
	if err != nil {
		return nil, "voice design failed", err
	}
	if len(generated.Data) == 0 {
		return nil, "voice design returned no audio", errors.New("voice design returned no audio")
	}
	generated.Notices = append(generated.Notices, notices...)
	out, summary, err := stageGeneratedAudio(ctx, tools.Config, req.Model, description, generated)
	if typed, ok := out.(ToolAudioResult); ok {
		if generated.VoiceID != "" {
			typed.Notices = append(typed.Notices, fmt.Sprintf(
				"Designed voice id: %s — generate_speech can speak new text in this voice (pass voice:%q and a MiniMax speech model such as fal-ai/minimax/speech-2.8-hd).",
				generated.VoiceID, generated.VoiceID))
			summary = fmt.Sprintf("designed voice %s with %s", generated.VoiceID, req.Model)
		} else {
			summary = fmt.Sprintf("designed a voice with %s", req.Model)
		}
		out = typed
	}
	return out, summary, err
}

func voiceGenerationToolDefinition() HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "generate_voice",
		Title:       "Generate voice",
		Description: voiceDesignDescription(),
		Example:     `{"name":"generate_voice","content":"A sweet, natural voice of an 8-year-old girl, warm, bright, and expressive"}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: generateVoiceParamSchema(),
		Validate: func(prefix string, call HarnessToolCall) []string {
			if strings.TrimSpace(call.Content) == "" {
				return []string{prefix + ".content is required for generate_voice (the description of the voice to design)"}
			}
			return nil
		},
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			return voiceDesignExecute(ctx, tools, VoiceDesignRequest{
				Model:       strings.TrimSpace(call.Model),
				Description: call.Content,
				PreviewText: call.PreviewText,
			})
		},
		Activity: audioGenerationActivity,
	}
}

// voiceChangerToolName is the change_voice tool's registry name. It lives in
// one place because three readers must agree on the spelling: the definition,
// the consumed-media table, and the harness's absent-tool check (which reads
// the name out of triage's toolTask).
const voiceChangerToolName = "change_voice"

// voiceChangeConfigured reports whether the change_voice tool should be
// offered. The tool follows Models.AudioProvider and fal is its only backend,
// so a replicate or runware selection closes the gate the way it closes
// extend_audio under runware; inside the fal route a voice-changer model must
// be configured AND a fal.ai key must be present. mergeAppConfig seeds the
// slot the provider-selection way, so choosing fal.ai as the audio provider is
// itself what enables the tool.
func voiceChangeConfigured(config AppConfig) bool {
	// fal-only: airplane mode drops the tool.
	if airplaneModeActive(config) {
		return false
	}
	if resolveAudioProvider(config) != "fal" {
		return false
	}
	if strings.TrimSpace(config.Providers.Fal.VoiceChangerModel) == "" {
		return false
	}
	return falKeyConfigured()
}

// resolveDefaultVoiceChangerModel returns the model change_voice uses when the
// call doesn't override it. The constant is only a belt: the gate requires the
// slot, and mergeAppConfig seeds it.
func resolveDefaultVoiceChangerModel(config AppConfig) string {
	if model := strings.TrimSpace(config.Providers.Fal.VoiceChangerModel); model != "" {
		return model
	}
	return defaultFalVoiceChangerModel
}

// voiceCatalogEntry is one voice the change_voice planner can name: the
// catalog's exact spelling plus a short descriptor it matches a user's
// description against (gender first, then accent and delivery).
type voiceCatalogEntry struct {
	Name  string
	Notes string
}

// elevenLabsVoiceCatalog describes the voices fal's elevenlabs voice-changer
// schema listed on 2026-11-24 (testdata/fal-schemas/elevenlabs-voice-changer
// .json pins them). The NAMES are the schema's; the descriptors are
// ElevenLabs' published voice labels with the gender its premade voices are
// known by — fal publishes bare names, and without a descriptor a planner
// cannot map "a deep male voice" onto one. Soft guidance only: a wrong
// descriptor mispicks a voice, it never fails a call.
//
// This table is the OFFLINE fallback, never the authority. ElevenLabs retires
// these default voices on 2026-12-31 for new non-expiring ones, so
// voiceChangerVoices replaces the list with whatever the endpoint's schema
// currently carries (a new name then appears bare until it is described
// here), and a name outside the list is passed through for the endpoint to
// judge — fal publishes examples, not an enum.
var elevenLabsVoiceCatalog = []voiceCatalogEntry{
	{"Alice", "female, British, confident"},
	{"Aria", "female, expressive, narration and audiobooks"},
	{"Bill", "male, American, reliable, narration and conversation"},
	{"Brian", "male, balanced, news and narration"},
	{"Callum", "male, intense, fiery narration"},
	{"Charlie", "male, Australian, casual"},
	{"Charlotte", "female, raspy, sultry"},
	{"Chris", "male, natural, narration"},
	{"Daniel", "male, deep, compelling narration"},
	{"Eric", "male, authentic, narration and podcasts"},
	{"George", "male, British, warm storyteller"},
	{"Jessica", "female, expressive, narration and stories"},
	{"Liam", "male, articulate, factual narration"},
	{"Lily", "female, British, warm, narration"},
	{"Laura", "female, upbeat, ads and casual dialogue"},
	{"Matilda", "female, friendly, self-assured"},
	// The endpoint's default — not among its examples, but a valid target.
	{"Rachel", "female, American, calm"},
	{"River", "male, American, laid-back, young"},
	{"Roger", "male, confident, narration and podcasts"},
	{"Sarah", "female, soft, calm narratives"},
	{"Will", "male, young, energetic"},
}

// voiceChangerVoices returns the voice names the change_voice description
// offers the planner, and whether they came from the endpoint's own schema.
// The schema is the authority: fal republishes the list when the catalog
// changes, so the planner's choices follow within the schema cache's TTL and
// no app update is needed when ElevenLabs swaps its default voices. With no
// app, no schema, or a voice property that lists none, the built-in table
// stands in. Either way the list is advice, never a closed set.
//
// Call it only past voiceChangeConfigured: the shared fetch loads the fal key
// the way generation calls do (the videoModelSupportsAudio contract).
func voiceChangerVoices(ctx context.Context, config AppConfig, app *App) ([]string, bool) {
	fallback := make([]string, 0, len(elevenLabsVoiceCatalog))
	for _, entry := range elevenLabsVoiceCatalog {
		fallback = append(fallback, entry.Name)
	}
	if app == nil || app.client == nil {
		return fallback, false
	}
	model := resolveDefaultVoiceChangerModel(config)
	cache := newFalSchemaCache(app.client, config.Storage.Root)
	schema := cache.Get(ctx, model)
	overrides := loadFalOverrides(config.Storage.Root)
	_, prop, ok := findNative(schema, overrides, "voice-change", model, "voice")
	if !ok {
		return fallback, false
	}
	voices := make([]string, 0, len(prop.Examples)+1)
	seen := map[string]bool{}
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" || seen[strings.ToLower(name)] {
			return
		}
		seen[strings.ToLower(name)] = true
		voices = append(voices, name)
	}
	for _, example := range prop.Examples {
		add(example)
	}
	// The default is a valid target too, though fal lists it beside the
	// examples rather than among them.
	if def, ok := prop.Default.(string); ok {
		add(def)
	}
	if len(voices) == 0 {
		return fallback, false
	}
	return voices, true
}

// lookupVoiceCatalog finds a voice's descriptor in the built-in table.
func lookupVoiceCatalog(name string) (voiceCatalogEntry, bool) {
	for _, entry := range elevenLabsVoiceCatalog {
		if strings.EqualFold(entry.Name, strings.TrimSpace(name)) {
			return entry, true
		}
	}
	return voiceCatalogEntry{}, false
}

// canonicalVoiceName resolves a planner-supplied voice against the catalog's
// spelling case-insensitively ("daniel" → "Daniel"). ok is false for a name
// the list doesn't carry, which is never an error by itself — fal publishes
// the list as examples, not an enum.
func canonicalVoiceName(voices []string, voice string) (string, bool) {
	voice = strings.TrimSpace(voice)
	for _, name := range voices {
		if name = strings.TrimSpace(name); name != "" && strings.EqualFold(name, voice) {
			return name, true
		}
	}
	return voice, false
}

// voiceChangeDescription assembles the change_voice tool description. The
// catalog rides in because it follows the endpoint's schema (see
// voiceChangerVoices): names the built-in table describes carry their
// descriptor, and any other is listed bare.
func voiceChangeDescription(voices []string) string {
	listed := make([]string, 0, len(voices))
	for _, name := range voices {
		if entry, ok := lookupVoiceCatalog(name); ok {
			listed = append(listed, fmt.Sprintf("%s (%s)", entry.Name, entry.Notes))
		} else {
			listed = append(listed, name)
		}
	}
	return "Use this when the user asks to CHANGE THE VOICE of an existing recording — make it sound like a different person, gender, or accent while keeping the words, pacing, and emotion (\"change the voice in this clip\", \"make me sound like a deep-voiced man\", \"re-voice this in a woman's voice\"). The newest audio clip in the conversation is the source: a clip attached or @-mentioned this turn, or the most recent one. The configured fal.ai voice changer (ElevenLabs speech-to-speech) takes NO prompt — voice must be the NAME of a target voice from this catalog, exactly as spelled: " +
		strings.Join(listed, ", ") +
		". The voice cannot be described in words: pick the catalog voice closest to what the user asked for (gender first, then accent and delivery), and when the user names no target pick a clearly different voice of the same gender and say which one you chose in the brief. A designed, cloned, or TTS voice id (such as a 32-character hex id) is not valid here — to re-generate or re-speak earlier TTS text in a different voice or voice id, use generate_speech instead. For a video's voice, chain extract_audio, then change_voice, then replace_audio in this same turn. To DESIGN a new voice from a description use generate_voice; to SPEAK written text use generate_speech; converting only a file's FORMAT (M4A to MP3) is the convert_audio edit, not this. The re-voiced clip replaces the source as the conversation's newest audio and is attached to the assistant reply."
}

// voiceChangeParamSchema is change_voice's planner-facing schema.
func voiceChangeParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"voice": stringParam("Required — the NAME of the target voice from the catalog in the tool description, exactly as spelled (e.g. \"Daniel\"). The voice changer has no prompt: a voice described in words never reaches the model, so translate what the user asked for into the closest catalog name."),
			"model": stringParam("Optional fal.ai voice-changer model override."),
		},
		"required": []string{"voice"},
	}
}

// looksLikeTTSVoiceID reports whether a single-token voice string has the
// shape of a TTS voice identifier (a 32-char hex id, a designed/cloned id with
// hyphens/digits, or a snake_case MiniMax/HeyGen catalog id) rather than a
// premade ElevenLabs first name like "Daniel" or "Harry".
func looksLikeTTSVoiceID(voice string) bool {
	if len(voice) == 32 && isHexString(voice) {
		return true
	}
	for _, r := range voice {
		if (r >= '0' && r <= '9') || r == '_' || r == '-' {
			return true
		}
	}
	return false
}

func isHexString(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}

// configuredRunwareSpeechVoiceNames returns the model id and human-friendly
// voice names published as ConstOptions by the configured Runware speech model
// (when one is configured and its schema is available), so change_voice's
// Validate can steer misrouted TTS voice names like "Bram" or "Meredith" back
// to generate_speech.
func configuredRunwareSpeechVoiceNames(ctx context.Context, config AppConfig, app *App) (string, []string) {
	if !speechGenerationConfigured(config) || resolveSpeechProvider(config) != "runware" || app == nil || app.client == nil {
		return "", nil
	}
	model := resolveDefaultSpeechModel(config)
	if model == "" {
		return "", nil
	}
	schema := newRunwareSchemaCache(app.client, config.Storage.Root).Get(ctx, model)
	return model, runwareSpeechSchemaVoiceNames(schema)
}

func runwareSpeechSchemaVoiceNames(schema *ModelInputSchema) []string {
	if schema == nil {
		return nil
	}
	speechProp, ok := schema.property("speech")
	if !ok || speechProp.Kind != schemaObject {
		return nil
	}
	voiceProp, ok := speechProp.Nested["voice"]
	if !ok || len(voiceProp.ConstOptions) == 0 || len(voiceProp.ConstOptions) > runwareSpeechCatalogHintMaxVoices {
		return nil
	}
	names := make([]string, 0, len(voiceProp.ConstOptions))
	for _, opt := range voiceProp.ConstOptions {
		if label := uniqueConstOptionLabel(voiceProp.ConstOptions, opt); label != "" && !strings.EqualFold(label, opt.Value) {
			names = append(names, label)
		} else if opt.Value != "" {
			names = append(names, opt.Value)
		}
	}
	return names
}

// voiceChangeExecute runs the voice change: resolves the model, normalizes the
// voice to the catalog's spelling, and stages the re-voiced clip. The caller
// has already supplied the source clip — a missing one fails in the definition
// before this runs.
func voiceChangeExecute(ctx context.Context, tools HarnessToolExecutionContext, req VoiceChangeRequest, voices []string) (any, string, error) {
	if tools.ChangeVoice == nil {
		return nil, "voice change unavailable", errors.New("voice changing is not available in this context")
	}
	if strings.TrimSpace(req.Model) == "" {
		req.Model = resolveDefaultVoiceChangerModel(tools.Config)
	}
	if strings.TrimSpace(req.Model) == "" {
		return nil, "voice change unavailable", errors.New("no voice changer model is configured")
	}
	if voice, ok := canonicalVoiceName(voices, req.Voice); ok {
		req.Voice = voice
	}
	// The target is the one input that decides what the result IS. Without it
	// the endpoint would quietly use its own default voice — a conversion,
	// but not the one anyone asked for — so the call fails here, before any
	// request leaves the app.
	if req.Voice == "" {
		return nil, "voice change needs a target voice", fmt.Errorf(
			"change_voice needs a target voice: pass voice as a catalog name (one of %s)", strings.Join(voices, ", "))
	}
	generated, err := tools.ChangeVoice(ctx, req)
	if err != nil {
		return nil, "voice change failed", err
	}
	if len(generated.Data) == 0 {
		return nil, "voice change returned no audio", errors.New("the voice changer returned no audio data")
	}
	out, summary, err := stageGeneratedAudio(ctx, tools.Config, req.Model, "voice: "+req.Voice, generated)
	if typed, ok := out.(ToolAudioResult); ok {
		out = typed
		summary = fmt.Sprintf("changed the voice to %s with %s", req.Voice, req.Model)
	}
	return out, summary, err
}

// voiceChangeActivity renders the fal change-voice command for change_voice's
// ToolAudioResult — a sibling of audioExtendActivity, so the tool row reads
// "fal change-voice <model>" rather than "fal generate".
func voiceChangeActivity(result HarnessToolResult) HarnessToolActivity {
	activity := defaultHarnessToolActivity(result)
	if typed, ok := result.Result.(ToolAudioResult); ok {
		activity.Command = []string{"fal", "change-voice", typed.Model}
	}
	return activity
}

// voiceChangeToolDefinition exposes the change_voice tool: re-voice an
// attached or recent recording as a named catalog voice. The source is the
// first attached audio — resolveTurnMedia already fills AttachedAudios with
// this turn's attachments and @-mentions, falls back to the newest audio
// artifact in conversation history, and the in-turn carry-forward feeds a clip
// an earlier call in the same turn produced (the extracted track of a video,
// so "change the voice in this video" chains). A missing source fails the call
// rather than inventing a recording — the extend_audio rule.
func voiceChangeToolDefinition(ctx context.Context, config AppConfig, app *App) HarnessToolDefinition {
	voices, _ := voiceChangerVoices(ctx, config, app)
	speechModel, speechVoices := configuredRunwareSpeechVoiceNames(ctx, config, app)
	return HarnessToolDefinition{
		Name:        voiceChangerToolName,
		Title:       "Change voice",
		Description: voiceChangeDescription(voices),
		Example:     `{"name":"change_voice","voice":"Daniel"}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: voiceChangeParamSchema(),
		Validate: func(prefix string, call HarnessToolCall) []string {
			voice := strings.TrimSpace(call.Voice)
			if voice == "" {
				if strings.TrimSpace(call.Content) != "" {
					return []string{prefix + ".voice is required for change_voice and must be a catalog voice NAME (the tool description lists them) — the tool has no content or prompt, so a voice described in words cannot reach the model"}
				}
				return []string{prefix + ".voice is required for change_voice (the NAME of the target voice — the tool description lists the catalog)"}
			}
			if _, ok := canonicalVoiceName(voices, voice); ok {
				return nil
			}
			// Off the list, a single word may still be a valid name the list
			// doesn't show (fal publishes examples, not an enum), so it rides
			// for the endpoint to judge. Words with spaces are a DESCRIPTION
			// the endpoint cannot read: correct it here instead of spending a
			// planner round on the 422.
			if strings.ContainsAny(voice, " \t,") {
				return []string{fmt.Sprintf(
					"%s.voice %q is a description, not a voice name — change_voice takes a catalog NAME: one of %s",
					prefix, voice, strings.Join(voices, ", "))}
			}
			// A machine/TTS voice ID (32-char hex HeyGen/Fish Audio ID,
			// designed ttv-voice-* ID, or snake_case MiniMax ID) can never be
			// an ElevenLabs premade name (steer the planner to generate_speech
			// before spending a 422 at fal.
			if looksLikeTTSVoiceID(voice) {
				return []string{fmt.Sprintf(
					"%s.voice %q is a TTS voice ID, not a change_voice catalog name — change_voice only takes a premade ElevenLabs voice NAME (one of %s). To speak or re-generate text with a voice ID, call generate_speech instead (with the text in content and voice:%q).",
					prefix, voice, strings.Join(voices, ", "), voice)}
			}
			// When the requested name belongs to the configured Runware speech
			// model's catalog (e.g. HeyGen's "Bram" or "Meredith") and not to
			// change_voice's catalog, steer the planner to generate_speech.
			if canonical, ok := canonicalVoiceName(speechVoices, voice); ok {
				return []string{fmt.Sprintf(
					"%s.voice %q is a voice from the configured speech model (%s), not a change_voice catalog name — to speak or re-generate text in that voice, call generate_speech instead (with the text in content and voice:%q). For change_voice on an existing recording, pick one of: %s",
					prefix, voice, speechModel, canonical, strings.Join(voices, ", "))}
			}
			return nil
		},
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			source := firstAttachedAudio(tools.AttachedAudios)
			if source == "" {
				return nil, "voice change needs an audio clip", errors.New("change_voice needs an audio clip: none is attached and the conversation has no earlier audio")
			}
			return voiceChangeExecute(ctx, tools, VoiceChangeRequest{
				Model:       strings.TrimSpace(call.Model),
				Voice:       strings.TrimSpace(call.Voice),
				SourceAudio: source,
			}, voices)
		},
		Activity: voiceChangeActivity,
	}
}

func soundEffectsGenerationToolDefinition(provider string) HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "generate_sound",
		Title:       "Generate sound",
		Description: soundEffectsGenerationDescription(provider),
		// The Example carries duration beside content the way generate_video's
		// and extend_audio's do: a format-schema planner reads only the catalog
		// (Example + Description), so this is the slot that shows a stated
		// length belongs on the call.
		Example:     `{"name":"generate_sound","content":"a calm lo-fi piano loop with soft rain in the background","duration":"10"}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: generateSoundParamSchema(),
		Validate: func(prefix string, call HarnessToolCall) []string {
			if strings.TrimSpace(call.Content) == "" {
				return []string{prefix + ".content is required for generate_sound (the description of the music or sound)"}
			}
			return nil
		},
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			// Duration precedence mirrors generate_video's: an explicit duration
			// on the call wins; otherwise the configured default applies. "auto"
			// (or empty) sends no duration and the model decides the clip length
			// from the prompt — the pre-setting behavior. Between the two sits
			// triage's stated length (the generate_video rule): in one recorded
			// conversation the planner dropped the user's "8s" into the prompt
			// prose, the configured "auto" sent nothing, and the endpoint
			// rendered 3s. The call's own value is re-spelled to a bare decimal
			// first (normalizeDurationSeconds).
			duration := normalizeDurationSeconds(call.Duration)
			recoveredDuration := ""
			if duration == "" {
				if recoveredDuration = triageDurationSeconds(tools.TriageTask); recoveredDuration != "" {
					duration = recoveredDuration
				} else {
					duration = strings.TrimSpace(tools.Config.Generation.Audio.Duration)
				}
			}
			if duration == "" || strings.EqualFold(duration, "auto") {
				duration = ""
			}
			output, summary, err := audioGenerationExecute(ctx, tools, AudioGenerateRequest{
				Model:          strings.TrimSpace(call.Model),
				Prompt:         call.Content,
				Kind:           audioKindSound,
				Duration:       duration,
				NegativePrompt: strings.TrimSpace(call.NegativePrompt),
				Loop:           call.Loop,
				Style:          strings.TrimSpace(call.Style),
			}, resolveDefaultSoundEffectsModel)
			if err != nil {
				return output, summary, err
			}
			result, ok := output.(ToolAudioResult)
			if !ok {
				return output, summary, nil
			}
			// Both ride only the successful call, the generate_video rule: a
			// failed one carries nothing but the error.
			if recoveredDuration != "" {
				result.Diagnostics = append(result.Diagnostics, fmt.Sprintf(
					"The planned call omitted duration, but triage named a %ss clip, so the call ran with duration %q instead of the configured default.",
					recoveredDuration, recoveredDuration))
			}
			if notice := soundLengthNotice(result, duration); notice != "" {
				result.Notices = append(result.Notices, notice)
			}
			return result, summary, nil
		},
		Activity: func(result HarnessToolResult) HarnessToolActivity {
			// The engine layer defaults audio activities to fal (the fal-era
			// belt for speech, extend, and voice design); sound routes by its
			// own provider, so the builder stamps it — the generate_speech
			// captured-config pattern.
			activity := audioGenerationActivity(result)
			if provider != "fal" {
				activity.Provider = provider
				if typed, ok := result.Result.(ToolAudioResult); ok {
					activity.Command = []string{provider, "generate", typed.Model}
				}
			}
			return activity
		},
	}
}

// soundEffectsVideoDescription assembles the add_sound_effects tool
// description. The deliverable wording covers both endpoint families: the
// video-soundtrack ones return the clip with the sound mixed in, the
// video-to-audio ones a standalone soundtrack the planner chains into
// replace_audio. Provider selects the backend facts (the generate_sound
// description's rule) — on Replicate the default endpoint is a
// video-to-audio model, so the standalone-soundtrack wording is the expected
// shape there.
func soundEffectsVideoDescription(provider string) string {
	backend := "fal.ai sound-effects model"
	if provider == "replicate" {
		backend = "Replicate sound-effects model"
	}
	if provider == "runware" {
		backend = "Runware sound-effects model"
	}
	return "Use this when the user asks to add or generate sound effects for an attached video — a synchronized soundtrack, foley, ambience for the picture (footsteps, rain, doors, whooshes, room tone). Requires an attached video; the configured " + backend + " watches the clip and generates matching sound. Pass content describing the sound — name off-screen sources the picture doesn't show (\"distant thunder, footsteps on gravel, low room tone\"); when the user didn't name specific sounds, describe the scene's likely sound world. The result is the video with the new soundtrack mixed in, or — when the configured model delivers sound only — a soundtrack clip; chain replace_audio in the same turn to lay that one under the video. Pass preserveSpeech:false when the generated sound must replace everything including dialogue; leave it unset to keep any speech in the clip. Generation runs for a minute or more."
}

// soundEffectsVideoParamSchema describes add_sound_effects's inputs. content
// is the sound description (the planner's steering; the model also reads the
// picture), preserveSpeech the optional dialogue-preservation toggle.
func soundEffectsVideoParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"content":        stringParam("Description of the sound to generate for the video — name on-screen and off-screen sources (footsteps, rain, distant traffic, room tone)."),
			"preserveSpeech": boolParam("Optional — true (the default) keeps any speech in the clip and generates the rest around it; false yields sound effects only and suppresses speech."),
		},
		"required": []string{"content"},
	}
}

// soundEffectsVideoToolDefinition exposes the add_sound_effects tool: it
// consumes an attached video and produces its generated soundtrack. The result
// kind follows the configured endpoint — a video with the sound mixed in rides
// the existing ToolVideoResult → artifact pipeline, a standalone soundtrack
// rides ToolAudioResult (and carries forward to replace_audio) — so no new
// persistence code. Mirrors lip_sync's attachment-guard pattern.
func soundEffectsVideoToolDefinition(provider string) HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "add_sound_effects",
		Title:       "Add sound effects",
		Description: soundEffectsVideoDescription(provider),
		Example:     `{"name":"add_sound_effects","content":"distant thunder, footsteps on gravel, low room tone"}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: soundEffectsVideoParamSchema(),
		Validate: func(prefix string, call HarnessToolCall) []string {
			if strings.TrimSpace(call.Content) == "" {
				return []string{prefix + ".content is required for add_sound_effects (the description of the sound to generate)"}
			}
			return nil
		},
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			if tools.GenerateSFX == nil {
				return nil, "sound effects unavailable", errors.New("sound-effects generation is not available in this context")
			}
			// The sound-effects endpoints take a single video reference, so
			// only the first attached video is used even when several are
			// attached.
			attachedVideo := firstAttachedVideo(tools.AttachedVideos)
			if attachedVideo == "" {
				return nil, "sound effects require an attached video", errors.New("add_sound_effects requires an attached video — ask the user to attach one first")
			}
			model := strings.TrimSpace(call.Model)
			if model == "" {
				model = resolveDefaultSoundEffectsVideoModel(tools.Config)
			}
			req := SFXGenerateRequest{
				Model:          model,
				Video:          attachedVideo,
				Prompt:         strings.TrimSpace(call.Content),
				NegativePrompt: strings.TrimSpace(call.NegativePrompt),
				PreserveSpeech: call.PreserveSpeech,
			}
			result, err := tools.GenerateSFX(ctx, req)
			if err != nil {
				return nil, "sound effects failed", err
			}
			// The endpoint family spans two output kinds; the response decides.
			// A video with the soundtrack mixed in is the richer deliverable; a
			// standalone soundtrack carries forward to replace_audio, so the
			// summary names that chain for the planner to finish the job.
			if result.Video.Data != nil {
				tempPath, err := writeTempVideo(result.Video)
				if err != nil {
					return nil, "sound effects failed", err
				}
				output := ToolVideoResult{
					Model:      model,
					Count:      1,
					Videos:     []ToolVideoFile{{TempPath: tempPath, MimeType: result.Video.MimeType, SourceURL: result.Video.SourceURL}},
					CostMicros: result.Video.CostMicros,
					Notices:    result.Video.Notices,
				}
				return output, fmt.Sprintf("added sound effects to the attached video with %s", model), nil
			}
			if result.Audio.Data != nil {
				tempPath, err := writeTempAudio(result.Audio)
				if err != nil {
					return nil, "sound effects failed", err
				}
				output := ToolAudioResult{
					Model:      model,
					Prompt:     req.Prompt,
					Count:      1,
					Audios:     []ToolAudioFile{{TempPath: tempPath, MimeType: result.Audio.MimeType, SourceURL: result.Audio.SourceURL}},
					CostMicros: result.Audio.CostMicros,
					Notices:    result.Audio.Notices,
				}
				return output, fmt.Sprintf("generated a sound-effects track for the attached video with %s — call replace_audio with it to lay the track under the clip", model), nil
			}
			return nil, "sound effects returned no media", errors.New("sound-effects model returned no video or audio")
		},
		Activity: func(result HarnessToolResult) HarnessToolActivity {
			// audioGenerationActivity's shape for both output kinds: the
			// video-with-soundtrack result reports MediaKind video, the
			// standalone soundtrack audio — the usage ledger folds both. The
			// builder stamps the routed provider itself: the engine's
			// ToolVideoResult default would attribute the clip to the video
			// provider, which can disagree with the audio backend.
			activity := defaultHarnessToolActivity(result)
			activity.Provider = provider
			switch typed := result.Result.(type) {
			case ToolVideoResult:
				activity.Command = []string{provider, "generate", typed.Model}
			case ToolAudioResult:
				activity.Command = []string{provider, "generate", typed.Model}
			}
			return activity
		},
	}
}

// extendAudioToolDefinition exposes the extend_audio tool: lengthen an existing
// clip with generated audio. The source is the first attached audio —
// resolveTurnMedia already fills AttachedAudios with this turn's attachments
// and @-mentions, falls back to the newest audio artifact in conversation
// history (audio sits outside the image/video cross-kind gate), and the
// in-turn carry-forward feeds a clip generated earlier in the same turn, so
// "generate a bed, then extend it" chains. A missing source fails the call
// rather than generating brand-new audio the user didn't ask for — the same
// unfulfillable-source rule as generate_video.
func extendAudioToolDefinition(provider string) HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "extend_audio",
		Title:       "Extend audio",
		Description: extendAudioDescription(provider),
		Example:     `{"name":"extend_audio","content":"continue the ambient pad with soft rain, growing slightly brighter","duration":"20"}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: extendAudioParamSchema(),
		Validate: func(prefix string, call HarnessToolCall) []string {
			if strings.TrimSpace(call.Content) == "" {
				return []string{prefix + ".content is required for extend_audio (how the added audio should sound)"}
			}
			switch strings.TrimSpace(call.Direction) {
			case "", "after", "before":
			default:
				return []string{prefix + `.direction must be "after" or "before" for extend_audio`}
			}
			return nil
		},
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			if tools.GenerateAudioExtend == nil {
				return nil, "audio extend unavailable", errors.New("audio extend is not available in this context")
			}
			source := firstAttachedAudio(tools.AttachedAudios)
			if source == "" {
				return nil, "audio extend needs an audio clip", errors.New("extend_audio needs an audio clip: none is attached and the conversation has no earlier audio")
			}
			req := AudioExtendRequest{
				Model:          strings.TrimSpace(call.Model),
				Prompt:         strings.TrimSpace(call.Content),
				Duration:       normalizeDurationSeconds(call.Duration),
				Direction:      strings.TrimSpace(call.Direction),
				NegativePrompt: strings.TrimSpace(call.NegativePrompt),
				Style:          strings.TrimSpace(call.Style),
				Lyrics:         strings.TrimSpace(call.Lyrics),
				SourceAudio:    source,
			}
			// Duration precedence mirrors generate_sound's: an explicit length on
			// the call wins, re-spelled to a bare decimal first
			// (normalizeDurationSeconds); otherwise the configured default
			// applies; "auto" (or empty) sends nothing and each extend flavor
			// keeps its own behavior — the mapped models' built-in default,
			// sonauto deciding from the audio.
			// Between the call and the config sits triage's stated length — the
			// seconds to ADD — the generate_video rule
			// ("add 30 seconds" must not fall to the default because the
			// planner dropped it.
			recoveredDuration := ""
			if req.Duration == "" {
				if recoveredDuration = triageDurationSeconds(tools.TriageTask); recoveredDuration != "" {
					req.Duration = recoveredDuration
				} else {
					req.Duration = strings.TrimSpace(tools.Config.Generation.Audio.ExtendDuration)
				}
			}
			if strings.EqualFold(req.Duration, "auto") {
				req.Duration = ""
			}
			if req.Model == "" {
				req.Model = resolveDefaultAudioExtendModel(tools.Config)
			}
			if req.Model == "" {
				return nil, "audio extend unavailable", errors.New("no audio extend model is configured")
			}
			generated, err := tools.GenerateAudioExtend(ctx, req)
			if err != nil {
				return nil, "audio extend failed", err
			}
			if len(generated.Data) == 0 {
				return nil, "audio extend returned no audio", errors.New("audio extend model returned no audio data")
			}
			output, summary, err := stageGeneratedAudio(ctx, tools.Config, req.Model, req.Prompt, generated)
			if err != nil {
				return output, summary, err
			}
			if result, ok := output.(ToolAudioResult); ok && recoveredDuration != "" {
				result.Diagnostics = append(result.Diagnostics, fmt.Sprintf(
					"The planned call omitted duration, but triage named a %ss extension, so the call ran with duration %q instead of the configured default.",
					recoveredDuration, recoveredDuration))
				return result, summary, nil
			}
			return output, summary, nil
		},
		Activity: func(result HarnessToolResult) HarnessToolActivity {
			// The engine layer defaults audio activities to fal (the fal-era
			// belt); extend routes by the audio provider, so the builder
			// stamps it — the generate_sound captured-config pattern.
			activity := audioExtendActivity(result)
			if provider == "replicate" {
				activity.Provider = "replicate"
				if typed, ok := result.Result.(ToolAudioResult); ok {
					activity.Command = []string{"replicate", "extend-audio", typed.Model}
				}
			}
			return activity
		},
	}
}

// extendAudioDescription assembles the extend_audio tool description.
// Provider selects the backend facts (the sound-effects description's rule):
// the fal wording names the preserve-exact inpaint default and the
// vocals-capable alternatives; the replicate wording names the continuation
// default and its forward-only, capped shape.
func extendAudioDescription(provider string) string {
	base := "Use this when the user asks to extend, continue, or lengthen an existing audio clip (\"make this 30 seconds longer\", \"continue this song\", \"add more rain at the end\"). The newest audio clip in the conversation is the source: a clip attached or @-mentioned this turn, or the most recent generated one. A bare \"extend this clip by 20 seconds\" with no description of the addition is a valid request — call the tool with content \"continue in the same style\" and the duration; do not ask the user what the added audio should sound like. content describes how the ADDED audio should sound; duration is the length to add in seconds, not the total length; direction picks \"after\" (append, the default) or \"before\" (prepend). For music extensions pass style (genre tags) and optionally lyrics for the added portion; for ambience or sound effects a plain description is enough."
	if provider == "replicate" {
		return base + " The configured Replicate extend model (meta/musicgen by default) continues the clip FORWARD from its end — direction \"before\" fails, and the model renders a bounded total length (about 30 seconds including the source), so very long sources refuse; style words fold into the prompt. Switch the Audio Provider to fal.ai for before-extensions, exact-preservation inpaint, or long sources. To create brand-new audio from a description, use generate_sound instead. To lengthen a clip with plain silence instead of generated sound, use pad_audio. The extended clip replaces the source as the conversation's newest audio and is attached to the assistant reply."
	}
	return base + " The configured fal.ai extend model is used by default (it preserves the original audio exactly and suits ambience/sound); pass model \"fal-ai/ace-step/audio-outpaint\" or \"sonauto/v2/extend\" for music with vocals. To create brand-new audio from a description, use generate_sound instead. To lengthen a clip with plain silence instead of generated sound, use pad_audio. The extended clip replaces the source as the conversation's newest audio and is attached to the assistant reply."
}

// audioExtendActivity renders the fal extend command for extend_audio's
// ToolAudioResult — a sibling of audioGenerationActivity, so the tool row
// reads "fal extend-audio <model>" rather than "fal generate".
func audioExtendActivity(result HarnessToolResult) HarnessToolActivity {
	activity := defaultHarnessToolActivity(result)
	if typed, ok := result.Result.(ToolAudioResult); ok {
		activity.Command = []string{"fal", "extend-audio", typed.Model}
	}
	return activity
}

// writeTempAudio writes downloaded audio bytes to a temp file, mirroring the
// video path. Thin wrapper over the shared writer.
func writeTempAudio(audio GeneratedAudio) (string, error) {
	return writeTempMediaBytes(audio.Data, "atelier-audio-*", audioExtensionForMediaType(audio.MimeType))
}

// transcribeAudioToolDefinition exposes the transcribe_audio tool. It consumes
// the user's attached audio clip (the first of AttachedAudios) and returns the
// transcript as evidence — the primary model weaves it into its reply. The
// backend follows the resolved transcription provider (see
// resolveTranscriptionProvider): fal.ai's speech-to-text endpoint
// (fal-ai/wizper by default) or the locally installed whisper CLI. Requires an
// attached audio clip, mirroring how upscale_image requires an attached image.
func transcribeAudioToolDefinition(config AppConfig) HarnessToolDefinition {
	provider := resolveTranscriptionProvider(config)
	return HarnessToolDefinition{
		Name:        "transcribe_audio",
		Title:       "Transcribe audio",
		Description: transcribeAudioDescription(provider),
		Example:     `{"name":"transcribe_audio"}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: transcribeAudioParamSchema(),
		Validate: func(prefix string, call HarnessToolCall) []string {
			switch strings.TrimSpace(call.Timestamps) {
			case "", "words", "segments":
				return nil
			default:
				return []string{prefix + `.timestamps must be "words" or "segments"`}
			}
		},
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			attachedAudio := firstAttachedAudio(tools.AttachedAudios)
			if attachedAudio == "" {
				return nil, "audio transcription requires an attached audio clip", errors.New("transcribe_audio requires an attached audio clip — ask the user to attach one first")
			}
			req := TranscribeAudioRequest{
				Audio:      attachedAudio,
				Task:       strings.TrimSpace(call.Task),
				Language:   strings.TrimSpace(call.Language),
				Timestamps: transcribeRequestTimestamps(call),
			}
			var backend string
			switch resolveTranscriptionProvider(tools.Config) {
			case transcriptionProviderLocalWhisper:
				if tools.TranscribeAudioLocal == nil {
					return nil, "audio transcription unavailable", errors.New("local whisper transcription is not available in this context")
				}
				req.Model = firstNonEmpty([]string{strings.TrimSpace(call.Model), resolveDefaultLocalWhisperModel(tools.Config)})
				backend = "local whisper"
				transcript, argv, err := tools.TranscribeAudioLocal(ctx, req)
				if err != nil {
					return nil, "audio transcription failed", err
				}
				output, summary, outErr := transcribeAudioOutput(req, backend, transcript)
				output.Command = argv
				return output, summary, outErr
			case transcriptionProviderReplicate:
				if tools.TranscribeAudio == nil {
					return nil, "audio transcription unavailable", errors.New("audio transcription is not available in this context")
				}
				req.Model = firstNonEmpty([]string{strings.TrimSpace(call.Model), resolveDefaultReplicateTranscribeModel(tools.Config)})
				backend = "Replicate"
				transcript, err := tools.TranscribeAudio(ctx, req)
				if err != nil {
					return nil, "audio transcription failed", err
				}
				return transcribeAudioOutput(req, backend, transcript)
			case transcriptionProviderRunware:
				// Runware's speech-to-text rides its Gemini text models — plain
				// text only, so a timestamps request degrades in the resolver
				// under a notice and this backend never produces a cue track.
				if tools.TranscribeAudio == nil {
					return nil, "audio transcription unavailable", errors.New("audio transcription is not available in this context")
				}
				req.Model = firstNonEmpty([]string{strings.TrimSpace(call.Model), resolveDefaultRunwareTranscribeModel(tools.Config)})
				backend = "Runware"
				transcript, err := tools.TranscribeAudio(ctx, req)
				if err != nil {
					return nil, "audio transcription failed", err
				}
				return transcribeAudioOutput(req, backend, transcript)
			}
			if tools.TranscribeAudio == nil {
				return nil, "audio transcription unavailable", errors.New("audio transcription is not available in this context")
			}
			req.Model = firstNonEmpty([]string{strings.TrimSpace(call.Model), resolveDefaultTranscribeModel(tools.Config)})
			backend = "fal"
			transcript, err := tools.TranscribeAudio(ctx, req)
			if err != nil {
				return nil, "audio transcription failed", err
			}
			return transcribeAudioOutput(req, backend, transcript)
		},
		Activity: func(result HarnessToolResult) HarnessToolActivity {
			activity := defaultHarnessToolActivity(result)
			if typed, ok := result.Result.(ToolTranscribeResult); ok {
				// Backend attribution mirrors the ffmpeg tools' own stamp: the
				// engine layer cannot know which runner served the call.
				switch provider {
				case transcriptionProviderLocalWhisper:
					activity.Provider = "whisper"
					command := []string{"whisper", "transcribe"}
					if typed.Model != "" {
						command = append(command, typed.Model)
					}
					activity.Command = command
				case transcriptionProviderReplicate:
					activity.Provider = "replicate"
					activity.Command = []string{"replicate", "transcribe", typed.Model}
				case transcriptionProviderRunware:
					activity.Provider = "runware"
					activity.Command = []string{"runware", "transcribe", typed.Model}
				default:
					activity.Provider = "fal"
					activity.Command = []string{"fal", "transcribe", typed.Model}
				}
			}
			return activity
		},
	}
}

// transcribeAudioOutput maps a backend transcript onto the tool result both
// Execute branches share — model, plain text, and (when the backend produced
// them) the timestamped fields, plus the summary line naming the backend,
// model, and produced timestamp granularity.
//
// Transcripts that would bloat evidence are persisted as artifacts instead:
// timestamped ones always stage as WebVTT (the chunks ride
// GeneratedTranscript.Chunks), and a plain transcript stages as .txt once it
// passes plainTranscriptArtifactChars. Evidence keeps a capped preview plus a
// notice pointing at the artifact — a long or timestamped transcript is large
// and token-dense enough to overflow context and invite the final model to
// re-type it (see transcriptEvidencePreviewLines). If a temp write fails, the
// full text stays in evidence instead — no artifact to point at.
func transcribeAudioOutput(req TranscribeAudioRequest, backend string, transcript GeneratedTranscript) (ToolTranscribeResult, string, error) {
	// A decoder loop over non-speech audio repeats one line hundreds of times
	// (a VTT whose last 32 minutes were the same cue) — collapse it before the
	// result renders, and let the notice tell the reply what was dropped.
	transcript = collapseTranscriptLoops(transcript)
	output := ToolTranscribeResult{
		Model:                 req.Model,
		Transcript:            transcript.Text,
		Timestamps:            transcript.Timestamps,
		TimestampedTranscript: transcript.TimestampedText,
		Notices:               append([]string(nil), transcript.Notices...),
		CostMicros:            transcript.CostMicros,
	}
	if transcript.Timestamps != "" && transcript.TimestampedText != "" {
		if tempPath, err := writeTempMediaBytes([]byte(renderTranscriptVTT(transcript.Chunks)), "atelier-transcript-*", ".vtt"); err == nil {
			output.Transcripts = append(output.Transcripts, ToolTranscriptFile{TempPath: tempPath, MimeType: "text/vtt"})
			output.TimestampedTranscript = capTranscriptPreview(transcript.TimestampedText)
			// The full plain text rides in the .vtt artifact, so an oversized
			// Transcript is capped against it rather than staged a second time.
			if len(transcript.Text) > plainTranscriptArtifactChars {
				output.Transcript = capPlainTranscriptPreview(transcript.Text, ".vtt")
			}
			output.Notices = append(output.Notices, fmt.Sprintf("The full %s-level transcript was saved as a WebVTT artifact attached to the reply; the evidence below carries only a preview.", transcript.Timestamps))
		}
	}
	if len(output.Transcripts) == 0 && len(transcript.Text) > plainTranscriptArtifactChars {
		if tempPath, err := writeTempMediaBytes([]byte(transcript.Text), "atelier-transcript-*", ".txt"); err == nil {
			output.Transcripts = append(output.Transcripts, ToolTranscriptFile{TempPath: tempPath, MimeType: "text/plain"})
			output.Transcript = capPlainTranscriptPreview(transcript.Text, ".txt")
			output.Notices = append(output.Notices, fmt.Sprintf("The full transcript (%d characters) was saved as a text artifact attached to the reply; the evidence below carries only a preview.", utf8.RuneCountInString(transcript.Text)))
		}
	}
	return output, transcribeAudioSummary(backend, req.Model, req.Task, transcript.Timestamps), nil
}

// capTranscriptPreview keeps the first transcriptEvidencePreviewLines lines of
// a timestamped rendering and closes with a pointer at the artifact holding
// the rest. Short transcripts pass through unchanged.
func capTranscriptPreview(rendered string) string {
	lines := strings.Split(rendered, "\n")
	if len(lines) <= transcriptEvidencePreviewLines {
		return rendered
	}
	return strings.Join(lines[:transcriptEvidencePreviewLines], "\n") +
		fmt.Sprintf("\n… (%d of %d lines shown — the full transcript is in the attached .vtt artifact)", transcriptEvidencePreviewLines, len(lines))
}

// capPlainTranscriptPreview keeps the first plainTranscriptArtifactChars runes
// of a plain transcript and closes with a pointer at the artifact holding the
// rest (".txt" when staged standalone, ".vtt" when it rides the timestamped
// artifact). The cut lands on a rune boundary (truncateRunes).
func capPlainTranscriptPreview(text, artifact string) string {
	if len(text) <= plainTranscriptArtifactChars {
		return text
	}
	head := truncateRunes(text, plainTranscriptArtifactChars)
	return head +
		fmt.Sprintf("\n\n… (%d of %d characters shown — the full transcript is in the attached %s artifact)",
			utf8.RuneCountInString(head), utf8.RuneCountInString(text), artifact)
}

// transcribeAudioDescription assembles the transcribe_audio tool description,
// naming the backend the turn will actually run on so the planner isn't told
// about fal when the local whisper CLI is configured.
func transcribeAudioDescription(provider string) string {
	backend := "Runs the configured fal.ai speech-to-text model and returns the transcript as evidence."
	modelHint := ""
	timestampScope := "word-level where the backend supports it; fal's wizper provides segments only"
	switch provider {
	case transcriptionProviderLocalWhisper:
		backend = "Runs the locally installed whisper CLI and returns the transcript as evidence."
		modelHint = " The optional model names a whisper size (e.g. \"small\", \"large-v3\") or whisper.cpp ggml model, overriding the Settings default."
	case transcriptionProviderReplicate:
		backend = "Runs the configured Replicate speech-to-text model and returns the transcript as evidence."
		modelHint = " The optional model names a Replicate model id (owner/name, e.g. \"openai/whisper\"), overriding the Settings default."
		timestampScope = "word-level where the backend supports it; the Replicate speech-to-text models provide segments only"
	}
	return "Use this when the user asks to transcribe, caption, or get a text version of an attached audio clip (a voice memo, recording, interview, etc.). Requires an attached audio clip. " +
		backend + modelHint + " Set subtitle to true whenever the user asks for a subtitle or caption file (\"generate vtt\", \"make an srt\", \"add captions\") — the transcription then carries segment timings and a .vtt subtitle artifact rides the reply; without it the result is a plain text transcript with no timing, from which no subtitle file can be built. Chain convert_subtitles (format \"srt\") for SubRip output, or burn_subtitles to render the captions onto an attached video. Pass timestamps: \"words\" or \"segments\" when the user wants timing information in the transcript itself — the result then also carries a time-stamped transcript (" + timestampScope + "). Set task to \"translate\" to translate the audio's speech to English text instead of transcribing it — combine it with subtitle for a \"translate this Japanese audio to English subtitles\" ask."
}

// transcribeAudioSummary names the backend, model, and timestamp granularity
// in the tool result's summary line; the model may legitimately be empty on
// the local backend (whisper's own default), the verb names the task
// (translate serves English text from foreign-language speech), and the
// granularity suffix only appears when the backend actually produced
// timestamps.
func transcribeAudioSummary(backend, model, task, timestamps string) string {
	verb := "transcribed"
	if strings.TrimSpace(task) == "translate" {
		verb = "translated"
	}
	suffix := ""
	switch timestamps {
	case "words":
		suffix = " with word timestamps"
	case "segments":
		suffix = " with segment timestamps"
	}
	if model == "" {
		return fmt.Sprintf("%s audio with %s%s", verb, backend, suffix)
	}
	return fmt.Sprintf("%s audio with %s (%s)%s", verb, backend, model, suffix)
}

// transcribeAudioParamSchema describes transcribe_audio's optional inputs. There
// is no "content" param — the audio comes from the user's attachment, not a
// prompt. task, language, timestamps, and subtitle are the steering inputs the
// planner can set; all are optional with sensible defaults.
func transcribeAudioParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"model": stringParam("Optional model override matching the configured transcription provider — a fal.ai speech-to-text endpoint id, a Replicate model id (owner/name), or a local whisper size (e.g. \"small\", \"large-v3\")."),
			"task": stringParam("Optional — \"transcribe\" (default) to transcribe the audio in its " +
				"original language, or \"translate\" to translate the speech to English text."),
			"language": stringParam("Optional — the spoken language as a two-letter code (e.g. \"fr\") " +
				"to guide transcription. Omit to let the model auto-detect."),
			"subtitle": boolParam("Set true whenever the user asks for a subtitle or caption file — " +
				"\"generate vtt\", \"make an srt\", \"add captions\". The transcription then carries segment timings " +
				"and a .vtt subtitle artifact rides the reply; chain convert_subtitles (format \"srt\") for SubRip " +
				"or burn_subtitles to render it onto a video."),
			"timestamps": enumParam("Optional — \"segments\" or \"words\" to also return a time-stamped "+
				"transcript (each segment or word with start–end times). Word-level requires a backend "+
				"that supports it (local whisper, fal-ai/whisper); wizper and the Replicate speech-to-text models serve segments only.",
				"words", "segments"),
		},
		"required": []string{},
	}
}

// transcribeRequestTimestamps resolves the transcription's timestamp
// granularity from the planner call. An explicit timestamps value wins;
// subtitle:true folds to segment-level when none was named, because a
// subtitle/caption file cannot exist without timings — the fold is what flips
// the local whisper runner from -otxt to -ovtt (and the cloud bodies to their
// chunk-level inputs), so a subtitle ask delivers a .vtt artifact even when
// the planner expressed the intent only through subtitle.
func transcribeRequestTimestamps(call HarnessToolCall) string {
	if ts := strings.TrimSpace(call.Timestamps); ts != "" {
		return ts
	}
	if call.Subtitle {
		return "segments"
	}
	return ""
}

// lipsyncDescription assembles the lip_sync tool description. When the
// configured video model cannot produce audio itself, the description notes
// that lip_sync can consume audio generated earlier in the same turn — the
// correct path for a non-audio video model. The attachment requirement stands
// either way: lip_sync always needs an audio clip plus a face.
func lipsyncDescription(videoAudioCapable bool) string {
	base := "Use this when the user asks to lip sync, dub, or sync audio to a face. Requires an attached audio clip AND an attached face: an image produces a talking-head video (audio-to-video), a video re-lip-syncs the existing clip (video-to-video). When both an image and a video are attached the video is used by default — pass faceFrom:\"image\" to drive the attached image instead (or faceFrom:\"video\" to be explicit). The synced video is attached to the assistant reply. Generation runs for a minute or more."
	if !videoAudioCapable {
		return base + " The audio clip may be one the user attached or one generate_speech produced earlier in this turn — generated speech carries forward automatically."
	}
	return base
}

// lipsyncToolDefinition exposes the lip_sync tool. It consumes an attached audio
// clip plus an attached face (image or video) and produces a lip-synced video.
// The mode is determined by which face attachment is present: image → audio-to-
// video (a talking head), video → video-to-video (re-lip-sync an existing clip).
// The result is a video, so it rides the existing ToolVideoResult → artifact
// pipeline (videosFromToolResults / writeChatVideoArtifacts) — no new
// persistence code. Mirrors transcribe_audio's attachment-guard pattern.
func lipsyncToolDefinition(config AppConfig, videoAudioCapable bool) HarnessToolDefinition {
	provider := resolveLipsyncProvider(config)
	return HarnessToolDefinition{
		Name:        "lip_sync",
		Title:       "Lip sync video",
		Description: lipsyncDescription(videoAudioCapable),
		Example:     `{"name":"lip_sync"}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: lipsyncParamSchema(),
		Validate: func(prefix string, call HarnessToolCall) []string {
			if face := strings.TrimSpace(call.FaceFrom); face != "" && face != "image" && face != "video" {
				return []string{prefix + ".faceFrom must be \"image\" or \"video\" for lip_sync"}
			}
			return nil
		},
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			if tools.GenerateLipsync == nil {
				return nil, "lip sync unavailable", errors.New("lip sync is not available in this context")
			}
			// fal's lip sync endpoints take a single audio_url, so only the
			// first attached audio is used even when several are attached.
			attachedAudio := firstAttachedAudio(tools.AttachedAudios)
			if attachedAudio == "" {
				return nil, "lip sync requires an attached audio clip", errors.New("lip_sync requires an attached audio clip — ask the user to attach one first")
			}
			// sync-lipsync v3 takes a single face source (image or video), so
			// only the first attached image is used even when several are
			// attached; multi-image faces aren't part of this tool.
			attachedImage := ""
			if len(tools.AttachedImages) > 0 {
				attachedImage = strings.TrimSpace(tools.AttachedImages[0])
			}
			attachedVideo := firstAttachedVideo(tools.AttachedVideos)
			if attachedImage == "" && attachedVideo == "" {
				return nil, "lip sync requires an attached face", errors.New("lip_sync requires an attached image or video to lip sync — ask the user to attach a face alongside the audio")
			}
			// Which face drives the sync: an explicit faceFrom chooses it
			// (video → video-to-video, image → audio-to-video); with none set,
			// an attached video takes precedence over an attached image — the
			// heuristic that shadowed a character-sheet face whenever a clip
			// rode along. The chosen face is the ONLY one sent on the request
			// (its doc contract is exactly one of Image/Video); the heuristic
			// path appends a notice so the user knows the other face was
			// skipped and how to override it.
			faceFrom := strings.ToLower(strings.TrimSpace(call.FaceFrom))
			if faceFrom == "image" && attachedImage == "" {
				return nil, "lip sync requires an image face", errors.New("lip_sync faceFrom is \"image\" but no image is attached — ask the user to attach one, or drop faceFrom to use the attached video")
			}
			if faceFrom == "video" && attachedVideo == "" {
				return nil, "lip sync requires a video face", errors.New("lip_sync faceFrom is \"video\" but no video is attached — ask the user to attach one, or drop faceFrom to use the attached image")
			}
			useVideoFace := attachedVideo != ""
			if faceFrom == "image" {
				useVideoFace = false
			} else if faceFrom == "video" {
				useVideoFace = true
			}
			model := strings.TrimSpace(call.Model)
			provider := resolveLipsyncProvider(tools.Config)
			if model == "" {
				if useVideoFace {
					model = resolveDefaultLipsyncVideoModel(tools.Config, provider)
				} else {
					model = resolveDefaultLipsyncImageModel(tools.Config, provider)
				}
			}
			lipsyncReq := LipsyncGenerateRequest{
				Model: model,
				Audio: attachedAudio,
			}
			var shadowNotice string
			if useVideoFace {
				lipsyncReq.Video = attachedVideo
				// Only the heuristic path notices: faceFrom:"video" with an
				// image also attached is an explicit choice, not a guess. The
				// inverse shadowing (an image face skipping an attached video)
				// can only happen via an explicit faceFrom:"image" — the
				// heuristic alone never picks an image over an attached video.
				if attachedImage != "" && faceFrom == "" {
					shadowNotice = "An image and a video were both attached; lip sync used the video face and skipped the image. Pass faceFrom:\"image\" on the lip_sync call to drive the attached image instead."
				}
			} else {
				lipsyncReq.Image = attachedImage
			}
			generated, err := tools.GenerateLipsync(ctx, lipsyncReq)
			if err != nil {
				return nil, "lip sync failed", err
			}
			if len(generated.Data) == 0 {
				return nil, "lip sync returned no video", errors.New("lip sync model returned no video data")
			}
			tempPath, err := writeTempVideo(generated)
			if err != nil {
				return nil, "lip sync failed", err
			}
			output := ToolVideoResult{
				Model:      model,
				Count:      1,
				Videos:     []ToolVideoFile{{TempPath: tempPath, MimeType: generated.MimeType, SourceURL: generated.SourceURL}},
				CostMicros: generated.CostMicros,
			}
			output.Notices = generated.Notices
			if shadowNotice != "" {
				output.Notices = append(output.Notices, shadowNotice)
			}
			summary := fmt.Sprintf("lip-synced the attached audio to a %s with %s", map[bool]string{true: "video", false: "image"}[useVideoFace], model)
			return output, summary, nil
		},
		Activity: func(result HarnessToolResult) HarnessToolActivity {
			activity := defaultHarnessToolActivity(result)
			if typed, ok := result.Result.(ToolVideoResult); ok {
				// The captured provider names the backend the definition was
				// built for — the transcribe_audio pattern (the builders
				// don't receive the executed call's context, but the
				// definition is rebuilt per turn against the effective
				// config).
				activity.Command = []string{provider, "lipsync", typed.Model}
				activity.Provider = provider
			}
			return activity
		},
	}
}

// lipsyncParamSchema describes lip_sync's inputs. There is no "content" param —
// the audio and face come from the user's attachments, not a prompt. model is
// the endpoint override (a fal endpoint or a Replicate owner/name slug, per the
// effective provider); faceFrom is the planner-facing choice of which attached
// face drives the sync when both kinds are attached.
func lipsyncParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"model":    stringParam("Optional lip sync model override on the configured provider (a fal endpoint or a Replicate owner/name slug)."),
			"faceFrom": enumParam("Optional — which attached face to sync when both an image and a video are attached. \"video\" (the default) re-lip-syncs the existing clip; \"image\" instead produces a talking head from the attached image. Choose \"image\" when the user's face reference is the image (e.g. a character sheet) and the attached video is only context.", "image", "video"),
		},
		"required": []string{},
	}
}

func imageGenerationToolDefinition(config AppConfig) HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "generate_image",
		Title:       "Generate image",
		Description: "Use this when the user asks to create, draw, paint, or render an image. Works from a text description; when the user attached an image, it becomes a reference the prompt directs — describe a transformation or restyle of that image, including edits the local image tools cannot make (remove or add an element, alter one region of the frame), or a new creation guided by it and any other attached images (image-to-image). The configured image model generates it and the image is attached to the assistant reply. Pass resolution (\"1k\", \"2k\", \"4k\") when the user asks for a specific output size or quality; omit it otherwise.",
		Example:     `{"name":"generate_image","content":"a watercolor of a lighthouse at dusk"}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: generateImageParamSchema(),
		Validate: func(prefix string, call HarnessToolCall) []string {
			if strings.TrimSpace(call.Content) == "" {
				return []string{prefix + ".content is required for generate_image (the image prompt)"}
			}
			return nil
		},
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			if tools.GenerateImage == nil {
				return nil, "image generation unavailable", errors.New("image generation is not available in this context")
			}
			// Attached images switch to image-to-image (or multi-reference edit
			// for models that declare an array source field): use the image-to-image
			// model and pass the source frames to the generator to transform.
			attachedImages := tools.AttachedImages
			model := strings.TrimSpace(call.Model)
			if model == "" {
				if len(attachedImages) > 0 {
					model = resolveDefaultImageEditModel(tools.Config)
				} else {
					model = resolveDefaultImageModel(tools.Config)
				}
			}
			if model == "" {
				return nil, "image generation unavailable", errors.New("no image model is configured")
			}
			// Aspect-ratio precedence: an explicit aspectRatio on the tool call
			// wins over everything. With no explicit ratio and exactly one source
			// image, the output inherits that frame's orientation rather than
			// getting the configured default stamped on — a portrait source used
			// to come back landscape because the config default ("16:9") was sent
			// to edit models that honor image_size. With zero or multiple
			// attached images there is no authoritative frame (text-to-image
			// has none; multi-image edit is a composite of references), so the
			// configured default applies. This mirrors generate_video's rule
			// below.
			ratio := strings.TrimSpace(call.AspectRatio)
			if ratio == "" && len(attachedImages) == 1 {
				ratio = aspectRatioFromImage(attachedImages[0])
			}
			if ratio == "" {
				ratio = strings.TrimSpace(tools.Config.Generation.Image.AspectRatio)
			}
			// Resolution tier precedence mirrors the ratio rule: an explicit
			// resolution on the call wins; otherwise the configured default tier
			// applies. The tier sets the pixel budget for the derived dimensions
			// and rides the request so fal models that speak tiers natively
			// (nano banana's resolution enum, seedream's auto_1K/auto_2K
			// image_size values) can be told directly — see resolveImageBody.
			tier := normalizeImageResolutionTier(call.Resolution)
			resolutionExplicit := tier != ""
			if tier == "" {
				tier = normalizeImageResolutionTier(tools.Config.Generation.Image.SizePreset)
			}
			width, height := imageSizeForPresetAndRatio(tier, ratio)
			imageReq := ImageGenerateRequest{
				Model:              model,
				Prompt:             strings.TrimSpace(call.Content),
				Width:              width,
				Height:             height,
				AspectRatio:        ratio,
				Resolution:         tier,
				ResolutionExplicit: resolutionExplicit,
				Steps:              tools.Config.Generation.Image.Steps,
			}
			if len(attachedImages) > 0 {
				imageReq.Images = attachedImages
			}
			payload, raw, notices, err := tools.GenerateImage(ctx, imageReq)
			if err != nil {
				return nil, "image generation failed", err
			}
			images := normalizeImagePayloads(payload.Images)
			if maybeImage := normalizeImagePayload(payload.Image); maybeImage != "" {
				images = append(images, maybeImage)
			}
			if maybeImage := normalizeImagePayload(payload.Response); maybeImage != "" {
				images = append(images, maybeImage)
			}
			images = append(images, collectImagesFromJSON(raw)...)
			images = dedupeStrings(images)
			if len(images) == 0 {
				return nil, "image generation returned no image", errors.New("image model returned no image data")
			}
			output := ToolImageResult{Model: model, Prompt: imageReq.Prompt, Count: len(images), Images: images, Notices: notices, CostMicros: payload.CostMicros, Diagnostics: payload.Diagnostics}
			summary := fmt.Sprintf("generated %d image%s with %s", len(images), pluralSuffix(len(images)), model)
			if imageCount := len(attachedImages); imageCount > 1 {
				summary = fmt.Sprintf("combined %d attached images into %d image%s with %s", imageCount, len(images), pluralSuffix(len(images)), model)
			} else if imageCount == 1 {
				summary = fmt.Sprintf("transformed the attached image into %d image%s with %s", len(images), pluralSuffix(len(images)), model)
			}
			return output, summary, nil
		},
		Activity: func(result HarnessToolResult) HarnessToolActivity {
			activity := defaultHarnessToolActivity(result)
			if typed, ok := result.Result.(ToolImageResult); ok {
				// The routed backend comes from config (the same source the
				// gateway routes by), not the model id — a fal model without a
				// fal-ai/ prefix (e.g. bytedance/...) would otherwise display
				// as "ollama".
				activity.Command = []string{imageGenerationProvider(config), "generate", typed.Model}
			}
			return activity
		},
	}
}

func filesystemToolRegistry() HarnessToolRegistry {
	return defaultHarnessToolRegistry(context.Background(), defaultAppConfig(), nil)
}

// jsonSchema helpers describe tool parameters to Ollama's native tool-calling
// API. They mirror the rules enforced by each tool's Validate func, which stays
// as a runtime backstop for the format-schema planner path.

func stringParam(description string) map[string]any {
	return map[string]any{"type": "string", "description": description}
}

func intParam(description string) map[string]any {
	return map[string]any{"type": "integer", "description": description}
}

func numberParam(description string) map[string]any {
	return map[string]any{"type": "number", "description": description}
}

func boolParam(description string) map[string]any {
	return map[string]any{"type": "boolean", "description": description}
}

func enumParam(description string, values ...string) map[string]any {
	return map[string]any{"type": "string", "description": description, "enum": values}
}

func listFilesParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"path": stringParam("Optional relative directory under the workspace root to list."),
		},
	}
}

func readFileParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"path":        stringParam("Relative path of a text file under the workspace root."),
			"maxBytes":    intParam("Optional cap on bytes read."),
			"allowBinary": boolParam("When true, do not reject binary file content."),
		},
		"required": []string{"path"},
	}
}

func runCommandParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"command":   stringParam("The allowlisted command to run."),
			"args":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Arguments to pass to the command."},
			"cwd":       stringParam("Optional relative working directory under the workspace root."),
			"timeoutMs": intParam("Optional timeout in milliseconds."),
			"env":       map[string]any{"type": "object", "description": "Optional environment variables."},
		},
		"required": []string{"command"},
	}
}

func writeFileParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"path":      stringParam("Relative path of the file to create or modify, under the workspace root."),
			"content":   stringParam("The text content to write."),
			"append":    boolParam("When true, append to the file instead of replacing it."),
			"overwrite": boolParam("When true, overwrite an existing file."),
		},
		"required": []string{"path", "content"},
	}
}

func generateImageParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"content":     stringParam("The image prompt — describe the image to create."),
			"model":       stringParam("Optional image generation model override."),
			"aspectRatio": enumParam("Optional — the output image shape. Omit to inherit a single attached image's orientation, else use the configured default.", "1:1", "16:9", "9:16", "4:3", "3:4", "3:2", "2:3", "21:9"),
			"resolution":  enumParam("Optional — the output resolution tier. Choose \"2k\" or \"4k\" only when the user asks for a larger, higher-quality image (wallpaper, print, hero art) and \"1k\" for quick drafts or thumbnails; otherwise omit to use the configured default. Tiers vary by model: an unsupported value is dropped with a notice and the model's default is used.", "1k", "2k", "4k"),
		},
		"required": []string{"content"},
	}
}

// imageUpscaleToolDefinition exposes the upscale_image tool. It takes an
// attached image and returns a higher-resolution version via the configured
// cloud upscaler — fal.ai, Replicate, or Runware per the image provider
// (upscale follows ImageProvider). No Ollama path; the attached-image
// requirement is enforced in Execute because Validate only sees the call, not
// tools.
func imageUpscaleToolDefinition(config AppConfig) HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "upscale_image",
		Title:       "Upscale image",
		Description: "Use this when the user asks to upscale, increase the resolution of, or make a higher-resolution version of an attached image. Requires an attached image. Runs unattended like image generation on the configured cloud image provider (fal.ai, Replicate, or Runware).",
		Example:     `{"name":"upscale_image","scale":"2x"}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: imageUpscaleParamSchema(),
		Validate: func(prefix string, call HarnessToolCall) []string {
			return nil
		},
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			if tools.UpscaleImage == nil {
				return nil, "image upscaling unavailable", errors.New("image upscaling is not available in this context")
			}
			// Upscaling is single-image: take the first attached image. The rest,
			// if any, are ignored — upscaling a montage isn't meaningful.
			attachedImage := ""
			if len(tools.AttachedImages) > 0 {
				attachedImage = strings.TrimSpace(tools.AttachedImages[0])
			}
			if attachedImage == "" {
				return nil, "image upscaling requires an attached image", errors.New("upscale_image requires an attached image — ask the user to attach one first")
			}
			model := strings.TrimSpace(call.Model)
			if model == "" {
				model = resolveDefaultImageUpscaleModel(tools.Config)
			}
			if model == "" {
				return nil, "image upscaling unavailable", errors.New("no upscale model is configured")
			}
			scale := 2.0
			if strings.TrimSpace(call.Scale) == "4x" {
				scale = 4.0
			}
			payload, notices, err := tools.UpscaleImage(ctx, ImageUpscaleRequest{
				Model: model,
				Image: attachedImage,
				Scale: scale,
			})
			if err != nil {
				return nil, "image upscaling failed", err
			}
			images := normalizeImagePayloads(payload.Images)
			if maybeImage := normalizeImagePayload(payload.Image); maybeImage != "" {
				images = append(images, maybeImage)
			}
			if maybeImage := normalizeImagePayload(payload.Response); maybeImage != "" {
				images = append(images, maybeImage)
			}
			images = dedupeStrings(images)
			if len(images) == 0 {
				return nil, "image upscaling returned no image", errors.New("upscale model returned no image data")
			}
			output := ToolImageResult{Model: model, Count: len(images), Images: images, CostMicros: payload.CostMicros, Notices: notices}
			summary := fmt.Sprintf("upscaled the attached image to %dx with %s", int(scale), model)
			return output, summary, nil
		},
		Activity: func(result HarnessToolResult) HarnessToolActivity {
			activity := defaultHarnessToolActivity(result)
			if typed, ok := result.Result.(ToolImageResult); ok {
				// The command's provider token is the routed backend — upscale
				// follows the image provider, the same seam
				// toolActivityFromResult attributes by.
				activity.Command = []string{imageGenerationProvider(config), "upscale", typed.Model}
			}
			return activity
		},
	}
}

func imageUpscaleParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"scale": enumParam("Optional — the upscale factor. Omit for 2x.", "2x", "4x"),
			"model": stringParam("Optional upscale model override."),
		},
		"required": []string{},
	}
}

// videoUpscaleToolDefinition exposes the upscale_video tool — the video sibling
// of upscale_image. It takes an attached clip and returns a
// higher-resolution version via the configured cloud video upscaler — fal.ai,
// or Replicate when replicate is the video provider (video upscale follows
// VideoProvider). The attached-video requirement is enforced in Execute
// because Validate only sees the call, not tools. The result rides the same
// ToolVideoResult pipeline as generate_video, so artifacts, history, and the
// chat reply's video card all work unchanged.
func videoUpscaleToolDefinition(config AppConfig) HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "upscale_video",
		Title:       "Upscale video",
		Description: "Use this when the user asks to upscale, increase the resolution of, or make a higher-resolution or 4K version of an attached video clip. Requires an attached video. Runs unattended like video generation on the configured cloud video provider (fal.ai or Replicate). Upscaling runs for a minute or more on longer clips.",
		Example:     `{"name":"upscale_video","scale":"2x"}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: videoUpscaleParamSchema(),
		Validate: func(prefix string, call HarnessToolCall) []string {
			return nil
		},
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			if tools.UpscaleVideo == nil {
				return nil, "video upscaling unavailable", errors.New("video upscaling is not available in this context")
			}
			attachedVideo := firstAttachedVideo(tools.AttachedVideos)
			if attachedVideo == "" {
				return nil, "video upscaling requires an attached video", errors.New("upscale_video requires an attached video — ask the user to attach one first")
			}
			model := strings.TrimSpace(call.Model)
			if model == "" {
				model = resolveDefaultVideoUpscaleModel(tools.Config)
			}
			if model == "" {
				return nil, "video upscaling unavailable", errors.New("no video upscale model is configured")
			}
			scale := 2.0
			if strings.TrimSpace(call.Scale) == "4x" {
				scale = 4.0
			}
			generated, err := tools.UpscaleVideo(ctx, VideoUpscaleRequest{
				Model: model,
				Video: attachedVideo,
				Scale: scale,
			})
			if err != nil {
				return nil, "video upscaling failed", err
			}
			if len(generated.Data) == 0 {
				return nil, "video upscaling returned no video", errors.New("upscale model returned no video data")
			}
			tempPath, err := writeTempVideo(generated)
			if err != nil {
				return nil, "video upscaling failed", err
			}
			output := ToolVideoResult{
				Model:      model,
				Count:      1,
				Videos:     []ToolVideoFile{{TempPath: tempPath, MimeType: generated.MimeType, SourceURL: generated.SourceURL}},
				Notices:    generated.Notices,
				CostMicros: generated.CostMicros,
			}
			return output, fmt.Sprintf("upscaled the attached video to %dx with %s", int(scale), model), nil
		},
		Activity: func(result HarnessToolResult) HarnessToolActivity {
			activity := defaultHarnessToolActivity(result)
			if typed, ok := result.Result.(ToolVideoResult); ok {
				// The command's provider token is the routed backend — video
				// upscale follows the video provider, the same seam
				// toolActivityFromResult attributes by.
				activity.Command = []string{videoGenerationProvider(config), "upscale", typed.Model}
			}
			return activity
		},
	}
}

func videoUpscaleParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"scale": enumParam("Optional — the upscale factor. Omit for 2x.", "2x", "4x"),
			"model": stringParam("Optional video upscale model override."),
		},
		"required": []string{},
	}
}

// videoReframeToolDefinition exposes the reframe_video tool — generative
// aspect-ratio conversion of an attached clip (16:9 → 9:16 for
// Reels/Shorts/TikTok, or widening a portrait clip), the outpainting sibling
// of upscale_video's resolution transform. Where transform_video's local crop
// trims the frame and its blur/pad modes cover the added canvas with a
// blurred copy or black bars, this tool GENERATES the added scene content —
// on fal, or on Replicate when replicate is the video provider (reframe
// follows VideoProvider). The attached-video requirement is enforced in
// Execute because Validate only sees the call, not tools. The result rides
// the same ToolVideoResult pipeline as generate_video, so artifacts, history,
// carry-forward, and the chat reply's video card all work unchanged.
func videoReframeToolDefinition(config AppConfig) HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "reframe_video",
		Title:       "Reframe video",
		Description: "Use this when the user asks to convert an attached video to a different aspect ratio and wants the added canvas area GENERATED — turn a 16:9 clip into 9:16 vertical for Reels/Shorts/TikTok (or 1:1/4:5), or widen a portrait clip — keeping the original footage intact while outpainting what the new shape adds. Requires an attached video. Runs unattended like video generation on the configured cloud video provider (fal.ai or Replicate), takes a minute or more on longer clips, and each model caps the input length in its own terms — an over-long clip is refused with the exact limit (trim with split_video and reframe the part you need). When the user names what should appear in the added area (\"a city skyline behind them\"), pass it as prompt. When center-cropping is acceptable, or a blurred or black background behind the untouched full frame is fine, prefer the local free transform_video (aspectRatio with mode crop/blur/pad) instead.",
		Example:     `{"name":"reframe_video","aspectRatio":"9:16"}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: videoReframeParamSchema(),
		Validate: func(prefix string, call HarnessToolCall) []string {
			if strings.TrimSpace(call.AspectRatio) == "" {
				return []string{prefix + `.aspectRatio is required for reframe_video — name the target shape like "9:16" or "16:9"`}
			}
			return nil
		},
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			if tools.ReframeVideo == nil {
				return nil, "video reframing unavailable", errors.New("video reframing is not available in this context")
			}
			attachedVideo := firstAttachedVideo(tools.AttachedVideos)
			if attachedVideo == "" {
				return nil, "video reframing requires an attached video", errors.New("reframe_video requires an attached video — ask the user to attach one first")
			}
			model := strings.TrimSpace(call.Model)
			if model == "" {
				model = resolveDefaultVideoReframeModel(tools.Config)
			}
			if model == "" {
				return nil, "video reframing unavailable", errors.New("no video reframe model is configured")
			}
			aspect := strings.TrimSpace(call.AspectRatio)
			// Resolution precedence mirrors the generate_video tier rule: an
			// explicit resolution on the call wins; otherwise the configured
			// Generation.Video.Resolution default applies (canonicalized here
			// as well as in mergeAppConfig because per-conversation overrides
			// and tests build configs without that pass); "" keeps the model's
			// own default tier.
			resolution := strings.TrimSpace(call.Resolution)
			if resolution == "" {
				resolution = normalizeVideoResolutionTier(tools.Config.Generation.Video.Resolution)
			}
			generated, err := tools.ReframeVideo(ctx, VideoReframeRequest{
				Model:       model,
				Video:       attachedVideo,
				AspectRatio: aspect,
				Resolution:  resolution,
				Prompt:      strings.TrimSpace(call.Content),
			})
			if err != nil {
				return nil, "video reframing failed", err
			}
			if len(generated.Data) == 0 {
				return nil, "video reframing returned no video", errors.New("reframe model returned no video data")
			}
			tempPath, err := writeTempVideo(generated)
			if err != nil {
				return nil, "video reframing failed", err
			}
			output := ToolVideoResult{
				Model:      model,
				Count:      1,
				Videos:     []ToolVideoFile{{TempPath: tempPath, MimeType: generated.MimeType, SourceURL: generated.SourceURL}},
				Notices:    generated.Notices,
				CostMicros: generated.CostMicros,
			}
			return output, fmt.Sprintf("reframed the attached video to %s with %s", aspect, model), nil
		},
		Activity: func(result HarnessToolResult) HarnessToolActivity {
			activity := defaultHarnessToolActivity(result)
			if typed, ok := result.Result.(ToolVideoResult); ok {
				// The command's provider token is the routed backend — reframe
				// follows the video provider, the same seam
				// toolActivityFromResult attributes by.
				activity.Command = []string{videoGenerationProvider(config), "reframe", typed.Model}
			}
			return activity
		},
	}
}

func videoReframeParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"aspectRatio": enumParam(`Required — the target shape: "9:16" for vertical (Reels/Shorts/TikTok), "16:9" to widen a portrait clip, "1:1", "4:5", "5:4", "4:3", "3:4", "3:2", "2:3", or "21:9". The model generates the added canvas area; the ratio must be one the configured model lists (unsupported ones fail with the model's supported set).`, "1:1", "4:5", "5:4", "9:16", "16:9", "4:3", "3:4", "3:2", "2:3", "21:9"),
			"prompt":      stringParam(`Optional — what to paint into the added canvas area, when the user names content for it (e.g. "a city skyline behind the subject"). Omitted on a bare ratio-only ask; reframe endpoints that require a description get a generic keep-the-scene instruction instead.`),
			"resolution":  enumParam(`Optional — the output resolution tier, "720p" or "1080p". Omit to use the configured default resolution (or let the model choose when no default is set); an unsupported value is dropped with a notice and the model's default is used.`, "720p", "1080p"),
			"model":       stringParam("Optional video reframe model override."),
		},
		"required": []string{"aspectRatio"},
	}
}

// videoRestyleToolDefinition exposes the restyle_video tool — video-to-video
// style transfer of an attached clip: the motion is kept while the look is
// re-rendered under a prompt (anime, claymation, a different art style or
// characters). The generative sibling of reframe_video's shape transform:
// reframe changes the canvas, restyle changes the content — on fal, or on
// Replicate when replicate is the video provider (restyle follows
// VideoProvider). The attached-video requirement is enforced in Execute
// because Validate only sees the call, not tools. The result rides the same
// ToolVideoResult pipeline as generate_video, so artifacts, history,
// carry-forward, and the chat reply's video card all work unchanged.
func videoRestyleToolDefinition(config AppConfig) HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "restyle_video",
		Title:       "Restyle video",
		Risk:        HarnessToolRiskRead,
		Example:     `{"name":"restyle_video","content":"redraw the clip in hand-drawn anime style"}`,
		Description: "Use this when the user asks to change the LOOK of an attached video while keeping its motion and timing — restyle it into anime, claymation, or another art style, change the characters' appearance, or re-render the clip with a different visual treatment. Requires an attached video and a description of the new look. Runs unattended like video generation on the configured cloud video provider (fal.ai or Replicate), takes a minute or more, and input clips are capped (commonly around 3-15 seconds). This is generation, not a local filter: every frame is re-rendered by the model. Attached images ride as style/appearance references on models that accept them (a style frame, or a character sheet for a costume or look change); models without a reference-image input ignore them with a notice. To swap the PERSON in the clip for a different character while keeping the scene and performance, use replace_character instead when it is listed. The restyled clip keeps the original audio where the model supports it.",
		ParamSchema: videoRestyleParamSchema(),
		Validate: func(prefix string, call HarnessToolCall) []string {
			if strings.TrimSpace(call.Content) == "" {
				return []string{prefix + `.content is required for restyle_video — describe the new look, e.g. "hand-drawn anime style" or "claymation, stop-motion feel"`}
			}
			return nil
		},
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			if tools.RestyleVideo == nil {
				return nil, "video restyling unavailable", errors.New("video restyling is not available in this context")
			}
			attachedVideo := firstAttachedVideo(tools.AttachedVideos)
			if attachedVideo == "" {
				return nil, "video restyling requires an attached video", errors.New("restyle_video requires an attached video — ask the user to attach one first")
			}
			model := strings.TrimSpace(call.Model)
			if model == "" {
				model = resolveDefaultVideoRestyleModel(tools.Config)
			}
			if model == "" {
				return nil, "video restyling unavailable", errors.New("no video restyle model is configured")
			}
			generated, err := tools.RestyleVideo(ctx, VideoRestyleRequest{
				Model:          model,
				Video:          attachedVideo,
				Prompt:         strings.TrimSpace(call.Content),
				Images:         tools.AttachedImages,
				NegativePrompt: strings.TrimSpace(call.NegativePrompt),
				Resolution:     strings.TrimSpace(call.Resolution),
			})
			if err != nil {
				return nil, "video restyling failed", err
			}
			if len(generated.Data) == 0 {
				return nil, "video restyling returned no video", errors.New("restyle model returned no video data")
			}
			tempPath, err := writeTempVideo(generated)
			if err != nil {
				return nil, "video restyling failed", err
			}
			output := ToolVideoResult{
				Model:       model,
				Prompt:      strings.TrimSpace(call.Content),
				Count:       1,
				Videos:      []ToolVideoFile{{TempPath: tempPath, MimeType: generated.MimeType, SourceURL: generated.SourceURL}},
				Notices:     generated.Notices,
				Diagnostics: generated.Diagnostics,
				CostMicros:  generated.CostMicros,
			}
			return output, fmt.Sprintf("restyled the attached video with %s", model), nil
		},
		Activity: func(result HarnessToolResult) HarnessToolActivity {
			activity := defaultHarnessToolActivity(result)
			if typed, ok := result.Result.(ToolVideoResult); ok {
				// The command's provider token is the routed backend — restyle
				// follows the video provider, the same seam
				// toolActivityFromResult attributes by.
				activity.Command = []string{videoGenerationProvider(config), "restyle", typed.Model}
			}
			return activity
		},
	}
}

func videoRestyleParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"content":        stringParam(`Required — the new look, as a style instruction: "hand-drawn anime style", "claymation / stop-motion", "1990s VHS camcorder footage". Describe the target style or character change, not a new scene — the attached clip's motion and timing are kept.`),
			"negativePrompt": stringParam(`Optional — describe what to keep out of the restyled clip (e.g. "text, watermark, extra limbs"). Ignored with a notice on models without a negative-prompt control.`),
			"resolution":     enumParam(`Optional — the output resolution tier, "720p" or "1080p" (omit for the model's default; ignored with a notice when the model has no tier control).`, "720p", "1080p"),
			"model":          stringParam("Optional video restyle model override."),
		},
		"required": []string{"content"},
	}
}

// imageSizeForAspectRatio derives concrete width/height from a named aspect
// ratio, using baseLong as the long-edge budget. Both edges are rounded to a
// multiple of 16 (a common constraint for diffusion image models) and floored
// at 256. An unrecognized ratio returns (0, 0) so the caller keeps the
// configured default dimensions.
func imageSizeForAspectRatio(baseLong int, ratio string) (int, int) {
	if baseLong <= 0 {
		baseLong = 1024
	}
	var wr, hr int
	switch strings.TrimSpace(ratio) {
	case "1:1":
		wr, hr = 1, 1
	case "16:9":
		wr, hr = 16, 9
	case "9:16":
		wr, hr = 9, 16
	case "4:3":
		wr, hr = 4, 3
	case "3:4":
		wr, hr = 3, 4
	case "3:2":
		wr, hr = 3, 2
	case "2:3":
		wr, hr = 2, 3
	case "21:9":
		wr, hr = 21, 9
	default:
		return 0, 0
	}
	longEdge := roundToMultipleOf16(baseLong)
	shortRatio, longRatio := wr, hr
	if shortRatio > longRatio {
		shortRatio, longRatio = longRatio, shortRatio
	}
	shortEdge := roundToMultipleOf16(baseLong * shortRatio / longRatio)
	if wr >= hr {
		return longEdge, shortEdge
	}
	return shortEdge, longEdge
}

func roundToMultipleOf16(n int) int {
	rounded := (n + 8) / 16 * 16
	if rounded < 256 {
		return 256
	}
	return rounded
}

// normalizeImageResolutionTier canonicalizes a resolution tier ("1k", "2k",
// "4k") from planner or config input, lowercased and trimmed. Anything else —
// including the legacy preset names — yields "" so callers fall back to their
// default rather than forwarding an unknown value to a provider.
func normalizeImageResolutionTier(tier string) string {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case "1k", "2k", "4k":
		return strings.ToLower(strings.TrimSpace(tier))
	}
	return ""
}

// normalizeVideoResolutionTier canonicalizes a video resolution tier ("480p",
// "720p", "1080p", "4k") from config input, lowercased and trimmed. Anything
// else yields "" so callers fall back to letting the model choose rather than
// forwarding an unknown value to a provider. Deliberately strict — the planner's
// per-call resolution param stays a free string, so a model with an exotic tier
// outside this set is still reachable per call; the Settings picker offers only
// these four.
func normalizeVideoResolutionTier(tier string) string {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case "480p", "720p", "1080p", "4k":
		return strings.ToLower(strings.TrimSpace(tier))
	}
	return ""
}

// durationParamPattern reads a call's duration value: a number with an
// optional seconds unit ("8", "8s", "7.5 s", "8 seconds") and nothing else.
var durationParamPattern = regexp.MustCompile(`(?i)^(\d+(?:\.\d+)?)\s*(?:s(?:ec(?:ond)?s?)?)?$`)

// normalizeDurationSeconds re-spells a call's duration in the bare decimal
// every resolver reads ("8s" → "8") and returns any other value trimmed but
// unchanged — "auto", "", and text no resolver can read, which keeps meeting
// the resolver's own unreadable-value notice. A planner takes the length from
// the user's wording and the user writes the unit: "8s" rode a generate_sound
// call verbatim in one recorded conversation, and every resolver parses the
// value with strconv.ParseFloat — the Runware, fal, and Replicate sound
// resolvers, the extend pair, videoDurationClamped — so the stated length
// dropped as unreadable on each, and soundLengthNotice, which parses the same
// way, stood silent beside it. (That conv shipped the wrong length only because
// its model had no duration control at all; on the default mirelo the same call
// would have fallen to the model's 10s default for an 8s ask.) The bare decimal
// is the one form every downstream reader accepts: triage's recovery already
// returns it (triageDurationSeconds) and the video enum leg reads it leniently
// (videoDurationClamped). The configured default is deliberately not routed
// through here — the Settings picker writes a video model's own enum spelling,
// which the resolver matches exactly.
func normalizeDurationSeconds(duration string) string {
	duration = strings.TrimSpace(duration)
	match := durationParamPattern.FindStringSubmatch(duration)
	if match == nil {
		return duration
	}
	return match[1]
}

// imageSizePresetLongEdge returns the long-edge pixel budget for a resolution
// tier. These are vetted values (the Settings Size dropdown lists them) so
// neither the model nor the user can request an out-of-budget generation by
// accident. An unknown tier falls back to the 1K long edge, matching
// defaultImageSizePreset.
func imageSizePresetLongEdge(preset string) int {
	switch normalizeImageResolutionTier(preset) {
	case "1k":
		return 1024
	case "2k":
		return 2048
	case "4k":
		return 4096
	default:
		return 1024
	}
}

// imageSizeForPresetAndRatio derives concrete width/height from a size preset
// (long-edge budget) and an aspect ratio, composing imageSizeForAspectRatio.
// An unknown ratio falls back to a square at the preset's long edge so a bad
// value never produces a zero-dimension request.
func imageSizeForPresetAndRatio(preset, ratio string) (int, int) {
	baseLong := imageSizePresetLongEdge(preset)
	ratio = strings.TrimSpace(ratio)
	if ratio == "" {
		ratio = defaultImageAspectRatio
	}
	width, height := imageSizeForAspectRatio(baseLong, ratio)
	if width == 0 || height == 0 {
		return baseLong, baseLong
	}
	return width, height
}

func generateVideoParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"content":        stringParam("The video prompt — describe the clip to create."),
			"model":          stringParam("Optional fal.ai video model override."),
			"negativePrompt": stringParam("Optional — describe what to keep out of the clip (e.g. \"blurry, text, watermark\")."),
			"aspectRatio":    enumParam("Optional — the output video shape, or \"auto\" to let the model decide. When the model exposes an aspect_ratio input this is sent directly; otherwise image-to-video models inherit the ratio from the source image, so the explicit ratio is only honored if that image already matches (the image is not reshaped). Omit to inherit the attached image's orientation (image-to-video), the attached clip's (extend), or the configured default (reference media and text-to-video).", "1:1", "16:9", "9:16", "4:3", "3:4", "3:2", "2:3", "21:9", "auto"),
			"duration":       stringParam("Optional — the target clip length in seconds (e.g. \"5\", \"8\"). A length the user states (\"create a 3s video\", \"make it 10 seconds long\") belongs HERE — prompt prose cannot set the clip's length, and an omitted duration falls to the configured default. Forwarded only when the model exposes a duration input; an unsupported value is dropped with a notice and the model's default is used. For an extend (an attached video) the value is the length of the *extension*, not the total output length — so \"5\" adds 5s to the source clip. Omit to use the configured default length (or the model's default when extending)."),
			"resolution":     stringParam("Optional — the output video resolution tier (e.g. \"480p\", \"720p\", \"1080p\", \"4k\"). Tiers vary by model, so an unsupported value is ignored with a notice and the model's default is used. Omit to use the configured default resolution (or let the model choose when no default is set)."),
			"fps":            stringParam("Optional — the output frame rate in frames per second (e.g. \"24\", \"30\", \"60\"). Only some video models expose an fps/frame_rate input; an unsupported value (or a model with no such input) is ignored with a notice and the model's default is used. Omit to let the model choose."),
			"generateAudio":  boolParam("Optional — set false to render a silent clip on models that would otherwise add audio. Some models generate audio by default yet expose no way to disable it; on those, a false value cannot be honored and the user is notified."),
			"useVideoAs":     enumParam("Optional — how an attached video is used. \"motion\" (the default) treats it as a source: with an image also attached, the video's motion is transferred onto the image's subject; with a video alone, the clip is extended. \"reference\" instead treats every attached image and video as references — characters, style, or scenes guiding a brand-new clip — which is the right choice whenever the user cites the attachments as examples to follow rather than the clip to continue or copy motion from.", "motion", "reference"),
			"source":         enumParam("Optional — which media drives the clip, overriding the attachment-based default routing. \"image\" animates the attached image (any attached video is not used); \"video\" operates on the attached video (attached images are not used); \"motion\" transfers the attached video's motion onto the attached image (needs both). Set this when the user's words point at one kind and the attachments say another — \"animate the image\" on a turn where the newest conversation artifact is a video, or \"extend the clip\" where it is an image: the named kind is fetched from conversation history when it is not attached. Omit to use the defaults.", "image", "video", "motion"),
			"imageRole":      enumParam("Optional — how attached images are used. Omit for the default (single image → image-to-video; two or more with useVideoAs:\"reference\" → reference media). Set \"keyframes\" to make a start→end transition from EXACTLY two attached images: the first is the opening frame, the last is the closing frame, and the model generates the video morphing between them. Use it when the user asks to transition, morph, or go from one image to another.", "keyframes"),
			"openingFrame":   enumParam("Optional, imageRole:\"keyframes\" only — which of the two images opens the transition: \"first\" (the default) or \"second\". The images resolve in a fixed order — attached files first, then @-mentioned assets — which need not match the order the user's words name the frames: when the message says \"start @img_x … end keyframe @img_y\" and img_x is the @-mention, the named start frame is the SECOND image, so pass openingFrame:\"second\". Omit when the words already match the resolution order.", "first", "second"),
		},
		"required": []string{"content"},
	}
}

func generateSpeechParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"content": stringParam("The text to speak."),
			"model":   stringParam("Optional speech model override (the configured provider's endpoint)."),
			"voice": stringParam("Optional — the voice for the speech: a value from the model's own catalog, exactly as " +
				"the catalog lists it (the voices named in the tool description; list_voices reports them otherwise). " +
				"A model without a voice selection ignores it with a note to the user."),
			"emotion": stringParam("Optional — the delivery tone when the user asks the speech to carry a mood " +
				"(\"say it sadly\", \"read it excitedly\"): an emotion the model supports, e.g. \"happy\", \"sad\", " +
				"\"angry\", \"neutral\". The selected model's own enum validates the value and a wrong one is ignored " +
				"with a note listing the valid ones; models without an emotion control ignore it entirely."),
			"speed": numberParam("Optional — the speaking rate when the user asks for faster or slower narration " +
				"(\"read it slower\", \"speed it up\"): a multiplier where 1 is normal, 0.5 is half speed, 2 is twice " +
				"as fast. Clamped to the selected model's declared range with a note; models without a speed control " +
				"ignore it entirely. (Not transform_video's playback multiplier — this shapes the synthesized voice.)"),
			"cloneVoice": boolParam("Optional — voice-cloning control. Omit to clone automatically when the user " +
				"attached an audio clip (unless the call also names a voice — a named voice is used directly); " +
				"true to require cloning from the attached clip; false to keep the regular " +
				"speech voice even when a clip is attached (e.g. the clip holds content to transcribe, not a voice to copy)."),
		},
		"required": []string{"content"},
	}
}

func generateSoundParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"content": stringParam("A description of the music or sound effect to create."),
			"model":   stringParam("Optional model override (an endpoint on the configured audio provider)."),
			"duration": stringParam("Optional — target clip length in seconds (e.g. \"10\"). " +
				"A length the user states (\"a 30-second track\") belongs HERE — prompt prose cannot set the audio's length. " +
				"Omit to use the configured default length; pass \"auto\" to let the model decide from the prompt. " +
				"Ignored by models that don't expose a duration control."),
			"negativePrompt": stringParam("Optional — describe what to keep out of the audio (e.g. \"vocals, percussion\"). " +
				"Ignored by models without a negative-prompt control."),
			"loop": boolParam("Optional — set true for a seamless, gapless loop (ambient beds, backgrounds). " +
				"Only some models support it; ignored otherwise with a note to the user."),
			"style": stringParam("Optional — the genre or mood of the music (e.g. \"jazz\", \"lo-fi\", \"orchestral\"). " +
				"Keep content as the pure lyrics or sound description and put the style here; some music models require a style."),
		},
		"required": []string{"content"},
	}
}

// extendAudioParamSchema is extend_audio's planner-facing schema. duration is
// the length of audio to ADD, mirroring generate_video's extend semantics —
// not the total output length.
func extendAudioParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"content": stringParam("How the added audio should sound — the continuation's description (ambience/sound) or musical direction (music). " +
				"When the user gave no direction beyond the length, pass \"continue in the same style\"."),
			"model": stringParam("Optional fal.ai extend model override — \"fal-ai/ace-step/audio-outpaint\" or \"sonauto/v2/extend\" for music with vocals. Omit for the configured default (suits ambience and sound effects)."),
			"duration": stringParam("Optional — the length of audio to ADD in seconds (e.g. \"20\"), not the total output length. " +
				"Omit to use the configured default extension length; pass \"auto\" to keep the model's own default " +
				"(sonauto decides on its own then)."),
			"direction": enumParam("Optional — where the generated audio is added. \"after\" (the default) appends to the clip's end; "+
				"\"before\" prepends to its start.", "after", "before"),
			"negativePrompt": stringParam("Optional — describe what to keep out of the added audio (e.g. \"vocals, percussion\"). " +
				"Ignored by models without a negative-prompt control."),
			"style": stringParam("Optional — genre/mood tags for music extensions (e.g. \"lofi, chill\", \"orchestral, epic\"). " +
				"Music extenders need them (ace-step requires tags); keep content as the description and put the genre here. " +
				"Ignored by ambience models."),
			"lyrics": stringParam("Optional — lyrics for the added portion of a song. " +
				"Omit for instrumental (music models treat empty lyrics as instrumental)."),
		},
		"required": []string{"content"},
	}
}

// ollamaToolSpecs maps the registry to Ollama's native tools array shape:
// [{ "type": "function", "function": { "name", "description", "parameters" } }].
func ollamaToolSpecs(registry HarnessToolRegistry) []map[string]any {
	specs := make([]map[string]any, 0, len(registry.definitions))
	for _, definition := range registry.definitions {
		parameters := definition.ParamSchema
		if parameters == nil {
			parameters = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		specs = append(specs, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        definition.Name,
				"description": definition.Description,
				"parameters":  parameters,
			},
		})
	}
	return specs
}

// workspaceRootPhrase describes the filesystem boundary in concrete terms.
// The tools operate on real files on the host machine, confined to a real
// directory — not an abstract or simulated "workspace". Naming the actual
// root keeps a planning model from concluding it cannot observe the machine.
func workspaceRootPhrase(fsConfig ConfigFilesystemTool) string {
	if root := strings.TrimSpace(fsConfig.Root); root != "" {
		return "the Atelier filesystem root (" + root + ")"
	}
	return "the Atelier filesystem root"
}

// runCommandDescription builds the run_command tool description from the live
// filesystem config so the model is told exactly which commands it may run.
// The command list is read from the same ConfigFilesystemTool.AllowedCommands
// that fs_tools.go enforces, so the prompt and the allowlist cannot drift.
func runCommandDescription(fsConfig ConfigFilesystemTool) string {
	base := "Use this to run an allowlisted command on this machine. Commands run for real; the working directory is confined to " + workspaceRootPhrase(fsConfig) + " and its subdirectories. Use it when the user or a skill provides a command, or when a command is the direct way to gather evidence such as searching text, listing with filters, counting, or checking status."
	allowed := make([]string, 0, len(fsConfig.AllowedCommands))
	for _, cmd := range fsConfig.AllowedCommands {
		if trimmed := strings.TrimSpace(cmd); trimmed != "" {
			allowed = append(allowed, trimmed)
		}
	}
	if len(allowed) == 0 {
		return base + " No commands are currently permitted by the allowlist."
	}
	return base + " Allowed commands (nothing else will run): " + strings.Join(allowed, ", ") + "."
}

func filesystemToolDefinitions(fsConfig ConfigFilesystemTool) []HarnessToolDefinition {
	definitions := []HarnessToolDefinition{
		{
			Name:        "list_files",
			Title:       "List files",
			Description: "Use this to inspect real files and directories under " + workspaceRootPhrase(fsConfig) + " on this machine.",
			Example:     `{"name":"list_files","path":"optional relative directory"}`,
			Risk:        HarnessToolRiskRead,
			ParamSchema: listFilesParamSchema(),
			Execute: func(_ context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
				output, err := tools.Filesystem.ListFiles(ToolFileListRequest{Path: call.Path})
				return output, fmt.Sprintf("listed %d entries", len(output.Entries)), err
			},
			Activity: func(result HarnessToolResult) HarnessToolActivity {
				activity := defaultHarnessToolActivity(result)
				if typed, ok := result.Result.(ToolFileListResult); ok {
					activity.Path = typed.Path
				}
				return activity
			},
		},
		{
			Name:        "read_file",
			Title:       "Read file",
			Description: "Use this to read a real text file from under " + workspaceRootPhrase(fsConfig) + " on this machine.",
			Example:     `{"name":"read_file","path":"relative/path.txt","maxBytes":20000}`,
			Risk:        HarnessToolRiskRead,
			ParamSchema: readFileParamSchema(),
			Validate: func(prefix string, call HarnessToolCall) []string {
				if strings.TrimSpace(call.Path) == "" {
					return []string{prefix + ".path is required for read_file"}
				}
				return nil
			},
			Execute: func(_ context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
				output, err := tools.Filesystem.ReadFile(ToolFileReadRequest{
					Path:        call.Path,
					MaxBytes:    call.MaxBytes,
					AllowBinary: call.AllowBinary,
				})
				return output, fmt.Sprintf("read %d bytes", output.Bytes), err
			},
			Activity: func(result HarnessToolResult) HarnessToolActivity {
				activity := defaultHarnessToolActivity(result)
				if typed, ok := result.Result.(ToolFileReadResult); ok {
					activity.Path = typed.Path
				}
				return activity
			},
		},
		{
			Name:        "run_command",
			Title:       "Run command",
			Description: runCommandDescription(fsConfig),
			Example:     `{"name":"run_command","command":"rg","args":["-n","Atelier","."],"cwd":"optional relative directory"}`,
			Risk:        HarnessToolRiskExec,
			ParamSchema: runCommandParamSchema(),
			NeedsPermission: func(call HarnessToolCall) bool {
				return !isReadOnlyCommandCall(call)
			},
			Validate: func(prefix string, call HarnessToolCall) []string {
				if strings.TrimSpace(call.Command) == "" {
					return []string{prefix + ".command is required for run_command"}
				}
				return nil
			},
			Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
				output, err := tools.Filesystem.RunCommand(ctx, ToolCommandRequest{
					Command:   call.Command,
					Args:      call.Args,
					Cwd:       call.Cwd,
					Env:       call.Env,
					TimeoutMS: call.TimeoutMS,
				})
				return output, commandResultSummary(output), err
			},
			Permission: func(call HarnessToolCall) ToolPermissionRequestEvent {
				command := append([]string{call.Command}, call.Args...)
				summary := formatCommandSummary(command)
				if summary == "" {
					summary = "Run command"
				}
				return ToolPermissionRequestEvent{
					Command: command,
					Cwd:     call.Cwd,
					Summary: summary,
				}
			},
			Activity: func(result HarnessToolResult) HarnessToolActivity {
				activity := defaultHarnessToolActivity(result)
				if typed, ok := result.Result.(ToolCommandResult); ok {
					activity.Command = typed.Command
					activity.Path = typed.Cwd
					activity.ExitCode = typed.ExitCode
					activity.StdoutPreview = previewToolContent(typed.Stdout)
					activity.StderrPreview = previewToolContent(typed.Stderr)
					activity.DurationMS = typed.DurationMS
				}
				return activity
			},
		},
		{
			Name:        "write_file",
			Title:       "Write file",
			Description: "Use this only when the user clearly asks to create or modify a real file under " + workspaceRootPhrase(fsConfig) + " on this machine.",
			Example:     `{"name":"write_file","path":"relative/path.txt","content":"text","overwrite":false,"append":false}`,
			Risk:        HarnessToolRiskWrite,
			ParamSchema: writeFileParamSchema(),
			Validate: func(prefix string, call HarnessToolCall) []string {
				var errors []string
				if strings.TrimSpace(call.Path) == "" {
					errors = append(errors, prefix+".path is required for write_file")
				}
				if call.Content == "" {
					errors = append(errors, prefix+".content is required for write_file")
				}
				return errors
			},
			Execute: func(_ context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
				output, err := tools.Filesystem.WriteFile(ToolFileWriteRequest{
					Path:      call.Path,
					Content:   call.Content,
					Append:    call.Append,
					Overwrite: call.Overwrite,
				})
				return output, fmt.Sprintf("wrote %d bytes", output.Bytes), err
			},
			Permission: func(call HarnessToolCall) ToolPermissionRequestEvent {
				summary := "Write file"
				if strings.TrimSpace(call.Path) != "" {
					summary = "Write " + call.Path
				}
				return ToolPermissionRequestEvent{
					Path:           call.Path,
					ContentPreview: previewToolContent(call.Content),
					Summary:        summary,
				}
			},
			Activity: func(result HarnessToolResult) HarnessToolActivity {
				activity := defaultHarnessToolActivity(result)
				if typed, ok := result.Result.(ToolFileWriteResult); ok {
					activity.Path = typed.Path
				}
				return activity
			},
		},
	}
	return definitions
}

func (r HarnessToolRegistry) Get(name string) (HarnessToolDefinition, bool) {
	definition, ok := r.byName[strings.TrimSpace(name)]
	return definition, ok
}

func (r HarnessToolRegistry) Names() []string {
	names := make([]string, 0, len(r.definitions))
	for _, definition := range r.definitions {
		names = append(names, definition.Name)
	}
	return names
}

func (r HarnessToolRegistry) NamesCSV() string {
	return strings.Join(r.Names(), ", ")
}

func (r HarnessToolRegistry) PromptCatalog() string {
	lines := make([]string, 0, len(r.definitions))
	for _, definition := range r.definitions {
		line := "- " + definition.Example
		if strings.TrimSpace(definition.Description) != "" {
			line += " - " + definition.Description
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

// videoAudioCapabilityMarker is the phrase videoGenerationDescription appends
// when the configured video model can produce audio. VideoAudioCapable probes
// for it rather than re-reading config so the registry stays the single source
// of truth for capability — the description and this predicate derive from the
// same flag set at build time and cannot drift.
const videoAudioCapabilityMarker = "can also generate synchronized audio"

// VideoAudioCapable reports whether the generate_video tool's description
// advertises native audio capability. It returns false when generate_video is
// not in the registry. Used by triage to bias narration requests toward a
// single generate_video call instead of a generate_speech + lip_sync chain.
func (r HarnessToolRegistry) VideoAudioCapable() bool {
	def, ok := r.Get("generate_video")
	if !ok {
		return false
	}
	return strings.Contains(def.Description, videoAudioCapabilityMarker)
}

// speechLocalProviderMarker is embedded in generate_speech's description when
// the tool routes to the local Ollama speech provider — sniffed back by
// SpeechServedLocally, the videoAudioCapabilityMarker pattern.
const speechLocalProviderMarker = "local Ollama speech model"

// SpeechServedLocally reports whether the registry's generate_speech routes to
// the local Ollama speech provider. The registry carries no config, so this
// reads the description's provider marker — the VideoAudioCapable pattern;
// the triage airplane paragraph uses it to keep generate_speech out of the
// cloud-only absent list.
func (r HarnessToolRegistry) SpeechServedLocally() bool {
	def, ok := r.Get("generate_speech")
	if !ok {
		return false
	}
	return strings.Contains(def.Description, speechLocalProviderMarker)
}

func (definition HarnessToolDefinition) RequiresPermission() bool {
	return definition.Risk == HarnessToolRiskWrite || definition.Risk == HarnessToolRiskExec
}

func (definition HarnessToolDefinition) RequiresPermissionFor(call HarnessToolCall) bool {
	if definition.NeedsPermission != nil {
		return definition.NeedsPermission(call)
	}
	return definition.RequiresPermission()
}

func defaultHarnessToolActivity(result HarnessToolResult) HarnessToolActivity {
	activity := HarnessToolActivity{
		Name:   result.Name,
		Status: result.Status,
		Error:  result.Error,
	}
	// Media tools report the resolved generation model and output count so
	// telemetry can show per-model media consumption: video/audio/image models
	// never carry tokens, so the usage ledger needs these fields instead of
	// prompt/completion counts. Centralized in the shared base because every
	// media tool's activity builder starts here; Command stays per-tool since
	// its verb differs (generate/lipsync/upscale). A failed call has no result
	// payload, so its media fields stay empty and it drops out of usage folds.
	switch typed := result.Result.(type) {
	case ToolVideoResult:
		activity.Model = typed.Model
		activity.MediaKind = "video"
		activity.MediaCount = typed.Count
		activity.CostMicros = typed.CostMicros
	case ToolAudioResult:
		activity.Model = typed.Model
		activity.MediaKind = "audio"
		activity.MediaCount = typed.Count
		activity.CostMicros = typed.CostMicros
	case ToolImageResult:
		activity.Model = typed.Model
		activity.MediaKind = "image"
		activity.MediaCount = typed.Count
		activity.CostMicros = typed.CostMicros
	case ToolTranscribeResult:
		// Transcription consumes fal credits without generating media: Model
		// and CostMicros ride the ledger, MediaKind stays empty so the count
		// folds (which describe produced media) skip it — the usage fold
		// admits cost-carrying activities without counts so its rows still
		// reconcile with the turn's money total.
		activity.Model = typed.Model
		activity.CostMicros = typed.CostMicros
	}
	return activity
}

func formatCommandSummary(command []string) string {
	parts := make([]string, 0, len(command))
	for _, arg := range command {
		if strings.TrimSpace(arg) == "" {
			continue
		}
		parts = append(parts, strconv.Quote(arg))
	}
	return strings.Join(parts, " ")
}

func commandResultSummary(result ToolCommandResult) string {
	return fmt.Sprintf("command exited with code %d", result.ExitCode)
}

func isReadOnlyCommandCall(call HarnessToolCall) bool {
	if len(reqEnvWithoutBlanks(call.Env)) > 0 {
		return false
	}
	name := normalizedCommandName(call.Command)
	// The read-only set is the default allowlist — every command it ships is
	// inherently read-only. Reading from one source prevents the two lists from
	// drifting: a command allowed by default that isn't recognized here would
	// needlessly prompt for permission. Commands a user adds to their own
	// configured allowlist are not read-only by default (this can't know that).
	if !isDefaultReadOnlyCommand(name) {
		return false
	}
	for _, arg := range call.Args {
		if commandFlagDenied(name, commandFlagName(strings.TrimSpace(arg))) {
			return false
		}
	}
	return true
}

// isDefaultReadOnlyCommand reports whether name is one of the commands the
// default allowlist ships with. It is the single source of truth for which
// commands skip permission gating, so that list and the read-only check
// cannot drift apart.
func isDefaultReadOnlyCommand(name string) bool {
	for _, allowed := range defaultFilesystemToolAllowedCommands() {
		if normalizedCommandName(allowed) == name {
			return true
		}
	}
	return false
}
