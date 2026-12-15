package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	falQueueBaseURL      = "https://queue.fal.run"
	falPlatformBaseURL   = "https://api.fal.ai"
	falOpenAPIBaseURL    = "https://fal.ai"
	defaultFalImageModel = "fal-ai/flux/schnell"
	// defaultFalImageEditModel is the image-to-image endpoint used to transform an
	// attached source image — the image-to-image sibling of defaultFalImageModel.
	defaultFalImageEditModel = "fal-ai/flux/dev/image-to-image"
	defaultFalVideoModel     = "fal-ai/kling-video/v2/master/text-to-video"
	// defaultFalVideoImageModel is the image-to-video endpoint used to animate an
	// attached image — the image-to-video sibling of defaultFalVideoModel.
	defaultFalVideoImageModel = "fal-ai/kling-video/v2/master/image-to-video"
	// defaultFalVideoExtendModel is the video-extend endpoint used to continue an
	// attached clip (Google Veo via fal). Veo extend chains a clip up to ~30s.
	defaultFalVideoExtendModel = "fal-ai/veo3.1/extend-video"
	// defaultFalVideoMotionModel is the motion-control endpoint used when the
	// user attaches both an image and a video — Kling applies the video's motion
	// to the image's subject. Its input requires image_url + video_url +
	// character_orientation (resolved to "video": output orientation follows the
	// motion video — better for complex motions and the longer 30s limit), all
	// mapped by resolveVideoBody.
	defaultFalVideoMotionModel = "fal-ai/kling-video/v2.6/pro/motion-control"
	// defaultFalVideoKeyframeModel is the start→end keyframe endpoint used when
	// the planner requests a transition (imageRole:"keyframes") — Seedance
	// image-to-video, whose schema declares end_image_url: "the generated video
	// will transition from the starting image to this ending image." The first
	// attached image is the opening frame (image_url), the last the closing
	// frame (end_image_url), both mapped by resolveVideoBody. A pinned slot
	// model that declares no frame fields refuses the keyframe request before
	// any money moves (resolveVideoBody's errFalKeyframesUnsupported), and the
	// tool layer retargets the transition onto the frame-capable image-to-video
	// slot under a notice — this default is the fallback's fallback.
	defaultFalVideoKeyframeModel = "fal-ai/bytedance/seedance-2.0/image-to-video"
	// defaultFalVideoUpscaleModel is the video upscaler endpoint used when none
	// is configured — the video sibling of defaultFalUpscaleModel: a simple,
	// cheap RealESRGAN-based upscaler that runs per frame and takes video_url +
	// scale. Other endpoints name the factor scale_factor (crystal) or
	// upscale_factor (topaz); resolveVideoUpscaleBody maps canonical scale onto
	// whichever the configured endpoint declares.
	defaultFalVideoUpscaleModel = "fal-ai/video-upscaler"
	// defaultFalVideoReframeModel is the generative video-reframe endpoint used
	// when none is configured — MiniMax H3-Max Reframe converts an attached
	// clip to a new aspect ratio by contain-fitting it onto the target canvas
	// and outpainting the rest, timeline and audio preserved (required
	// video_url + aspect_ratio enum [16:9 9:16 1:1 4:3 3:4 21:9 9:21], an
	// optional resolution tier [480p 768p 1080p, default 768p], and an optional
	// guidance prompt — unauthored, the endpoint captions the source itself;
	// clips 0.25–300 seconds, billed per second of the input clip).
	// Alternatives the picker surfaces: LTX-2.3 Reframe (five ratios, 720p/1080p)
	// and Luma Ray 2 / Ray 3.2 reframe (a required prompt);
	// resolveVideoReframeBody maps the canonical ratio/resolution onto whichever
	// endpoint is configured.
	defaultFalVideoReframeModel = "minimax/h3-max/reframe-video"
	// defaultFalVideoRestyleModel is the video-restyle endpoint used when none is
	// configured — Kling o3 video-to-video edit re-renders an attached clip
	// under a prompt while keeping its motion: anime, claymation, a different
	// look or characters (video_url + prompt required, inputs 3–15s / ≤200MB,
	// optional reference images for appearance, original audio kept by default).
	// Alternatives the picker surfaces: the o3 standard/4k tiers, Wan 2.7
	// edit-video (2–10s inputs, a resolution tier and match-input duration), and
	// the LTX-2.3-22B video-to-video family; resolveVideoRestyleBody maps the
	// canonical prompt/resolution/references onto whichever endpoint is
	// configured.
	defaultFalVideoRestyleModel = "fal-ai/kling-video/o3/pro/video-to-video/edit"
	// defaultFalVideoCharacterModel is the character-replacement endpoint the
	// replace_character tool uses when none is configured — MiniMax H3 Max
	// Recast swaps the main people in an attached clip for the people in
	// reference photos (one photo per person, mapped left to right, up to
	// four) while keeping the clip's scene, camera, motion, shot timing, and
	// soundtrack (video_url + reference_image_urls required, 5–30s sources with
	// no shot over 15s). Alternatives the picker surfaces: the Kling o1/o3
	// video-to-video edit endpoints (a prompt plus character "elements" — a
	// frontal image with up to three extra angles each, the character-sheet
	// shape) and Wan 2.2 Animate Replace (one reference image, no prompt);
	// resolveCharacterReplaceBody maps the canonical characters onto whichever
	// endpoint is configured.
	defaultFalVideoCharacterModel = "minimax/h3-max/recast"
	// defaultFalAudioModel is the text-to-speech endpoint used by the
	// generate_speech tool when none is configured.
	defaultFalAudioModel = "fal-ai/elevenlabs/tts/multilingual-v2"
	// defaultFalAudioCloneModel is the voice-cloning endpoint used by
	// generate_speech when the user attached a reference clip — the
	// cloning sibling of defaultFalAudioModel, selected by attachment the way
	// lipsync picks its image/video endpoints. MiniMax voice-clone (the
	// voice-design default's cloning sibling) registers the reference sample
	// from audio_url and returns a TTS preview of the cloned voice speaking
	// the prompt, both mapped by resolveAudioBody.
	defaultFalAudioCloneModel = "fal-ai/minimax/voice-clone"
	// defaultFalSoundEffectsModel is the text-to-audio endpoint used by the
	// generate_sound tool when none is configured — fal's text-to-audio category
	// covers both sound effects and music, and this endpoint takes prompt,
	// duration_seconds, and loop.
	defaultFalSoundEffectsModel = "fal-ai/elevenlabs/sound-effects/v2"
	// defaultFalSoundEffectsVideoModel is the video-to-sound-effects endpoint
	// used by the add_sound_effects tool when none is configured — Mirelo SFX
	// 2.0 watches an attached clip and generates a synchronized soundtrack for
	// it, returning the video with the sound mixed in (video_url required;
	// text_prompt, negative_prompt, preserve_speech optional; duration 1–600s
	// clamped to the video; num_samples billed per sample, so the resolver pins
	// one). Alternatives the picker surfaces: the video-to-audio twin
	// (mirelo-ai/sfx2.0/video-to-audio delivers the soundtrack as a standalone
	// audio clip instead), MMAudio V2 (fal-ai/mmaudio-v2, ~30s inputs, required
	// prompt), and CassetteAI's video-sound-effects generator;
	// resolveSFXBody maps the canonical prompt/source/duration onto whichever
	// endpoint is configured.
	defaultFalSoundEffectsVideoModel = "mirelo-ai/sfx2.0/video-to-video"
	// defaultFalVoiceDesignModel is the voice-design endpoint used by the
	// generate_voice tool when none is configured — MiniMax Voice Design turns a
	// written voice description ("a sweet, natural voice of an 8-year-old …")
	// into a preview clip of that voice plus a reusable custom_voice_id. Its
	// required inputs are prompt (the description, ≤2000 chars) and preview_text
	// (the line the preview speaks, ≤500 chars — fal bills the design per
	// "cloned voices", one per call, not per preview character); the voice
	// id feeds generate_speech on a MiniMax speech endpoint as its voice input.
	defaultFalVoiceDesignModel = "fal-ai/minimax/voice-design"
	// defaultFalVoiceChangerModel is the voice-changer endpoint used by the
	// change_voice tool when none is configured — ElevenLabs speech-to-speech
	// keeps an attached recording's delivery, pacing, and emotion and re-voices
	// it as a named catalog voice. Required: audio_url. Optional: voice (a
	// plain string naming a premade voice, default "Rachel" — the schema's
	// examples list the catalog, which is why SchemaProperty keeps Examples),
	// model_id, four tuning dials, remove_background_noise, seed, and
	// output_format (mp3_44100_128 by default); fal bills it per WHOLE
	// minute (falBillsWholeMinutes). There is no prompt input: the target is
	// a voice NAME, never a description.
	// Pinned in testdata/fal-schemas/elevenlabs-voice-changer.json
	// (captured 2026-11-24) and mapped by resolveVoiceChangeBody.
	defaultFalVoiceChangerModel = "fal-ai/elevenlabs/voice-changer"
	// defaultFalDialogueModel is the multi-speaker dialogue endpoint the
	// generate_dialogue tool uses when none is configured — ElevenLabs
	// text-to-dialogue takes an ordered list of {voice, text} turns and renders
	// the whole conversation in one generation (turn-taking, reactions, and
	// pauses included), billed per 1,000 characters of spoken text. It is the
	// turn-list shape: mureka/api/generate/podcast declares the same one under
	// `conversations`, so resolveFalDialogueBody finds both by schema.
	// Pinned in testdata/fal-schemas/elevenlabs-text-to-dialogue-eleven-v3.json
	// (captured 2026-12-15).
	defaultFalDialogueModel = "fal-ai/elevenlabs/text-to-dialogue/eleven-v3"
	// defaultFalAudioExtendModel is the audio-extend endpoint used by the
	// extend_audio tool when none is configured — stable-audio-25/inpaint
	// appends or prepends generated audio while preserving the unmasked original
	// exactly (mask_start/mask_end/seconds_total, capped at 190s total). The
	// music-oriented siblings (fal-ai/ace-step/audio-outpaint, sonauto/v2/extend)
	// and stable-audio-3's audio-outpainting packagings are selected per-call
	// via the model override or in Settings; all are mapped by
	// resolveAudioExtendBody, each by a flavor rule naming its exact endpoint.
	defaultFalAudioExtendModel = "fal-ai/stable-audio-25/inpaint"
	// defaultFalInpaintModel is the image editor's mask-inpainting endpoint
	// when none is configured — FLUX.1 Fill [pro] (verified 2026-10 against
	// fal's registry-backed OpenAPI route: the schema lives at
	// fal-ai/flux-pro/v1/fill; the once-advertised "fill-masking" id is NOT
	// registered). Required prompt + image_url + mask_url; there is no
	// image_size input — the output generally follows the source's shape,
	// and fal documents that fill operates
	// through mask-based editing, "preserves everything outside the mask
	// untouched". White mask regions are the fill area (fal's mask-painter
	// convention), matching Atelier's canonical polarity. The image-edit
	// sibling of defaultFalImageEditModel; resolveInpaintBody maps the
	// canonical source/mask/prompt onto it.
	defaultFalInpaintModel = "fal-ai/flux-pro/v1/fill"
	// defaultFalTranscribeModel is the speech-to-text endpoint used when none is
	// configured — fal's optimized Whisper v3 edition. Accepts audio_url as a
	// hosted URL or an inline data URI, so no fal storage upload is needed.
	defaultFalTranscribeModel = "fal-ai/wizper"
	// defaultFalUpscaleModel is the image upscaler endpoint used when none is
	// configured on the fal path — a simple, cheap ESRGAN-based upscaler that
	// takes image_url + scale. fal serves every image provider but replicate,
	// whose upscale follows imageGenerationProvider (Ollama has no upscaler).
	defaultFalUpscaleModel = "fal-ai/esrgan"
	// defaultFalLipsyncImageModel is the audio-to-video lip sync endpoint used
	// when the user attaches an audio clip plus an image — drives a face into a
	// talking-head video. sync-lipsync v3 image-to-video is the endpoint that
	// actually accepts an image_url face source (required: image_url, audio_url).
	// Do NOT use kling-video/lipsync/audio-to-video here: despite its name it is a
	// video-to-video endpoint (required: video_url, audio_url) with no image
	// input — selecting it for an audio+image turn drops the image and 422s.
	defaultFalLipsyncImageModel = "fal-ai/sync-lipsync/v3/image-to-video"
	// defaultFalLipsyncVideoModel is the video-to-video lip sync endpoint used
	// when the user attaches an audio clip plus a video — re-lip-syncs an
	// existing clip. Kling's lipsync/audio-to-video is exactly that contract
	// (required: video_url, audio_url); despite its name it is a video-face
	// endpoint, never the image-face slot above.
	defaultFalLipsyncVideoModel = "fal-ai/kling-video/lipsync/audio-to-video"
	// defaultFalVideoDuration / defaultFalVideoAspectRatio are fal's enum
	// defaults for text-to-video; kept here so config defaults and the client
	// agree on a single source of truth.
	defaultFalVideoDuration    = "5"
	defaultFalVideoAspectRatio = "16:9"
	// defaultFalAudioExtendSeconds is the built-in fallback the mapped extend
	// flavors apply when no length reaches them — the inpaint/outpaint resolvers
	// read it (ace-step's own extend_after_duration default is also 30), and the
	// Default Extension Length setting's "auto" keeps it as each model's own
	// behavior.
	defaultFalAudioExtendSeconds = 30.0
	// defaultFalSoundDuration is the generate_sound duration setting's default:
	// "auto" sends no duration and the model picks the clip length from the
	// prompt (elevenlabs' documented null behavior), so the setting changes
	// nothing until the user opts into a fixed length.
	defaultFalSoundDuration = "auto"
	// defaultFalAudioExtendDuration is the Default Extension Length setting's
	// default: "auto" sends no length, so each extend model keeps its own
	// behavior (the mapped flavors' defaultFalAudioExtendSeconds; sonauto
	// decides from the audio) — the pre-setting behavior.
	defaultFalAudioExtendDuration = "auto"
	// falPollInterval is the delay between queue status checks.
	falPollInterval = 1500 * time.Millisecond
	// falVideoMaxBytes caps a downloaded video. Generated clips are typically a
	// few MB; this bounds a runaway response without truncating a real result.
	falVideoMaxBytes = 256 * 1024 * 1024
	// falAudioMaxBytes caps a downloaded audio clip.
	falAudioMaxBytes = 128 * 1024 * 1024
	// falInlineMediaMaxBytes is the size above which embedded media (base64 data
	// URIs) is uploaded to fal's CDN storage before submission. fal's queue
	// endpoint rejects request bodies it considers too large (a multi-MB video
	// sent inline as base64 returns 422 "Request is too large"), so media above
	// this threshold is uploaded once and the hosted URL is passed instead. 1 MB
	// is comfortably under fal's limit while covering typical images and short
	// audio clips inline; larger video/audio goes through storage.
	falInlineMediaMaxBytes = 1024 * 1024
	// falStorageTokenURL is fal's CDN token endpoint. A POST with the fal API key
	// returns a short-lived bearer token + the CDN base URL for file uploads.
	falStorageTokenURL = "https://rest.fal.ai/storage/auth/token?storage_type=fal-cdn-v3"
)

// FalClient talks to fal.ai's asynchronous queue API for image generation.
// It is deliberately not a ChatProvider — chat runs on the ProviderRegistry;
// media generation has two cloud clients now (this one and ReplicateClient in
// replicate_client.go, routed by imageGenerationProvider/
// videoGenerationProvider), and neither participates in chat. The client
// mirrors the OpenRouter client shape (value type, injected HTTP client, key
// read from the OS keyring at construction time).
type FalClient struct {
	httpClient *http.Client
	apiKey     string
	// cdnToken caches a fal CDN upload token until its expiry, so repeated media
	// uploads in one turn (e.g. lip sync sends both audio and video) reuse one
	// token rather than re-authenticating per file. fal tokens last ~30 days, so
	// the cache is conservative; on any auth failure the caller re-fetches.
	cdnToken   string
	cdnBaseURL string
	// jobSink, when set, receives the queue handle of every submitted job —
	// the hook runMediaGeneration uses to diagnose and stop a job that
	// outlives the local timeout (media_timeout.go). Callers set it to a
	// *mediaJob they own, right after constructing the client.
	jobSink      *mediaJob
	cdnTokenType string
}

func newFalClient(httpClient *http.Client, apiKey string) FalClient {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return FalClient{httpClient: httpClient, apiKey: strings.TrimSpace(apiKey)}
}

// fetchOpenAPISchema returns the raw OpenAPI JSON describing a fal endpoint's
// input schema. This is a public endpoint; no Authorization is required.
func (client FalClient) fetchOpenAPISchema(ctx context.Context, model string) ([]byte, error) {
	path := "/api/openapi/queue/openapi.json?endpoint_id=" + url.QueryEscape(strings.TrimSpace(model))
	resp, err := client.do(ctx, falOpenAPIBaseURL, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}

// falImage is a single image entry in a fal result payload.
type falImage struct {
	URL    string `json:"url"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
}

// falSubmitResponse is returned by POST {base}/{model}.
type falSubmitResponse struct {
	RequestID   string `json:"request_id"`
	StatusURL   string `json:"status_url"`
	ResponseURL string `json:"response_url"`
	CancelURL   string `json:"cancel_url"`
}

// falStatusResponse is returned by GET {base}/{model}/requests/{id}/status.
type falStatusResponse struct {
	Status string `json:"status"` // IN_QUEUE | IN_PROGRESS | COMPLETED | FAILED
	Error  string `json:"error,omitempty"`
	Logs   []struct {
		Message string `json:"message"`
		Level   string `json:"level,omitempty"`
	} `json:"logs,omitempty"`
}

// falResultResponse is returned by GET {base}/{model}/requests/{id}.
type falResultResponse struct {
	Data      json.RawMessage `json:"data,omitempty"`
	Images    []falImage      `json:"images,omitempty"`
	Video     *falVideoFile   `json:"video,omitempty"`
	Audio     falAudioField   `json:"audio,omitempty"`
	AudioFile *falVideoFile   `json:"audio_file,omitempty"`
	Error     string          `json:"error,omitempty"`
}

// falAudioField tolerates the two shapes fal endpoints use for the "audio"
// result: a single File object (most endpoints) or an array of Files
// (sonauto/v2/extend returns a list — its num_songs input can yield several;
// the first entry is the clip). Without this, json.Unmarshal rejects the
// array shape before GenerateAudio's firstFalAudioURL fallback can run.
type falAudioField struct {
	File *falVideoFile
}

func (field *falAudioField) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '[' {
		var files []falVideoFile
		if err := json.Unmarshal(trimmed, &files); err != nil {
			return err
		}
		if len(files) > 0 {
			first := files[0]
			field.File = &first
		}
		return nil
	}
	var file falVideoFile
	if err := json.Unmarshal(trimmed, &file); err != nil {
		return err
	}
	field.File = &file
	return nil
}

// falVideoFile is a fal "File" result object (url + metadata). It backs the
// video and audio result fields, which share the same shape.
type falVideoFile struct {
	URL         string `json:"url"`
	ContentType string `json:"content_type,omitempty"`
	FileName    string `json:"file_name,omitempty"`
	FileSize    int64  `json:"file_size,omitempty"`
}

// falVideoField tolerates the two shapes fal video-soundtrack endpoints use
// for the "video" result: a single File object (mmaudio-v2) or an array of
// Files (mirelo sfx2.0 video-to-video returns one per sample; the first entry
// is the clip). Mirrors falAudioField — without it json.Unmarshal rejects the
// array shape before the SFX result walk can pick a URL.
type falVideoField struct {
	File *falVideoFile
}

func (field *falVideoField) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '[' {
		var files []falVideoFile
		if err := json.Unmarshal(trimmed, &files); err != nil {
			return err
		}
		if len(files) > 0 {
			first := files[0]
			field.File = &first
		}
		return nil
	}
	var file falVideoFile
	if err := json.Unmarshal(trimmed, &file); err != nil {
		return err
	}
	field.File = &file
	return nil
}

// GeneratedAudio is a downloaded text-to-audio result. Data holds the raw audio
// bytes so the caller can write them to disk as a file-path artifact.
type GeneratedAudio struct {
	Data      []byte
	MimeType  string
	SourceURL string
	// VoiceID is the reusable custom voice id a voice-design endpoint reports
	// for its generated voice (MiniMax Voice Design's custom_voice_id). Empty
	// for plain speech/music/sound generation, which produces no voice.
	VoiceID string
	// CostMicros estimates the generation's USD-millionth cost, stamped by the
	// tool gateway after a successful call (fal_pricing.go). Not part of fal's
	// response — the transport itself never sets it.
	CostMicros int64
	// Notices holds deterministic, user-facing caveats produced while resolving
	// the request against the model's schema (e.g. a requested loop the model
	// cannot honor). Surfaced verbatim in the chat reply.
	Notices []string
}

// GeneratedTranscript is a speech-to-text result: the transcribed text of an
// audio clip. Unlike GeneratedAudio there are no bytes to download — wizper
// returns the transcript inline in the result payload's "text" field.
type GeneratedTranscript struct {
	Text string
	// Timestamps names the granularity of TimestampedText — "segments" or
	// "words" — empty when only plain text was produced.
	Timestamps string
	// TimestampedText is the timestamped rendering, one chunk per line
	// ("[HH:MM:SS.mmm --> HH:MM:SS.mmm] text"). Present only when the caller
	// requested timestamps and the backend produced them.
	TimestampedText string
	// Chunks carries the structured timestamped units behind TimestampedText.
	// The tool layer re-renders them as a WebVTT artifact (the full transcript
	// rides as a file, not model context) and derives the capped evidence
	// preview — evidence never needs more than the preview.
	Chunks []transcriptChunk `json:"-"`
	// CostMicros estimates the transcription's USD-millionth cost, stamped by
	// the tool gateway on the fal path only (fal_pricing.go); the local
	// whisper runner never sets it.
	CostMicros int64
	// Notices holds deterministic, user-facing caveats (e.g. an auto-detected
	// language, or a word-level request served at segment level). Surfaced
	// verbatim in the chat reply.
	Notices []string
}

// TranscribeAudioRequest is the canonical transcription request, shared by the
// fal and local-whisper backends so the tool layer cannot drift between them.
// Audio is a hosted URL or inline data URI for fal, a data URL for the local
// runner. Task is "transcribe" (default) or "translate"; Language is an
// optional two-letter hint. Timestamps is "" (plain text), "segments", or
// "words" — the backends degrade word-level to segments with a notice when
// the model cannot serve it.
type TranscribeAudioRequest struct {
	Model      string
	Audio      string
	Task       string
	Language   string
	Timestamps string
}

// transcriptChunk is one timestamped unit — a word or a segment — normalized
// across every backend that produces timestamps (fal's chunks, whisper.cpp's
// VTT cues, openai-whisper's json). End is nil for an open range.
type transcriptChunk struct {
	Start float64
	End   *float64
	Text  string
}

// falTranscribeModelSupportsWordChunks reports whether a fal speech-to-text
// endpoint can return word-level chunks. fal-ai/whisper exposes chunk_level
// "word"; wizper's schema pins chunk_level to the const "segment" (verified
// against the live OpenAPI documents). Unknown models are treated as
// segment-only — the safe degradation, with a notice rather than a 422.
func falTranscribeModelSupportsWordChunks(model string) bool {
	return strings.Contains(strings.ToLower(model), "whisper")
}

// formatTranscriptSeconds renders a chunk boundary as HH:MM:SS.mmm — the same
// shape whisper.cpp's VTT cues use, so local and fal transcripts read alike.
func formatTranscriptSeconds(seconds float64) string {
	if seconds < 0 || math.IsNaN(seconds) {
		seconds = 0
	}
	total := int64(seconds)
	millis := int64(math.Round((seconds - float64(total)) * 1000))
	if millis >= 1000 {
		total++
		millis = 0
	}
	return fmt.Sprintf("%02d:%02d:%02d.%03d", total/3600, total%3600/60, total%60, millis)
}

// renderTimestampedChunks lays chunks out one per line, e.g.
// "[00:00:01.520 --> 00:00:02.100] Atelier". An open-ended chunk (nil end)
// renders with its start only; empty-text chunks are dropped.
func renderTimestampedChunks(chunks []transcriptChunk) string {
	lines := make([]string, 0, len(chunks))
	for _, chunk := range chunks {
		text := strings.TrimSpace(chunk.Text)
		if text == "" {
			continue
		}
		if chunk.End != nil {
			lines = append(lines, fmt.Sprintf("[%s --> %s] %s", formatTranscriptSeconds(chunk.Start), formatTranscriptSeconds(*chunk.End), text))
			continue
		}
		lines = append(lines, fmt.Sprintf("[%s] %s", formatTranscriptSeconds(chunk.Start), text))
	}
	return strings.Join(lines, "\n")
}

// renderTranscriptVTT renders chunks as a WebVTT document — the artifact form
// of a timestamped transcript: subtitle players load it directly, and it is
// provider-neutral (fal chunks, whisper.cpp VTT, openai-whisper json all
// normalize to the same chunks). An open-ended chunk (nil end) closes at its
// start, since a VTT cue needs both timestamps; empty-text chunks are dropped
// like in renderTimestampedChunks.
func renderTranscriptVTT(chunks []transcriptChunk) string {
	var builder strings.Builder
	builder.WriteString("WEBVTT\n\n")
	for _, chunk := range chunks {
		text := strings.TrimSpace(chunk.Text)
		if text == "" {
			continue
		}
		end := chunk.Start
		if chunk.End != nil && *chunk.End >= chunk.Start {
			end = *chunk.End
		}
		fmt.Fprintf(&builder, "%s --> %s\n%s\n\n", formatTranscriptSeconds(chunk.Start), formatTranscriptSeconds(end), text)
	}
	return strings.TrimSpace(builder.String())
}

// maxIdenticalTranscriptCues bounds how many consecutive identical cue texts a
// legitimate transcript may carry. Real repetition exists (a song's refrain),
// but a decoder hallucination loop dwarfs it — one recorded conversation's VTT
// carried the same line 471 times across half an hour of near-silent audio,
// each VAD blip decoded independently into the model's silence prior.
const maxIdenticalTranscriptCues = 10

// collapseTranscriptLoops tames the speech-to-text decoders' repetition
// failure: on non-speech audio the model emits one confident phrase over and
// over, and whisper.cpp's VAD time-mapping then smears those cues across the
// gated stretches (the conv above's 77% cue coverage from 29% decoded audio).
// Segment-level cue runs longer than maxIdenticalTranscriptCues collapse to
// the first occurrence, and the plain text follows (rebuilt from the surviving
// chunks, since a backend's top-level text still carries the loop). A
// timestamp-less transcript collapses repeated identical LINES under the same
// bound — whisper's plain .txt writes one segment per line, so its loops look
// identical there (that conversation's first transcript carried the same 471).
// Word-level chunks are never touched: consecutive identical words are ordinary
// speech, not a loop. The returned transcript carries a notice when anything
// was dropped, so the reply states the collapse.
func collapseTranscriptLoops(transcript GeneratedTranscript) GeneratedTranscript {
	if transcript.Timestamps == "segments" && len(transcript.Chunks) > 0 {
		filtered, dropped := collapseTranscriptCueLoops(transcript.Chunks, maxIdenticalTranscriptCues)
		if dropped == 0 {
			return transcript
		}
		transcript.Chunks = filtered
		if rendered := renderTimestampedChunks(filtered); rendered != "" {
			transcript.TimestampedText = rendered
		}
		if joined := joinTranscriptChunkText(filtered); joined != "" {
			transcript.Text = joined
		}
		transcript.Notices = append(transcript.Notices, fmt.Sprintf("The transcription repeated the same line %d consecutive times — a decoder loop over non-speech audio; the repetition was collapsed to the first occurrence.", dropped))
		return transcript
	}
	text, dropped := collapseTranscriptLineLoops(transcript.Text, maxIdenticalTranscriptCues)
	if dropped == 0 {
		return transcript
	}
	transcript.Text = text
	transcript.Notices = append(transcript.Notices, fmt.Sprintf("The transcription repeated the same line %d consecutive times — a decoder loop over non-speech audio; the repetition was collapsed to the first occurrence.", dropped))
	return transcript
}

// collapseTranscriptCueLoops drops every cue beyond the first of a consecutive
// identical-text run longer than maxRun (trimmed texts must match exactly) and
// returns the surviving chunks plus how many cues were dropped.
func collapseTranscriptCueLoops(chunks []transcriptChunk, maxRun int) ([]transcriptChunk, int) {
	filtered := make([]transcriptChunk, 0, len(chunks))
	dropped := 0
	runText := ""
	runKept := 0
	for _, chunk := range chunks {
		text := strings.TrimSpace(chunk.Text)
		if text != "" && text == runText {
			if runKept < maxRun {
				filtered = append(filtered, chunk)
				runKept++
			} else {
				dropped++
			}
			continue
		}
		runText = text
		runKept = 0
		if text != "" {
			runKept = 1
		}
		filtered = append(filtered, chunk)
	}
	return filtered, dropped
}

// collapseTranscriptLineLoops applies the same bound to a plain transcript's
// lines and returns the collapsed text plus the dropped-line count.
func collapseTranscriptLineLoops(text string, maxRun int) (string, int) {
	lines := strings.Split(text, "\n")
	filtered := make([]string, 0, len(lines))
	dropped := 0
	runLine := ""
	runKept := 0
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" && trimmed == runLine {
			if runKept < maxRun {
				filtered = append(filtered, line)
				runKept++
			} else {
				dropped++
			}
			continue
		}
		runLine = trimmed
		runKept = 0
		if trimmed != "" {
			runKept = 1
		}
		filtered = append(filtered, line)
	}
	if dropped == 0 {
		return text, 0
	}
	return strings.Join(filtered, "\n"), dropped
}

// GeneratedVideo is a downloaded text-to-video result. Data holds the raw video
// bytes so the caller can write them to disk as a file-path artifact — video is
// never carried as a base64 data URL the way images are.
type GeneratedVideo struct {
	Data      []byte
	MimeType  string
	SourceURL string
	// CostMicros estimates the generation's USD-millionth cost, stamped by the
	// tool gateway after a successful call (fal_pricing.go). Not part of fal's
	// response — the transport itself never sets it. Shared by every caller of
	// the GenerateVideo transport: generation, lipsync, and video upscale.
	CostMicros int64
	// Notices holds deterministic, user-facing caveats produced while resolving
	// the request against the model's schema (e.g. a model with no source-video
	// input when the user attached a video to extend). Surfaced verbatim in the
	// chat reply. Mirrors GeneratedAudio.Notices.
	Notices []string
	// Diagnostics holds machine-facing resolution decisions recorded on a
	// successful call (e.g. which schema field a multi-reference rebind mapped
	// the attached sources onto). Never surfaced in the chat reply — they ride
	// tool evidence and the persisted run via ToolVideoResult.Diagnostics.
	Diagnostics []string
}

// GenerateImage submits an already-native fal request body (built by
// resolveImageBody against the model's schema) and downloads the result. It is a
// thin transport: it does not know about canonical params, source-image field
// names (image_url vs image_urls), or notices. The raw fal JSON is returned so
// the tool's existing harvest logic (collectImagesFromJSON) can scavenge any
// image fields in unexpected locations.
func (client FalClient) GenerateImage(ctx context.Context, model string, body map[string]any) (ollamaGenerateResponse, []byte, error) {
	model = strings.TrimSpace(model)
	if model == "" {
		model = defaultFalImageModel
	}
	if body == nil {
		body = map[string]any{}
	}

	submit, err := client.submit(ctx, model, body)
	if err != nil {
		return ollamaGenerateResponse{}, nil, err
	}
	requestID := strings.TrimSpace(submit.RequestID)
	if requestID == "" {
		return ollamaGenerateResponse{}, nil, errors.New("fal submit returned no request id")
	}
	statusURL, resultURL := falQueueURLs(submit, model, requestID)
	client.recordMediaJob(model, submit, requestID, statusURL, resultURL)

	if err := client.waitForCompletion(ctx, statusURL); err != nil {
		return ollamaGenerateResponse{}, nil, err
	}

	response, err := client.imagesFromJob(ctx, resultURL, model)
	return response, nil, err
}

// imagesFromJob fetches a completed fal result and downloads every image as a
// base64 data URL packed into a synthetic ollamaGenerateResponse — the shared
// shape GenerateImage and UpscaleImage produce. Returns nil raw: the fal
// client has already downloaded each result URL into the base64 data URLs
// above. Passing the raw fal JSON up would let the tool's
// collectImagesFromJSON backstop re-harvest the source URLs (https://...)
// alongside the data URLs; those URLs then fail to decode at artifact-write
// time and the whole turn save aborts with an orphaned file.
func (client FalClient) imagesFromJob(ctx context.Context, resultURL, model string) (ollamaGenerateResponse, error) {
	result, _, err := client.fetchResult(ctx, resultURL)
	if err != nil {
		return ollamaGenerateResponse{}, err
	}
	dataURLs, err := client.downloadImages(ctx, result.Images)
	if err != nil {
		return ollamaGenerateResponse{}, err
	}
	if len(dataURLs) == 0 {
		return ollamaGenerateResponse{}, errors.New("fal result returned no images")
	}
	return ollamaGenerateResponse{
		Model:  model,
		Image:  dataURLs[0],
		Images: dataURLs,
		Done:   true,
	}, nil
}

// UpscaleImage submits an attached image to the configured fal upscaler
// endpoint, polls until completion, and returns the upscaled image as a base64
// data URL packed into a synthetic ollamaGenerateResponse — the same shape
// GenerateImage produces, so the tool's result normalization is reused. fal is
// the only upscale backend; there is no Ollama path.
func (client FalClient) UpscaleImage(ctx context.Context, req ImageUpscaleRequest) (ollamaGenerateResponse, error) {
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = defaultFalUpscaleModel
	}

	scale := req.Scale
	if scale <= 0 {
		scale = 2
	}
	body := map[string]any{
		"image_url": falImageURL(req.Image),
		"scale":     scale,
	}

	submit, err := client.submit(ctx, model, body)
	if err != nil {
		return ollamaGenerateResponse{}, err
	}
	requestID := strings.TrimSpace(submit.RequestID)
	if requestID == "" {
		return ollamaGenerateResponse{}, errors.New("fal submit returned no request id")
	}
	statusURL, resultURL := falQueueURLs(submit, model, requestID)
	client.recordMediaJob(model, submit, requestID, statusURL, resultURL)

	if err := client.waitForCompletion(ctx, statusURL); err != nil {
		return ollamaGenerateResponse{}, err
	}

	return client.imagesFromJob(ctx, resultURL, model)
}

// firstNonEmpty returns the first entry of values that is non-empty after
// trimming, or "" when none is. Used to pick a single source image from a
// request's image slice.
func firstNonEmpty(values []string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// falCDNTokenResponse mirrors the response from fal's CDN token endpoint.
type falCDNTokenResponse struct {
	Token     string `json:"token"`
	TokenType string `json:"token_type"`
	BaseURL   string `json:"base_url"`
}

// cdnUploadToken returns a cached fal CDN upload token, fetching a fresh one
// when the cache is empty. The token authorizes file uploads to fal's CDN
// (POST {base_url}/files/upload); the base URL is per-token and returned
// alongside it. Errors propagate so the caller can fall back to inline data.
func (client FalClient) cdnUploadToken(ctx context.Context) (token, tokenType, baseURL string, err error) {
	if client.cdnToken != "" && client.cdnBaseURL != "" {
		return client.cdnToken, client.cdnTokenType, client.cdnBaseURL, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, falStorageTokenURL, strings.NewReader("{}"))
	if err != nil {
		return "", "", "", err
	}
	req.Header.Set("Authorization", "Key "+client.apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.httpClient.Do(req)
	if err != nil {
		return "", "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", "", "", fmt.Errorf("fal CDN token request returned %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var parsed falCDNTokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return "", "", "", err
	}
	if strings.TrimSpace(parsed.Token) == "" || strings.TrimSpace(parsed.BaseURL) == "" {
		return "", "", "", errors.New("fal CDN token response missing token or base_url")
	}
	tokenType = strings.TrimSpace(parsed.TokenType)
	if tokenType == "" {
		tokenType = "Bearer"
	}
	return parsed.Token, tokenType, parsed.BaseURL, nil
}

// uploadToCDN uploads raw media bytes to fal's CDN storage and returns the
// hosted access URL. The URL is what fal model endpoints expect for large media
// inputs that would exceed the inline base64 size limit. mimeType is sent as
// the Content-Type and used to name the file; filename is optional metadata.
func (client FalClient) uploadToCDN(ctx context.Context, data []byte, mimeType, filename string) (string, error) {
	token, tokenType, baseURL, err := client.cdnUploadToken(ctx)
	if err != nil {
		return "", err
	}
	uploadURL := strings.TrimRight(baseURL, "/") + "/files/upload"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", tokenType+" "+token)
	req.Header.Set("Content-Type", mimeType)
	// Set a short server-side expiry so uploaded media cleans itself up. These
	// files are ephemeral — they exist only to pass into a model endpoint that
	// runs seconds later — so a 1-hour window is generous (covers retries across
	// planning rounds) while preventing indefinite accumulation on the CDN.
	req.Header.Set("X-Fal-Object-Lifecycle-Preference", `{"expiration_duration_seconds":3600}`)
	if filename != "" {
		req.Header.Set("X-Fal-File-Name", filename)
	}
	resp, err := client.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("fal CDN upload returned %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var result struct {
		AccessURL string `json:"access_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	if strings.TrimSpace(result.AccessURL) == "" {
		return "", errors.New("fal CDN upload returned no access_url")
	}
	return result.AccessURL, nil
}

// resolveMediaURL normalizes a media reference for fal, uploading it to fal's
// CDN storage when the decoded payload exceeds the inline limit. Small payloads
// stay inline as data URIs (no upload round-trip); large ones — typically
// attached video and long audio — get a hosted URL so fal's queue endpoint
// doesn't reject the request with 422 "Request is too large". Already-hosted
// URLs (http/https) and small data URIs pass through unchanged. On any upload
// failure the original data URI is returned (so the request still goes through,
// possibly failing at fal with the original 422 rather than an opaque upload
// error). defaultMediaType is the fallback when the payload's MIME can't be
// detected (e.g. bare base64 without a data: prefix).
func (client FalClient) resolveMediaURL(ctx context.Context, reference, defaultMediaType, filename string) (string, error) {
	return client.resolveMediaURLWith(ctx, reference, defaultMediaType, filename, false)
}

// resolveMediaURLHosted is the force-host variant: it uploads every data-URI /
// bare-base64 payload to fal's CDN regardless of size, returning the hosted URL.
// Already-hosted http(s) URLs pass through. This exists because some fal
// endpoints reject inline data URIs at the downstream layer even when fal's own
// queue accepts them — sync-lipsync v3 returns 500 "downstream_service_error"
// on a data:image/...;base64 image_url (on several recorded turns), while
// Seedance happily accepts the same inline payload. Hosting the media sidesteps
// the downstream rejection. On upload failure the original data URI is returned
// so the request still goes through (the same fail-soft contract as
// resolveMediaURL); the caller surfaces fal's error verbatim.
func (client FalClient) resolveMediaURLHosted(ctx context.Context, reference, defaultMediaType, filename string) (string, error) {
	return client.resolveMediaURLWith(ctx, reference, defaultMediaType, filename, true)
}

// resolveMediaURLWith is the shared body for resolveMediaURL (threshold-gated
// upload) and resolveMediaURLHosted (always upload). forceHost skips the inline
// threshold so every payload is uploaded, used by endpoints whose downstream
// rejects data URIs.
func (client FalClient) resolveMediaURLWith(ctx context.Context, reference, defaultMediaType, filename string, forceHost bool) (string, error) {
	reference = strings.TrimSpace(reference)
	if reference == "" {
		return "", nil
	}
	// Already-hosted URLs pass straight through — nothing to upload.
	if strings.HasPrefix(reference, "http://") || strings.HasPrefix(reference, "https://") {
		return reference, nil
	}

	// Extract the raw bytes + media type from either a data URI or bare base64.
	var data []byte
	var mediaType string
	if path, ok := artifactMediaPath(reference); ok {
		// A local artifact (hydrated history, or a large staged upload the
		// request carries instead of a data URL). Read the bytes and flow into
		// the same inline-vs-upload decision below.
		mediaType = mediaTypeForExtension(strings.ToLower(filepath.Ext(path)))
		if mediaType == "" {
			mediaType = defaultMediaType
		}
		fileData, err := os.ReadFile(path)
		if err != nil {
			return reference, nil // unreadable — pass through, let fal reject
		}
		data = fileData
		if detected := http.DetectContentType(data); strings.HasPrefix(detected, strings.SplitN(defaultMediaType, "/", 2)[0]+"/") {
			mediaType = detected
		}
	} else if strings.HasPrefix(reference, "data:") {
		comma := strings.Index(reference, ",")
		if comma < 0 {
			return reference, nil // malformed data URI — let fal reject it
		}
		header := reference[len("data:"):comma]
		mediaType = header
		if semicolon := strings.Index(header, ";"); semicolon >= 0 {
			mediaType = header[:semicolon]
		}
		if mediaType == "" || mediaType == "base64" {
			mediaType = defaultMediaType
		}
		var err error
		data, err = base64.StdEncoding.DecodeString(reference[comma+1:])
		if err != nil {
			return reference, nil // undecodable — pass through, let fal reject
		}
	} else {
		// Bare base64 (the shape images arrive in after Ollama stripping).
		decoded, err := base64.StdEncoding.DecodeString(reference)
		if err != nil {
			return reference, nil
		}
		data = decoded
		mediaType = defaultMediaType
		if detected := http.DetectContentType(data); strings.HasPrefix(detected, strings.SplitN(defaultMediaType, "/", 2)[0]+"/") {
			mediaType = detected
		}
	}

	// Small enough to send inline — wrap as a data URI (the existing behavior).
	// forceHost skips this branch so the payload is uploaded regardless of size.
	if !forceHost && len(data) <= falInlineMediaMaxBytes {
		return "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(data), nil
	}

	// Oversized (or forced) — upload to fal's CDN and return the hosted URL.
	accessURL, err := client.uploadToCDN(ctx, data, mediaType, filename)
	if err != nil {
		// Upload failed — fall back to the inline data URI. The request will
		// likely 422 at fal, but that error is more actionable than an opaque
		// upload failure, and a transient CDN issue shouldn't block the turn.
		return "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(data), nil
	}
	return accessURL, nil
}

// falImageURL normalizes an image reference for fal's image_url input. fal
// requires an HTTP(S) URL or a data URI and rejects bare base64 with a 422; the
// rest of the app carries attached images as bare base64 (the data: prefix is
// stripped for Ollama), so wrap those in a data URI, sniffing the media type
// from the decoded bytes. URLs and existing data URIs pass through unchanged.
func falImageURL(image string) string {
	image = strings.TrimSpace(image)
	if image == "" {
		return ""
	}
	if strings.HasPrefix(image, "http://") || strings.HasPrefix(image, "https://") || strings.HasPrefix(image, "data:") {
		return image
	}
	mediaType := "image/png"
	if data, err := base64.StdEncoding.DecodeString(image); err == nil {
		if detected := http.DetectContentType(data); strings.HasPrefix(detected, "image/") {
			mediaType = detected
		}
	}
	return "data:" + mediaType + ";base64," + image
}

// falAudioURL normalizes an audio reference for fal's audio_url input, mirroring
// falImageURL. fal-ai/wizper accepts a hosted URL or a data URI and rejects bare
// base64; the harness carries attached audio as data URLs (which are already
// data: URIs), so this is mostly a pass-through with bare-base64 wrapping as a
// fallback. http.DetectContentType can't reliably distinguish audio subtypes, so
// a bare base64 payload is wrapped as audio/mpeg (the most portable default).
func falAudioURL(audio string) string {
	audio = strings.TrimSpace(audio)
	if audio == "" {
		return ""
	}
	if strings.HasPrefix(audio, "http://") || strings.HasPrefix(audio, "https://") || strings.HasPrefix(audio, "data:") {
		return audio
	}
	// A local artifact URL (a staged upload riding the request) must become a
	// data URI — fal cannot fetch the app's own URL scheme.
	if path, ok := artifactMediaPath(audio); ok {
		if data, err := os.ReadFile(path); err == nil {
			mediaType := mediaTypeForExtension(strings.ToLower(filepath.Ext(path)))
			if !strings.HasPrefix(mediaType, "audio/") {
				mediaType = "audio/mpeg"
			}
			return "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(data)
		}
		return ""
	}
	mediaType := "audio/mpeg"
	if data, err := base64.StdEncoding.DecodeString(audio); err == nil {
		if detected := http.DetectContentType(data); strings.HasPrefix(detected, "audio/") {
			mediaType = detected
		}
	}
	return "data:" + mediaType + ";base64," + audio
}

// falVideoURL normalizes a video reference for fal's video_url input, mirroring
// falImageURL/falAudioURL. fal accepts a hosted URL or a data URI and rejects
// bare base64; the harness carries attached video as data URLs (already data:
// URIs), so this is mostly a pass-through with bare-base64 wrapping as a
// fallback. http.DetectContentType can't reliably distinguish video subtypes, so
// a bare base64 payload is wrapped as video/mp4 (the most portable default).
func falVideoURL(video string) string {
	video = strings.TrimSpace(video)
	if video == "" {
		return ""
	}
	if strings.HasPrefix(video, "http://") || strings.HasPrefix(video, "https://") || strings.HasPrefix(video, "data:") {
		return video
	}
	// A local artifact URL (a staged upload riding the request) must become a
	// data URI — fal cannot fetch the app's own URL scheme. The fal generate
	// path pre-resolves sources through resolveMediaURL (which hosts oversized
	// payloads); this free-function shape keeps the lipsync body builder
	// working the same way.
	if path, ok := artifactMediaPath(video); ok {
		if data, err := os.ReadFile(path); err == nil {
			mediaType := mediaTypeForExtension(strings.ToLower(filepath.Ext(path)))
			if !strings.HasPrefix(mediaType, "video/") {
				mediaType = "video/mp4"
			}
			return "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(data)
		}
		return ""
	}
	mediaType := "video/mp4"
	if data, err := base64.StdEncoding.DecodeString(video); err == nil {
		if detected := http.DetectContentType(data); strings.HasPrefix(detected, "video/") {
			mediaType = detected
		}
	}
	return "data:" + mediaType + ";base64," + video
}

// GenerateVideo submits an already-native fal request body (built by
// resolveVideoBody against the model's schema) to the fal queue, polls until
// completion, and downloads the resulting clip as raw bytes. It is a thin
// transport, mirroring GenerateAudio: the canonical params (prompt, duration,
// aspect ratio, source image/video, generate_audio) are mapped onto the model's
// native fields by resolveVideoBody before this is called. The queue submit/poll
// mechanics are identical to GenerateImage/GenerateAudio; only the result shape
// differs (a single "video" object rather than an "images" array or audio file).
// Video generation runs for minutes rather than seconds, so callers must pass a
// context with a suitably long deadline.
func (client FalClient) GenerateVideo(ctx context.Context, model string, body map[string]any) (GeneratedVideo, error) {
	model = strings.TrimSpace(model)
	if model == "" {
		model = defaultFalVideoModel
	}
	if body == nil {
		body = map[string]any{}
	}

	submit, err := client.submit(ctx, model, body)
	if err != nil {
		return GeneratedVideo{}, err
	}
	requestID := strings.TrimSpace(submit.RequestID)
	if requestID == "" {
		return GeneratedVideo{}, errors.New("fal submit returned no request id")
	}
	statusURL, resultURL := falQueueURLs(submit, model, requestID)
	client.recordMediaJob(model, submit, requestID, statusURL, resultURL)

	if err := client.waitForCompletion(ctx, statusURL); err != nil {
		return GeneratedVideo{}, err
	}

	return client.videoFromJob(ctx, resultURL)
}

// videoFromJob fetches a completed fal result and downloads its video output
// as raw bytes — the shared tail of GenerateVideo and the timeout policy's
// RecoverVideoJob (media_timeout.go).
func (client FalClient) videoFromJob(ctx context.Context, resultURL string) (GeneratedVideo, error) {
	result, raw, err := client.fetchResult(ctx, resultURL)
	if err != nil {
		return GeneratedVideo{}, err
	}

	videoURL := ""
	if result.Video != nil {
		videoURL = strings.TrimSpace(result.Video.URL)
	}
	if videoURL == "" {
		videoURL = firstFalVideoURL(raw)
	}
	if videoURL == "" {
		return GeneratedVideo{}, errors.New("fal result returned no video")
	}

	data, mimeType, err := client.downloadVideo(ctx, videoURL)
	if err != nil {
		return GeneratedVideo{}, err
	}
	return GeneratedVideo{Data: data, MimeType: mimeType, SourceURL: videoURL}, nil
}

// GenerateAudio submits a text-to-audio request to the fal queue, polls until
// completion, and downloads the resulting clip as raw bytes. It sends the prompt
// as both "prompt" and "text": music/sound-effect endpoints read "prompt" while
// text-to-speech endpoints read "text", and fal's audio inputs ignore the extra
// field. The result is a "audio" (or "audio_file") File object.
// GenerateAudio submits an already-native fal request body (built by
// resolveAudioBody against the model's schema) and downloads the result. It is a
// thin transport: it does not know about canonical params or notices.
func (client FalClient) GenerateAudio(ctx context.Context, model string, body map[string]any) (GeneratedAudio, error) {
	model = strings.TrimSpace(model)
	if model == "" {
		model = defaultFalAudioModel
	}
	if body == nil {
		body = map[string]any{}
	}

	submit, err := client.submit(ctx, model, body)
	if err != nil {
		return GeneratedAudio{}, err
	}
	requestID := strings.TrimSpace(submit.RequestID)
	if requestID == "" {
		return GeneratedAudio{}, errors.New("fal submit returned no request id")
	}
	statusURL, resultURL := falQueueURLs(submit, model, requestID)
	client.recordMediaJob(model, submit, requestID, statusURL, resultURL)

	if err := client.waitForCompletion(ctx, statusURL); err != nil {
		return GeneratedAudio{}, err
	}

	return client.audioFromJob(ctx, resultURL)
}

// audioFromJob fetches a completed fal result and downloads its audio output —
// the shared tail of GenerateAudio and the timeout policy's RecoverAudioJob.
func (client FalClient) audioFromJob(ctx context.Context, resultURL string) (GeneratedAudio, error) {
	result, raw, err := client.fetchResult(ctx, resultURL)
	if err != nil {
		return GeneratedAudio{}, err
	}

	audioURL := ""
	for _, file := range []*falVideoFile{result.Audio.File, result.AudioFile} {
		if file != nil && strings.TrimSpace(file.URL) != "" {
			audioURL = strings.TrimSpace(file.URL)
			break
		}
	}
	if audioURL == "" {
		audioURL = firstFalAudioURL(raw)
	}
	if audioURL == "" {
		return GeneratedAudio{}, errors.New("fal result returned no audio")
	}

	data, mimeType, err := client.downloadAudio(ctx, audioURL)
	if err != nil {
		return GeneratedAudio{}, err
	}
	return GeneratedAudio{Data: data, MimeType: mimeType, SourceURL: audioURL}, nil
}

// GenerateSFX submits an already-native video-sound-effects request body (built
// by resolveSFXBody against the model's schema) to the fal queue, polls until
// completion, and downloads the result. The queue mechanics are identical to
// GenerateVideo/GenerateAudio; only the result shape differs — the endpoint
// family spans two output kinds, and which one came back is decided by the
// response, not the request: video-soundtrack endpoints (mirelo sfx2.0
// video-to-video, mmaudio-v2) return the input clip with the generated
// soundtrack mixed in, while video-to-audio endpoints (mirelo sfx2.0
// video-to-audio) return the soundtrack as a standalone audio clip. Exactly one
// of the result's Video/Audio is populated; an empty both means failure.
func (client FalClient) GenerateSFX(ctx context.Context, model string, body map[string]any) (SFXGenerateResult, error) {
	model = strings.TrimSpace(model)
	if model == "" {
		model = defaultFalSoundEffectsVideoModel
	}
	if body == nil {
		body = map[string]any{}
	}

	submit, err := client.submit(ctx, model, body)
	if err != nil {
		return SFXGenerateResult{}, err
	}
	requestID := strings.TrimSpace(submit.RequestID)
	if requestID == "" {
		return SFXGenerateResult{}, errors.New("fal submit returned no request id")
	}
	statusURL, resultURL := falQueueURLs(submit, model, requestID)
	client.recordMediaJob(model, submit, requestID, statusURL, resultURL)

	if err := client.waitForCompletion(ctx, statusURL); err != nil {
		return SFXGenerateResult{}, err
	}

	return client.sfxFromJob(ctx, resultURL)
}

// falSFXResultResponse is the result shape the video-sound-effects endpoints
// return: a "video" File (or File array), an "audio"/"audio_file" File, or
// both absent on failure. The tolerant fields accept each family's spelling,
// mirroring falResultResponse without the image members this call never
// produces.
type falSFXResultResponse struct {
	Video     falVideoField `json:"video,omitempty"`
	Audio     falAudioField `json:"audio,omitempty"`
	AudioFile *falVideoFile `json:"audio_file,omitempty"`
	Error     string        `json:"error,omitempty"`
}

// sfxFromJob fetches a completed SFX result and downloads whichever media kind
// it holds — video first (the soundtrack-mixed clip is the richer deliverable),
// then audio. The raw walk is the fallback for endpoints that nest the result
// differently, the same ladder videoFromJob/audioFromJob run separately.
func (client FalClient) sfxFromJob(ctx context.Context, resultURL string) (SFXGenerateResult, error) {
	resp, err := client.do(ctx, "", http.MethodGet, resultURL, nil)
	if err != nil {
		return SFXGenerateResult{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32*1024*1024))
	if err != nil {
		return SFXGenerateResult{}, err
	}
	var payload falSFXResultResponse
	if err := json.Unmarshal(raw, &payload); err != nil {
		return SFXGenerateResult{}, err
	}
	if strings.TrimSpace(payload.Error) != "" {
		return SFXGenerateResult{}, errors.New(payload.Error)
	}

	videoURL := ""
	if payload.Video.File != nil {
		videoURL = strings.TrimSpace(payload.Video.File.URL)
	}
	if videoURL == "" {
		videoURL = firstFalVideoURL(raw)
	}
	if videoURL != "" {
		data, mimeType, err := client.downloadVideo(ctx, videoURL)
		if err != nil {
			return SFXGenerateResult{}, err
		}
		return SFXGenerateResult{Video: GeneratedVideo{Data: data, MimeType: mimeType, SourceURL: videoURL}}, nil
	}

	audioURL := ""
	for _, file := range []*falVideoFile{payload.Audio.File, payload.AudioFile} {
		if file != nil && strings.TrimSpace(file.URL) != "" {
			audioURL = strings.TrimSpace(file.URL)
			break
		}
	}
	if audioURL == "" {
		audioURL = firstFalAudioURL(raw)
	}
	if audioURL == "" {
		return SFXGenerateResult{}, errors.New("fal result returned no video or audio")
	}
	data, mimeType, err := client.downloadAudio(ctx, audioURL)
	if err != nil {
		return SFXGenerateResult{}, err
	}
	return SFXGenerateResult{Audio: GeneratedAudio{Data: data, MimeType: mimeType, SourceURL: audioURL}}, nil
}

// RecoverSFXJob is RecoverVideoJob for sound-effects results, which may be a
// video or a standalone audio clip: a completed job is fetched through
// sfxFromJob (the kind-agnostic tail), a failed or cancelled one is reported,
// and a still-running one is cancelled and re-checked — fal answers 400
// ALREADY_COMPLETED when the cancel races a completion, and the finished
// result is fetched in that case too.
func (client FalClient) RecoverSFXJob(ctx context.Context, job mediaJob) (SFXGenerateResult, error) {
	state, detail, err := client.jobStatus(ctx, job)
	if err == nil {
		switch state {
		case mediaJobCompleted:
			return client.sfxFromJob(ctx, job.ResultURL)
		case mediaJobFailed:
			msg := detail
			if msg == "" {
				msg = "fal reported a failed generation"
			}
			return SFXGenerateResult{}, fmt.Errorf("the fal job %s then failed: %s", job.ID, msg)
		case mediaJobCanceled:
			return SFXGenerateResult{}, fmt.Errorf("the fal job %s was cancelled", job.ID)
		}
	}
	if cerr := client.CancelMediaJob(ctx, job); cerr != nil {
		return SFXGenerateResult{}, fmt.Errorf("the fal job %s could not be cancelled (%s) and may still be running on fal's side", job.ID, cerr)
	}
	if state, _, err := client.jobStatus(ctx, job); err == nil && state == mediaJobCompleted {
		return client.sfxFromJob(ctx, job.ResultURL)
	}
	return SFXGenerateResult{}, fmt.Errorf("the fal job %s was cancelled after the timeout", job.ID)
}

// GenerateVoiceDesign submits a voice-design request (a written description of
// the voice plus the line its preview speaks) to the fal queue, polls until
// completion, and downloads the preview clip. It mirrors GenerateAudio's
// transport and additionally lifts the result's custom_voice_id — the reusable
// id of the designed voice — into GeneratedAudio.VoiceID, so the generate_voice
// tool can surface it for follow-up speech generation.
func (client FalClient) GenerateVoiceDesign(ctx context.Context, model string, body map[string]any) (GeneratedAudio, error) {
	model = strings.TrimSpace(model)
	if model == "" {
		model = defaultFalVoiceDesignModel
	}
	if body == nil {
		body = map[string]any{}
	}

	submit, err := client.submit(ctx, model, body)
	if err != nil {
		return GeneratedAudio{}, err
	}
	requestID := strings.TrimSpace(submit.RequestID)
	if requestID == "" {
		return GeneratedAudio{}, errors.New("fal submit returned no request id")
	}
	statusURL, resultURL := falQueueURLs(submit, model, requestID)
	client.recordMediaJob(model, submit, requestID, statusURL, resultURL)

	if err := client.waitForCompletion(ctx, statusURL); err != nil {
		return GeneratedAudio{}, err
	}

	result, raw, err := client.fetchResult(ctx, resultURL)
	if err != nil {
		return GeneratedAudio{}, err
	}

	audioURL := ""
	for _, file := range []*falVideoFile{result.Audio.File, result.AudioFile} {
		if file != nil && strings.TrimSpace(file.URL) != "" {
			audioURL = strings.TrimSpace(file.URL)
			break
		}
	}
	if audioURL == "" {
		audioURL = firstFalAudioURL(raw)
	}
	if audioURL == "" {
		return GeneratedAudio{}, errors.New("fal result returned no audio")
	}
	data, mimeType, err := client.downloadAudio(ctx, audioURL)
	if err != nil {
		return GeneratedAudio{}, err
	}
	return GeneratedAudio{Data: data, MimeType: mimeType, SourceURL: audioURL, VoiceID: falCustomVoiceID(raw)}, nil
}

// falCustomVoiceID extracts a voice-design result's custom_voice_id from the
// raw payload — at the top level, or nested under "data" the way fal nests
// some outputs. Empty when the endpoint reports none (e.g. the Qwen
// voice-design family returns the preview audio only).
func falCustomVoiceID(raw []byte) string {
	var payload struct {
		CustomVoiceID string `json:"custom_voice_id"`
		Data          struct {
			CustomVoiceID string `json:"custom_voice_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	if id := strings.TrimSpace(payload.CustomVoiceID); id != "" {
		return id
	}
	return strings.TrimSpace(payload.Data.CustomVoiceID)
}

// TranscribeAudio submits an audio clip to fal's speech-to-text endpoint
// (fal-ai/wizper by default), polls until completion, and returns the
// transcript text. fal-ai/wizper accepts audio_url as a hosted URL or an inline
// data URI (see falAudioURL), so no fal storage upload is needed. The transcript
// lives in the result payload's top-level "text" field; when req.Timestamps is
// set, the payload's "chunks" array is also rendered as TimestampedText (see
// TranscribeAudioRequest for the levels and degradations).
func (client FalClient) TranscribeAudio(ctx context.Context, req TranscribeAudioRequest) (GeneratedTranscript, error) {
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = defaultFalTranscribeModel
	}
	task := strings.TrimSpace(req.Task)
	if task == "" {
		task = "transcribe"
	}
	body := map[string]any{
		"audio_url": falAudioURL(req.Audio),
		"task":      task,
	}
	if hint := strings.TrimSpace(req.Language); hint != "" {
		body["language"] = hint
	}
	var transcript GeneratedTranscript
	// Timestamps map onto fal's chunk_level input — fal-ai/wizper and
	// fal-ai/whisper both accept it. A word-level request on a segment-only
	// model degrades to segments with a notice rather than failing the call.
	switch strings.TrimSpace(req.Timestamps) {
	case "segments":
		body["chunk_level"] = "segment"
		transcript.Timestamps = "segments"
	case "words":
		if falTranscribeModelSupportsWordChunks(model) {
			body["chunk_level"] = "word"
			transcript.Timestamps = "words"
		} else {
			body["chunk_level"] = "segment"
			transcript.Timestamps = "segments"
			transcript.Notices = append(transcript.Notices, fmt.Sprintf("%s provides segment-level timestamps only — returning segments", model))
		}
	}

	submit, err := client.submit(ctx, model, body)
	if err != nil {
		return GeneratedTranscript{}, err
	}
	requestID := strings.TrimSpace(submit.RequestID)
	if requestID == "" {
		return GeneratedTranscript{}, errors.New("fal submit returned no request id")
	}
	statusURL, resultURL := falQueueURLs(submit, model, requestID)
	// Transcription gets the job handle for the timeout policy's cancel-only
	// path — transcripts are cheap to redo, so there is no recover step.
	client.recordMediaJob(model, submit, requestID, statusURL, resultURL)

	if err := client.waitForCompletion(ctx, statusURL); err != nil {
		return GeneratedTranscript{}, err
	}

	result, raw, err := client.fetchResult(ctx, resultURL)
	if err != nil {
		return GeneratedTranscript{}, err
	}

	text := ""
	chunks := []transcriptChunk(nil)
	var payload falTranscriptPayload
	if len(result.Data) > 0 {
		if err := json.Unmarshal(result.Data, &payload); err == nil {
			text = strings.TrimSpace(payload.Text)
			chunks = payload.chunks()
		}
	}
	if text == "" || (transcript.Timestamps != "" && len(chunks) == 0) {
		// Speech-to-text results often sit at the top level of the raw result
		// (no "data" envelope) — parse it for whichever half is still missing,
		// the same layered approach firstFalTranscriptText takes for text.
		var rawPayload falTranscriptPayload
		if err := json.Unmarshal(raw, &rawPayload); err == nil {
			if text == "" {
				text = strings.TrimSpace(rawPayload.Text)
			}
			if len(chunks) == 0 {
				chunks = rawPayload.chunks()
			}
		}
	}
	if text == "" {
		text = firstFalTranscriptText(raw)
	}
	if text == "" && len(chunks) > 0 {
		// A chunk-only payload still yields a usable plain transcript.
		parts := make([]string, 0, len(chunks))
		for _, chunk := range chunks {
			if trimmed := strings.TrimSpace(chunk.Text); trimmed != "" {
				parts = append(parts, trimmed)
			}
		}
		text = strings.Join(parts, " ")
	}
	if text == "" {
		return GeneratedTranscript{}, errors.New("fal transcription returned no text")
	}
	transcript.Text = text
	if transcript.Timestamps != "" {
		if rendered := renderTimestampedChunks(chunks); rendered != "" {
			transcript.TimestampedText = rendered
			transcript.Chunks = chunks
		} else {
			// The model accepted chunk_level but returned no chunks — report
			// plain text rather than claiming a timestamped transcript.
			transcript.Timestamps = ""
		}
	}
	return transcript, nil
}

// falTranscriptPayload mirrors the speech-to-text result: the plain "text"
// plus the optional "chunks" array of {timestamp: [start, end], text} entries
// shared by fal-ai/wizper and fal-ai/whisper. The end timestamp may be null.
type falTranscriptPayload struct {
	Text   string              `json:"text"`
	Chunks []falTranscriptUnit `json:"chunks"`
}

type falTranscriptUnit struct {
	Timestamp []*float64 `json:"timestamp"`
	Text      string     `json:"text"`
}

func (payload falTranscriptPayload) chunks() []transcriptChunk {
	chunks := make([]transcriptChunk, 0, len(payload.Chunks))
	for _, unit := range payload.Chunks {
		chunk := transcriptChunk{Text: unit.Text}
		if len(unit.Timestamp) > 0 && unit.Timestamp[0] != nil {
			chunk.Start = *unit.Timestamp[0]
		}
		if len(unit.Timestamp) > 1 {
			chunk.End = unit.Timestamp[1]
		}
		chunks = append(chunks, chunk)
	}
	return chunks
}

// firstFalTranscriptText walks the raw fal result for a "text" string field, as
// a fallback when the structured Data payload is absent or shaped differently.
func firstFalTranscriptText(raw []byte) string {
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	if text, ok := payload["text"].(string); ok {
		return strings.TrimSpace(text)
	}
	return ""
}

func (client FalClient) submit(ctx context.Context, model string, body map[string]any) (falSubmitResponse, error) {
	resp, err := client.do(ctx, falQueueBaseURL, http.MethodPost, "/"+model, body)
	if err != nil {
		return falSubmitResponse{}, err
	}
	defer resp.Body.Close()

	var payload falSubmitResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return falSubmitResponse{}, err
	}
	return payload, nil
}

// falQueueURLs resolves the status and result URLs for a submitted request. fal
// returns absolute status_url/response_url in the submit response; use those
// verbatim. Their path lives under the fal "app" id (the first two segments of
// the endpoint), NOT the full model id — reconstructing from the full model id
// yields a path fal answers with 405 Method Not Allowed. Reconstruct from the
// app path only as a fallback if fal omits the URLs.
func falQueueURLs(submit falSubmitResponse, model, requestID string) (statusURL, resultURL string) {
	statusURL = strings.TrimSpace(submit.StatusURL)
	resultURL = strings.TrimSpace(submit.ResponseURL)
	if statusURL == "" || resultURL == "" {
		base := falQueueBaseURL + "/" + falAppPath(model) + "/requests/" + requestID
		if statusURL == "" {
			statusURL = base + "/status"
		}
		if resultURL == "" {
			resultURL = base
		}
	}
	return statusURL, resultURL
}

// recordMediaJob publishes a submitted job's queue handle to the client's
// jobSink when the caller runs under runMediaGeneration (media_timeout.go) —
// without a sink the call behaves exactly as before the timeout policy existed.
func (client FalClient) recordMediaJob(model string, submit falSubmitResponse, requestID, statusURL, resultURL string) {
	if client.jobSink == nil {
		return
	}
	cancelURL := strings.TrimSpace(submit.CancelURL)
	if cancelURL == "" {
		cancelURL = strings.TrimSuffix(statusURL, "/status") + "/cancel"
	}
	*client.jobSink = mediaJob{
		Provider:  "fal",
		ID:        requestID,
		StatusURL: statusURL,
		ResultURL: resultURL,
		CancelURL: cancelURL,
	}
}

// falAppPath returns the fal application path — the first two segments of an
// endpoint id (e.g. "fal-ai/kling-video" from
// "fal-ai/kling-video/v2/master/image-to-video"). fal's queue status and result
// routes live under the app path, not the full endpoint id.
func falAppPath(model string) string {
	segments := strings.Split(strings.Trim(strings.TrimSpace(model), "/"), "/")
	if len(segments) <= 2 {
		return strings.Join(segments, "/")
	}
	return strings.Join(segments[:2], "/")
}

func (client FalClient) waitForCompletion(ctx context.Context, statusURL string) error {
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("fal image generation cancelled: %w", err)
		}

		resp, err := client.do(ctx, "", http.MethodGet, statusURL, nil)
		if err != nil {
			return err
		}
		var status falStatusResponse
		decodeErr := json.NewDecoder(resp.Body).Decode(&status)
		resp.Body.Close()
		if decodeErr != nil {
			return decodeErr
		}

		switch strings.ToUpper(strings.TrimSpace(status.Status)) {
		case "COMPLETED":
			return nil
		case "FAILED":
			msg := strings.TrimSpace(status.Error)
			if msg == "" && len(status.Logs) > 0 {
				msg = status.Logs[len(status.Logs)-1].Message
			}
			if msg == "" {
				msg = "fal reported a failed generation"
			}
			return errors.New(msg)
		case "":
			return errors.New("fal status response was missing a status field")
		case "IN_QUEUE", "IN_PROGRESS":
			// keep polling
		default:
			// Unknown but non-empty status: treat as still in progress.
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("fal image generation cancelled: %w", ctx.Err())
		case <-time.After(falPollInterval):
		}
	}
}

// jobStatus polls a submitted job's status endpoint once and normalizes the
// answer into mediaJobState. detail carries fal's error text (or last log
// line) for failed jobs, so the timeout policy can quote it.
func (client FalClient) jobStatus(ctx context.Context, job mediaJob) (mediaJobState, string, error) {
	statusURL := strings.TrimSpace(job.StatusURL)
	if statusURL == "" {
		return mediaJobUnknown, "", errors.New("fal job has no status url")
	}
	resp, err := client.do(ctx, "", http.MethodGet, statusURL, nil)
	if err != nil {
		return mediaJobUnknown, "", err
	}
	defer resp.Body.Close()
	var status falStatusResponse
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		return mediaJobUnknown, "", err
	}
	switch strings.ToUpper(strings.TrimSpace(status.Status)) {
	case "COMPLETED":
		return mediaJobCompleted, "", nil
	case "FAILED":
		msg := strings.TrimSpace(status.Error)
		if msg == "" && len(status.Logs) > 0 {
			msg = status.Logs[len(status.Logs)-1].Message
		}
		return mediaJobFailed, msg, nil
	case "":
		return mediaJobUnknown, "", errors.New("fal status response was missing a status field")
	default:
		// IN_QUEUE / IN_PROGRESS, and unknown non-empty statuses, are still
		// in progress — the same rule waitForCompletion applies.
		return mediaJobRunning, "", nil
	}
}

// CancelMediaJob PUTs the job's cancel URL (fal documents the queue cancel at
// exactly this route). fal answers 202 CANCELLATION_REQUESTED while a cancel
// is in flight, 400 ALREADY_COMPLETED when the job finished first, and 404 for
// an unknown request id — all three mean nothing is running anymore, which is
// the outcome the caller wanted, so all are reported as success; the recovery
// methods re-check the status when the completed case matters. Everything else
// (network errors, 5xx) is a real failure.
func (client FalClient) CancelMediaJob(ctx context.Context, job mediaJob) error {
	cancelURL := strings.TrimSpace(job.CancelURL)
	if cancelURL == "" && job.StatusURL != "" {
		cancelURL = strings.TrimSuffix(strings.TrimSpace(job.StatusURL), "/status") + "/cancel"
	}
	if cancelURL == "" {
		return errors.New("fal job has no cancel url")
	}
	// do() maps every 4xx to an error, but the cancel's own 4xx codes carry
	// outcome semantics — read the raw response instead.
	noFollow := *client.httpClient
	noFollow.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, _, err := client.doOnce(ctx, &noFollow, http.MethodPut, cancelURL, cancelURL, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusAccepted, resp.StatusCode == http.StatusBadRequest, resp.StatusCode == http.StatusNotFound:
		return nil
	case resp.StatusCode >= 400:
		return fmt.Errorf("fal cancel returned %s", resp.Status)
	}
	return nil
}

// RecoverVideoJob resolves a video job that outlived the local timeout: a
// completed job is fetched and delivered (the bill stands either way), a
// failed or cancelled one is reported, and a still-running one is cancelled
// and re-checked — fal answers 400 ALREADY_COMPLETED when the cancel races a
// completion, and the finished clip is fetched in that case too. Error texts
// are self-contained; runMediaGeneration prefixes only the timeout.
func (client FalClient) RecoverVideoJob(ctx context.Context, job mediaJob) (GeneratedVideo, error) {
	state, detail, err := client.jobStatus(ctx, job)
	if err == nil {
		switch state {
		case mediaJobCompleted:
			return client.videoFromJob(ctx, job.ResultURL)
		case mediaJobFailed:
			msg := detail
			if msg == "" {
				msg = "fal reported a failed generation"
			}
			return GeneratedVideo{}, fmt.Errorf("the fal job %s then failed: %s", job.ID, msg)
		case mediaJobCanceled:
			return GeneratedVideo{}, fmt.Errorf("the fal job %s was cancelled", job.ID)
		}
	}
	if cerr := client.CancelMediaJob(ctx, job); cerr != nil {
		return GeneratedVideo{}, fmt.Errorf("the fal job %s could not be cancelled (%s) and may still be running on fal's side", job.ID, cerr)
	}
	if state, _, err := client.jobStatus(ctx, job); err == nil && state == mediaJobCompleted {
		// The cancel raced a completion — the generation is billed either
		// way, so fetch rather than discard.
		return client.videoFromJob(ctx, job.ResultURL)
	}
	return GeneratedVideo{}, fmt.Errorf("the fal job %s was cancelled after the timeout", job.ID)
}

// RecoverImageJob is RecoverVideoJob for image results (generate_image and
// upscale_image share the same ollamaGenerateResponse shape). model labels the
// recovered response — the job handle alone doesn't carry it, and the tool
// layer attributes activities by the result's model.
func (client FalClient) RecoverImageJob(ctx context.Context, job mediaJob, model string) (ollamaGenerateResponse, error) {
	state, detail, err := client.jobStatus(ctx, job)
	if err == nil {
		switch state {
		case mediaJobCompleted:
			return client.imagesFromJob(ctx, job.ResultURL, model)
		case mediaJobFailed:
			msg := detail
			if msg == "" {
				msg = "fal reported a failed generation"
			}
			return ollamaGenerateResponse{}, fmt.Errorf("the fal job %s then failed: %s", job.ID, msg)
		case mediaJobCanceled:
			return ollamaGenerateResponse{}, fmt.Errorf("the fal job %s was cancelled", job.ID)
		}
	}
	if cerr := client.CancelMediaJob(ctx, job); cerr != nil {
		return ollamaGenerateResponse{}, fmt.Errorf("the fal job %s could not be cancelled (%s) and may still be running on fal's side", job.ID, cerr)
	}
	if state, _, err := client.jobStatus(ctx, job); err == nil && state == mediaJobCompleted {
		return client.imagesFromJob(ctx, job.ResultURL, model)
	}
	return ollamaGenerateResponse{}, fmt.Errorf("the fal job %s was cancelled after the timeout", job.ID)
}

// RecoverAudioJob is RecoverVideoJob for audio results (generate_audio and the
// audio extend/share the GeneratedAudio shape).
func (client FalClient) RecoverAudioJob(ctx context.Context, job mediaJob) (GeneratedAudio, error) {
	state, detail, err := client.jobStatus(ctx, job)
	if err == nil {
		switch state {
		case mediaJobCompleted:
			return client.audioFromJob(ctx, job.ResultURL)
		case mediaJobFailed:
			msg := detail
			if msg == "" {
				msg = "fal reported a failed generation"
			}
			return GeneratedAudio{}, fmt.Errorf("the fal job %s then failed: %s", job.ID, msg)
		case mediaJobCanceled:
			return GeneratedAudio{}, fmt.Errorf("the fal job %s was cancelled", job.ID)
		}
	}
	if cerr := client.CancelMediaJob(ctx, job); cerr != nil {
		return GeneratedAudio{}, fmt.Errorf("the fal job %s could not be cancelled (%s) and may still be running on fal's side", job.ID, cerr)
	}
	if state, _, err := client.jobStatus(ctx, job); err == nil && state == mediaJobCompleted {
		return client.audioFromJob(ctx, job.ResultURL)
	}
	return GeneratedAudio{}, fmt.Errorf("the fal job %s was cancelled after the timeout", job.ID)
}

func (client FalClient) fetchResult(ctx context.Context, resultURL string) (falResultResponse, []byte, error) {
	resp, err := client.do(ctx, "", http.MethodGet, resultURL, nil)
	if err != nil {
		return falResultResponse{}, nil, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32*1024*1024))
	if err != nil {
		return falResultResponse{}, nil, err
	}
	var payload falResultResponse
	if err := json.Unmarshal(raw, &payload); err != nil {
		return falResultResponse{}, raw, err
	}
	if strings.TrimSpace(payload.Error) != "" {
		return falResultResponse{}, raw, errors.New(payload.Error)
	}
	// fal nests image arrays under data for some models; fall back to scanning
	// the raw JSON for any url fields if the top-level Images list is empty.
	if len(payload.Images) == 0 {
		payload.Images = collectFalImagesFromJSON(raw)
	}
	return payload, raw, nil
}

// downloadImages fetches each image URL and re-encodes it as a data URL so the
// rest of the pipeline (which assumes base64) works unchanged. If a URL cannot
// be fetched the error is returned unless at least one image succeeded.
func (client FalClient) downloadImages(ctx context.Context, images []falImage) ([]string, error) {
	dataURLs := make([]string, 0, len(images))
	var lastErr error
	for _, image := range images {
		url := strings.TrimSpace(image.URL)
		if url == "" {
			continue
		}
		dataURL, err := client.fetchAsDataURL(ctx, url)
		if err != nil {
			lastErr = err
			continue
		}
		dataURLs = append(dataURLs, dataURL)
	}
	if len(dataURLs) == 0 && lastErr != nil {
		return nil, lastErr
	}
	return dataURLs, nil
}

func (client FalClient) fetchAsDataURL(ctx context.Context, url string) (string, error) {
	return fetchImageAsDataURL(ctx, client.httpClient, url)
}

// fetchImageAsDataURL downloads an image URL and returns it as a base64 data
// URL, rejecting payloads that are not decodable images. Shared by FalClient
// (fal result URLs) and the OpenAI-compatible image client (url results).
func fetchImageAsDataURL(ctx context.Context, httpClient *http.Client, url string) (string, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("image download failed: %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32*1024*1024))
	if err != nil {
		return "", err
	}
	if !isImageBytes(data) {
		return "", errors.New("downloaded image is not a supported image")
	}
	mediaType := http.DetectContentType(data)
	return "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(data), nil
}

// downloadVideo fetches a generated video URL and returns its raw bytes and MIME
// type. Unlike images (re-encoded as base64 data URLs), video bytes are handed
// back for the caller to write straight to a file-path artifact.
func (client FalClient) downloadVideo(ctx context.Context, videoURL string) ([]byte, string, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, videoURL, nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := client.httpClient.Do(httpReq)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, "", fmt.Errorf("video download failed: %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, falVideoMaxBytes))
	if err != nil {
		return nil, "", err
	}
	if !isVideoBytes(data) {
		return nil, "", errors.New("downloaded fal result is not a supported video")
	}
	mimeType := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if mimeType == "" || !strings.HasPrefix(mimeType, "video/") {
		mimeType = http.DetectContentType(data)
	}
	if !strings.HasPrefix(mimeType, "video/") {
		mimeType = "video/mp4"
	}
	return data, mimeType, nil
}

// downloadAudio fetches a generated audio URL and returns its raw bytes and MIME
// type, for the caller to write straight to a file-path artifact.
func (client FalClient) downloadAudio(ctx context.Context, audioURL string) ([]byte, string, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, audioURL, nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := client.httpClient.Do(httpReq)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, "", fmt.Errorf("audio download failed: %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, falAudioMaxBytes))
	if err != nil {
		return nil, "", err
	}
	mimeType := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if !isAudioBytes(data) && !strings.HasPrefix(mimeType, "audio/") {
		return nil, "", errors.New("downloaded fal result is not a supported audio clip")
	}
	if !strings.HasPrefix(mimeType, "audio/") {
		if detected := http.DetectContentType(data); strings.HasPrefix(detected, "audio/") {
			mimeType = detected
		} else {
			mimeType = "audio/mpeg"
		}
	}
	return data, mimeType, nil
}

// firstFalAudioURL walks the raw fal result for the first http(s) URL that looks
// like an audio file. Used as a fallback when the top-level audio object is
// absent or named differently.
func firstFalAudioURL(raw []byte) string {
	var payload any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	found := ""
	walkJSONStrings(payload, func(value string) {
		if found != "" {
			return
		}
		trimmed := strings.TrimSpace(value)
		if !strings.HasPrefix(trimmed, "http://") && !strings.HasPrefix(trimmed, "https://") {
			return
		}
		lower := strings.ToLower(trimmed)
		for _, ext := range []string{".mp3", ".wav", ".ogg", ".flac", ".m4a", ".aac", ".opus"} {
			if strings.Contains(lower, ext) {
				found = trimmed
				return
			}
		}
	})
	return found
}

// firstFalVideoURL walks the raw fal result for the first http(s) URL that looks
// like a video file. Used as a fallback when the top-level "video" object is
// absent (some endpoints nest the result differently).
func firstFalVideoURL(raw []byte) string {
	var payload any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	found := ""
	walkJSONStrings(payload, func(value string) {
		if found != "" {
			return
		}
		trimmed := strings.TrimSpace(value)
		if !strings.HasPrefix(trimmed, "http://") && !strings.HasPrefix(trimmed, "https://") {
			return
		}
		lower := strings.ToLower(trimmed)
		for _, ext := range []string{".mp4", ".webm", ".mov", ".m4v"} {
			if strings.Contains(lower, ext) {
				found = trimmed
				return
			}
		}
	})
	return found
}

// collectFalImagesFromJSON walks the raw fal result and pulls out any string
// value that looks like an image URL (an http(s) URL ending in an image
// extension or referenced under an "images"/"image" key). Used as a fallback
// when the top-level Images list is empty.
func collectFalImagesFromJSON(raw []byte) []falImage {
	var payload any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil
	}
	var images []falImage
	walkJSONStrings(payload, func(value string) {
		trimmed := strings.TrimSpace(value)
		if !strings.HasPrefix(trimmed, "http://") && !strings.HasPrefix(trimmed, "https://") {
			return
		}
		lower := strings.ToLower(trimmed)
		for _, ext := range []string{".png", ".jpg", ".jpeg", ".webp", ".gif"} {
			if strings.Contains(lower, ext) {
				images = append(images, falImage{URL: trimmed})
				return
			}
		}
	})
	return images
}

// VerifyKey confirms the API key is accepted by fal without starting a
// generation. It pings the platform API's model-search endpoint — a cheap
// authenticated GET that returns 200 for a valid key and 401 for a bad one.
// Used by the Settings "Check Connection" button so a bad key fails fast and
// cheaply rather than mid-generation.
func (client FalClient) VerifyKey(ctx context.Context) error {
	resp, err := client.do(ctx, falPlatformBaseURL, http.MethodGet, "/v1/models", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// FalModel is one entry from fal's public model catalog (GET /v1/models),
// flattened into the fields a model picker needs. It is separate from
// ModelInfo (the ChatProvider abstraction) because fal is image-only and never
// participates in the chat/harness model roles.
type FalModel struct {
	ID           string   `json:"id"`
	DisplayName  string   `json:"displayName"`
	Category     string   `json:"category"`
	Description  string   `json:"description"`
	Status       string   `json:"status"`
	Tags         []string `json:"tags"`
	ThumbnailURL string   `json:"thumbnailUrl"`
}

// falModelsPage mirrors the paginated /v1/models response. Each entry carries an
// endpoint id and (optionally) a metadata block — metadata is absent for
// endpoints without a registry entry, so it is a pointer we null-check.
type falModelsPage struct {
	Models []struct {
		EndpointID string `json:"endpoint_id"`
		Metadata   *struct {
			DisplayName  string   `json:"display_name"`
			Category     string   `json:"category"`
			Description  string   `json:"description"`
			Status       string   `json:"status"`
			Tags         []string `json:"tags"`
			ThumbnailURL string   `json:"thumbnail_url"`
		} `json:"metadata"`
	} `json:"models"`
	NextCursor *string `json:"next_cursor"`
	HasMore    bool    `json:"has_more"`
}

const (
	// falTextToImageCategory is the /v1/models category filter for text-to-image
	// endpoints — the ones eligible as an image-generation model.
	falTextToImageCategory = "text-to-image"
	// falTextToVideoCategory is the /v1/models category filter for text-to-video
	// endpoints — the ones eligible as a video-generation model.
	falTextToVideoCategory = "text-to-video"
	// falImageToVideoCategory is the /v1/models category filter for
	// image-to-video endpoints — used to animate an attached image.
	falImageToVideoCategory = "image-to-video"
	// falAudioToVideoCategory is the /v1/models category filter for audio-to-video
	// endpoints — used by the audio-to-video lip sync lister (an audio clip drives
	// a face image into a talking-head video, e.g. kling lipsync/audio-to-video).
	falAudioToVideoCategory = "audio-to-video"
	// falVideoToVideoCategory is the /v1/models category filter for video-to-video
	// endpoints — used by the video-to-video lip sync lister (an audio clip
	// re-lip-syncs an existing video, e.g. sync-lipsync, latentsync).
	falVideoToVideoCategory = "video-to-video"
	// falTextToAudioCategory / falTextToSpeechCategory are the /v1/models
	// category filters for audio-generation endpoints (music/sound effects and
	// speech, respectively).
	falTextToAudioCategory  = "text-to-audio"
	falTextToSpeechCategory = "text-to-speech"
	// falAudioToAudioCategory is the /v1/models category filter for
	// audio-to-audio endpoints — audio in, audio out. The extend_audio Settings
	// lister fetches it and post-filters for extend/outpaint/inpaint ids
	// (stable-audio-25/inpaint, ace-step/audio-outpaint, sonauto/v2/extend).
	falAudioToAudioCategory = "audio-to-audio"
	// falVideoToAudioCategory is the /v1/models category filter for
	// video-to-audio endpoints — video in, audio out. The video sound-effects
	// lister fetches it alongside video-to-video because Mirelo's sfx2.0 family
	// spans both (video-to-video returns the clip with the soundtrack mixed in,
	// video-to-audio the standalone soundtrack).
	falVideoToAudioCategory = "video-to-audio"
	// falSpeechToTextCategory is the /v1/models category filter for
	// speech-to-text (transcription) endpoints — fal-ai/wizper and friends.
	// ListFalTranscribeModels is the only consumer.
	falSpeechToTextCategory = "speech-to-text"
	// falImageUpscalingCategory is not a dedicated /v1/models category — fal
	// files upscalers under the broader image-to-image bucket alongside
	// inpainting, background removal, and other image-editing endpoints. We
	// fetch that category and post-filter by id/tags so the Settings picker
	// shows only upscalers. Kept as a named constant for clarity at the call
	// site; ListFalUpscaleModels is the only consumer.
	falImageUpscalingCategory = "image-to-image"
	// falModelsPageSize is how many models to request per catalog page.
	falModelsPageSize = 100
	// falModelsDefaultMax caps how many models an unscoped ListModels walk will
	// accumulate so we don't walk the entire (large, growing) catalog on a
	// settings open. Category-scoped walks are exempt: they feed the Settings
	// filter pickers, which post-filter a whole category, so they exhaust the
	// pagination instead — video-to-video outgrew this cap (226 entries) and its
	// silently-dropped tail took five extend endpoints with it.
	falModelsDefaultMax = 200
)

// ListModels returns fal's public model catalog filtered by category (empty
// means all categories), walking the paginated /v1/models endpoint until the
// catalog is exhausted or maxModels entries have been collected. maxModels <= 0
// applies falModelsDefaultMax for an unscoped walk and no cap for a
// category-scoped one (categories are small and bounded; only the whole catalog
// is large). fal allows this endpoint keyless (a key only raises rate limits),
// but it routes through the shared do() helper, which requires the configured
// key — matching VerifyKey and the rest of the client.
func (client FalClient) ListModels(ctx context.Context, category string, maxModels int) ([]FalModel, error) {
	if maxModels <= 0 && strings.TrimSpace(category) == "" {
		maxModels = falModelsDefaultMax
	}

	models := make([]FalModel, 0, falModelsPageSize)
	cursor := ""
	for {
		query := url.Values{}
		if trimmed := strings.TrimSpace(category); trimmed != "" {
			query.Set("category", trimmed)
		}
		query.Set("limit", strconv.Itoa(falModelsPageSize))
		if cursor != "" {
			query.Set("cursor", cursor)
		}

		resp, err := client.do(ctx, falPlatformBaseURL, http.MethodGet, "/v1/models?"+query.Encode(), nil)
		if err != nil {
			return nil, err
		}
		var page falModelsPage
		decodeErr := json.NewDecoder(resp.Body).Decode(&page)
		resp.Body.Close()
		if decodeErr != nil {
			return nil, decodeErr
		}

		for _, entry := range page.Models {
			id := strings.TrimSpace(entry.EndpointID)
			if id == "" {
				continue
			}
			model := FalModel{ID: id, DisplayName: id}
			if entry.Metadata != nil {
				if name := strings.TrimSpace(entry.Metadata.DisplayName); name != "" {
					model.DisplayName = name
				}
				model.Category = entry.Metadata.Category
				model.Description = entry.Metadata.Description
				model.Status = entry.Metadata.Status
				model.Tags = entry.Metadata.Tags
				model.ThumbnailURL = entry.Metadata.ThumbnailURL
			}
			models = append(models, model)
			if maxModels > 0 && len(models) >= maxModels {
				return models, nil
			}
		}

		if !page.HasMore || page.NextCursor == nil || strings.TrimSpace(*page.NextCursor) == "" {
			return models, nil
		}
		cursor = strings.TrimSpace(*page.NextCursor)
	}
}

// maxFalRedirects caps how many redirects do() follows while preserving the
// request method and body. fal can 3xx-redirect a submit to a canonical
// endpoint; net/http's default client downgrades a redirected POST to a GET
// (per the 301/302/303 spec), and the queue submit endpoint answers that GET
// with 405 Method Not Allowed. Following the redirect ourselves with the method
// and body intact avoids that failure mode.
const maxFalRedirects = 5

// maxFalTransientRetries is the number of times do() will re-issue a request
// after a transient 5xx response. A single retry covers the common case, seen
// in one recorded conversation — a fal result-fetch 500
// "downstream_service_error" that succeeds on the immediate next attempt —
// without compounding load during a real fal outage. 4xx and network errors are
// never retried.
const maxFalTransientRetries = 1

// maxFalRateLimitRetries / falRateLimitRetryWait give 429 responses their own,
// more patient budget: a rate limit needs the window to refill, so an
// immediate re-issue (the 5xx treatment) is useless. The settings screen fires
// ~30 paginated /v1/models requests on load and fal 429s the tail of that
// burst — the audio listers sit last in the chain, and their swallowed
// failures used to leave those model pickers with zero options and no
// dropdown (one recorded follow-up: the speech combobox "didn't open"). Two
// waits (2s, 4s) ride out a short window; a longer one still surfaces the error
// to the caller's own degrade path. Bounded by the caller's context, so a
// canceled call stops waiting.
const (
	maxFalRateLimitRetries = 2
	falRateLimitRetryWait  = 2 * time.Second
)

func (client FalClient) do(ctx context.Context, baseURL, method, path string, body map[string]any) (*http.Response, error) {
	if strings.TrimSpace(client.apiKey) == "" {
		return nil, errors.New("fal api key is not configured")
	}

	var bodyBytes []byte
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		bodyBytes = data
	}

	// Follow redirects manually so a redirected POST stays a POST. A copy of the
	// client whose CheckRedirect returns ErrUseLastResponse hands us the 3xx
	// response instead of auto-following (and downgrading) it, while still
	// sharing the underlying Transport and its connection pool.
	noFollow := *client.httpClient
	noFollow.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	target := baseURL + path
	// A transient 5xx (downstream_service_error and similar) gets one retry
	// before the error surfaces. The original target/body are re-issued so a
	// consumed 500 response body doesn't block the retry. Non-transient errors
	// (4xx, network errors, redirect exhaustion) return immediately.
	var resp *http.Response
	var finalTarget string
	var retryable bool
	for attempt := 0; ; attempt++ {
		got, finalT, err := client.doOnce(ctx, &noFollow, method, target, path, bodyBytes)
		if err != nil {
			return nil, err
		}
		resp = got
		finalTarget = finalT
		if resp.StatusCode == http.StatusTooManyRequests && attempt < maxFalRateLimitRetries {
			// A rate-limited request was never accepted, so re-issuing is
			// safe for both GETs and queue submits — but only after the
			// wait, which the immediate 5xx retry cannot offer.
			resp.Body.Close()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt+1) * falRateLimitRetryWait):
			}
			continue
		}
		retryable = isFalTransientStatus(resp.StatusCode) && attempt < maxFalTransientRetries
		if !retryable {
			break
		}
		// Drain before retry so the connection can be reused.
		resp.Body.Close()
	}

	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		trimmed := strings.TrimSpace(string(message))
		switch resp.StatusCode {
		case http.StatusUnauthorized:
			return nil, fmt.Errorf("fal authentication failed: %s", trimmed)
		case http.StatusTooManyRequests:
			return nil, fmt.Errorf("fal rate limited: %s", trimmed)
		default:
			// Name the method and endpoint: a bare "fal returned 405" is opaque
			// when several models are in play.
			return nil, fmt.Errorf("fal %s %s returned %s: %s", method, finalTarget, resp.Status, trimmed)
		}
	}
	return resp, nil
}

// doOnce issues a single request (following redirects) and returns the final
// response plus the final (post-redirect) target. It is the per-attempt core of
// do(); the retry loop lives in the caller. bodyBytes is the already-marshaled
// request body, re-readable via bytes.NewReader on each attempt; the original
// path is kept only for clearer redirect-exhaustion error messages.
func (client FalClient) doOnce(ctx context.Context, noFollow *http.Client, method, target, path string, bodyBytes []byte) (*http.Response, string, error) {
	var resp *http.Response
	for hop := 0; ; hop++ {
		var reader io.Reader
		if bodyBytes != nil {
			reader = bytes.NewReader(bodyBytes)
		}
		httpReq, err := http.NewRequestWithContext(ctx, method, target, reader)
		if err != nil {
			return nil, "", err
		}
		httpReq.Header.Set("Authorization", "Key "+client.apiKey)
		if bodyBytes != nil {
			httpReq.Header.Set("Content-Type", "application/json")
		}

		resp, err = noFollow.Do(httpReq)
		if err != nil {
			return nil, "", err
		}
		if !isRedirectStatus(resp.StatusCode) {
			break
		}
		location := strings.TrimSpace(resp.Header.Get("Location"))
		resolved, resolveErr := resp.Request.URL.Parse(location)
		resp.Body.Close()
		if location == "" || resolveErr != nil {
			return nil, "", fmt.Errorf("fal %s %s returned %s with no usable redirect location", method, target, resp.Status)
		}
		if hop >= maxFalRedirects {
			return nil, "", fmt.Errorf("fal %s %s exceeded %d redirects", method, target, maxFalRedirects)
		}
		target = resolved.String()
	}
	return resp, target, nil
}

// isFalTransientStatus reports whether a fal HTTP status is worth retrying. fal
// surfaces upstream provider failures as 500 "downstream_service_error" and
// occasional 502/503/504 from its own edge; all are transient. 429 is excluded
// here because it already has a dedicated rate-limit message, and 4xx are
// excluded because they are deterministic (auth, validation) and would just
// fail again.
func isFalTransientStatus(code int) bool {
	switch code {
	case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

func isRedirectStatus(code int) bool {
	switch code {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	}
	return false
}
