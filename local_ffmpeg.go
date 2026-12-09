package main

// Local ffmpeg tools: the video/audio transform tools that run on the
// locally installed ffmpeg CLI (see local_tools.go for binary detection and
// the shared runners). They follow the media-tool conventions of
// tools_registry.go — attachment-driven sources (the turn's media slots carry
// attached, @-mentioned, or history-fallback clips), outputs staged as temp
// files wrapped in ToolVideoResult/ToolAudioResult/ToolImageResult so the
// existing artifact, carry-forward, and telemetry pipelines serve them
// unchanged. Everything ffmpeg-specific lives here: arg builders (pure, so
// tests can pin them), the concat-list writer, ffprobe parsing, and the tool
// definitions with their planner-facing descriptions.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"atelier/internal/mediasniff"
)

// ffmpegModelName is the Model stamped on every ffmpeg tool result and
// telemetry activity. ffmpeg is a binary, not a model, but the media-result
// fields and the usage ledger key on Model — a stable label keeps ffmpeg
// consumption visible as its own row.
const ffmpegModelName = "ffmpeg"

// ffmpegToolsConfigured reports whether the ffmpeg-backed media tools should
// be offered: the local ffmpeg CLI must be detected (PATH or the Settings
// override). Like the fal tool gates, this avoids offering a tool that is
// guaranteed to fail at call time.
func ffmpegToolsConfigured(config AppConfig) bool {
	_, ok := resolveLocalFFmpegBinary(config)
	return ok
}

// localMediaEditUnavailableNote is the code-authored note delivered to the
// final model — as its own trailing user message, never in the system prompt —
// when triage flagged the turn as a local media edit and no ffmpeg CLI is
// configured. It tells the model what actually happened (the capability is
// absent, not broken) and the exact remedy to relay, so a from-knowledge
// answer can't masquerade as a failed edit or hand the user a raw CLI recipe.
const localMediaEditUnavailableNote = "Atelier note: the user's latest request asks for a local media edit — capturing a frame or a contact sheet, splitting or trimming a clip or audio recording, joining clips or audio files, converting an audio file's format, cropping/resizing/rotating/reversing a clip, fading a clip or recording in or out, padding a recording with silence, or extracting/replacing audio — but no ffmpeg CLI was detected on this machine, so Atelier has no tool that can perform it. Do not claim the edit was done and do not attempt it through other tools. Tell the user plainly that local media editing needs a one-time install: install ffmpeg with `brew install ffmpeg` (or set an explicit binary in Settings → Local Tools); Atelier detects it automatically on the next message."

// mediaEditFallbackNotice returns the deterministic one-line blockquote for
// the chat reply when the final model's answer did not already mention ffmpeg
// — the remedy is always visible to the user, without duplicating what the
// model said. Empty when the flag is off or the answer covered it.
func mediaEditFallbackNotice(unavailable bool, assistantContent string) string {
	if !unavailable {
		return ""
	}
	if strings.Contains(strings.ToLower(assistantContent), "ffmpeg") {
		return ""
	}
	return "> ⚠️ Local media editing isn't available yet — install ffmpeg (`brew install ffmpeg`, or set the binary in Settings → Local Tools) and Atelier picks it up automatically."
}

// ffmpegToolDefinitions assembles the ffmpeg-backed tool catalog. probe_media
// additionally needs ffprobe (detected separately — it powers the JSON report);
// the transform tools degrade without it (they re-encode rather than probe),
// and join_audios' auto mode re-encodes rather than comparing unprobed clips
// (its crossfade measures clips through the pure-Go byte sniff instead).
// list_video_transitions needs ffmpeg itself — its entire value is the
// installed build's xfade report, so like probe_media it is offered only when
// its CLI resolves.
func ffmpegToolDefinitions(config AppConfig) []HarnessToolDefinition {
	definitions := []HarnessToolDefinition{
		screenshotVideoToolDefinition(),
		contactSheetVideoToolDefinition(),
		splitVideoToolDefinition(),
		splitAudioToolDefinition(),
		joinVideosToolDefinition(),
		joinAudiosToolDefinition(),
		extractAudioToolDefinition(),
		removeAudioToolDefinition(),
		replaceAudioToolDefinition(),
		convertAudioToolDefinition(),
		convertVideoToolDefinition(),
		burnSubtitlesToolDefinition(),
		transformVideoToolDefinition(),
		transformAudioToolDefinition(),
		padAudioToolDefinition(),
		reverseVideoToolDefinition(),
	}
	if _, ok := resolveLocalFFprobeBinary(config); ok {
		definitions = append(definitions, probeMediaToolDefinition())
	}
	if _, ok := resolveLocalFFmpegBinary(config); ok {
		definitions = append(definitions, listVideoTransitionsToolDefinition())
	}
	return definitions
}

// ---------------------------------------------------------------------------
// Timestamps
// ---------------------------------------------------------------------------

// parseMediaTimestamp reads a planner-supplied media timestamp: bare seconds
// ("42", "12.5") or a clock value ("1:30", "00:01:30.5" — via
// parseClockTimestamp, which handles the 2–3 segment forms). Negative and
// non-numeric values are rejected. The original string is forwarded to ffmpeg
// (it accepts both forms); this validates and yields seconds for arithmetic.
func parseMediaTimestamp(token string) (float64, bool) {
	token = strings.TrimSpace(token)
	if token == "" || strings.HasPrefix(token, "-") {
		return 0, false
	}
	if !strings.Contains(token, ":") {
		seconds, err := strconv.ParseFloat(token, 64)
		if err != nil || seconds < 0 {
			return 0, false
		}
		return seconds, true
	}
	return parseClockTimestamp(token)
}

// screenshotTimestampsCap bounds how many frames one screenshot_video call may
// capture. The batch form exists so "N frames at equal intervals" is one call
// instead of N planner calls against the 3-per-round cap; 16 keeps a stray
// "screenshot every second" request from turning into hundreds of seeks.
// contact_sheet_video shares the cap for both its frame count and grid width.
const screenshotTimestampsCap = 16

const (
	// contactSheetDefaultCount is how many frames contact_sheet_video tiles
	// when the planner sets neither at nor count — a bare "make a contact
	// sheet of this clip" still produces a usable overview.
	contactSheetDefaultCount = 8
	// contactSheetCellWidth is each cell's scaled width in the composed
	// sheet: enough detail for a vision model to read a frame, small enough
	// that a four-column sheet stays ~2K pixels wide.
	contactSheetCellWidth = 480
	// contactSheetFirstFrameSkip is how much of the clip's duration the
	// equal-interval sampling skips at the start (see contactSheetTimestamps).
	contactSheetFirstFrameSkip = 0.10
)

// splitTimestampTokens splits a planner-supplied screenshot `at` value into its
// individual timestamps: a single timestamp passes through alone, a list is
// comma-separated ("0,9.08,18.17" — spaces after commas tolerated). Tokens are
// trimmed but not validated; parseMediaTimestamp is the per-token check. Order
// is preserved — it is the frame order the user asked for.
func splitTimestampTokens(at string) []string {
	raw := strings.FieldsFunc(at, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' })
	tokens := make([]string, 0, len(raw))
	for _, token := range raw {
		if token = strings.TrimSpace(token); token != "" {
			tokens = append(tokens, token)
		}
	}
	return tokens
}

// equalIntervalTimestamps spreads count frame captures evenly across a clip of
// the given duration: i/count × duration for i = 0..count-1 — the first frame
// at 0 and the last at (count-1)/count × duration, so the clip's final frame is
// never requested (on a looping clip it would duplicate the first). Values are
// pre-rendered as bare-second strings, the form ffmpeg takes directly.
func equalIntervalTimestamps(durationSeconds float64, count int) []string {
	timestamps := make([]string, 0, count)
	for i := 0; i < count; i++ {
		seconds := float64(i) * durationSeconds / float64(count)
		timestamps = append(timestamps, strconv.FormatFloat(seconds, 'f', -1, 64))
	}
	return timestamps
}

// screenshotTimestampsPhrase renders a timestamp list for summaries and result
// prompts: up to six values joined with commas, longer lists show the first
// five and an ellipsis — "0, 9.083, 18.167, 27.25, 36.333, …".
func screenshotTimestampsPhrase(timestamps []string) string {
	shown := timestamps
	if len(shown) > 6 {
		shown = shown[:5]
	}
	phrase := strings.Join(shown, ", ")
	if len(timestamps) > 6 {
		phrase += ", …"
	}
	return phrase
}

// contactSheetTimestamps spreads count captures across a clip of the given
// duration, starting 10% in — AI-generated clips often open on a black frame
// (the same dodge as the video poster extractor), and a black cell in a
// poster-reference sheet is wasted ink. The last frame lands at
// skip + (count-1)/count × span, never at the clip's very end (on a looping
// clip it would duplicate the first). Values are pre-rendered as bare-second
// strings, the form ffmpeg takes directly.
func contactSheetTimestamps(durationSeconds float64, count int) []string {
	first := durationSeconds * contactSheetFirstFrameSkip
	span := durationSeconds - first
	timestamps := make([]string, 0, count)
	for i := 0; i < count; i++ {
		seconds := first + float64(i)*span/float64(count)
		timestamps = append(timestamps, strconv.FormatFloat(seconds, 'f', -1, 64))
	}
	return timestamps
}

// contactSheetGrid picks the sheet's grid for count captured frames: the
// caller's columns when set, else the near-square ceil(√n) (8 frames land
// 3x3, 9 land 3x3, 10 land 4x3). Rows always cover every frame —
// ceil(count/columns) — and a column count larger than the frame count
// collapses to a single row.
func contactSheetGrid(count, columns int) (int, int) {
	if columns <= 0 {
		columns = int(math.Ceil(math.Sqrt(float64(count))))
		if columns < 1 {
			columns = 1
		}
	}
	rows := (count + columns - 1) / columns
	if rows < 1 {
		rows = 1
	}
	return columns, rows
}

// ---------------------------------------------------------------------------
// Staging: attached media data URLs → real files ffmpeg can read
// ---------------------------------------------------------------------------

// stagedMediaExtension maps an attached media type onto the file extension the
// staged input file gets, so ffmpeg's format detection starts from a hint it
// trusts (it still sniffs the content).
func stagedMediaExtension(mediaType string) string {
	switch {
	case strings.HasPrefix(mediaType, "video/"):
		return videoExtensionForMediaType(mediaType)
	case strings.HasPrefix(mediaType, "audio/"):
		return audioExtensionForMediaType(mediaType)
	case strings.HasPrefix(mediaType, "image/jpeg"):
		return ".jpg"
	case strings.HasPrefix(mediaType, "image/webp"):
		return ".webp"
	case strings.HasPrefix(mediaType, "image/heic"), strings.HasPrefix(mediaType, "image/heif"):
		return ".heic"
	case strings.HasPrefix(mediaType, "image/avif"):
		return ".avif"
	case strings.HasPrefix(mediaType, "image/tiff"):
		return ".tiff"
	case strings.HasPrefix(mediaType, "image/gif"):
		return ".gif"
	case strings.HasPrefix(mediaType, "image/bmp"):
		return ".bmp"
	case strings.HasPrefix(mediaType, "image/"):
		return ".png"
	default:
		return ".bin"
	}
}

// stageMediaDataURL decodes an attached-media data URL into a real file inside
// dir (named base+ext by media type) — the ffmpeg sibling of the whisper
// runner's temp-file decode. ffmpeg and ffprobe read real files, not data
// URLs. A /atelier-artifact/ source (hydrated history, or a large staged
// upload) stream-copies the file instead of round-tripping it through memory —
// a multi-hundred-MB clip never holds its full bytes in RAM just to land in a
// temp file.
func stageMediaDataURL(dir, base, dataURL string) (string, error) {
	if path, ok := artifactMediaPath(dataURL); ok {
		mediaType := mediaTypeForExtension(strings.ToLower(filepath.Ext(path)))
		staged := filepath.Join(dir, base+stagedMediaExtension(mediaType))
		source, err := os.Open(path)
		if err != nil {
			return "", err
		}
		defer source.Close()
		target, err := os.Create(staged)
		if err != nil {
			return "", err
		}
		if _, err := io.Copy(target, source); err != nil {
			target.Close()
			return "", err
		}
		if err := target.Close(); err != nil {
			return "", err
		}
		return staged, nil
	}
	data, mediaType, err := decodeMediaDataURL(dataURL)
	if err != nil {
		return "", err
	}
	return stageMediaBytes(dir, base, data, mediaType)
}

// artifactMediaPath resolves a /atelier-artifact/ URL to its on-disk path,
// rejecting traversal. The boolean mirrors stagedUploadPath's contract: false
// simply means "not an artifact URL".
func artifactMediaPath(dataURL string) (string, bool) {
	trimmed := strings.TrimSpace(dataURL)
	if !strings.HasPrefix(trimmed, artifactPrefix+"/") {
		return "", false
	}
	path := filepath.FromSlash(strings.TrimPrefix(trimmed, artifactPrefix))
	if strings.Contains(path, "..") {
		return "", false
	}
	return path, true
}

// stageMediaBytes is the decoded form of stageMediaDataURL: callers that
// already hold the bytes (and need the media type for a codec-aware output
// decision) stage without decoding twice.
func stageMediaBytes(dir, base string, data []byte, mediaType string) (string, error) {
	path := filepath.Join(dir, base+stagedMediaExtension(mediaType))
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return "", err
	}
	return path, nil
}

// promoteStagedOutput moves a finished output file out of the per-call staging
// directory into its own temp file, so the executor can RemoveAll the staging
// dir while the harness later moves the output into the conversation's
// artifacts directory (the same lifecycle writeTempVideo establishes).
func promoteStagedOutput(stagedPath, prefix, ext string) (string, error) {
	final, err := os.CreateTemp("", prefix+ext)
	if err != nil {
		return "", err
	}
	name := final.Name()
	final.Close()
	os.Remove(name)
	if err := moveFile(stagedPath, name); err != nil {
		os.Remove(name)
		return "", err
	}
	return name, nil
}

// ---------------------------------------------------------------------------
// Arg builders (pure — pinned by tests)
// ---------------------------------------------------------------------------

// ffmpegScreenshotArgs grabs one frame at a timestamp as JPEG. -ss before -i
// is a fast input seek; re-encoding exactly one frame keeps it accurate.
// displayWidth/displayHeight carry the clip's DISPLAY size for an anamorphic
// source (frames stored squeezed, stretched on playback): the frame is
// resampled to what a player shows, because JPEG carries no aspect metadata
// to correct the squeeze at view time. Zero means square pixels — the stored
// frame is captured untouched.
func ffmpegScreenshotArgs(input, at, output string, displayWidth, displayHeight int) []string {
	args := []string{"-ss", at, "-i", input}
	if displayWidth > 0 && displayHeight > 0 {
		args = append(args, "-vf", fmt.Sprintf("scale=%d:%d,setsar=1", displayWidth, displayHeight))
	}
	return append(args, "-frames:v", "1", "-q:v", "2", output)
}

// ffmpegLastFrameArgs grabs the clip's FINAL frame as JPEG: seek one second
// before the container's end and let the reverse filter emit the tail's last
// frame first, so -frames:v 1 stops on exactly it. The 1s window clears the
// audio tail a plain timestamp always trips over (the container duration
// probe_media reports includes it, so it sits past the last video frame);
// a clip whose video ends more than a second before its container falls
// through and keeps the original capture error. displayWidth/displayHeight
// carry the anamorphic display size exactly like ffmpegScreenshotArgs — the
// scale runs before reverse, which also shrinks the decoded tail reverse
// buffers.
func ffmpegLastFrameArgs(input, output string, displayWidth, displayHeight int) []string {
	args := []string{"-sseof", "-1", "-i", input}
	vf := "reverse"
	if displayWidth > 0 && displayHeight > 0 {
		vf = fmt.Sprintf("scale=%d:%d,setsar=1,reverse", displayWidth, displayHeight)
	}
	args = append(args, "-vf", vf)
	return append(args, "-frames:v", "1", "-q:v", "2", output)
}

// isEndTimestampToken reports whether a screenshot/contact-sheet `at` token is
// the explicit "the clip's final frame" form.
func isEndTimestampToken(token string) bool {
	return strings.EqualFold(strings.TrimSpace(token), "end")
}

// captureFrameAtTimestamp grabs one frame for a screenshot_video /
// contact_sheet_video timestamp and returns its JPEG bytes. The plain seek
// runs first; when it produces no frame — the timestamp is at or past the
// clip's end, which is what the rounded container duration a user (or the
// planner, off probe_media's report) quotes always is — an end-relative grab
// supplies the clip's final frame. The third return reports that fallback;
// on total failure the ORIGINAL seek error comes back, because it names the
// timestamp behavior while the fallback's error would only name the window.
// The second return is the executed argv of the capture that produced the
// frame (the fallback's when it fired) for the activity record.
func captureFrameAtTimestamp(ctx context.Context, config AppConfig, input, timestamp, framePath string, displayWidth, displayHeight int) ([]byte, []string, bool, error) {
	if isEndTimestampToken(timestamp) {
		data, argv, err := runFrameCapture(ctx, config, ffmpegLastFrameArgs(input, framePath, displayWidth, displayHeight), framePath)
		return data, argv, err == nil, err
	}
	data, argv, err := runFrameCapture(ctx, config, ffmpegScreenshotArgs(input, timestamp, framePath, displayWidth, displayHeight), framePath)
	if err == nil {
		return data, argv, false, nil
	}
	retryData, retryArgv, retryErr := runFrameCapture(ctx, config, ffmpegLastFrameArgs(input, framePath, displayWidth, displayHeight), framePath)
	if retryErr != nil {
		return nil, nil, false, err
	}
	return retryData, retryArgv, true, nil
}

// runFrameCapture runs one ffmpeg frame capture and reads the JPEG back — the
// shared body of the screenshot/contact-sheet capture loops: a nil error
// always carries the frame bytes, and the second return is the executed argv
// for the activity record.
func runFrameCapture(ctx context.Context, config AppConfig, args []string, framePath string) ([]byte, []string, error) {
	argv, err := runLocalFFmpeg(ctx, config, args)
	if err != nil {
		return nil, nil, err
	}
	data, err := os.ReadFile(framePath)
	if err != nil {
		return nil, nil, err
	}
	if len(data) == 0 {
		return nil, nil, errors.New("the frame file was empty")
	}
	return data, argv, nil
}

// ffmpegContactSheetArgs tiles a consecutively numbered JPEG sequence into one
// grid image. -framerate 1 feeds the tile filter one image per timeline
// second and -frames:v 1 stops after the single composed frame. Every cell is
// scaled to contactSheetCellWidth (height follows the frame's own aspect,
// floored even for the chroma) so a 4K source does not balloon the sheet, and
// the thin black margin/padding keeps adjacent frames readable as separate
// images.
func ffmpegContactSheetArgs(sequence string, columns, rows int, output string) []string {
	return []string{
		"-framerate", "1", "-start_number", "0", "-i", sequence,
		"-vf", fmt.Sprintf("scale=%d:-2,tile=%dx%d:margin=8:padding=4:color=black", contactSheetCellWidth, columns, rows),
		"-frames:v", "1", "-q:v", "2", output,
	}
}

// ffmpegSplitArgs cuts a segment. fast copies streams (instant, but cut points
// land on keyframes); accurate re-encodes for an exact cut. startRaw keeps the
// caller's format (seconds or clock) while durationSeconds is precomputed from
// parsed values; durationSeconds <= 0 means through the end of the input.
func ffmpegSplitArgs(input, startRaw string, durationSeconds float64, fast bool, output string) []string {
	args := []string{}
	if startRaw != "" {
		args = append(args, "-ss", startRaw)
	}
	args = append(args, "-i", input)
	if durationSeconds > 0 {
		args = append(args, "-t", strconv.FormatFloat(durationSeconds, 'f', -1, 64))
	}
	if fast {
		args = append(args, "-c", "copy", "-avoid_negative_ts", "make_zero")
	} else {
		args = append(args, "-c:v", "libx264", "-preset", "veryfast", "-crf", "18",
			"-c:a", "aac", "-b:a", "192k", "-movflags", "+faststart")
	}
	return append(args, output)
}

// ffmpegJoinArgs concatenates via the concat demuxer (listFile holds the
// clips in sequence order). copy keeps every stream byte-identical (requires
// matching inputs); re-encode normalizes anything into H.264/AAC MP4.
func ffmpegJoinArgs(listFile string, streamCopy bool, output string) []string {
	args := []string{"-f", "concat", "-safe", "0", "-i", listFile}
	if streamCopy {
		args = append(args, "-c", "copy")
	} else {
		args = append(args, "-c:v", "libx264", "-preset", "veryfast", "-crf", "18",
			"-c:a", "aac", "-b:a", "192k")
	}
	return append(args, "-movflags", "+faststart", output)
}

// ---------------------------------------------------------------------------
// Join transitions
// ---------------------------------------------------------------------------

const (
	// joinTransitionsDefaultSeconds is the junction overlap when the planner
	// names a transition but no duration — the house default across editors.
	joinTransitionsDefaultSeconds = 1.0
	// joinTransitionsMinSeconds and joinTransitionsMaxSeconds bound the
	// planner-supplied transition duration; Validate turns a violation into
	// a planner correction.
	joinTransitionsMinSeconds = 0.1
	joinTransitionsMaxSeconds = 10.0
	// joinTransitionsDefaultFPS stands in for the frame rate when only the
	// MP4 box sniff measured a clip (the reverseVideoDefaultFPS figure).
	joinTransitionsDefaultFPS = 30.0
	// joinTransitionsFPSTolerance is the frame-rate difference below which
	// two clips count as matching (concatCompatible's figure).
	joinTransitionsFPSTolerance = 0.01
)

// xfadeTransitions enumerates the transition kinds join_videos accepts. xfade
// itself ships more (and grows them between ffmpeg releases), but every name
// here exists in any build carrying the filter (ffmpeg 4.3+), so the curated
// list stays stable across installs; the runtime capability check substitutes
// "fade" when an install somehow lacks one. "crossfade" is a planner-facing
// alias for "fade", not an ffmpeg name.
var xfadeTransitions = []string{
	"fade", "dissolve", "fadeblack", "fadewhite", "fadegrays",
	"wipeleft", "wiperight", "wipeup", "wipedown",
	"slideleft", "slideright", "slideup", "slidedown",
	"circlecrop", "circleopen", "circleclose", "rectcrop", "radial", "distance",
	"smoothleft", "smoothright", "smoothup", "smoothdown",
	"horzopen", "horzclose", "vertopen", "vertclose",
	"diagtl", "diagtr", "diagbl", "diagbr",
	"hlslice", "hrslice", "vuslice", "vdslice",
	"wipetl", "wipetr", "wipebl", "wipebr",
	"hblur", "pixelize", "squeezeh", "squeezev",
}

// normalizeXFadeTransition trims a planner-supplied transition name and maps
// the "crossfade" alias onto "fade" plus the film-word iris aliases onto
// xfade's circle transitions. ok is false for anything outside the curated
// enum — the Validate hook turns that into a planner correction, and the
// executor refuses (a direct API path bypasses Validate) rather than encoding
// an unknown ffmpeg option value.
func normalizeXFadeTransition(name string) (string, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "crossfade" {
		return "fade", true
	}
	if alias, ok := xfadeTransitionIrisAlias(name); ok {
		return alias, true
	}
	for _, known := range xfadeTransitions {
		if name == known {
			return name, true
		}
	}
	return "", false
}

// xfadeTransitionIrisAlias maps the film word "iris" onto the circle
// transitions in its common spellings: bare "iris" and "iris-out" mean the
// closing circle (the classic iris-out — circleclose), "iris-in" the opening
// one (circleopen).
func xfadeTransitionIrisAlias(name string) (string, bool) {
	switch strings.NewReplacer("-", "", "_", "", " ", "").Replace(name) {
	case "iris", "irisout":
		return "circleclose", true
	case "irisin":
		return "circleopen", true
	}
	return "", false
}

// joinClipFact is one staged clip's measured shape: what the transition
// builder needs to lay out the junctions and normalize every input onto a
// common frame. Width/Height are the DISPLAY size (an anamorphic clip's
// stretched size — the normalization target, paired with setsar=1); Duration
// is the probed container duration, which includes the audio tail, so a
// junction may hold the outgoing clip's last frame for a few milliseconds on
// sources with a long audio tail; HasAudio decides between acrossfade and a
// synthesized silent track.
type joinClipFact struct {
	Duration float64
	Width    int
	Height   int
	FPS      float64
	HasAudio bool
}

// joinClipFacts measures every staged input in sequence order. ok is false
// when ANY clip is unmeasurable: the junction offsets need every duration,
// and a wrong offset garbles the transition — the executor degrades to the
// plain concat join with a notice rather than encoding a broken graph.
func joinClipFacts(ctx context.Context, config AppConfig, inputs, sources []string) ([]joinClipFact, bool) {
	facts := make([]joinClipFact, 0, len(inputs))
	for i, input := range inputs {
		fact, ok := joinClipFactFor(ctx, config, input, sources[i])
		if !ok {
			return nil, false
		}
		facts = append(facts, fact)
	}
	return facts, true
}

// joinClipFactFor measures one staged clip: ffprobe answers for any container
// (the display size when anamorphic, the real frame rate); the MP4 box sniff
// (mvhd duration, tkhd size, a 'soun' trak) covers generation outputs without
// ffprobe, standing in the 30fps default — the reverseVideoSourceFacts shape.
func joinClipFactFor(ctx context.Context, config AppConfig, input, sourceDataURL string) (joinClipFact, bool) {
	if _, ok := resolveLocalFFprobeBinary(config); ok {
		if probe, err := probeStagedMedia(ctx, config, input, "video"); err == nil &&
			probe.Duration > 0 && probe.Width > 0 && probe.Height > 0 {
			fact := joinClipFact{
				Duration: probe.Duration,
				Width:    probe.Width,
				Height:   probe.Height,
				FPS:      probe.FPS,
				HasAudio: probe.AudioCodec != "",
			}
			if probe.DisplayWidth > 0 && probe.DisplayHeight > 0 {
				fact.Width = probe.DisplayWidth
				fact.Height = probe.DisplayHeight
			}
			return fact, true
		}
	}
	if data, _, err := decodeMediaDataURL(sourceDataURL); err == nil {
		seconds, durationOK := mediasniff.MP4Duration(data)
		width, height, sizeOK := mediasniff.MP4VideoDimensions(data)
		if durationOK && sizeOK {
			return joinClipFact{
				Duration: seconds,
				Width:    int(width),
				Height:   int(height),
				FPS:      joinTransitionsDefaultFPS,
				HasAudio: mediasniff.MP4HasAudioTrack(data),
			}, true
		}
	}
	return joinClipFact{}, false
}

// joinTransitionPlan is everything the transitioned join's ffmpeg invocation
// needs, plus the decisions the executor turns into notices. InputArgs holds
// the synthetic inputs ("-f lavfi -t <dur> -i anullsrc=...") that follow the
// real clips' -i args on the command line; the graph references their audio
// by input index.
type joinTransitionPlan struct {
	Transition    string
	FilterComplex string
	InputArgs     []string
	Seconds       float64
	Clamped       bool
	Normalized    bool
	Synthesized   []int
	OutputSeconds float64
}

// joinTransitionsFilterGraph lays out a transitioned join: one xfade per
// junction on the video side and one equal-power acrossfade per junction on
// the audio side (acrossfadeFilter), every input normalized onto the FIRST
// clip's frame (xfade refuses
// inputs that differ in size, frame rate, or pixel format — scale+pad keeps
// every pixel, letterboxing rather than cropping). Clips without audio get a
// synthesized anullsrc input so the audio chain stays uniform: acrossfade
// errors when either side is silent, and plainly concatenating the audio
// would drift out of sync because the video timeline shortens by the
// junction overlaps. The transition length clamps to half the shortest clip,
// because a junction cannot overlap more than its clips can give.
func joinTransitionsFilterGraph(clips []joinClipFact, transition string, requestedSeconds float64) joinTransitionPlan {
	target := clips[0]
	targetFPS := target.FPS
	if targetFPS <= 0 {
		targetFPS = joinTransitionsDefaultFPS
	}
	seconds := requestedSeconds
	if seconds <= 0 {
		seconds = joinTransitionsDefaultSeconds
	}
	shortest := clips[0].Duration
	for _, clip := range clips[1:] {
		if clip.Duration < shortest {
			shortest = clip.Duration
		}
	}
	clamped := false
	if maxSeconds := shortest / 2; seconds > maxSeconds {
		seconds = maxSeconds
		clamped = true
	}
	normalized := false
	for _, clip := range clips {
		clipFPS := clip.FPS
		if clipFPS <= 0 {
			clipFPS = joinTransitionsDefaultFPS
		}
		if clip.Width != target.Width || clip.Height != target.Height ||
			math.Abs(clipFPS-targetFPS) > joinTransitionsFPSTolerance {
			normalized = true
			break
		}
	}
	width, height := evenDown(target.Width), evenDown(target.Height)
	fpsText := formatFilterFPS(targetFPS)
	secondsText := formatPlaybackSpeed(seconds)
	videoChain := fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2,setsar=1,fps=%s,format=yuv420p",
		width, height, width, height, fpsText)

	// Synthetic silent inputs come after the real clips on the command line;
	// the graph references their audio by input index.
	inputCount := len(clips)
	plan := joinTransitionPlan{Transition: transition, Seconds: seconds, Clamped: clamped, Normalized: normalized}
	var video []string
	var audio []string
	for i, clip := range clips {
		video = append(video, fmt.Sprintf("[%d:v]%s[v%d]", i, videoChain, i))
		if clip.HasAudio {
			audio = append(audio, fmt.Sprintf("[%d:a]aformat=sample_rates=48000:channel_layouts=stereo[ain%d]", i, i))
			continue
		}
		plan.Synthesized = append(plan.Synthesized, i+1)
		plan.InputArgs = append(plan.InputArgs, "-f", "lavfi",
			"-t", formatPlaybackSpeed(clip.Duration),
			"-i", "anullsrc=channel_layout=stereo:sample_rate=48000")
		audio = append(audio, fmt.Sprintf("[%d:a]aformat=sample_rates=48000:channel_layouts=stereo[ain%d]", inputCount, i))
		inputCount++
	}
	// Junction offsets run on the merged timeline: the transition into clip
	// i+1 starts where the merged output so far ends minus this junction's
	// own overlap — each xfade shortens the total by the transition length,
	// and the audio chain (acrossfade) overlaps by the same amount, so the
	// sides stay frame-locked. From the second junction on, the chain's left
	// input is the previous junction's output, not the raw clip.
	elapsed := 0.0
	for i := 0; i < len(clips)-1; i++ {
		elapsed += clips[i].Duration
		offset := formatPlaybackSpeed(elapsed - float64(i+1)*seconds)
		leftVideo, leftAudio := fmt.Sprintf("v%d", i), fmt.Sprintf("ain%d", i)
		if i > 0 {
			leftVideo, leftAudio = fmt.Sprintf("vx%d", i), fmt.Sprintf("ax%d", i)
		}
		video = append(video, fmt.Sprintf("[%s][v%d]xfade=transition=%s:duration=%s:offset=%s[vx%d]",
			leftVideo, i+1, transition, secondsText, offset, i+1))
		audio = append(audio, fmt.Sprintf("[%s][ain%d]%s[ax%d]",
			leftAudio, i+1, acrossfadeFilter(secondsText), i+1))
	}
	last := len(clips) - 1
	video = append(video, fmt.Sprintf("[vx%d]format=yuv420p[vout]", last))
	audio = append(audio, fmt.Sprintf("[ax%d]aformat=sample_rates=48000:channel_layouts=stereo[aout]", last))
	total := 0.0
	for _, clip := range clips {
		total += clip.Duration
	}
	plan.OutputSeconds = total - float64(last)*seconds
	plan.FilterComplex = strings.Join(append(video, audio...), ";")
	return plan
}

// ffmpegJoinTransitionArgs assembles the transitioned join's invocation: the
// real clips' -i args, the plan's synthetic silent inputs, the graph, and the
// house re-encode — geometry filters cannot stream-copy, and the concat
// demuxer is not involved at all.
func ffmpegJoinTransitionArgs(inputs []string, plan joinTransitionPlan, output string) []string {
	args := make([]string, 0, 2*len(inputs)+len(plan.InputArgs)+14)
	for _, input := range inputs {
		args = append(args, "-i", input)
	}
	args = append(args, plan.InputArgs...)
	args = append(args, "-filter_complex", plan.FilterComplex,
		"-map", "[vout]", "-map", "[aout]",
		"-c:v", "libx264", "-preset", "veryfast", "-crf", "18",
		"-c:a", "aac", "-b:a", "192k",
		"-movflags", "+faststart")
	return append(args, output)
}

// formatJoinSeconds renders a junction length or output duration for a notice
// in its shortest form at millisecond precision (2, 0.5, 19.54): probed
// durations are decimal strings whose sums and differences pick up binary
// floating-point dust that %g would print in full.
func formatJoinSeconds(seconds float64) string {
	return strconv.FormatFloat(math.Round(seconds*1000)/1000, 'f', -1, 64)
}

// acrossfadeFilter renders the acrossfade stage both join tools chain at a
// junction: an EQUAL-POWER crossfade — quarter-sine curves on both sides, so
// the outgoing cos² and incoming sin² gains sum to one — rather than
// acrossfade's default linear ramps. Joined clips are unrelated material (two
// songs, two scenes' ambience), and linear ramps halve their summed power at
// the midpoint: an audible dip, measured −3.06 dB on white noise against
// −0.07 dB for the quarter-sine pair.
func acrossfadeFilter(secondsText string) string {
	return "acrossfade=d=" + secondsText + ":c1=qsin:c2=qsin"
}

// audioTransitions enumerates the transition kinds join_audios accepts. Audio
// has two: the crossfade (acrossfade — the clips overlap and blend) and the
// dip (afade out, afade in, concat — the outgoing clip fades to silence and
// the incoming rises from it at the cut, no overlap), where xfade gives video
// dozens. "fade" is the crossfade's planner-facing alias and "fadeblack" the
// dip's — join_videos' names for the same two shapes, so the vocabulary
// transfers between the siblings.
var audioTransitions = []string{"crossfade", "fade", "dip", "fadeblack"}

// normalizeAudioTransition trims a planner-supplied transition name and maps
// the aliases onto the canonical kinds: "fade" → "crossfade", "fadeblack" →
// "dip". ok is false for anything else — the Validate hook turns that into a
// planner correction, and the executor refuses (a direct API path bypasses
// Validate).
func normalizeAudioTransition(name string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "crossfade", "fade":
		return "crossfade", true
	case "dip", "fadeblack":
		return "dip", true
	}
	return "", false
}

const (
	// joinAudioDefaultSampleRate and joinAudioDefaultChannels shape a
	// crossfaded join when no clip's sample rate or channel count could be
	// read (the byte sniff measures length only) — the video chain's 48 kHz
	// stereo.
	joinAudioDefaultSampleRate = 48000
	joinAudioDefaultChannels   = 2
)

// joinAudioClipFact is one staged audio clip's measured shape: what the
// crossfade builder needs to clamp the overlap and normalize every input onto
// a common sample rate and channel layout. Codec feeds the re-encode target;
// it is empty when only the byte sniff measured the clip.
type joinAudioClipFact struct {
	Duration   float64
	SampleRate int
	Channels   int
	Codec      string
}

// joinAudioClipFacts measures every staged input in sequence order. ok is
// false when ANY clip is unmeasurable: the overlap clamps to the shortest clip,
// and acrossfade silently drops a side shorter than the overlap (a 0.5s clip
// joined to a 3s one with a 1s crossfade renders the 3s clip alone) — the
// executor degrades to the plain concat join with a notice rather than
// encoding a graph that may lose a clip.
func joinAudioClipFacts(ctx context.Context, config AppConfig, inputs, sources []string) ([]joinAudioClipFact, bool) {
	facts := make([]joinAudioClipFact, 0, len(inputs))
	for i, input := range inputs {
		fact, ok := joinAudioClipFactFor(ctx, config, input, sources[i])
		if !ok {
			return nil, false
		}
		facts = append(facts, fact)
	}
	return facts, true
}

// joinAudioClipFactFor measures one staged clip: ffprobe answers for any
// container (codec, rate, channels, duration); the pure-Go sniff
// (mediasniff.AudioDuration — WAV, MP3, FLAC, OGG, M4A, ADTS) covers the length when
// ffprobe is absent, leaving the shape to the defaults.
func joinAudioClipFactFor(ctx context.Context, config AppConfig, input, sourceDataURL string) (joinAudioClipFact, bool) {
	if _, ok := resolveLocalFFprobeBinary(config); ok {
		if probe, err := probeStagedMedia(ctx, config, input, "audio"); err == nil && probe.Duration > 0 {
			return joinAudioClipFact{
				Duration:   probe.Duration,
				SampleRate: probe.SampleRate,
				Channels:   probe.Channels,
				Codec:      probe.AudioCodec,
			}, true
		}
	}
	if data, _, err := decodeMediaDataURL(sourceDataURL); err == nil {
		if seconds, ok := mediasniff.AudioDuration(data); ok {
			return joinAudioClipFact{Duration: seconds}, true
		}
	}
	return joinAudioClipFact{}, false
}

// joinAudioTransitionPlan is everything a transitioned join's ffmpeg
// invocation needs, plus the decisions the executor turns into notices.
// SampleRate/Channels are the shape every input was normalized onto. Seconds is
// the per-junction transition length after clamping; OutputSeconds the
// rendered length (a crossfade shortens the clips' sum by one overlap per
// junction, a dip keeps it).
type joinAudioTransitionPlan struct {
	FilterComplex string
	Seconds       float64
	SampleRate    int
	Channels      int
	Clamped       bool
	Normalized    bool
	Defaulted     bool
	OutputSeconds float64
}

// joinAudioOutputShape picks the sample rate and channel count every input of
// a transitioned join is normalized onto — the FIRST clip's, both acrossfade
// and the concat filter need one shape across their inputs — and reports
// whether any measured clip differed (normalized) or the first clip reported
// no shape at all (defaulted to the video chain's 48 kHz stereo; the byte
// sniff measures length only).
func joinAudioOutputShape(clips []joinAudioClipFact) (sampleRate, channels int, normalized, defaulted bool) {
	sampleRate, channels = clips[0].SampleRate, clips[0].Channels
	if sampleRate <= 0 || channels <= 0 {
		return joinAudioDefaultSampleRate, joinAudioDefaultChannels, false, true
	}
	for _, clip := range clips[1:] {
		if clip.SampleRate > 0 && clip.Channels > 0 && (clip.SampleRate != sampleRate || clip.Channels != channels) {
			return sampleRate, channels, true, false
		}
	}
	return sampleRate, channels, false, false
}

// shortestJoinAudioClip is the shortest measured duration among the clips —
// what both transition clamps measure against.
func shortestJoinAudioClip(clips []joinAudioClipFact) float64 {
	shortest := clips[0].Duration
	for _, clip := range clips[1:] {
		if clip.Duration < shortest {
			shortest = clip.Duration
		}
	}
	return shortest
}

// joinAudioTransitionsFilterGraph lays out a crossfaded join: one equal-power
// acrossfade per junction (acrossfadeFilter), every input first normalized
// onto the FIRST clip's sample rate
// and channel layout (acrossfade negotiates one shape for both sides, so a
// 44.1 kHz clip meeting a 48 kHz one would otherwise resample implicitly to
// whichever the graph picked), and the output pinned to that shape. When the
// first clip reports no shape (the byte sniff measures length only) the chain
// lands on 48 kHz stereo. The overlap clamps to half the shortest clip — a
// middle clip gives one overlap at each end, and acrossfade silently drops a
// side shorter than the overlap.
func joinAudioTransitionsFilterGraph(clips []joinAudioClipFact, requestedSeconds float64) joinAudioTransitionPlan {
	seconds := requestedSeconds
	if seconds <= 0 {
		seconds = joinTransitionsDefaultSeconds
	}
	plan := joinAudioTransitionPlan{Seconds: seconds}
	if maxSeconds := shortestJoinAudioClip(clips) / 2; plan.Seconds > maxSeconds {
		plan.Seconds = maxSeconds
		plan.Clamped = true
	}
	plan.SampleRate, plan.Channels, plan.Normalized, plan.Defaulted = joinAudioOutputShape(clips)
	shape := fmt.Sprintf("aformat=sample_rates=%d:channel_layouts=%s", plan.SampleRate, audioChannelLayout(plan.Channels))
	secondsText := formatPlaybackSpeed(plan.Seconds)
	chain := make([]string, 0, 2*len(clips))
	for i := range clips {
		chain = append(chain, fmt.Sprintf("[%d:a]%s[ain%d]", i, shape, i))
	}
	// From the second junction on, the chain's left input is the previous
	// junction's output, not the raw clip.
	for i := 0; i < len(clips)-1; i++ {
		left := fmt.Sprintf("ain%d", i)
		if i > 0 {
			left = fmt.Sprintf("ax%d", i)
		}
		chain = append(chain, fmt.Sprintf("[%s][ain%d]%s[ax%d]", left, i+1, acrossfadeFilter(secondsText), i+1))
	}
	last := len(clips) - 1
	chain = append(chain, fmt.Sprintf("[ax%d]%s[aout]", last, shape))
	total := 0.0
	for _, clip := range clips {
		total += clip.Duration
	}
	plan.OutputSeconds = total - float64(last)*plan.Seconds
	plan.FilterComplex = strings.Join(chain, ";")
	return plan
}

// joinAudioDipFilterGraph lays out a dip-to-silence join — the audio analog of
// xfade's fadeblack, and the junction form of transform_audio's fades: at
// every cut the outgoing clip fades to silence over half the transition and
// the incoming clip rises from silence over the other half, then the clips
// are concatenated with NO overlap, so the recording keeps the clips'
// combined length where a crossfade shortens it. Each clip's edges carry only
// the fades its junctions need — the first clip fades out alone, the last
// fades in alone, the recording's own start and end stay untouched (those
// are transform_audio's). Every input is normalized onto the first clip's
// shape (the concat filter refuses mismatched inputs, the reason acrossfade
// needed it too); the transition clamps to the shortest clip, since a middle
// clip carries a half-fade at each end and the two must fit inside it. The
// afade stages are audioFadeFilters' — the default linear curve, for the same
// reason the single-clip fades use it: nothing is summed through a dip.
func joinAudioDipFilterGraph(clips []joinAudioClipFact, requestedSeconds float64) joinAudioTransitionPlan {
	seconds := requestedSeconds
	if seconds <= 0 {
		seconds = joinTransitionsDefaultSeconds
	}
	plan := joinAudioTransitionPlan{Seconds: seconds}
	if shortest := shortestJoinAudioClip(clips); plan.Seconds > shortest {
		plan.Seconds = shortest
		plan.Clamped = true
	}
	plan.SampleRate, plan.Channels, plan.Normalized, plan.Defaulted = joinAudioOutputShape(clips)
	shape := fmt.Sprintf("aformat=sample_rates=%d:channel_layouts=%s", plan.SampleRate, audioChannelLayout(plan.Channels))
	half := plan.Seconds / 2
	last := len(clips) - 1
	chain := make([]string, 0, len(clips)+1)
	var labels strings.Builder
	total := 0.0
	for i, clip := range clips {
		var edges fadePlan
		if i > 0 {
			edges.In = half
		}
		if i < last {
			edges.Out, edges.OutStart = half, clip.Duration-half
		}
		stages := append([]string{shape}, audioFadeFilters(edges)...)
		chain = append(chain, fmt.Sprintf("[%d:a]%s[ain%d]", i, strings.Join(stages, ","), i))
		fmt.Fprintf(&labels, "[ain%d]", i)
		total += clip.Duration
	}
	chain = append(chain, fmt.Sprintf("%sconcat=n=%d:v=0:a=1[aout]", labels.String(), len(clips)))
	plan.OutputSeconds = total
	plan.FilterComplex = strings.Join(chain, ";")
	return plan
}

// audioChannelLayout names a channel count for aformat: ffmpeg's mono/stereo
// for the common pair, else the "<n>c" default-layout spelling.
func audioChannelLayout(channels int) string {
	switch channels {
	case 1:
		return "mono"
	case 2:
		return "stereo"
	default:
		return fmt.Sprintf("%dc", channels)
	}
}

// audioShapePhrase renders a sample rate and channel count for a notice
// ("44.1 kHz stereo", "48 kHz mono", "22.05 kHz 6-channel").
func audioShapePhrase(sampleRate, channels int) string {
	rate := strconv.FormatFloat(float64(sampleRate)/1000, 'f', -1, 64) + " kHz"
	switch channels {
	case 1:
		return rate + " mono"
	case 2:
		return rate + " stereo"
	default:
		return fmt.Sprintf("%s %d-channel", rate, channels)
	}
}

// ffmpegJoinAudioTransitionArgs assembles a transitioned join's invocation:
// the clips' -i args, the graph (crossfade or dip), the mapped output, and the
// re-encode target derived from the first clip — a filtered join cannot
// stream-copy, and the concat demuxer is not involved at all.
func ffmpegJoinAudioTransitionArgs(inputs []string, plan joinAudioTransitionPlan, codecArgs []string, output string) []string {
	args := make([]string, 0, 2*len(inputs)+len(codecArgs)+5)
	for _, input := range inputs {
		args = append(args, "-i", input)
	}
	args = append(args, "-filter_complex", plan.FilterComplex, "-map", "[aout]")
	args = append(args, codecArgs...)
	return append(args, output)
}

// parseXFadeTransitions reads the transition names out of `ffmpeg -h
// filter=xfade`: under the "transition" option line, each enum value prints
// as "<name>  <int>  <flags>  <description>", and the block ends at the next
// option ("duration", "offset"). Empty on anything unexpected — the callers
// treat an unparsable help output as "capability unknown" and stand down.
func parseXFadeTransitions(helpOutput []byte) []string {
	names := []string{}
	inValues := false
	for _, line := range strings.Split(string(helpOutput), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if !inValues {
			if strings.HasPrefix(trimmed, "transition") {
				inValues = true
			}
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) >= 3 && isXFadeValueLine(fields) {
			names = append(names, fields[0])
			continue
		}
		break
	}
	return names
}

// xfadeValueNameShape matches an enum value's name column in the xfade help
// output ("fade", "circleopen").
var xfadeValueNameShape = regexp.MustCompile(`^[a-z][a-z0-9]*$`)

// isXFadeValueLine recognizes one enum value row: a lowercase name, an
// integer ordinal, then ffmpeg's per-context flags ("..FVA.......").
func isXFadeValueLine(fields []string) bool {
	if !xfadeValueNameShape.MatchString(fields[0]) {
		return false
	}
	_, err := strconv.Atoi(fields[1])
	return err == nil
}

// parseFFmpegVersion reads the version out of `ffmpeg -version`'s first line
// ("ffmpeg version 7.1.1 Copyright ..."); some builds prefix the number with
// an 'n' (git checkouts). Empty on anything unexpected.
func parseFFmpegVersion(versionOutput []byte) string {
	first := strings.SplitN(string(versionOutput), "\n", 2)[0]
	fields := strings.Fields(first)
	if len(fields) >= 3 && fields[0] == "ffmpeg" && fields[1] == "version" {
		return strings.TrimPrefix(fields[2], "n")
	}
	return ""
}

// installedXFadeTransitions asks the resolved ffmpeg which transitions its
// xfade filter actually ships, plus its version. ok is false when ffmpeg is
// absent, could not run, or the help output did not parse — the join skips
// the capability check and lets ffmpeg validate the transition itself, and
// list_video_transitions reports the failure (fail-soft, like every probe).
func installedXFadeTransitions(ctx context.Context, config AppConfig) (transitions []string, version string, probeArgv []string, ok bool) {
	resolved, resolvedOK := resolveLocalFFmpegBinary(config)
	if !resolvedOK {
		return nil, "", nil, false
	}
	help, argv, err := runLocalMediaCLI(ctx, resolved, "ffmpeg", localFFmpegTimeout, []string{"-hide_banner", "-h", "filter=xfade"})
	if err != nil {
		return nil, "", nil, false
	}
	names := parseXFadeTransitions(help)
	if len(names) == 0 {
		return nil, "", nil, false
	}
	if out, _, err := runLocalMediaCLI(ctx, resolved, "ffmpeg", localFFmpegTimeout, []string{"-version"}); err == nil {
		version = parseFFmpegVersion(out)
	}
	return names, version, argv, true
}

// audioMP3FallbackArgs is the shared re-encode target for the audio tools'
// unknown-codec fallbacks (extract_audio's vocabulary: MP3 192kbps).
var audioMP3FallbackArgs = []string{"-c:a", "libmp3lame", "-b:a", "192k"}

// ffmpegSplitAudioArgs cuts a segment out of an audio file with stream copy —
// no re-encode, no quality loss. -ss/-t sit AFTER -i (output seeking): audio
// has no keyframes to snap to, and packet-boundary output seeking stays
// accurate even on VBR MP3s whose input seek would estimate by bitrate. -vn
// drops embedded cover art; -avoid_negative_ts make_zero keeps the cut's
// timestamps starting at zero. codecArgs (empty = -c:a copy) carries the
// unknown-mime fallback's MP3 re-encode.
func ffmpegSplitAudioArgs(input, startRaw string, durationSeconds float64, codecArgs []string, output string) []string {
	args := []string{"-i", input}
	if startRaw != "" {
		args = append(args, "-ss", startRaw)
	}
	if durationSeconds > 0 {
		args = append(args, "-t", strconv.FormatFloat(durationSeconds, 'f', -1, 64))
	}
	args = append(args, "-vn")
	if len(codecArgs) == 0 {
		args = append(args, "-c:a", "copy")
	} else {
		args = append(args, codecArgs...)
	}
	return append(args, "-avoid_negative_ts", "make_zero", output)
}

// ffmpegJoinAudioArgs concatenates audio files via the concat demuxer (listFile
// holds the clips in sequence order). copy keeps every stream byte-identical
// (requires matching codec, sample rate, and channel count); re-encode
// normalizes to the codec args the caller derived from the first clip.
func ffmpegJoinAudioArgs(listFile, output string, streamCopy bool, codecArgs []string) []string {
	args := []string{"-f", "concat", "-safe", "0", "-i", listFile, "-vn"}
	if streamCopy {
		args = append(args, "-c:a", "copy")
	} else {
		args = append(args, codecArgs...)
	}
	return append(args, output)
}

// ffmpegExtractAudioArgs pulls the audio track: copy streams the codec as-is
// into a matching container; convert re-encodes to MP3 192kbps — the safe
// output for any codec the copy containers cannot hold.
func ffmpegExtractAudioArgs(input, output string, streamCopy bool) []string {
	args := []string{"-i", input, "-vn"}
	if streamCopy {
		args = append(args, "-c:a", "copy")
	} else {
		args = append(args, "-c:a", "libmp3lame", "-b:a", "192k")
	}
	return append(args, output)
}

// ffmpegRemoveAudioArgs keeps the first video stream untouched and drops the
// audio: -map 0:v:0 pins the selection (default selection could otherwise
// drag a subtitle stream into a container that rejects it), -an removes the
// audio track, and the copy means no re-encode and no quality loss.
func ffmpegRemoveAudioArgs(input, output string) []string {
	return []string{"-i", input, "-map", "0:v:0", "-c:v", "copy", "-an", "-movflags", "+faststart", output}
}

// ffmpegConvertAudioArgs transcodes the whole input into the target format
// (codecArgs carry the encoder and bitrate). -vn drops embedded cover art —
// an MP3 with album art carries a video stream ffmpeg would otherwise try to
// mux into the output.
func ffmpegConvertAudioArgs(input, output string, codecArgs []string) []string {
	args := []string{"-i", input, "-vn"}
	args = append(args, codecArgs...)
	return append(args, output)
}

// ffmpegConvertVideoArgs transcodes the whole clip into the target container:
// codecArgs carry everything target-specific (video encoder + CRF, audio
// encoder + bitrate, faststart on the MP4 family), so the builder stays
// format-agnostic the way the audio one does.
func ffmpegConvertVideoArgs(input, output string, codecArgs []string) []string {
	args := []string{"-i", input}
	args = append(args, codecArgs...)
	return append(args, output)
}

// ffmpegTransformAudioArgs re-encodes a recording through an -af chain (the
// fades) into codecArgs' target — a filtered stream cannot stream-copy. -vn
// drops embedded cover art, the audio tools' shared idiom.
func ffmpegTransformAudioArgs(input, audioFilters string, codecArgs []string, output string) []string {
	args := []string{"-i", input, "-vn", "-af", audioFilters}
	args = append(args, codecArgs...)
	return append(args, output)
}

// ffmpegPadAudioArgs pads a recording through an -af silence chain onto a fixed
// total length: -t is an output option, so it caps the finished file at the
// target (apad emits silence in frame-sized packets and would otherwise run a
// packet past it). The executor refuses a source already at or past the target
// first — on its own -t would TRUNCATE that recording instead of padding it
// (verified on ffmpeg 9: a 7s clip comes out 5.000s). -vn drops embedded cover
// art, the audio tools' shared idiom.
func ffmpegPadAudioArgs(input, audioFilters string, targetSeconds float64, codecArgs []string, output string) []string {
	args := []string{"-i", input, "-vn", "-af", audioFilters, "-t", formatJoinSeconds(targetSeconds)}
	args = append(args, codecArgs...)
	return append(args, output)
}

// ffmpegReplaceAudioArgs lays audio under a video: video streams are copied
// when the output container holds them, otherwise re-encoded; audio always
// becomes AAC (uniform, plays everywhere); -shortest ends the output when the
// shorter input ends.
func ffmpegReplaceAudioArgs(video, audio string, copyVideo bool, output string) []string {
	args := []string{"-i", video, "-i", audio, "-map", "0:v:0", "-map", "1:a:0"}
	if copyVideo {
		args = append(args, "-c:v", "copy")
	} else {
		args = append(args, "-c:v", "libx264", "-preset", "veryfast", "-crf", "18")
	}
	return append(args, "-c:a", "aac", "-b:a", "192k", "-shortest", "-movflags", "+faststart", output)
}

// ffmpegTransformArgs applies -vf/-af filter chains with the house re-encode
// preset — geometry and speed filters cannot stream-copy, so every transform
// re-encodes. An empty chain is omitted (a speed-only transform passes just
// -af), since an empty filtergraph argument is a CLI error.
func ffmpegTransformArgs(input, videoFilters, audioFilters, output string) []string {
	args := []string{"-i", input}
	if videoFilters != "" {
		args = append(args, "-vf", videoFilters)
	}
	if audioFilters != "" {
		args = append(args, "-af", audioFilters)
	}
	return append(args,
		"-c:v", "libx264", "-preset", "veryfast", "-crf", "18",
		"-c:a", "aac", "-b:a", "192k", "-movflags", "+faststart", output)
}

// videoTransformFilters resolves one transform_video call into its -vf chain
// plus the op phrases for the summary, applying the ops in transform_image's
// order: aspectRatio crop (or, with mode blur/pad, the fill that lands the
// frame on a target-aspect canvas), then width/height resize, then rotate,
// then flip (rotation is not aspect-aware — it turns the finished frame), then
// the playback-speed rescale (setpts only touches timestamps, so it composes
// with any geometry). srcWidth and srcHeight are the source clip's dimensions
// and must be positive whenever aspectRatio or a fill mode is set; the other
// branches need no source geometry. With both width and height and no
// aspectRatio, the default cover idiom
// (force_original_aspect_ratio=increase + crop) lands on exactly those pixels
// while center-trimming the overflowing side — mode blur/pad instead contains
// the frame on exactly those pixels and fills the remainder. The shape is
// never stretched.
func videoTransformFilters(call HarnessToolCall, srcWidth, srcHeight int) (string, []string) {
	var chain []string
	var ops []string
	aspect := strings.TrimSpace(call.AspectRatio)
	mode := strings.TrimSpace(call.Mode)
	fill := transformFillMode(call)
	if aspect != "" {
		aspectWidth, aspectHeight, _ := parseAspectRatio(aspect)
		if fill {
			canvasWidth, canvasHeight := aspectFillDimensions(srcWidth, srcHeight, aspectWidth, aspectHeight)
			canvasWidth, canvasHeight = evenDown(canvasWidth), evenDown(canvasHeight)
			chain = append(chain, fillFilterChain(mode, srcWidth, srcHeight, canvasWidth, canvasHeight))
			ops = append(ops, fillOpPhrase(mode, aspect, canvasWidth, canvasHeight))
		} else {
			cropWidth, cropHeight := aspectCropDimensions(srcWidth, srcHeight, aspectWidth, aspectHeight)
			cropWidth, cropHeight = evenDown(cropWidth), evenDown(cropHeight)
			chain = append(chain, fmt.Sprintf("crop=%d:%d", cropWidth, cropHeight))
			ops = append(ops, fmt.Sprintf("cropped to %s (center %dx%d)", aspect, cropWidth, cropHeight))
		}
	}
	switch {
	case call.Width > 0 && call.Height > 0:
		if fill && aspect == "" {
			// The fill already names the exact canvas, so no separate resize
			// phrase — the frame was contained onto exactly these pixels.
			chain = append(chain, fillFilterChain(mode, srcWidth, srcHeight, call.Width, call.Height))
			ops = append(ops, fillOpPhrase(mode, "", call.Width, call.Height))
		} else {
			if aspect == "" {
				chain = append(chain, fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=increase,crop=%d:%d",
					call.Width, call.Height, call.Width, call.Height))
			} else {
				chain = append(chain, fmt.Sprintf("scale=%d:%d", call.Width, call.Height))
			}
			ops = append(ops, fmt.Sprintf("resized to %dx%d", call.Width, call.Height))
		}
	case call.Width > 0:
		chain = append(chain, fmt.Sprintf("scale=%d:-2", call.Width))
		ops = append(ops, fmt.Sprintf("resized to %d pixels wide", call.Width))
	case call.Height > 0:
		chain = append(chain, fmt.Sprintf("scale=-2:%d", call.Height))
		ops = append(ops, fmt.Sprintf("resized to %d pixels tall", call.Height))
	}
	switch call.Rotate {
	case 90:
		chain = append(chain, "transpose=1")
		ops = append(ops, "rotated 90° clockwise")
	case 180:
		chain = append(chain, "transpose=1,transpose=1")
		ops = append(ops, "rotated 180°")
	case 270:
		chain = append(chain, "transpose=2")
		ops = append(ops, "rotated 270° clockwise")
	}
	switch strings.TrimSpace(call.Flip) {
	case "horizontal":
		chain = append(chain, "hflip")
		ops = append(ops, "flipped horizontal")
	case "vertical":
		chain = append(chain, "vflip")
		ops = append(ops, "flipped vertical")
	}
	if call.Speed != 0 {
		chain = append(chain, "setpts=PTS/"+formatPlaybackSpeed(call.Speed))
		ops = append(ops, formatPlaybackSpeed(call.Speed)+"x playback speed")
	}
	return strings.Join(chain, ","), ops
}

// formatPlaybackSpeed renders a playback multiplier in its shortest exact form
// (3, 0.5, 1.75) for both the setpts expression and the op phrase.
func formatPlaybackSpeed(speed float64) string {
	return strconv.FormatFloat(speed, 'f', -1, 64)
}

// formatFilterFPS renders a frame rate for the fps filter: six significant
// digits absorb avg_frame_rate's rational-rate expansion (30000/1001 reads
// 29.97, not 29.97002997002997) while staying exact for the common rates.
// Both sides of an xfade get the same normalized rate, so the rounding never
// splits the chain.
func formatFilterFPS(fps float64) string {
	return strconv.FormatFloat(fps, 'g', 6, 64)
}

// atempoChain decomposes a playback multiplier into atempo filter instances,
// each inside the filter's [0.5, 2.0] tempo envelope — one instance tops out
// at 2x, so a 3x speedup or a 0.25x crawl needs a chain. atempo changes tempo
// without shifting pitch, keeping the audio in sync with the setpts-rescaled
// video. speed must be positive and within transform_video's validated range.
func atempoChain(speed float64) string {
	stages := []string{}
	for speed > 2.0 {
		stages = append(stages, "atempo=2.0")
		speed /= 2.0
	}
	for speed < 0.5 {
		stages = append(stages, "atempo=0.5")
		speed /= 0.5
	}
	return strings.Join(append(stages, "atempo="+formatPlaybackSpeed(speed)), ",")
}

// videoPortionSpeedFilterComplex builds the single-invocation filter_complex
// behind a portion speed change: the head before startSec, the
// [startSec, endSec) middle rescaled by speed, and (when endBounded) the tail
// from endSec are trimmed, timestamp-reset, and concatenated — concat requires
// each segment to start at zero, hence the per-segment PTS-STARTPTS resets,
// and the middle's audio rides the same atempo chain as a whole-clip change so
// it stays pitch-preserved and in sync. hasAudio selects the atrim/asetpts
// chains (referencing [0:a] on a silent clip is a filtergraph error);
// outputFilters (crop/scale/rotate/flip from videoTransformFilters, plus any
// fade stages) is applied to the joined output, so shape ops and fades cover
// the whole clip; outputAudioFilters (the afade stages) likewise runs on the
// joined audio. The final video label is always [vout]; the audio label is
// [acat] straight off the concat, or [aout] when outputAudioFilters ran — the
// args builder maps whichever applies.
func videoPortionSpeedFilterComplex(outputFilters string, startSec, endSec float64, endBounded, hasAudio bool, speed float64, outputAudioFilters string) string {
	segments := 1
	if startSec > 0 {
		segments++
	}
	if endBounded {
		segments++
	}
	speedExpr := "(PTS-STARTPTS)/" + formatPlaybackSpeed(speed)
	var parts []string
	var labels strings.Builder
	// Head: [clip start, startSec) at normal speed.
	if startSec > 0 {
		bound := "end=" + formatPlaybackSpeed(startSec)
		parts = append(parts, "[0:v]trim="+bound+",setpts=PTS-STARTPTS[v0]")
		labels.WriteString("[v0]")
		if hasAudio {
			parts = append(parts, "[0:a]atrim="+bound+",asetpts=PTS-STARTPTS[a0]")
			labels.WriteString("[a0]")
		}
	}
	// Middle: [startSec, endSec) rescaled by speed (to the clip's end when
	// endBounded is false).
	middleBound := "start=" + formatPlaybackSpeed(startSec)
	if endBounded {
		middleBound += ":end=" + formatPlaybackSpeed(endSec)
	}
	parts = append(parts, "[0:v]trim="+middleBound+",setpts="+speedExpr+"[v1]")
	labels.WriteString("[v1]")
	if hasAudio {
		parts = append(parts, "[0:a]atrim="+middleBound+",asetpts="+speedExpr+","+atempoChain(speed)+"[a1]")
		labels.WriteString("[a1]")
	}
	// Tail: [endSec, clip end) at normal speed.
	if endBounded {
		bound := "start=" + formatPlaybackSpeed(endSec)
		parts = append(parts, "[0:v]trim="+bound+",setpts=PTS-STARTPTS[v2]")
		labels.WriteString("[v2]")
		if hasAudio {
			parts = append(parts, "[0:a]atrim="+bound+",asetpts=PTS-STARTPTS[a2]")
			labels.WriteString("[a2]")
		}
	}
	concat := labels.String() + "concat=n=" + strconv.Itoa(segments) + ":v=1:a="
	if hasAudio {
		concat += "1"
	} else {
		concat += "0"
	}
	if outputFilters == "" {
		concat += "[vout]"
	} else {
		concat += "[vcat]"
	}
	if hasAudio {
		concat += "[acat]"
	}
	parts = append(parts, concat)
	if outputFilters != "" {
		parts = append(parts, "[vcat]"+outputFilters+"[vout]")
	}
	if hasAudio && outputAudioFilters != "" {
		parts = append(parts, "[acat]"+outputAudioFilters+"[aout]")
	}
	return strings.Join(parts, ";")
}

// ffmpegPortionSpeedArgs runs a portion speed change's filter_complex with the
// house re-encode preset. Every segment re-encodes once into uniform streams —
// the concat filter cannot stream-copy, so the normal-speed head and tail are
// re-encoded too. audioFiltered maps the [aout] label a post-concat audio
// chain (the fades) produced instead of the concat's own [acat].
func ffmpegPortionSpeedArgs(input, filterComplex string, hasAudio, audioFiltered bool, output string) []string {
	args := []string{"-i", input, "-filter_complex", filterComplex, "-map", "[vout]"}
	if hasAudio {
		if audioFiltered {
			args = append(args, "-map", "[aout]")
		} else {
			args = append(args, "-map", "[acat]")
		}
	}
	return append(args,
		"-c:v", "libx264", "-preset", "veryfast", "-crf", "18",
		"-c:a", "aac", "-b:a", "192k", "-movflags", "+faststart", output)
}

// portionSpeedPhrase renders the op phrase for a portion speed change:
// "3x playback speed from 10s to 20s", with "the start"/"the end" for the
// open bounds.
func portionSpeedPhrase(startSec, endSec float64, endBounded bool, speed float64) string {
	startLabel := "the start"
	if startSec > 0 {
		startLabel = formatPlaybackSpeed(startSec) + "s"
	}
	endLabel := "the end"
	if endBounded {
		endLabel = formatPlaybackSpeed(endSec) + "s"
	}
	return fmt.Sprintf("%sx playback speed from %s to %s", formatPlaybackSpeed(speed), startLabel, endLabel)
}

// transformVideoClipFacts resolves what a duration-dependent transform needs
// from the attached clip: its total duration (to validate portion bounds and
// clamp an end past the clip, or to place a fade-out) and whether it carries
// audio (the filter_complex must not reference [0:a] on a silent clip).
// ffprobe answers both for any container; the MP4 box sniff (mvhd duration, a
// 'soun' trak) covers generation outputs when ffprobe is unavailable — the
// same fallback shape as the aspect crop's dimension resolution. purpose names
// the operation in the error ("the portion speed change", "the fade out").
func transformVideoClipFacts(ctx context.Context, config AppConfig, input, sourceDataURL, purpose string) (float64, bool, error) {
	if _, ok := resolveLocalFFprobeBinary(config); ok {
		if probe, err := probeStagedMedia(ctx, config, input, "video"); err == nil && probe.Duration > 0 {
			return probe.Duration, probe.AudioCodec != "", nil
		}
	}
	if data, _, err := decodeMediaDataURL(sourceDataURL); err == nil {
		if seconds, ok := mediasniff.MP4Duration(data); ok {
			return seconds, mediasniff.MP4HasAudioTrack(data), nil
		}
	}
	return 0, false, fmt.Errorf("transform_video could not read the attached clip's duration for %s — ffprobe is unavailable and the clip is not a readable MP4", purpose)
}

// portionOutputDuration is the rendered length of a portion speed change: the
// normal-speed head and tail plus the middle divided by the speed — what a
// fade-out on that output is timed against.
func portionOutputDuration(startSec, endSec float64, endBounded bool, duration, speed float64) float64 {
	middleEnd := duration
	if endBounded {
		middleEnd = endSec
	}
	output := startSec + (middleEnd-startSec)/speed
	if endBounded {
		output += duration - endSec
	}
	return output
}

// ---------------------------------------------------------------------------
// Single-clip fades
// ---------------------------------------------------------------------------

// Single-clip fade bounds. The floor matches the join transitions' (anything
// shorter is a cut); the ceiling is three times theirs because a lone clip's
// fade legitimately runs long — a 20s tail-out on a music track is ordinary,
// where a 20s overlap between two joined clips would swallow both.
const (
	fadeMinSeconds = 0.1
	fadeMaxSeconds = 30.0
)

// normalizeFadeTarget resolves transform_video's fadeTarget: "both" (the
// default — picture to/from black and soundtrack to/from silence together, the
// fade-to-black every editor means), "video" (picture only; the sound keeps
// playing), or "audio" (dip the sound; the picture stays). ok is false for
// anything else — Validate turns that into a planner correction.
func normalizeFadeTarget(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "both":
		return "both", true
	case "video":
		return "video", true
	case "audio":
		return "audio", true
	}
	return "", false
}

// validateFadeParams is the Validate fragment the fade-capable tools share:
// each fade, when set, must sit inside [fadeMinSeconds, fadeMaxSeconds].
func validateFadeParams(prefix, tool string, call HarnessToolCall) []string {
	for _, fade := range []struct {
		name  string
		value float64
	}{{"fadeIn", call.FadeIn}, {"fadeOut", call.FadeOut}} {
		if fade.value != 0 && (fade.value < fadeMinSeconds || fade.value > fadeMaxSeconds) {
			return []string{fmt.Sprintf("%s.%s must be between %v and %v seconds for %s", prefix, fade.name, fadeMinSeconds, fadeMaxSeconds, tool)}
		}
	}
	return nil
}

// fadePlan is a single-clip fade pair resolved against the OUTPUT timeline:
// In/Out are the fade lengths after clamping and OutStart is where the
// fade-out begins (output duration minus Out). ffmpeg's fade and afade take an
// absolute start time and have no end-relative form, which is why a fade-out
// needs the rendered duration. Clamped carries the notices for fades the clamp
// shortened.
type fadePlan struct {
	In       float64
	Out      float64
	OutStart float64
	Clamped  []string
}

// resolveFadePlan clamps each requested fade to half the output duration — a
// 5s fade-out on a 3s clip is an over-ask, not an error (the join transitions'
// clamp-to-half-the-shortest-clip stance) — and computes the fade-out's start.
// With no known duration (zero) the fades pass through unclamped: a fade-in
// alone starts at zero and needs no measurement, so the caller measures
// best-effort for it and only fails closed when a fade-out has nothing to be
// timed against.
func resolveFadePlan(fadeIn, fadeOut, outputDuration float64) fadePlan {
	plan := fadePlan{In: fadeIn, Out: fadeOut}
	if outputDuration <= 0 {
		return plan
	}
	limit := outputDuration / 2
	if plan.In > limit {
		plan.Clamped = append(plan.Clamped, fmt.Sprintf("the requested %ss fade in is longer than half the %ss output, so it was shortened to %ss.", formatJoinSeconds(fadeIn), formatJoinSeconds(outputDuration), formatJoinSeconds(limit)))
		plan.In = limit
	}
	if plan.Out > limit {
		plan.Clamped = append(plan.Clamped, fmt.Sprintf("the requested %ss fade out is longer than half the %ss output, so it was shortened to %ss.", formatJoinSeconds(fadeOut), formatJoinSeconds(outputDuration), formatJoinSeconds(limit)))
		plan.Out = limit
	}
	if plan.Out > 0 {
		plan.OutStart = outputDuration - plan.Out
	}
	return plan
}

// videoFadeFilters renders the fade stages for a video chain: fade=t=in from
// black over In seconds at the start, fade=t=out to black over Out seconds
// from OutStart. They go LAST on the chain so their times read the output
// timeline — after a setpts rescale, the frames already carry output stamps.
func videoFadeFilters(plan fadePlan) []string {
	var stages []string
	if plan.In > 0 {
		stages = append(stages, "fade=t=in:st=0:d="+formatJoinSeconds(plan.In))
	}
	if plan.Out > 0 {
		stages = append(stages, "fade=t=out:st="+formatJoinSeconds(plan.OutStart)+":d="+formatJoinSeconds(plan.Out))
	}
	return stages
}

// audioFadeFilters is videoFadeFilters' afade twin, on the default (linear)
// curve on purpose: the equal-power quarter-sine the crossfades use corrects
// the summed power of TWO signals through a blend, and a fade to silence sums
// nothing — the linear ramp is what every editor's "fade out" means.
func audioFadeFilters(plan fadePlan) []string {
	var stages []string
	if plan.In > 0 {
		stages = append(stages, "afade=t=in:st=0:d="+formatJoinSeconds(plan.In))
	}
	if plan.Out > 0 {
		stages = append(stages, "afade=t=out:st="+formatJoinSeconds(plan.OutStart)+":d="+formatJoinSeconds(plan.Out))
	}
	return stages
}

// fadeFilterChains renders the comma-joined fade chains transform_video
// appends to its video and audio filters, honoring the target: "video" leaves
// the audio chain empty, "audio" the video chain, "both" fills both.
func fadeFilterChains(plan fadePlan, target string) (videoChain, audioChain string) {
	if target != "audio" {
		videoChain = strings.Join(videoFadeFilters(plan), ",")
	}
	if target != "video" {
		audioChain = strings.Join(audioFadeFilters(plan), ",")
	}
	return videoChain, audioChain
}

// appendFilterChain joins two comma-separated filter chains, either of which
// may be empty — an empty filtergraph argument is a CLI error, so the result
// is empty only when both are.
func appendFilterChain(chain, more string) string {
	switch {
	case chain == "":
		return more
	case more == "":
		return chain
	}
	return chain + "," + more
}

// fadeOpPhrases renders the summary ops for a fade pair, naming what the
// target fades from/to: "faded in from black and silence over 1s", "faded out
// to silence over 2s".
func fadeOpPhrases(plan fadePlan, target string) []string {
	edge := "black and silence"
	switch target {
	case "video":
		edge = "black"
	case "audio":
		edge = "silence"
	}
	var ops []string
	if plan.In > 0 {
		ops = append(ops, fmt.Sprintf("faded in from %s over %ss", edge, formatJoinSeconds(plan.In)))
	}
	if plan.Out > 0 {
		ops = append(ops, fmt.Sprintf("faded out to %s over %ss", edge, formatJoinSeconds(plan.Out)))
	}
	return ops
}

// clipDurationForEqualIntervals resolves the attached clip's duration for an
// ffmpeg tool's equal-interval batch form (count without at): ffprobe answers
// for any container; the MP4 box sniff (mvhd) covers generation outputs when
// ffprobe is unavailable — the same fallback shape as
// transformVideoClipFacts. The error names the calling tool and its
// explicit-at escape so the planner can repair into a timestamp list instead
// of retrying the same call.
func clipDurationForEqualIntervals(ctx context.Context, config AppConfig, input, sourceDataURL, tool string) (float64, error) {
	if _, ok := resolveLocalFFprobeBinary(config); ok {
		if probe, err := probeStagedMedia(ctx, config, input, "video"); err == nil && probe.Duration > 0 {
			return probe.Duration, nil
		}
	}
	if data, _, err := decodeMediaDataURL(sourceDataURL); err == nil {
		if seconds, ok := mediasniff.MP4Duration(data); ok {
			return seconds, nil
		}
	}
	return 0, fmt.Errorf(`%s could not read the clip's duration for the equal-interval capture (ffprobe is unavailable and the clip is not a readable MP4) — capture explicit timestamps instead, e.g. {"name":"%s","at":"0,30,60"}`, tool, tool)
}

// aspectCorrection describes an anamorphic clip: frames stored at
// StoredWidth×StoredHeight, displayed at DisplayWidth×DisplayHeight by
// players stretching non-square pixels. SampleAspectRatio and
// DisplayAspectRatio carry ffprobe's strings when it answered (empty on the
// MP4-sniff path, which only sees the two sizes).
type aspectCorrection struct {
	StoredWidth        int
	StoredHeight       int
	DisplayWidth       int
	DisplayHeight      int
	SampleAspectRatio  string
	DisplayAspectRatio string
}

// screenshotAspectCorrection resolves whether the attached clip is
// anamorphic — frames stored at one size, displayed at another — and the
// display size screenshots must be resampled to (a raw frame dump carries
// the squeezed storage size, and JPEG has no aspect metadata to fix it at
// view time). ffprobe's sample_aspect_ratio answers for any container;
// without ffprobe the MP4 sniff compares tkhd's presentation size against
// the coded sample size in stsd — a difference is the container's own
// stretch. A 90°/270° rotation swaps the display axes (the stretch rotates
// with the frame, and ffmpeg auto-rotates the captured frame before the
// resample). Fail-soft: ok false means square pixels, nothing readable, or
// no way to check — capture proceeds untouched rather than failing.
func screenshotAspectCorrection(ctx context.Context, config AppConfig, input, sourceDataURL string) (aspectCorrection, bool) {
	if _, ok := resolveLocalFFprobeBinary(config); ok {
		if probe, err := probeStagedMedia(ctx, config, input, "video"); err == nil {
			num, den, _ := parseVideoRational(probe.SampleAspectRatio)
			if displayWidth, displayHeight, stretched := anamorphicDisplayDimensions(probe.Width, probe.Height, num, den); stretched {
				correction := aspectCorrection{
					StoredWidth:        probe.Width,
					StoredHeight:       probe.Height,
					DisplayWidth:       displayWidth,
					DisplayHeight:      displayHeight,
					SampleAspectRatio:  probe.SampleAspectRatio,
					DisplayAspectRatio: probe.DisplayAspectRatio,
				}
				if probe.Rotation%180 != 0 {
					correction.DisplayWidth, correction.DisplayHeight = displayHeight, displayWidth
				}
				return correction, true
			}
			return aspectCorrection{}, false
		}
	}
	if data, _, err := decodeMediaDataURL(sourceDataURL); err == nil {
		codedWidth, codedHeight, ok := mediasniff.MP4CodedVideoDimensions(data)
		if !ok {
			return aspectCorrection{}, false
		}
		storedWidth, storedHeight, ok := mediasniff.MP4VideoDimensions(data)
		if !ok {
			return aspectCorrection{}, false
		}
		displayWidth, displayHeight := int(math.Round(storedWidth)), int(math.Round(storedHeight))
		if displayWidth != codedWidth || displayHeight != codedHeight {
			correction := aspectCorrection{
				StoredWidth:   codedWidth,
				StoredHeight:  codedHeight,
				DisplayWidth:  displayWidth,
				DisplayHeight: displayHeight,
			}
			// The turn the ffprobe branch reads from rotation metadata rides
			// tkhd's matrix here: the presentation pair describes the on-side
			// frames, and ffmpeg turns them upright before the resample.
			if mediasniff.MP4VideoQuarterTurn(data) {
				correction.DisplayWidth, correction.DisplayHeight = displayHeight, displayWidth
			}
			return correction, true
		}
	}
	return aspectCorrection{}, false
}

// aspectCorrectionNotice renders the user-facing notice for a resampled
// capture: what the clip stores, what players show, and that the frames were
// captured at the display size. DisplayAspectRatio (ffprobe's "16:9") rides
// along when known.
func aspectCorrectionNotice(correction aspectCorrection) string {
	aspect := "non-square pixels"
	if correction.DisplayAspectRatio != "" {
		aspect += ", " + correction.DisplayAspectRatio
	}
	return fmt.Sprintf("the video stores frames at %dx%d and stretches them to %dx%d on playback (%s) — captured frames were resampled to the display size so they are not squeezed",
		correction.StoredWidth, correction.StoredHeight, correction.DisplayWidth, correction.DisplayHeight, aspect)
}

// evenDown floors a pixel count to the nearest even value — H.264's yuv420p
// chroma needs even dimensions, and a computed crop rect can land odd (a
// 1000x333 clip cropped to 1:1 is 333x333).
func evenDown(value int) int {
	return value - value%2
}

// containScaleDimensions scales width×height to the largest even-pixel frame
// that fits inside canvasWidth×canvasHeight without changing aspect — the
// fill modes' foreground. Truncation before evenDown keeps the frame inside
// the canvas even when the exact scale lands on a rounding boundary.
func containScaleDimensions(width, height, canvasWidth, canvasHeight int) (int, int) {
	if width <= 0 || height <= 0 || canvasWidth <= 0 || canvasHeight <= 0 {
		return width, height
	}
	scale := math.Min(float64(canvasWidth)/float64(width), float64(canvasHeight)/float64(height))
	fittedWidth := evenDown(int(float64(width) * scale))
	fittedHeight := evenDown(int(float64(height) * scale))
	if fittedWidth < 2 {
		fittedWidth = 2
	}
	if fittedHeight < 2 {
		fittedHeight = 2
	}
	return fittedWidth, fittedHeight
}

// transformFillMode reports whether the call's mode asks transform_video to
// fill the added canvas (blur/pad) instead of cropping it away.
func transformFillMode(call HarnessToolCall) bool {
	mode := strings.TrimSpace(call.Mode)
	return mode == "blur" || mode == "pad"
}

// fillFilterChain builds the blur/pad filter graph that lands a width×height
// source on a canvasWidth×canvasHeight canvas without cropping: the foreground
// is contained (even-pixel, aspect-preserving) and centered; blur fills the
// remaining canvas with an enlarged, heavily blurred copy of the frame (the
// standard vertical-video background), pad letterboxes with black bars. The
// graph's internal labels let it sit inside a longer -vf chain or a
// filter_complex segment — its input and output stay unlabeled.
func fillFilterChain(mode string, srcWidth, srcHeight, canvasWidth, canvasHeight int) string {
	fgWidth, fgHeight := containScaleDimensions(srcWidth, srcHeight, canvasWidth, canvasHeight)
	if mode == "pad" {
		return fmt.Sprintf("scale=%d:%d,pad=%d:%d:(ow-iw)/2:(oh-ih)/2",
			fgWidth, fgHeight, canvasWidth, canvasHeight)
	}
	sigma := canvasWidth / 40
	if canvasHeight < canvasWidth {
		sigma = canvasHeight / 40
	}
	if sigma < 10 {
		sigma = 10
	}
	return fmt.Sprintf("split=2[bg][fg];"+
		"[bg]scale=%d:%d:force_original_aspect_ratio=increase,crop=%d:%d,gblur=sigma=%d[bgf];"+
		"[fg]scale=%d:%d[fgf];"+
		"[bgf][fgf]overlay=(W-w)/2:(H-h)/2",
		canvasWidth, canvasHeight, canvasWidth, canvasHeight, sigma, fgWidth, fgHeight)
}

// fillOpPhrase renders the op phrase for a fill: "filled to 9:16 (1080x1920)
// with a blurred background" / "padded to 1080x1920 (black bars)". An empty
// aspect names a canvas that came from explicit width+height.
func fillOpPhrase(mode, aspect string, canvasWidth, canvasHeight int) string {
	shape := fmt.Sprintf("%dx%d", canvasWidth, canvasHeight)
	if aspect != "" {
		shape = fmt.Sprintf("%s (%s)", aspect, shape)
	}
	if mode == "pad" {
		return "padded to " + shape + " (black bars)"
	}
	return "filled to " + shape + " with a blurred background"
}

// concatListFileContents renders the concat demuxer's playlist: one
// "file '<path>'" line per clip, in sequence order. Single quotes in a path
// are escaped with the concat demuxer's quote-escaping idiom.
func concatListFileContents(paths []string) string {
	var builder strings.Builder
	for _, path := range paths {
		escaped := strings.ReplaceAll(path, "'", `'\''`)
		fmt.Fprintf(&builder, "file '%s'\n", escaped)
	}
	return builder.String()
}

// ---------------------------------------------------------------------------
// ffprobe: metadata for evidence and codec-aware decisions
// ---------------------------------------------------------------------------

// ToolProbeResult is probe_media's evidence payload: the compact facts of an
// attached clip. No media slices — everything rides the standard role:"tool"
// path verbatim (it is already small; the ffprobe JSON is parsed and
// projected, never passed through). The aspect fields surface anamorphic
// sources — frames stored at Width×Height but stretched on playback: pixels
// that aren't square (SampleAspectRatio "4:3" say), so players show
// DisplayWidth×DisplayHeight instead.
type ToolProbeResult struct {
	Kind               string  `json:"kind"`
	Duration           float64 `json:"durationSeconds"`
	Width              int     `json:"width,omitempty"`
	Height             int     `json:"height,omitempty"`
	FPS                float64 `json:"fps,omitempty"`
	VideoCodec         string  `json:"videoCodec,omitempty"`
	AudioCodec         string  `json:"audioCodec,omitempty"`
	SampleRate         int     `json:"sampleRate,omitempty"`
	Channels           int     `json:"channels,omitempty"`
	Format             string  `json:"format,omitempty"`
	BitRate            string  `json:"bitrate,omitempty"`
	SizeBytes          int64   `json:"sizeBytes,omitempty"`
	SampleAspectRatio  string  `json:"sampleAspectRatio,omitempty"`
	DisplayAspectRatio string  `json:"displayAspectRatio,omitempty"`
	DisplayWidth       int     `json:"displayWidth,omitempty"`
	DisplayHeight      int     `json:"displayHeight,omitempty"`
	Rotation           int     `json:"rotation,omitempty"`
	// Command records the executed ffprobe argv that produced these facts
	// (the CommandProvider contract).
	Command []string `json:"-"`
}

// ToolCommand names the executed argv of the local CLI run behind this result.
func (r ToolProbeResult) ToolCommand() []string { return r.Command }

// ffprobeSideData is the rotation-bearing subset of ffprobe's per-stream
// side_data_list entries.
type ffprobeSideData struct {
	Rotation float64 `json:"rotation"`
}

// ffprobeReport is the subset of ffprobe -show_format -show_streams JSON the
// tools consume.
type ffprobeReport struct {
	Format struct {
		Duration   string `json:"duration"`
		FormatName string `json:"format_name"`
		BitRate    string `json:"bit_rate"`
		Size       string `json:"size"`
	} `json:"format"`
	Streams []struct {
		CodecType          string            `json:"codec_type"`
		CodecName          string            `json:"codec_name"`
		Width              int               `json:"width"`
		Height             int               `json:"height"`
		AvgFrameRate       string            `json:"avg_frame_rate"`
		SampleAspectRatio  string            `json:"sample_aspect_ratio"`
		DisplayAspectRatio string            `json:"display_aspect_ratio"`
		SampleRate         string            `json:"sample_rate"`
		Channels           int               `json:"channels"`
		SideDataList       []ffprobeSideData `json:"side_data_list"`
		Tags               map[string]string `json:"tags"`
	} `json:"streams"`
}

// probeStagedMedia runs ffprobe over a staged media file and parses it into
// the compact ToolProbeResult. kind labels the clip for evidence ("video" or
// "audio").
func probeStagedMedia(ctx context.Context, config AppConfig, path, kind string) (ToolProbeResult, error) {
	output, probeArgv, err := runLocalFFprobe(ctx, config, []string{
		"-v", "error", "-print_format", "json", "-show_format", "-show_streams", path,
	})
	if err != nil {
		return ToolProbeResult{}, err
	}
	var report ffprobeReport
	if err := json.Unmarshal(output, &report); err != nil {
		return ToolProbeResult{}, fmt.Errorf("ffprobe output could not be parsed: %v: %s", err, truncateLocalToolOutput(output))
	}
	result := ToolProbeResult{Kind: kind, Format: report.Format.FormatName, BitRate: report.Format.BitRate, Command: probeArgv}
	if seconds, err := strconv.ParseFloat(strings.TrimSpace(report.Format.Duration), 64); err == nil {
		result.Duration = seconds
	}
	if size, err := strconv.ParseInt(strings.TrimSpace(report.Format.Size), 10, 64); err == nil {
		result.SizeBytes = size
	}
	for _, stream := range report.Streams {
		switch stream.CodecType {
		case "video":
			if result.VideoCodec == "" {
				result.VideoCodec = stream.CodecName
				result.Width = stream.Width
				result.Height = stream.Height
				result.FPS = parseFrameRate(stream.AvgFrameRate)
				result.Rotation = ffprobeRotation(stream.SideDataList, stream.Tags)
				// The aspect fields only carry the anomaly: SampleAspectRatio
				// reports for every clip with a known ratio (square included),
				// the display size only when it differs from the stored one.
				if num, den, ok := parseVideoRational(stream.SampleAspectRatio); ok && num > 0 {
					result.SampleAspectRatio = stream.SampleAspectRatio
					if displayWidth, displayHeight, stretched := anamorphicDisplayDimensions(stream.Width, stream.Height, num, den); stretched {
						result.DisplayAspectRatio = stream.DisplayAspectRatio
						result.DisplayWidth = displayWidth
						result.DisplayHeight = displayHeight
					}
				}
			}
		case "audio":
			if result.AudioCodec == "" {
				result.AudioCodec = stream.CodecName
			}
			if result.SampleRate == 0 {
				if rate, err := strconv.Atoi(strings.TrimSpace(stream.SampleRate)); err == nil {
					result.SampleRate = rate
				}
			}
			if result.Channels == 0 {
				result.Channels = stream.Channels
			}
		}
	}
	return result, nil
}

// parseVideoRational reads ffprobe's rational strings ("4:3", "1:1", "0:1")
// as integers. ok is false for anything that is not N:D with a nonzero D;
// num == 0 is ffprobe's "unknown" (0:1), which callers treat as square.
func parseVideoRational(value string) (num, den int, ok bool) {
	parts := strings.Split(strings.TrimSpace(value), ":")
	if len(parts) != 2 {
		return 0, 0, false
	}
	num, numErr := strconv.Atoi(strings.TrimSpace(parts[0]))
	den, denErr := strconv.Atoi(strings.TrimSpace(parts[1]))
	if numErr != nil || denErr != nil || den == 0 {
		return 0, 0, false
	}
	return num, den, true
}

// anamorphicDisplayDimensions computes the square-pixel display size of a
// frame stored width×height under a sample aspect ratio: displayWidth =
// round(width × num/den), height unchanged — SAR stretches width only. ok is
// false for square pixels (num == den), unknown or degenerate ratios, and a
// ratio that rounds back onto the stored width.
func anamorphicDisplayDimensions(width, height, num, den int) (displayWidth, displayHeight int, ok bool) {
	if width <= 0 || height <= 0 || num <= 0 || den <= 0 || num == den {
		return 0, 0, false
	}
	scaled := int(math.Round(float64(width) * float64(num) / float64(den)))
	if scaled <= 0 || scaled == width {
		return 0, 0, false
	}
	return scaled, height, true
}

// ffprobeRotation reads a stream's rotation metadata: modern ffprobe reports
// the display matrix's degrees in side_data_list, older builds a "rotate"
// tag. Upright (or unparseable) is 0.
func ffprobeRotation(sideData []ffprobeSideData, tags map[string]string) int {
	for _, data := range sideData {
		if data.Rotation != 0 {
			return int(math.Round(data.Rotation))
		}
	}
	if tagged := strings.TrimSpace(tags["rotate"]); tagged != "" {
		if degrees, err := strconv.ParseFloat(tagged, 64); err == nil && degrees != 0 {
			return int(math.Round(degrees))
		}
	}
	return 0
}

// parseFrameRate reads ffprobe's rational frame rate ("30000/1001", "25/1")
// as a float. Unparseable or degenerate values yield 0.
func parseFrameRate(rate string) float64 {
	parts := strings.Split(strings.TrimSpace(rate), "/")
	numerator, err := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	if err != nil {
		return 0
	}
	if len(parts) == 1 {
		return numerator
	}
	denominator, err := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
	if err != nil || denominator == 0 {
		return 0
	}
	return numerator / denominator
}

// concatCompatible reports whether two probed clips can be stream-copied into
// one concat output: same video codec, dimensions, frame rate, and audio
// codec. A missing video codec (audio-only clip) is never concat-copy-safe.
func concatCompatible(a, b ToolProbeResult) bool {
	if a.VideoCodec == "" || b.VideoCodec == "" {
		return false
	}
	return a.VideoCodec == b.VideoCodec &&
		a.Width == b.Width && a.Height == b.Height &&
		absFloat(a.FPS-b.FPS) < 0.01 &&
		a.AudioCodec == b.AudioCodec
}

// concatCompatibleAudio is the audio-file sibling: the concat demuxer's
// stream-copy join needs the same codec AND the same container timing shape —
// a 44.1kHz clip spliced into 48kHz plays sped-up/slowed-down, and a mono
// into stereo shifts every later clip. A clip without an audio stream (probe
// missed it) never copies, mirroring concatCompatible's video-codec guard.
func concatCompatibleAudio(a, b ToolProbeResult) bool {
	if a.AudioCodec == "" || b.AudioCodec == "" {
		return false
	}
	return a.AudioCodec == b.AudioCodec &&
		a.SampleRate == b.SampleRate &&
		a.Channels == b.Channels
}

// mp4Family reports whether a probed clip's container can hold copied H.264
// video (mp4/mov/m4v families — ffprobe reports "mov,mp4,m4a,3gp,3g2,mj2").
func mp4Family(format string) bool {
	return strings.Contains(format, "mp4") || strings.Contains(format, "mov") || strings.Contains(format, "m4v")
}

func absFloat(value float64) float64 {
	if value < 0 {
		return -value
	}
	return value
}

// ---------------------------------------------------------------------------
// Tool definitions
// ---------------------------------------------------------------------------

// screenshotVideoToolDefinition exposes screenshot_video: one or more frames
// of the attached video, as JPEGs attached to the reply. The batch forms are
// one call regardless of frame count — the plan cap is 3 calls per round, so
// "10 screenshots at equal intervals" as 10 calls is structurally unreachable
// (conv_8ba2eae289b5f884d7064b18: 3 of 10 frames, loop budget spent).
func screenshotVideoToolDefinition() HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "screenshot_video",
		Title:       "Screenshot video",
		Description: "Use this when the user asks to grab a frame, take a screenshot, still, or thumbnail of an attached video. Requires an attached video clip (one attached or @-mentioned this turn, or the conversation's newest video). at names the frame's timestamp — seconds (\"42\", \"12.5\") or clock (\"00:01:30\") — or \"end\" for the clip's final frame (the right form for a \"last frame\" screenshot ask; the count form can't express it), and may be a comma-separated list to capture several specific frames in ONE call (\"0,9.08,18.17\"). A timestamp at or past the clip's end — including the rounded duration probe_media reports, which includes the audio tail — captures the clip's final frame instead of failing, with a notice. count is the equal-interval batch form: omit at and set count to N to capture N frames spread evenly across the whole clip — the tool reads the duration itself, so prefer it for \"N screenshots/screenshots at equal intervals\" requests and plan it as a single call with no probe_media round. When both are set, at wins. Frames are captured at the clip's display size — a clip that stores frames squeezed and stretches them on playback (non-square pixels) is resampled so its frames come out correctly shaped. Each captured JPEG frame is attached to the assistant reply and becomes the conversation's newest image.",
		Example:     `{"name":"screenshot_video","at":"4.5"}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: screenshotVideoParamSchema(),
		Validate: func(prefix string, call HarnessToolCall) []string {
			at := strings.TrimSpace(call.At)
			if at == "" {
				if call.Count < 1 {
					return []string{prefix + ".at or .count is required for screenshot_video (the frame timestamp, or how many equal-interval frames to capture)"}
				}
				if call.Count > screenshotTimestampsCap {
					return []string{fmt.Sprintf("%s.count must be between 1 and %d for screenshot_video (capture more via multiple calls)", prefix, screenshotTimestampsCap)}
				}
				return nil
			}
			tokens := splitTimestampTokens(at)
			if len(tokens) == 0 {
				return []string{prefix + ".at is required for screenshot_video (the timestamp of the frame)"}
			}
			if len(tokens) > screenshotTimestampsCap {
				return []string{fmt.Sprintf("%s.at lists %d timestamps; screenshot_video captures at most %d per call", prefix, len(tokens), screenshotTimestampsCap)}
			}
			for _, token := range tokens {
				if !isEndTimestampToken(token) {
					if _, ok := parseMediaTimestamp(token); !ok {
						return []string{prefix + `.at must be a timestamp in seconds ("42") or clock ("00:01:30") for screenshot_video, or "end" for the clip's final frame, or a comma-separated list of them`}
					}
				}
			}
			return nil
		},
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			source := firstAttachedVideo(tools.AttachedVideos)
			if source == "" {
				return nil, "screenshot requires an attached video clip", errors.New("screenshot_video requires an attached video clip — ask the user to attach one first")
			}
			staging, err := os.MkdirTemp("", "atelier-ffmpeg-*")
			if err != nil {
				return nil, "screenshot failed", err
			}
			defer os.RemoveAll(staging)
			input, err := stageMediaDataURL(staging, "input", source)
			if err != nil {
				return nil, "screenshot failed", err
			}
			// Resolve the frame list: explicit timestamps in the planner's
			// order, or count frames spread evenly across the clip (the
			// duration read here, not by a probe_media round).
			at := strings.TrimSpace(call.At)
			var timestamps []string
			equalIntervals := false
			if at != "" {
				timestamps = splitTimestampTokens(at)
			} else {
				duration, err := clipDurationForEqualIntervals(ctx, tools.Config, input, source, "screenshot_video")
				if err != nil {
					return nil, "screenshot failed", err
				}
				timestamps = equalIntervalTimestamps(duration, call.Count)
				equalIntervals = true
			}
			// Anamorphic capture correction: a clip that stores frames squeezed
			// and stretches them on playback must be resampled to its display
			// size, or every frame comes out squeezed. Fail-soft — the capture
			// itself must never fail over this check.
			correction, aspectCorrected := screenshotAspectCorrection(ctx, tools.Config, input, source)
			images := make([]string, 0, len(timestamps))
			var missed []string
			var endSubstituted []string
			var captureArgv []string
			for i, timestamp := range timestamps {
				framePath := filepath.Join(staging, fmt.Sprintf("frame_%02d.jpg", i+1))
				data, argv, finalFrame, captureErr := captureFrameAtTimestamp(ctx, tools.Config, input, timestamp, framePath, correction.DisplayWidth, correction.DisplayHeight)
				if captureErr == nil {
					images = append(images, "data:image/jpeg;base64,"+base64.StdEncoding.EncodeToString(data))
					if captureArgv == nil {
						captureArgv = argv
					}
					if finalFrame && !isEndTimestampToken(timestamp) {
						endSubstituted = append(endSubstituted, timestamp)
					}
				}
				if captureErr != nil {
					// A single-frame call keeps the historical hard error; in a
					// batch, one bad timestamp (the final-frame fallback already
					// tried) must not discard the frames that did capture.
					if len(timestamps) == 1 {
						return nil, "screenshot failed", fmt.Errorf("ffmpeg produced no frame at %s: %v", timestamp, captureErr)
					}
					missed = append(missed, timestamp)
				}
			}
			if len(images) == 0 {
				return nil, "screenshot failed", fmt.Errorf("ffmpeg produced no frames at %s", screenshotTimestampsPhrase(timestamps))
			}
			prompt := "frame at " + timestamps[0]
			summary := fmt.Sprintf("captured the frame at %s from the attached video with ffmpeg", timestamps[0])
			if isEndTimestampToken(timestamps[0]) {
				prompt = "the clip's final frame"
				summary = "captured the clip's final frame from the attached video with ffmpeg"
			}
			if len(timestamps) > 1 {
				prompt = fmt.Sprintf("%d frames at %s", len(timestamps), screenshotTimestampsPhrase(timestamps))
				summary = fmt.Sprintf("captured %d of %d frames from the attached video with ffmpeg", len(images), len(timestamps))
				if equalIntervals {
					summary = fmt.Sprintf("captured %d of %d frames at equal intervals across the attached video with ffmpeg", len(images), len(timestamps))
				}
			}
			var notices []string
			if aspectCorrected {
				notices = append(notices, aspectCorrectionNotice(correction))
			}
			for _, timestamp := range endSubstituted {
				notices = append(notices, fmt.Sprintf("no frame exists at %s — the timestamp is at or past the end of the clip — so the clip's final frame was captured instead", timestamp))
			}
			for _, timestamp := range missed {
				notices = append(notices, fmt.Sprintf("no frame was captured at %s — the timestamp is likely past the end of the clip", timestamp))
			}
			output := ToolImageResult{
				Model:   ffmpegModelName,
				Prompt:  prompt,
				Count:   len(images),
				Images:  images,
				Notices: notices,
				Command: captureArgv,
			}
			return output, summary, nil
		},
		Activity: ffmpegActivity("screenshot"),
	}
}

// contactSheetVideoToolDefinition exposes contact_sheet_video: N frames of the
// attached video tiled into one JPEG — the storyboard-style overview a poster
// prompt (or any vision model) reads from a single attachment. The frame
// capture reuses screenshot_video's machinery (duration read, anamorphic
// resample); the tile pass is one ffmpeg invocation of the tile filter, so the
// tool needs ffmpeg alone — compose_images' collage, the image-side sibling,
// additionally needs ImageMagick.
func contactSheetVideoToolDefinition() HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "contact_sheet_video",
		Title:       "Contact sheet",
		Description: `Use this when the user asks for a contact sheet, montage, or tiled grid image of an attached video's frames — one JPEG showing N frames side by side, e.g. a storyboard-style overview to reference while designing poster art. Requires an attached video clip (one attached or @-mentioned this turn, or the conversation's newest video). count sets how many frames (1–16, the default 8); at names explicit timestamps instead — seconds ("42", "12.5") or clock ("00:01:30") or "end" for the clip's final frame, comma-separated for several ("0,9.08,18.17") — captured in that order; at wins when both are set. A timestamp at or past the clip's end captures the clip's final frame instead of failing, with a notice. columns sets the grid width (frames per row); omit it for a near-square grid. Equal-interval sampling starts 10% into the clip, where AI-generated clips often open on a black frame. The sheet is attached to the reply and becomes the conversation's newest image. For separate full-size frames use screenshot_video instead.`,
		Example:     `{"name":"contact_sheet_video","count":8,"columns":3}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: contactSheetVideoParamSchema(),
		Validate: func(prefix string, call HarnessToolCall) []string {
			if at := strings.TrimSpace(call.At); at != "" {
				tokens := splitTimestampTokens(at)
				if len(tokens) == 0 {
					return []string{prefix + ".at must be a timestamp in seconds (\"42\") or clock (\"00:01:30\") for contact_sheet_video, or a comma-separated list of them; omit at to capture count frames at equal intervals"}
				}
				if len(tokens) > screenshotTimestampsCap {
					return []string{fmt.Sprintf("%s.at lists %d timestamps; contact_sheet_video captures at most %d per call", prefix, len(tokens), screenshotTimestampsCap)}
				}
				for _, token := range tokens {
					if !isEndTimestampToken(token) {
						if _, ok := parseMediaTimestamp(token); !ok {
							return []string{prefix + `.at must be a timestamp in seconds ("42") or clock ("00:01:30") for contact_sheet_video, or "end" for the clip's final frame, or a comma-separated list of them; omit at to capture count frames at equal intervals`}
						}
					}
				}
			} else if call.Count < 0 || call.Count > screenshotTimestampsCap {
				return []string{fmt.Sprintf("%s.count must be between 1 and %d for contact_sheet_video (omitted means the default %d)", prefix, screenshotTimestampsCap, contactSheetDefaultCount)}
			}
			if call.Columns < 0 || call.Columns > screenshotTimestampsCap {
				return []string{fmt.Sprintf("%s.columns must be between 1 and %d for contact_sheet_video (omitted means a near-square grid)", prefix, screenshotTimestampsCap)}
			}
			return nil
		},
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			source := firstAttachedVideo(tools.AttachedVideos)
			if source == "" {
				return nil, "contact sheet requires an attached video clip", errors.New("contact_sheet_video requires an attached video clip — ask the user to attach one first")
			}
			staging, err := os.MkdirTemp("", "atelier-ffmpeg-*")
			if err != nil {
				return nil, "contact sheet failed", err
			}
			defer os.RemoveAll(staging)
			input, err := stageMediaDataURL(staging, "input", source)
			if err != nil {
				return nil, "contact sheet failed", err
			}
			// Resolve the frame list: explicit timestamps in the planner's
			// order, or count frames spread across the clip — the duration
			// read here, not by a probe_media round.
			at := strings.TrimSpace(call.At)
			var timestamps []string
			if at != "" {
				timestamps = splitTimestampTokens(at)
			} else {
				count := call.Count
				if count <= 0 {
					count = contactSheetDefaultCount
				}
				duration, err := clipDurationForEqualIntervals(ctx, tools.Config, input, source, "contact_sheet_video")
				if err != nil {
					return nil, "contact sheet failed", err
				}
				timestamps = contactSheetTimestamps(duration, count)
			}
			// Anamorphic capture correction: the same fail-soft resample
			// screenshot_video applies, so every cell shows the frame a
			// player would show rather than the squeezed storage frame.
			correction, aspectCorrected := screenshotAspectCorrection(ctx, tools.Config, input, source)
			var captured []string
			var missed []string
			var endSubstituted []string
			for i, timestamp := range timestamps {
				framePath := filepath.Join(staging, fmt.Sprintf("frame_%02d.jpg", i+1))
				_, _, finalFrame, captureErr := captureFrameAtTimestamp(ctx, tools.Config, input, timestamp, framePath, correction.DisplayWidth, correction.DisplayHeight)
				if captureErr == nil {
					if finalFrame && !isEndTimestampToken(timestamp) {
						endSubstituted = append(endSubstituted, timestamp)
					}
				}
				if captureErr != nil {
					// One bad timestamp (the final-frame fallback already
					// tried) must not discard the frames that did capture —
					// the grid is recomputed from the survivors below.
					missed = append(missed, timestamp)
					continue
				}
				captured = append(captured, framePath)
			}
			if len(captured) == 0 {
				return nil, "contact sheet failed", fmt.Errorf("contact_sheet_video captured no frames at %s", screenshotTimestampsPhrase(timestamps))
			}
			// The tile filter reads an image2 sequence, which stops at the
			// first gap — a missed timestamp leaves one in the capture names,
			// so the survivors are renamed into a fresh zero-based sequence.
			for i, path := range captured {
				seqPath := filepath.Join(staging, fmt.Sprintf("tile_%03d.jpg", i))
				if err := os.Rename(path, seqPath); err != nil {
					return nil, "contact sheet failed", err
				}
			}
			columns, rows := contactSheetGrid(len(captured), call.Columns)
			sheetPath := filepath.Join(staging, "contact_sheet.jpg")
			composeArgv, err := runLocalFFmpeg(ctx, tools.Config, ffmpegContactSheetArgs(filepath.Join(staging, "tile_%03d.jpg"), columns, rows, sheetPath))
			if err != nil {
				return nil, "contact sheet failed", err
			}
			data, err := os.ReadFile(sheetPath)
			if err != nil {
				return nil, "contact sheet failed", err
			}
			if len(data) == 0 {
				return nil, "contact sheet failed", errors.New("the contact sheet file was empty")
			}
			var notices []string
			if aspectCorrected {
				notices = append(notices, aspectCorrectionNotice(correction))
			}
			for _, timestamp := range endSubstituted {
				notices = append(notices, fmt.Sprintf("no frame exists at %s — the timestamp is at or past the end of the clip — so the clip's final frame was captured instead", timestamp))
			}
			for _, timestamp := range missed {
				notices = append(notices, fmt.Sprintf("no frame was captured at %s — the timestamp is likely past the end of the clip", timestamp))
			}
			prompt := fmt.Sprintf("contact sheet of %d evenly spaced frames", len(captured))
			summary := fmt.Sprintf("built a %dx%d contact sheet of %d evenly spaced frames from the attached video with ffmpeg", columns, rows, len(captured))
			if at != "" {
				phrase := screenshotTimestampsPhrase(timestamps)
				prompt = fmt.Sprintf("contact sheet of %d frames at %s", len(captured), phrase)
				summary = fmt.Sprintf("built a %dx%d contact sheet of %d frames at %s from the attached video with ffmpeg", columns, rows, len(captured), phrase)
			}
			output := ToolImageResult{
				Model:   ffmpegModelName,
				Prompt:  prompt,
				Count:   1,
				Images:  []string{"data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(data)},
				Notices: notices,
				Command: composeArgv,
			}
			return output, summary, nil
		},
		Activity: ffmpegActivity("contact sheet"),
	}
}

// splitVideoToolDefinition exposes split_video: cut a segment out of the
// attached video (trim away the rest). One call keeps exactly one segment —
// the description teaches the planner that a multi-part split is one call per
// part in the same plan (conv_e11bdd971b1b1e674d23c6e3: "split into two
// parts at the 10s mark" produced only the tail clip because the planner
// mapped the whole task onto a single start=10 call).
func splitVideoToolDefinition() HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "split_video",
		Title:       "Split video",
		Description: "Use this when the user asks to cut, trim, split, or crop out a portion of an attached video — keep a segment, drop the beginning or end, or split off the tail (for an audio file, use split_audio instead). Each call keeps exactly ONE segment and attaches one clip: to split a clip into parts, plan one call per part in the same plan — splitting a clip at 10s is two calls, {\"end\":\"10\"} for the first part and {\"start\":\"10\"} for the second, not one call. Requires an attached video clip (one attached or @-mentioned this turn, or the conversation's newest video). start and end are timestamps in seconds (\"10\", \"12.5\") or clock (\"00:01:30\"); omit start for the beginning of the clip, omit end for through the end. mode \"accurate\" (the default) re-encodes so the cut lands on the exact frame; \"fast\" copies the streams without re-encoding — instant and lossless, but cuts land on the video's keyframes so the clip may begin slightly before the requested start (the right choice for long videos and for clips from the same generator). The resulting clip is attached to the assistant reply and becomes the conversation's newest video.",
		Example:     `{"name":"split_video","start":"10","end":"25"}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: splitVideoParamSchema(),
		Validate: func(prefix string, call HarnessToolCall) []string {
			switch strings.TrimSpace(call.Mode) {
			case "", "fast", "accurate":
			default:
				return []string{prefix + `.mode must be "fast" or "accurate" for split_video`}
			}
			start, hasStart := parseMediaTimestamp(call.Start)
			end, hasEnd := parseMediaTimestamp(call.End)
			if strings.TrimSpace(call.Start) != "" && !hasStart {
				return []string{prefix + `.start must be a timestamp in seconds ("10") or clock ("00:01:30") for split_video`}
			}
			if strings.TrimSpace(call.End) != "" && !hasEnd {
				return []string{prefix + `.end must be a timestamp in seconds ("25") or clock ("00:00:25") for split_video`}
			}
			if hasStart && hasEnd && end <= start {
				return []string{prefix + ".end must be after start for split_video"}
			}
			return nil
		},
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			source := firstAttachedVideo(tools.AttachedVideos)
			if source == "" {
				return nil, "split requires an attached video clip", errors.New("split_video requires an attached video clip — ask the user to attach one first")
			}
			startRaw := strings.TrimSpace(call.Start)
			endRaw := strings.TrimSpace(call.End)
			fast := strings.TrimSpace(call.Mode) == "fast"
			duration := 0.0
			if endRaw != "" {
				end, _ := parseMediaTimestamp(endRaw)
				start, _ := parseMediaTimestamp(startRaw)
				duration = end - start
			}
			staging, err := os.MkdirTemp("", "atelier-ffmpeg-*")
			if err != nil {
				return nil, "split failed", err
			}
			defer os.RemoveAll(staging)
			input, err := stageMediaDataURL(staging, "input", source)
			if err != nil {
				return nil, "split failed", err
			}
			staged := filepath.Join(staging, "split.mp4")
			splitArgv, err := runLocalFFmpeg(ctx, tools.Config, ffmpegSplitArgs(input, startRaw, duration, fast, staged))
			if err != nil {
				return nil, "split failed", err
			}
			tempPath, err := promoteStagedOutput(staged, "atelier-video-*", ".mp4")
			if err != nil {
				return nil, "split failed", err
			}
			output := ToolVideoResult{
				Model:   ffmpegModelName,
				Prompt:  splitPrompt(startRaw, endRaw),
				Count:   1,
				Videos:  []ToolVideoFile{{TempPath: tempPath, MimeType: "video/mp4"}},
				Command: splitArgv,
			}
			if fast {
				output.Notices = append(output.Notices, "fast mode cuts on the video's keyframes, so the clip may begin slightly before the requested start; pass mode \"accurate\" for an exact cut.")
			}
			return output, fmt.Sprintf("split the attached video%s with ffmpeg (%s)", splitRangePhrase(startRaw, endRaw), splitModePhrase(fast)), nil
		},
		Activity: ffmpegActivity("split"),
	}
}

// splitAudioToolDefinition exposes split_audio: cut a segment out of the
// attached audio file (trim away the rest) — the audio sibling of
// split_video, and simpler: audio has no keyframes, so one stream-copy mode
// serves every format and the cut loses nothing. Like split_video, one call
// keeps exactly one segment.
func splitAudioToolDefinition() HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "split_audio",
		Title:       "Split audio",
		Description: "Use this when the user asks to cut, trim, split, or crop out a portion of an attached AUDIO file — keep a segment of a recording, drop the beginning or end, or split off the tail (for a video clip, use split_video instead). Each call keeps exactly ONE segment and attaches one audio file: to split a recording into parts, plan one call per part in the same plan — splitting at 10s is two calls, {\"end\":\"10\"} for the first part and {\"start\":\"10\"} for the second, not one call. Requires an attached audio clip (one attached or @-mentioned this turn, or the conversation's newest audio). start and end are timestamps in seconds (\"10\", \"12.5\") or clock (\"00:01:30\"); omit start for the beginning of the file, omit end for through the end (an end past the file's length just runs to the end). The audio is stream-copied with no re-encoding, so there is no quality loss and the output keeps the source's format; cuts land on the codec's frame boundaries (a few milliseconds — inaudible). The resulting clip is attached to the assistant reply and becomes the conversation's newest audio.",
		Example:     `{"name":"split_audio","start":"10","end":"25"}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: splitAudioParamSchema(),
		Validate: func(prefix string, call HarnessToolCall) []string {
			start, hasStart := parseMediaTimestamp(call.Start)
			end, hasEnd := parseMediaTimestamp(call.End)
			if strings.TrimSpace(call.Start) != "" && !hasStart {
				return []string{prefix + `.start must be a timestamp in seconds ("10") or clock ("00:01:30") for split_audio`}
			}
			if strings.TrimSpace(call.End) != "" && !hasEnd {
				return []string{prefix + `.end must be a timestamp in seconds ("25") or clock ("00:00:25") for split_audio`}
			}
			if hasStart && hasEnd && end <= start {
				return []string{prefix + ".end must be after start for split_audio"}
			}
			return nil
		},
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			source := firstAttachedAudio(tools.AttachedAudios)
			if source == "" {
				return nil, "split requires an attached audio clip", errors.New("split_audio requires an attached audio clip — ask the user to attach one first")
			}
			startRaw := strings.TrimSpace(call.Start)
			endRaw := strings.TrimSpace(call.End)
			duration := 0.0
			if endRaw != "" {
				end, _ := parseMediaTimestamp(endRaw)
				start, _ := parseMediaTimestamp(startRaw)
				duration = end - start
			}
			staging, err := os.MkdirTemp("", "atelier-ffmpeg-*")
			if err != nil {
				return nil, "split failed", err
			}
			defer os.RemoveAll(staging)
			data, mediaType, err := decodeMediaDataURL(source)
			if err != nil {
				return nil, "split failed", err
			}
			input, err := stageMediaBytes(staging, "input", data, mediaType)
			if err != nil {
				return nil, "split failed", err
			}
			ext, mimeType, codecArgs, targetNotice := splitAudioTarget(mediaType)
			staged := filepath.Join(staging, "split"+ext)
			splitArgv, err := runLocalFFmpeg(ctx, tools.Config, ffmpegSplitAudioArgs(input, startRaw, duration, codecArgs, staged))
			if err != nil {
				return nil, "split failed", err
			}
			tempPath, err := promoteStagedOutput(staged, "atelier-audio-*", ext)
			if err != nil {
				return nil, "split failed", err
			}
			output := ToolAudioResult{
				Model:   ffmpegModelName,
				Prompt:  splitPrompt(startRaw, endRaw),
				Count:   1,
				Audios:  []ToolAudioFile{{TempPath: tempPath, MimeType: mimeType}},
				Command: splitArgv,
			}
			if targetNotice != "" {
				output.Notices = append(output.Notices, targetNotice)
			}
			return output, fmt.Sprintf("split the attached audio%s with ffmpeg (%s)", splitRangePhrase(startRaw, endRaw), splitAudioModePhrase(codecArgs)), nil
		},
		Activity: ffmpegActivity("split-audio"),
	}
}

// splitAudioTarget picks the split output container from the attachment's
// media type: stream copy keeps the source codec in its own container, so the
// output extension mirrors the input. An unrecognized audio type falls back
// to MP3 192kbps re-encoding with a notice — copying into a container the
// codec cannot live in would fail at ffmpeg time (extract_audio's fallback
// vocabulary).
func splitAudioTarget(mediaType string) (ext, mimeType string, codecArgs []string, notice string) {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "audio/mpeg":
		return ".mp3", "audio/mpeg", nil, ""
	case "audio/wav", "audio/x-wav", "audio/wave", "audio/vnd.wave":
		return ".wav", "audio/wav", nil, ""
	case "audio/mp4", "audio/x-m4a", "audio/aac":
		return ".m4a", "audio/mp4", nil, ""
	case "audio/flac", "audio/x-flac":
		return ".flac", "audio/flac", nil, ""
	case "audio/ogg", "audio/opus", "audio/vorbis":
		return ".ogg", "audio/ogg", nil, ""
	default:
		return ".mp3", "audio/mpeg", audioMP3FallbackArgs, "the audio format could not be identified from the attachment, so it was converted to MP3 192kbps."
	}
}

// splitAudioModePhrase labels the split for the tool summary: copy (the
// normal path) vs the MP3 fallback re-encode.
func splitAudioModePhrase(codecArgs []string) string {
	if len(codecArgs) == 0 {
		return "stream copy"
	}
	return "converted to MP3"
}

// joinVideosToolDefinition exposes join_videos: concatenate attached clips
// into one, honoring attachment order as the sequence — optionally blended
// through a transition at every junction.
func joinVideosToolDefinition() HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "join_videos",
		Title:       "Join videos",
		Description: "Use this when the user asks to combine, concatenate, merge, stitch, or join multiple video clips into one (for audio files, use join_audios instead). Requires at least two videos attached or @-mentioned this turn — the clips are joined in EXACTLY the order they were attached or mentioned; that order is the sequence, so tell the user to reorder the attachments if they want a different one (older conversation clips are not picked up automatically). mode \"auto\" (the default) copies the streams untouched when every clip matches in codec, resolution, frame rate, and audio (fast, lossless — clips from the same generator always match) and re-encodes otherwise; \"copy\" forces stream copy; \"reencode\" forces re-encoding. transition (optional) blends the clips through that effect at every junction instead of hard-cutting: crossfade/dissolve/fadeblack, wipes, slides, circles, pixelize and more — run list_video_transitions to see what the installed ffmpeg supports (\"crossfade\" aliases \"fade\"; the film word \"iris\" aliases \"circleclose\" — the classic iris-out — and \"iris-in\" aliases \"circleopen\"). A transition always re-encodes (mode \"copy\" is rejected), applies to EVERY junction, and transitionDuration (optional, seconds, 0.1–10, default 1) sets its length — the joined video is the clips' combined length minus one overlap per junction; differing clips are scaled to the first clip's frame (letterboxed, never cropped), and clips without audio get silence so the crossfade stays in sync; the audio crossfade is equal-power, so loudness holds steady through the blend. The joined video is attached to the assistant reply and becomes the conversation's newest video.",
		Example:     `{"name":"join_videos"}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: joinVideosParamSchema(),
		Validate: func(prefix string, call HarnessToolCall) []string {
			var errs []string
			switch strings.TrimSpace(call.Mode) {
			case "", "auto", "copy", "reencode":
			default:
				errs = append(errs, prefix+`.mode must be "auto", "copy", or "reencode" for join_videos`)
			}
			if name := strings.TrimSpace(call.Transition); name != "" {
				if _, ok := normalizeXFadeTransition(name); !ok {
					errs = append(errs, prefix+`.transition must be a transition join_videos accepts ("fade"/"crossfade", "dissolve", "fadeblack", "wipeleft", "slideleft", "circleopen", ...) — run list_video_transitions to see what the installed ffmpeg supports`)
				}
				if call.TransitionDuration != 0 && (call.TransitionDuration < joinTransitionsMinSeconds || call.TransitionDuration > joinTransitionsMaxSeconds) {
					errs = append(errs, prefix+fmt.Sprintf(".transitionDuration must be between %v and %v seconds when set (omit it for 1 second)", joinTransitionsMinSeconds, joinTransitionsMaxSeconds))
				}
				if strings.TrimSpace(call.Mode) == "copy" {
					errs = append(errs, prefix+`.mode "copy" cannot carry a transition (transitions re-encode) — drop the transition, or use mode "auto" or "reencode"`)
				}
			}
			return errs
		},
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			sources := nonEmptyVideos(tools.AttachedVideos)
			if len(sources) < 2 {
				return nil, "join needs at least two clips", errors.New("join_videos needs at least two video clips — ask the user to attach or @-mention the clips to join, in sequence order")
			}
			staging, err := os.MkdirTemp("", "atelier-ffmpeg-*")
			if err != nil {
				return nil, "join failed", err
			}
			defer os.RemoveAll(staging)
			inputs := make([]string, 0, len(sources))
			for i, source := range sources {
				input, err := stageMediaDataURL(staging, fmt.Sprintf("input-%03d", i+1), source)
				if err != nil {
					return nil, "join failed", err
				}
				inputs = append(inputs, input)
			}
			if strings.TrimSpace(call.Transition) != "" {
				return executeTransitionedJoin(ctx, tools, call, staging, inputs, sources)
			}
			return runConcatJoin(ctx, tools, call, staging, inputs, nil)
		},
		Activity: ffmpegActivity("join"),
	}
}

// runConcatJoin is the concat-demuxer join the tool has always run: an auto
// probe decides copy-vs-reencode (the notice explains what auto decided, or
// why it could not), and the output is promoted out of staging. Also the
// degradation target of executeTransitionedJoin — the join itself is still
// doable when the clips cannot be measured, so the requested transition
// stands down under a substitution notice rather than failing the call.
func runConcatJoin(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall, staging string, inputs []string, notices []string) (any, string, error) {
	listFile := filepath.Join(staging, "concat.txt")
	if err := os.WriteFile(listFile, []byte(concatListFileContents(inputs)), 0o644); err != nil {
		return nil, "join failed", err
	}
	streamCopy, notice := joinCopyMode(ctx, tools.Config, call.Mode, inputs)
	if notice != "" {
		notices = append(notices, notice)
	}
	staged := filepath.Join(staging, "joined.mp4")
	joinArgv, err := runLocalFFmpeg(ctx, tools.Config, ffmpegJoinArgs(listFile, streamCopy, staged))
	if err != nil {
		return nil, "join failed", err
	}
	tempPath, err := promoteStagedOutput(staged, "atelier-video-*", ".mp4")
	if err != nil {
		return nil, "join failed", err
	}
	output := ToolVideoResult{
		Model:   ffmpegModelName,
		Prompt:  fmt.Sprintf("joined %d clips in attachment order", len(inputs)),
		Count:   1,
		Videos:  []ToolVideoFile{{TempPath: tempPath, MimeType: "video/mp4"}},
		Notices: notices,
		Command: joinArgv,
	}
	return output, fmt.Sprintf("joined %d clips in attachment order with ffmpeg (%s)", len(inputs), joinModePhrase(streamCopy)), nil
}

// executeTransitionedJoin joins the staged clips through one transition at
// every junction (joinTransitionsFilterGraph builds the graph; the plan's
// decisions ride notices). Every clip must be measurable — the junction
// offsets need exact durations — so an unmeasurable clip degrades to the
// plain concat join instead of failing the call.
func executeTransitionedJoin(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall, staging string, inputs, sources []string) (any, string, error) {
	requested := strings.TrimSpace(call.Transition)
	transition, ok := normalizeXFadeTransition(requested)
	if !ok {
		return nil, "join failed", fmt.Errorf("join_videos does not know the %q transition — run list_video_transitions to see what the installed ffmpeg supports", requested)
	}
	var notices []string
	if installed, _, _, capabilityKnown := installedXFadeTransitions(ctx, tools.Config); capabilityKnown && !slices.Contains(installed, transition) {
		notices = append(notices, fmt.Sprintf("the installed ffmpeg does not support the %q transition, so \"fade\" was used instead — run list_video_transitions to see what it supports.", requested))
		transition = "fade"
	}
	facts, measurable := joinClipFacts(ctx, tools.Config, inputs, sources)
	if !measurable {
		notices = append(notices, "the clips' lengths could not be measured (ffprobe is unavailable and at least one clip is not a readable MP4), so the join ran without the requested transition — transitions need exact junction offsets. Install ffprobe (`brew install ffmpeg`) or use MP4 clips for transitioned joins.")
		return runConcatJoin(ctx, tools, call, staging, inputs, notices)
	}
	plan := joinTransitionsFilterGraph(facts, transition, call.TransitionDuration)
	if plan.Clamped {
		notices = append(notices, fmt.Sprintf("the %s transition was shortened to %ss at each junction — an overlap may not exceed half of the shortest clip.", plan.Transition, formatJoinSeconds(plan.Seconds)))
	}
	if plan.Normalized {
		notices = append(notices, "the clips differ in size or frame rate; each was scaled to the first clip's frame (extra area letterboxed, never cropped) so the transitions could run.")
	}
	if len(plan.Synthesized) > 0 {
		noun := "clip"
		if len(plan.Synthesized) > 1 {
			noun = "clips"
		}
		notices = append(notices, fmt.Sprintf("%s %s had no audio, so silence was generated for the crossfade and the joined video stays in sync.", noun, joinClipNumbers(plan.Synthesized)))
	}
	staged := filepath.Join(staging, "joined.mp4")
	joinArgv, err := runLocalFFmpeg(ctx, tools.Config, ffmpegJoinTransitionArgs(inputs, plan, staged))
	if err != nil {
		return nil, "join failed", err
	}
	tempPath, err := promoteStagedOutput(staged, "atelier-video-*", ".mp4")
	if err != nil {
		return nil, "join failed", err
	}
	combined := 0.0
	for _, fact := range facts {
		combined += fact.Duration
	}
	output := ToolVideoResult{
		Model:   ffmpegModelName,
		Prompt:  fmt.Sprintf("joined %d clips with a %s transition", len(inputs), plan.Transition),
		Count:   1,
		Videos:  []ToolVideoFile{{TempPath: tempPath, MimeType: "video/mp4"}},
		Command: joinArgv,
		Notices: append(notices, fmt.Sprintf("the %s transition overlaps the clips by %ss at each junction, so the video is %ss shorter than the clips combined; the join was re-encoded (transitions cannot stream-copy).",
			plan.Transition, formatJoinSeconds(plan.Seconds), formatJoinSeconds(combined-plan.OutputSeconds))),
	}
	summary := fmt.Sprintf("joined %d clips in attachment order with ffmpeg (%s transition, %ss at each junction, re-encoded, %ss output)",
		len(inputs), plan.Transition, formatJoinSeconds(plan.Seconds), formatJoinSeconds(plan.OutputSeconds))
	return output, summary, nil
}

// joinClipNumbers renders 1-based clip positions for a notice ("2" or
// "2, 3").
func joinClipNumbers(numbers []int) string {
	parts := make([]string, len(numbers))
	for i, number := range numbers {
		parts[i] = strconv.Itoa(number)
	}
	return strings.Join(parts, ", ")
}

// joinCopyMode decides whether the join can stream-copy: an explicit mode
// wins; "auto" probes every input and copies only when all clips are
// concat-compatible. The notice explains what auto decided (or why it could
// not), because a silent re-encode on five clips is a long wait.
func joinCopyMode(ctx context.Context, config AppConfig, mode string, inputs []string) (streamCopy bool, notice string) {
	switch strings.TrimSpace(mode) {
	case "copy":
		return true, ""
	case "reencode":
		return false, ""
	}
	probes := make([]ToolProbeResult, 0, len(inputs))
	for _, input := range inputs {
		probe, err := probeStagedMedia(ctx, config, input, "video")
		if err != nil {
			return false, "the clips' formats could not be compared (ffprobe failed), so the join was re-encoded to be safe; pass mode \"copy\" to force a stream copy."
		}
		probes = append(probes, probe)
	}
	for i := 1; i < len(probes); i++ {
		if !concatCompatible(probes[0], probes[i]) {
			return false, "the clips differ in codec, resolution, frame rate, or audio, so the join was re-encoded into one uniform format."
		}
	}
	return true, "the clips matched in codec, resolution, frame rate, and audio, so they were joined by stream copy (lossless, no re-encoding)."
}

// joinAudiosToolDefinition exposes join_audios: concatenate attached audio
// files into one, honoring attachment order as the sequence — the audio
// sibling of join_videos. Completes split_audio's story: "remove the middle
// section" is two splits plus the join of the kept parts. An optional
// transition blends the clips at every junction instead of hard-cutting — a
// crossfade or a dip to silence, audio's two, where xfade gives video dozens.
func joinAudiosToolDefinition() HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "join_audios",
		Title:       "Join audio",
		Description: "Use this when the user asks to combine, concatenate, merge, stitch, or join multiple AUDIO files into one — stitch voice memos or podcast chapters into a single recording, or reassemble the parts a split_audio call kept (for video clips, use join_videos instead). Requires at least two audio clips attached or @-mentioned this turn — they are joined in EXACTLY the order they were attached or mentioned; that order is the sequence, so tell the user to reorder the attachments if they want a different one. mode \"auto\" (the default) copies the streams untouched when every clip matches in codec, sample rate, and channel count (fast, lossless) and re-encodes to the FIRST clip's format otherwise; \"copy\" forces stream copy; \"reencode\" forces re-encoding. transition (optional) joins the clips through an effect at every junction instead of hard-cutting — audio has two, the siblings of join_videos' visual transitions: \"crossfade\" (or \"fade\") overlaps the clips through an equal-power crossfade (loudness holds steady through the blend), so the joined recording is the clips' combined length minus one overlap per junction; \"dip\" (or \"fadeblack\", join_videos' name for the same shape) fades the outgoing clip out to silence and the incoming clip in from silence at the cut with NO overlap — the natural break between podcast chapters or songs — so the recording keeps the clips' combined length (its own start and end stay untouched; fade those with transform_audio). A transition always re-encodes (mode \"copy\" is rejected) into the first clip's format, applies to EVERY junction, and transitionDuration (optional, seconds, 0.1–10, default 1) sets its length — a dip splits it, half fading out and half fading in; clips with a different sample rate or channel count are converted to the first clip's so the transition can run. The joined audio is attached to the assistant reply and becomes the conversation's newest audio.",
		Example:     `{"name":"join_audios"}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: joinAudiosParamSchema(),
		Validate: func(prefix string, call HarnessToolCall) []string {
			var errs []string
			switch strings.TrimSpace(call.Mode) {
			case "", "auto", "copy", "reencode":
			default:
				errs = append(errs, prefix+`.mode must be "auto", "copy", or "reencode" for join_audios`)
			}
			if name := strings.TrimSpace(call.Transition); name != "" {
				if _, ok := normalizeAudioTransition(name); !ok {
					errs = append(errs, prefix+`.transition must be "crossfade" (or "fade") or "dip" (or "fadeblack") for join_audios — audio blends through a crossfade or dips through silence; dissolves, wipes, and slides are join_videos' picture effects`)
				}
				if call.TransitionDuration != 0 && (call.TransitionDuration < joinTransitionsMinSeconds || call.TransitionDuration > joinTransitionsMaxSeconds) {
					errs = append(errs, prefix+fmt.Sprintf(".transitionDuration must be between %v and %v seconds when set (omit it for 1 second)", joinTransitionsMinSeconds, joinTransitionsMaxSeconds))
				}
				if strings.TrimSpace(call.Mode) == "copy" {
					errs = append(errs, prefix+`.mode "copy" cannot carry a transition (a crossfade or dip re-encodes) — drop the transition, or use mode "auto" or "reencode"`)
				}
			}
			return errs
		},
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			sources := nonEmptyAudios(tools.AttachedAudios)
			if len(sources) < 2 {
				return nil, "join needs at least two audio clips", errors.New("join_audios needs at least two audio clips — ask the user to attach or @-mention the audio files to join, in sequence order")
			}
			staging, err := os.MkdirTemp("", "atelier-ffmpeg-*")
			if err != nil {
				return nil, "join failed", err
			}
			defer os.RemoveAll(staging)
			inputs := make([]string, 0, len(sources))
			for i, source := range sources {
				input, err := stageMediaDataURL(staging, fmt.Sprintf("input-%03d", i+1), source)
				if err != nil {
					return nil, "join failed", err
				}
				inputs = append(inputs, input)
			}
			if strings.TrimSpace(call.Transition) != "" {
				return executeTransitionedAudioJoin(ctx, tools, call, staging, inputs, sources)
			}
			return runConcatAudioJoin(ctx, tools, call, staging, inputs, nil)
		},
		Activity: ffmpegActivity("join-audios"),
	}
}

// runConcatAudioJoin is the concat-demuxer join the tool has always run: the
// auto probe decides copy-vs-reencode (the notice explains what auto decided,
// or why it could not), a re-encode lands on the first clip's codec family,
// and the output is promoted out of staging. Also the degradation target of
// executeTransitionedAudioJoin — the join itself is still doable when the
// clips cannot be measured, so the requested crossfade stands down under a
// substitution notice rather than failing the call.
func runConcatAudioJoin(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall, staging string, inputs []string, notices []string) (any, string, error) {
	listFile := filepath.Join(staging, "concat.txt")
	if err := os.WriteFile(listFile, []byte(concatListFileContents(inputs)), 0o644); err != nil {
		return nil, "join failed", err
	}
	streamCopy, probes, notice := joinAudioCopyMode(ctx, tools.Config, call.Mode, inputs)
	// Copy keeps the first clip's own container; a re-encode normalizes to
	// the target derived from the first probed clip (MP3 when no probe
	// survived).
	ext, mimeType := filepath.Ext(inputs[0]), audioMimeForExtension(filepath.Ext(inputs[0]))
	codecArgs := []string(nil)
	if !streamCopy {
		if len(probes) > 0 {
			var targetNotice string
			ext, mimeType, codecArgs, targetNotice = joinAudioReencodeTarget(probes[0])
			if targetNotice != "" {
				notice = strings.TrimSpace(notice + " " + targetNotice)
			}
		} else {
			ext, mimeType, codecArgs = ".mp3", "audio/mpeg", audioMP3FallbackArgs
		}
	}
	staged := filepath.Join(staging, "joined"+ext)
	joinArgv, err := runLocalFFmpeg(ctx, tools.Config, ffmpegJoinAudioArgs(listFile, staged, streamCopy, codecArgs))
	if err != nil {
		return nil, "join failed", err
	}
	tempPath, err := promoteStagedOutput(staged, "atelier-audio-*", ext)
	if err != nil {
		return nil, "join failed", err
	}
	if notice != "" {
		notices = append(notices, notice)
	}
	output := ToolAudioResult{
		Model:   ffmpegModelName,
		Prompt:  fmt.Sprintf("joined %d audio clips in attachment order", len(inputs)),
		Count:   1,
		Audios:  []ToolAudioFile{{TempPath: tempPath, MimeType: mimeType}},
		Notices: notices,
		Command: joinArgv,
	}
	return output, fmt.Sprintf("joined %d audio clips in attachment order with ffmpeg (%s)", len(inputs), joinModePhrase(streamCopy)), nil
}

// executeTransitionedAudioJoin joins the staged clips through a transition at
// every junction — a crossfade (joinAudioTransitionsFilterGraph) or a dip to
// silence (joinAudioDipFilterGraph); the plan's decisions ride notices. Every
// clip must be measurable — the crossfade's overlap clamps to the shortest clip
// and acrossfade silently drops a side shorter than the overlap; the dip's
// fade-outs start at each clip's end — so an unmeasurable clip degrades to the
// plain concat join instead of failing the call. The re-encode target follows
// the first clip's codec the way the plain re-encode does, so two WAVs join
// into a WAV.
func executeTransitionedAudioJoin(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall, staging string, inputs, sources []string) (any, string, error) {
	requested := strings.TrimSpace(call.Transition)
	transition, ok := normalizeAudioTransition(requested)
	if !ok {
		return nil, "join failed", fmt.Errorf("join_audios does not know the %q transition — \"crossfade\" and \"dip\" are the two transitions audio has (dissolves, wipes, and slides are join_videos' picture effects)", requested)
	}
	facts, measurable := joinAudioClipFacts(ctx, tools.Config, inputs, sources)
	if !measurable {
		notices := []string{fmt.Sprintf("the clips' lengths could not be measured (ffprobe is unavailable and at least one clip's container could not be read), so the join ran without the requested %s — the transition has to fit inside the clips. Install ffprobe (`brew install ffmpeg`) for transitioned joins.", transition)}
		return runConcatAudioJoin(ctx, tools, call, staging, inputs, notices)
	}
	var plan joinAudioTransitionPlan
	var notices []string
	if transition == "dip" {
		plan = joinAudioDipFilterGraph(facts, call.TransitionDuration)
		if plan.Clamped {
			notices = append(notices, fmt.Sprintf("the dip was shortened to %ss at each junction — its two half-fades must fit inside the shortest clip.", formatJoinSeconds(plan.Seconds)))
		}
	} else {
		plan = joinAudioTransitionsFilterGraph(facts, call.TransitionDuration)
		if plan.Clamped {
			notices = append(notices, fmt.Sprintf("the %s was shortened to %ss at each junction — an overlap may not exceed half of the shortest clip.", transition, formatJoinSeconds(plan.Seconds)))
		}
	}
	if plan.Normalized {
		notices = append(notices, fmt.Sprintf("the clips differ in sample rate or channel count; each was converted to the first clip's (%s) so the %s could run.", audioShapePhrase(plan.SampleRate, plan.Channels), transition))
	}
	if plan.Defaulted {
		notices = append(notices, fmt.Sprintf("the clips' sample rate and channel count could not be read (ffprobe is unavailable), so the %s join was rendered at %s.", transition, audioShapePhrase(plan.SampleRate, plan.Channels)))
	}
	ext, mimeType, codecArgs, targetNotice := joinAudioReencodeTarget(ToolProbeResult{AudioCodec: facts[0].Codec})
	if targetNotice != "" {
		notices = append(notices, targetNotice)
	}
	staged := filepath.Join(staging, "joined"+ext)
	joinArgv, err := runLocalFFmpeg(ctx, tools.Config, ffmpegJoinAudioTransitionArgs(inputs, plan, codecArgs, staged))
	if err != nil {
		return nil, "join failed", err
	}
	tempPath, err := promoteStagedOutput(staged, "atelier-audio-*", ext)
	if err != nil {
		return nil, "join failed", err
	}
	if transition == "dip" {
		notices = append(notices, fmt.Sprintf("the dip fades each clip out to silence and the next in from silence over %ss at each junction (half each side) with no overlap, so the recording is the clips' combined length (%ss); the join was re-encoded (a dip cannot stream-copy).",
			formatJoinSeconds(plan.Seconds), formatJoinSeconds(plan.OutputSeconds)))
	} else {
		shortened := float64(len(facts)-1) * plan.Seconds
		notices = append(notices, fmt.Sprintf("the %s overlaps the clips by %ss at each junction, so the recording is %ss shorter than the clips combined; the join was re-encoded (a crossfade cannot stream-copy).",
			transition, formatJoinSeconds(plan.Seconds), formatJoinSeconds(shortened)))
	}
	output := ToolAudioResult{
		Model:   ffmpegModelName,
		Prompt:  fmt.Sprintf("joined %d audio clips with a %s", len(inputs), transition),
		Count:   1,
		Audios:  []ToolAudioFile{{TempPath: tempPath, MimeType: mimeType}},
		Notices: notices,
		Command: joinArgv,
	}
	summary := fmt.Sprintf("joined %d audio clips in attachment order with ffmpeg (%s, %ss at each junction, re-encoded, %ss output)",
		len(inputs), transition, formatJoinSeconds(plan.Seconds), formatJoinSeconds(plan.OutputSeconds))
	return output, summary, nil
}

// joinAudioCopyMode decides whether the audio join can stream-copy: an
// explicit mode wins; "auto" probes every clip and copies only when all match
// in codec, sample rate, and channel count (the concat demuxer's copy
// requirements). The notice explains what auto decided (or why it could not),
// because a silent re-encode of a long recording is a long wait. The probed
// clips ride back for the re-encode target; an empty slice means the target
// falls back to MP3.
func joinAudioCopyMode(ctx context.Context, config AppConfig, mode string, inputs []string) (streamCopy bool, probes []ToolProbeResult, notice string) {
	switch strings.TrimSpace(mode) {
	case "copy":
		return true, nil, ""
	case "reencode":
		probe, err := probeStagedMedia(ctx, config, inputs[0], "audio")
		if err != nil {
			return false, nil, "the first clip's codec could not be probed, so the join was converted to MP3 192kbps; install ffprobe (it ships with ffmpeg) to keep the first clip's format instead."
		}
		return false, []ToolProbeResult{probe}, ""
	}
	probes = make([]ToolProbeResult, 0, len(inputs))
	for _, input := range inputs {
		probe, err := probeStagedMedia(ctx, config, input, "audio")
		if err != nil {
			return false, nil, "the clips' formats could not be compared (ffprobe failed), so the join was re-encoded to be safe; pass mode \"copy\" to force a stream copy."
		}
		probes = append(probes, probe)
	}
	for i := 1; i < len(probes); i++ {
		if !concatCompatibleAudio(probes[0], probes[i]) {
			return false, probes, "the clips differ in codec, sample rate, or channel count, so the join was re-encoded into the first clip's format."
		}
	}
	return true, probes, "the clips matched in codec, sample rate, and channel count, so they were joined by stream copy (lossless, no re-encoding)."
}

// audioCodecReencodeTarget maps a probed codec onto the re-encode target that
// keeps its family — pcm→WAV, mp3, aac→M4A, flac, opus/vorbis→OGG — so
// matching-family sources keep their format and quality (a WAV does not
// degrade to a lossy codec). known is false for an empty or unmapped codec,
// where the result is the MP3 192k fallback and the caller words its own
// notice.
func audioCodecReencodeTarget(codec string) (ext, mimeType string, codecArgs []string, known bool) {
	switch {
	case strings.HasPrefix(codec, "pcm"):
		return ".wav", "audio/wav", []string{"-c:a", "pcm_s16le"}, true
	case codec == "mp3":
		return ".mp3", "audio/mpeg", []string{"-c:a", "libmp3lame", "-b:a", "192k"}, true
	case codec == "aac":
		return ".m4a", "audio/mp4", []string{"-c:a", "aac", "-b:a", "192k"}, true
	case codec == "flac":
		return ".flac", "audio/flac", []string{"-c:a", "flac"}, true
	case codec == "opus":
		return ".ogg", "audio/ogg", []string{"-c:a", "libopus", "-b:a", "192k"}, true
	case codec == "vorbis":
		return ".ogg", "audio/ogg", []string{"-c:a", "libvorbis", "-b:a", "192k"}, true
	}
	return ".mp3", "audio/mpeg", audioMP3FallbackArgs, false
}

// joinAudioReencodeTarget normalizes a mismatched join to the FIRST clip's
// codec, so matching-family sources keep their format and quality (two WAVs
// with different rates do not degrade to a lossy codec). An unrecognized or
// unprobed codec falls back to MP3 with a notice (extract_audio's vocabulary).
func joinAudioReencodeTarget(probe ToolProbeResult) (ext, mimeType string, codecArgs []string, notice string) {
	ext, mimeType, codecArgs, known := audioCodecReencodeTarget(probe.AudioCodec)
	switch {
	case known:
		return ext, mimeType, codecArgs, ""
	case probe.AudioCodec == "":
		return ext, mimeType, codecArgs, "the first clip's codec could not be identified, so the join was converted to MP3 192kbps."
	default:
		return ext, mimeType, codecArgs, fmt.Sprintf("the first clip's codec (%s) has no re-encode mapping here, so the join was converted to MP3 192kbps.", probe.AudioCodec)
	}
}

// transformAudioTarget is joinAudioReencodeTarget's single-clip twin: the
// faded recording re-encodes in its own format, falling back to MP3 192k with
// a notice when the codec is unknown — the sniff-only measurement (no ffprobe)
// yields a duration but no codec.
func transformAudioTarget(codec string) (ext, mimeType string, codecArgs []string, notice string) {
	ext, mimeType, codecArgs, known := audioCodecReencodeTarget(codec)
	switch {
	case known:
		return ext, mimeType, codecArgs, ""
	case codec == "":
		return ext, mimeType, codecArgs, "the recording's codec could not be identified, so the faded recording was converted to MP3 192kbps."
	default:
		return ext, mimeType, codecArgs, fmt.Sprintf("the recording's codec (%s) has no re-encode mapping here, so the faded recording was converted to MP3 192kbps.", codec)
	}
}

// padAudioTarget is transformAudioTarget's silence-padding twin: the padded
// recording keeps its own codec, falling back to MP3 192k with a pad-worded
// notice when the codec is unknown or unmapped.
func padAudioTarget(codec string) (ext, mimeType string, codecArgs []string, notice string) {
	ext, mimeType, codecArgs, known := audioCodecReencodeTarget(codec)
	switch {
	case known:
		return ext, mimeType, codecArgs, ""
	case codec == "":
		return ext, mimeType, codecArgs, "the recording's codec could not be identified, so the padded recording was converted to MP3 192kbps."
	default:
		return ext, mimeType, codecArgs, fmt.Sprintf("the recording's codec (%s) has no re-encode mapping here, so the padded recording was converted to MP3 192kbps.", codec)
	}
}

// audioMimeForExtension maps a staged audio file's extension onto the MIME
// type the artifact carries — the reverse of the copy path, where the output
// container is the first clip's own extension.
func audioMimeForExtension(ext string) string {
	switch strings.ToLower(strings.TrimSpace(ext)) {
	case ".wav":
		return "audio/wav"
	case ".m4a":
		return "audio/mp4"
	case ".ogg":
		return "audio/ogg"
	case ".flac":
		return "audio/flac"
	default:
		return "audio/mpeg"
	}
}

// extractAudioToolDefinition exposes extract_audio: pull the audio track out
// of the attached video as a clip attached to the reply.
func extractAudioToolDefinition() HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "extract_audio",
		Title:       "Extract audio",
		Description: "Use this when the user asks to extract, pull out, or export the audio track of an attached video (get the sound from a clip, make a standalone audio file of it; to keep the picture but deliver it silent, use remove_audio). Requires an attached video clip. The track is copied without re-encoding when its codec allows (AAC → .m4a, MP3 → .mp3) and otherwise converted to MP3 192kbps with a notice. The audio clip is attached to the assistant reply and becomes the conversation's newest audio — a transcribe_audio call in the same turn can transcribe it directly.",
		Example:     `{"name":"extract_audio"}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: extractAudioParamSchema(),
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			source := firstAttachedVideo(tools.AttachedVideos)
			if source == "" {
				return nil, "audio extraction requires an attached video clip", errors.New("extract_audio requires an attached video clip — ask the user to attach one first")
			}
			staging, err := os.MkdirTemp("", "atelier-ffmpeg-*")
			if err != nil {
				return nil, "audio extraction failed", err
			}
			defer os.RemoveAll(staging)
			input, err := stageMediaDataURL(staging, "input", source)
			if err != nil {
				return nil, "audio extraction failed", err
			}
			ext, mimeType, streamCopy, convertNotice := extractAudioTarget(ctx, tools.Config, input)
			staged := filepath.Join(staging, "audio"+ext)
			extractArgv, err := runLocalFFmpeg(ctx, tools.Config, ffmpegExtractAudioArgs(input, staged, streamCopy))
			if err != nil {
				return nil, "audio extraction failed", err
			}
			tempPath, err := promoteStagedOutput(staged, "atelier-audio-*", ext)
			if err != nil {
				return nil, "audio extraction failed", err
			}
			output := ToolAudioResult{
				Model:   ffmpegModelName,
				Prompt:  "audio track extracted from the attached video",
				Count:   1,
				Audios:  []ToolAudioFile{{TempPath: tempPath, MimeType: mimeType}},
				Command: extractArgv,
			}
			if convertNotice != "" {
				output.Notices = append(output.Notices, convertNotice)
			}
			return output, fmt.Sprintf("extracted the audio track from the attached video with ffmpeg (%s)", extractModePhrase(streamCopy, ext)), nil
		},
		Activity: ffmpegActivity("extract-audio"),
	}
}

// extractAudioTarget picks the extraction output: copy AAC into .m4a or MP3
// into .mp3 when the probed codec says the container holds it untouched;
// anything else (or no probe) converts to MP3 with a notice explaining why.
func extractAudioTarget(ctx context.Context, config AppConfig, input string) (ext, mimeType string, streamCopy bool, notice string) {
	probe, err := probeStagedMedia(ctx, config, input, "video")
	if err != nil {
		return ".mp3", "audio/mpeg", false, "the audio codec could not be probed, so the track was converted to MP3; install ffprobe (it ships with ffmpeg) to copy the original codec instead."
	}
	switch probe.AudioCodec {
	case "aac":
		return ".m4a", "audio/mp4", true, ""
	case "mp3":
		return ".mp3", "audio/mpeg", true, ""
	case "":
		return ".mp3", "audio/mpeg", false, "the video appears to have no audio stream; the extracted file may be silent."
	default:
		return ".mp3", "audio/mpeg", false, fmt.Sprintf("the audio codec (%s) has no copy-safe standalone container here, so the track was converted to MP3 192kbps.", probe.AudioCodec)
	}
}

// removeAudioToolDefinition exposes remove_audio: deliver the attached video
// with its audio track dropped — extract_audio's mirror image.
func removeAudioToolDefinition() HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "remove_audio",
		Title:       "Remove audio",
		Description: "Use this when the user asks to remove, strip, drop, or mute the audio of an attached video — keep the picture, deliver it with no sound track (for the soundtrack as a standalone audio file, use extract_audio; to put different audio under the clip, use replace_audio). Requires an attached video clip (one attached or @-mentioned this turn, or the conversation's newest video). The video stream is copied with no re-encoding — no quality loss, and the output keeps the source's container. The silent clip is attached to the assistant reply and becomes the conversation's newest video.",
		Example:     `{"name":"remove_audio"}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: removeAudioParamSchema(),
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			source := firstAttachedVideo(tools.AttachedVideos)
			if source == "" {
				return nil, "audio removal requires an attached video clip", errors.New("remove_audio requires an attached video clip — ask the user to attach one first")
			}
			staging, err := os.MkdirTemp("", "atelier-ffmpeg-*")
			if err != nil {
				return nil, "audio removal failed", err
			}
			defer os.RemoveAll(staging)
			input, err := stageMediaDataURL(staging, "input", source)
			if err != nil {
				return nil, "audio removal failed", err
			}
			ext, mimeType := silentVideoTarget(input)
			staged := filepath.Join(staging, "silent"+ext)
			removeArgv, err := runLocalFFmpeg(ctx, tools.Config, ffmpegRemoveAudioArgs(input, staged))
			if err != nil {
				return nil, "audio removal failed", err
			}
			tempPath, err := promoteStagedOutput(staged, "atelier-video-*", ext)
			if err != nil {
				return nil, "audio removal failed", err
			}
			output := ToolVideoResult{
				Model:   ffmpegModelName,
				Prompt:  "audio track removed from the attached video",
				Count:   1,
				Videos:  []ToolVideoFile{{TempPath: tempPath, MimeType: mimeType}},
				Command: removeArgv,
			}
			summary := "removed the audio track from the attached video with ffmpeg (stream copy)"
			if probe, err := probeStagedMedia(ctx, tools.Config, input, "video"); err == nil && probe.AudioCodec == "" {
				output.Notices = append(output.Notices, "the video has no audio track to begin with, so the copy matches the source.")
				summary = "copied the attached video with ffmpeg (it has no audio track)"
			}
			return output, summary, nil
		},
		Activity: ffmpegActivity("remove-audio"),
	}
}

// silentVideoTarget mirrors the staged input's container: the video stream is
// copied, so the output keeps the container it came from (a codec always
// lives in the container it came from). An unrecognized extension falls back
// to .mp4 — an exotic codec that cannot live there fails loudly in ffmpeg.
func silentVideoTarget(input string) (ext, mimeType string) {
	switch strings.ToLower(filepath.Ext(input)) {
	case ".webm":
		return ".webm", "video/webm"
	case ".mov":
		return ".mov", "video/quicktime"
	default:
		return ".mp4", "video/mp4"
	}
}

// convertAudioToolDefinition exposes convert_audio: re-encode the attached
// audio file into another format — the audio sibling of convert_image, and
// the tool a "convert to mp3" ask routes to.
func convertAudioToolDefinition() HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "convert_audio",
		Title:       "Convert audio",
		Description: "Use this when the user asks to convert an attached AUDIO file to another format or codec — make an MP3 out of an M4A/AAC recording, a WAV or FLAC copy for lossless editing or archiving, an OGG for the web (for a video's soundtrack, use extract_audio; to cut a segment out, use split_audio). Requires an attached audio file (one attached or @-mentioned this turn, or the conversation's newest audio). format is one of \"mp3\", \"wav\", \"m4a\", \"flac\", \"ogg\". quality is optional 1-100 for the lossy formats — higher is a higher bitrate (90+ ≈ 320 kbps, 70 ≈ 256, 40 ≈ 192, the default, below ≈ 128) — and does not apply to wav or flac, which are lossless. The converted file is attached to the assistant reply and becomes the conversation's newest audio.",
		Example:     `{"name":"convert_audio","format":"mp3"}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: convertAudioParamSchema(),
		Validate: func(prefix string, call HarnessToolCall) []string {
			format := convertAudioFormat(call.Format)
			if format == "" {
				return []string{prefix + `.format is required for convert_audio ("mp3", "wav", "m4a", "flac", or "ogg")`}
			}
			if !convertAudioFormats[format] {
				return []string{prefix + `.format must be one of "mp3", "wav", "m4a", "flac", "ogg" for convert_audio`}
			}
			if call.Quality != 0 {
				if call.Quality < 1 || call.Quality > 100 {
					return []string{prefix + ".quality must be 1-100 for convert_audio"}
				}
				if !convertAudioQualityFormats[format] {
					return []string{prefix + ".quality applies to mp3, m4a, or ogg output only — omit it for " + format + " (lossless)"}
				}
			}
			return nil
		},
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			source := firstAttachedAudio(tools.AttachedAudios)
			if source == "" {
				return nil, "conversion requires an attached audio file", errors.New("convert_audio requires an attached audio file — ask the user to attach one first")
			}
			format := convertAudioFormat(call.Format)
			quality := call.Quality
			staging, err := os.MkdirTemp("", "atelier-ffmpeg-*")
			if err != nil {
				return nil, "conversion failed", err
			}
			defer os.RemoveAll(staging)
			input, err := stageMediaDataURL(staging, "input", source)
			if err != nil {
				return nil, "conversion failed", err
			}
			ext, mimeType, codecArgs := convertAudioTarget(format, quality)
			staged := filepath.Join(staging, "converted"+ext)
			convertArgv, err := runLocalFFmpeg(ctx, tools.Config, ffmpegConvertAudioArgs(input, staged, codecArgs))
			if err != nil {
				return nil, "conversion failed", err
			}
			tempPath, err := promoteStagedOutput(staged, "atelier-audio-*", ext)
			if err != nil {
				return nil, "conversion failed", err
			}
			return ToolAudioResult{
				Model:   ffmpegModelName,
				Prompt:  "converted to " + convertAudioTargetPhrase(format, quality),
				Count:   1,
				Audios:  []ToolAudioFile{{TempPath: tempPath, MimeType: mimeType}},
				Command: convertArgv,
			}, fmt.Sprintf("converted the attached audio to %s with ffmpeg", convertAudioTargetPhrase(format, quality)), nil
		},
		Activity: ffmpegActivity("convert-audio"),
	}
}

// convertAudioFormats are the output formats convert_audio accepts — the same
// containers splitAudioTarget maps attachments onto.
var convertAudioFormats = map[string]bool{
	"mp3": true, "wav": true, "m4a": true, "flac": true, "ogg": true,
}

// convertAudioQualityFormats are the lossy formats convert_audio's quality
// setting applies to; wav and flac are lossless and have no quality knob.
var convertAudioQualityFormats = map[string]bool{
	"mp3": true, "m4a": true, "ogg": true,
}

// convertAudioFormat normalizes the planner's format input: trimmed and
// lowercased, so "MP3" and " mp3 " land on "mp3". Empty stays empty (the
// required-format validation error).
func convertAudioFormat(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

// convertAudioBitrate maps the quality input onto a streaming bitrate tier
// for the lossy targets. Zero (omitted) lands on the house default 192k —
// the rate extract_audio's fallback, join_audios' re-encode, and
// splitAudioTarget's fallback all standardize on.
func convertAudioBitrate(quality int) int {
	switch {
	case quality <= 0:
		return 192
	case quality >= 90:
		return 320
	case quality >= 70:
		return 256
	case quality >= 40:
		return 192
	default:
		return 128
	}
}

// convertAudioTarget builds the output shape for the requested format: the
// container, its MIME type, and the codec args. Lossy formats carry the
// quality tier's bitrate; wav and flac are lossless and take none.
func convertAudioTarget(format string, quality int) (ext, mimeType string, codecArgs []string) {
	bitrate := strconv.Itoa(convertAudioBitrate(quality)) + "k"
	switch format {
	case "wav":
		return ".wav", "audio/wav", []string{"-c:a", "pcm_s16le"}
	case "flac":
		return ".flac", "audio/flac", []string{"-c:a", "flac"}
	case "m4a":
		return ".m4a", "audio/mp4", []string{"-c:a", "aac", "-b:a", bitrate}
	case "ogg":
		return ".ogg", "audio/ogg", []string{"-c:a", "libvorbis", "-b:a", bitrate}
	default:
		return ".mp3", "audio/mpeg", []string{"-c:a", "libmp3lame", "-b:a", bitrate}
	}
}

// convertAudioTargetPhrase names the conversion result for the evidence
// prompt and summary: "mp3 (192 kbps)" for the lossy targets, bare format
// for the lossless ones.
func convertAudioTargetPhrase(format string, quality int) string {
	if !convertAudioQualityFormats[format] {
		return format
	}
	return fmt.Sprintf("%s (%d kbps)", format, convertAudioBitrate(quality))
}

// convertVideoToolDefinition exposes convert_video: re-encode the attached
// video into another container — the video sibling of convert_audio, and the
// tool a "convert to mp4" ask routes to (conv_62e121b8: with no video
// conversion tool, triage routed the ask to text and the reply claimed a
// conversion was "initiated").
func convertVideoToolDefinition() HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "convert_video",
		Title:       "Convert video",
		Description: "Use this when the user asks to convert an attached VIDEO file to another container format or codec — make an MP4 out of an MKV/MOV/AVI download for a phone or editor, a WebM for the web, or an MKV archive copy (for a video's soundtrack, use extract_audio; to cut a segment out, use split_video; to change the shape, size, or speed, use transform_video). Requires an attached video file (one attached or @-mentioned this turn, or the conversation's newest video). format is one of \"mp4\", \"mov\", \"mkv\", \"webm\". quality is optional 1-100 — higher is higher fidelity (90+ ≈ near-lossless, 70 ≈ the house quality — the default, 40 ≈ smaller files, below ≈ smallest). The whole clip re-encodes (H.264 + AAC for mp4/mov/mkv, VP9 + Opus for webm) — a conversion never stream-copies, so a same-format ask still normalizes the encoding. The converted file is attached to the assistant reply and becomes the conversation's newest video.",
		Example:     `{"name":"convert_video","format":"mp4"}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: convertVideoParamSchema(),
		Validate: func(prefix string, call HarnessToolCall) []string {
			format := convertVideoFormat(call.Format)
			if format == "" {
				return []string{prefix + `.format is required for convert_video ("mp4", "mov", "mkv", or "webm")`}
			}
			if !convertVideoFormats[format] {
				return []string{prefix + `.format must be one of "mp4", "mov", "mkv", or "webm" for convert_video`}
			}
			if call.Quality != 0 && (call.Quality < 1 || call.Quality > 100) {
				return []string{prefix + ".quality must be 1-100 for convert_video"}
			}
			return nil
		},
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			source := firstAttachedVideo(tools.AttachedVideos)
			if source == "" {
				return nil, "conversion requires an attached video file", errors.New("convert_video requires an attached video file — ask the user to attach one first")
			}
			format := convertVideoFormat(call.Format)
			quality := call.Quality
			staging, err := os.MkdirTemp("", "atelier-ffmpeg-*")
			if err != nil {
				return nil, "conversion failed", err
			}
			defer os.RemoveAll(staging)
			input, err := stageMediaDataURL(staging, "input", source)
			if err != nil {
				return nil, "conversion failed", err
			}
			ext, mimeType, codecArgs := convertVideoTarget(format, quality)
			staged := filepath.Join(staging, "converted"+ext)
			convertArgv, err := runLocalFFmpeg(ctx, tools.Config, ffmpegConvertVideoArgs(input, staged, codecArgs))
			if err != nil {
				return nil, "conversion failed", err
			}
			tempPath, err := promoteStagedOutput(staged, "atelier-video-*", ext)
			if err != nil {
				return nil, "conversion failed", err
			}
			return ToolVideoResult{
				Model:   ffmpegModelName,
				Prompt:  "converted to " + convertVideoTargetPhrase(format, quality),
				Count:   1,
				Videos:  []ToolVideoFile{{TempPath: tempPath, MimeType: mimeType}},
				Command: convertArgv,
			}, fmt.Sprintf("converted the attached video to %s with ffmpeg", convertVideoTargetPhrase(format, quality)), nil
		},
		Activity: ffmpegActivity("convert-video"),
	}
}

// convertVideoFormats are the output containers convert_video accepts — the
// video targets the house H.264 encode plus a WebM for the web.
var convertVideoFormats = map[string]bool{
	"mp4": true, "mov": true, "mkv": true, "webm": true,
}

// convertVideoFormat normalizes the planner's format input the way
// convertAudioFormat does: trimmed and lowercased. Empty stays empty (the
// required-format validation error).
func convertVideoFormat(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

// convertVideoCRF maps the quality input onto an x264 CRF tier. Zero
// (omitted) lands on the house default 18 — the rate every transform_video
// re-encode standardizes on.
func convertVideoCRF(quality int) int {
	switch {
	case quality >= 90:
		return 16
	case quality >= 70:
		return 18
	case quality >= 40:
		return 21
	case quality > 0:
		return 25
	default:
		return 18
	}
}

// convertVideoVP9CRF maps the same quality input onto VP9's CRF scale (its
// 0-63 range sits a few steps higher than x264's for similar quality).
func convertVideoVP9CRF(quality int) int {
	switch {
	case quality >= 90:
		return 20
	case quality >= 70:
		return 24
	case quality >= 40:
		return 28
	case quality > 0:
		return 33
	default:
		return 24
	}
}

// convertVideoTarget builds the output shape for the requested container:
// the extension, its MIME type, and the full codec args. mp4/mov/mkv share
// the house H.264 encode (faststart on the MP4-family containers); webm runs
// VP9 + Opus in constant-quality mode. The audio track takes
// convertAudioBitrate's tier, so quality means the same thing on both sides
// of the convert_audio/convert_video pair.
func convertVideoTarget(format string, quality int) (ext, mimeType string, codecArgs []string) {
	bitrate := strconv.Itoa(convertAudioBitrate(quality)) + "k"
	switch format {
	case "mov":
		return ".mov", "video/quicktime", []string{
			"-c:v", "libx264", "-preset", "veryfast", "-crf", strconv.Itoa(convertVideoCRF(quality)),
			"-c:a", "aac", "-b:a", bitrate, "-movflags", "+faststart",
		}
	case "mkv":
		return ".mkv", "video/x-matroska", []string{
			"-c:v", "libx264", "-preset", "veryfast", "-crf", strconv.Itoa(convertVideoCRF(quality)),
			"-c:a", "aac", "-b:a", bitrate,
		}
	case "webm":
		return ".webm", "video/webm", []string{
			"-c:v", "libvpx-vp9", "-crf", strconv.Itoa(convertVideoVP9CRF(quality)), "-b:v", "0", "-row-mt", "1",
			"-c:a", "libopus", "-b:a", bitrate,
		}
	default:
		return ".mp4", "video/mp4", []string{
			"-c:v", "libx264", "-preset", "veryfast", "-crf", strconv.Itoa(convertVideoCRF(quality)),
			"-c:a", "aac", "-b:a", bitrate, "-movflags", "+faststart",
		}
	}
}

// convertVideoTargetPhrase names the conversion result for the evidence
// prompt and summary: the container plus the CRF tier actually applied.
func convertVideoTargetPhrase(format string, quality int) string {
	if format == "webm" {
		return fmt.Sprintf("%s (CRF %d)", format, convertVideoVP9CRF(quality))
	}
	return fmt.Sprintf("%s (CRF %d)", format, convertVideoCRF(quality))
}

// convertVideoParamSchema is convert_audio's schema with the video
// vocabulary; format/quality ride the same shared HarnessToolCall fields.
func convertVideoParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"format":  enumParam(`The output format: "mp4", "mov", "mkv", or "webm".`, "mp4", "mov", "mkv", "webm"),
			"quality": intParam(`Optional 1-100: higher means higher fidelity (90+ ≈ near-lossless, 70 ≈ the house quality — the default, 40 ≈ smaller files, below ≈ smallest).`),
		},
		"required": []string{"format"},
	}
}

// replaceAudioToolDefinition exposes replace_audio: lay a new audio track
// under the attached video (narration, music, sound over a clip).
func replaceAudioToolDefinition() HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "replace_audio",
		Title:       "Replace audio",
		Description: "Use this when the user asks to put different audio under a video — add narration, music, or a sound effect (often one generate_speech or generate_sound just produced) to a silent clip, or swap a video's soundtrack (to remove the audio without adding any, use remove_audio). Requires an attached video AND an attached audio clip (attached, @-mentioned, or generated earlier this turn). The video stream is copied when the container allows it; the audio is encoded to AAC; the result ends when the shorter of the two inputs ends. The new video is attached to the assistant reply and becomes the conversation's newest video.",
		Example:     `{"name":"replace_audio"}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: replaceAudioParamSchema(),
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			video := firstAttachedVideo(tools.AttachedVideos)
			if video == "" {
				return nil, "audio replacement requires an attached video clip", errors.New("replace_audio requires an attached video clip — ask the user to attach one first")
			}
			audio := firstAttachedAudio(tools.AttachedAudios)
			if audio == "" {
				return nil, "audio replacement requires an attached audio clip", errors.New("replace_audio requires an attached audio clip — ask the user to attach the new audio (or generate it first in this turn)")
			}
			staging, err := os.MkdirTemp("", "atelier-ffmpeg-*")
			if err != nil {
				return nil, "audio replacement failed", err
			}
			defer os.RemoveAll(staging)
			videoPath, err := stageMediaDataURL(staging, "video", video)
			if err != nil {
				return nil, "audio replacement failed", err
			}
			audioPath, err := stageMediaDataURL(staging, "audio", audio)
			if err != nil {
				return nil, "audio replacement failed", err
			}
			copyVideo, notice := replaceAudioCopyVideo(ctx, tools.Config, videoPath)
			staged := filepath.Join(staging, "replaced.mp4")
			replaceArgv, err := runLocalFFmpeg(ctx, tools.Config, ffmpegReplaceAudioArgs(videoPath, audioPath, copyVideo, staged))
			if err != nil {
				return nil, "audio replacement failed", err
			}
			tempPath, err := promoteStagedOutput(staged, "atelier-video-*", ".mp4")
			if err != nil {
				return nil, "audio replacement failed", err
			}
			output := ToolVideoResult{
				Model:   ffmpegModelName,
				Prompt:  "attached audio laid under the attached video",
				Count:   1,
				Videos:  []ToolVideoFile{{TempPath: tempPath, MimeType: "video/mp4"}},
				Command: replaceArgv,
			}
			if notice != "" {
				output.Notices = append(output.Notices, notice)
			}
			return output, "replaced the attached video's audio with the attached audio clip using ffmpeg", nil
		},
		Activity: ffmpegActivity("replace-audio"),
	}
}

// replaceAudioCopyVideo decides whether the video stream can be copied into
// the MP4 output: MP4-family containers hold H.264/HEVC as-is; anything else
// (WebM/VP9, say) re-encodes, with a notice because that costs time.
func replaceAudioCopyVideo(ctx context.Context, config AppConfig, videoPath string) (streamCopy bool, notice string) {
	probe, err := probeStagedMedia(ctx, config, videoPath, "video")
	if err != nil {
		// Fail safe toward copying: generated clips are overwhelmingly MP4, and
		// a copy that cannot work fails loudly in ffmpeg rather than silently
		// burning a re-encode.
		return true, ""
	}
	if mp4Family(probe.Format) {
		return true, ""
	}
	return false, fmt.Sprintf("the video's container (%s) cannot hold a copied stream inside MP4, so the video was re-encoded.", probe.Format)
}

// burnSubtitlesToolDefinition exposes burn_subtitles: render the
// conversation's subtitles onto the attached video's frames — hardcoded
// captions that show in every player — the ffmpeg sibling of the in-process
// convert_subtitles (subtitle.go), sharing its source ladder.
func burnSubtitlesToolDefinition() HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "burn_subtitles",
		Title:       "Burn subtitles",
		Description: "Use this when the user asks to burn or hardcode subtitles into a video — render the captions onto the frames (\"open captions\") so the text is part of the picture and shows even in players that load no subtitle file (to convert a subtitle file's FORMAT instead, use convert_subtitles; to keep it a separate sidecar file, there is nothing to do — attach it and players load it themselves). Requires an attached video clip (one attached or @-mentioned this turn, or the conversation's newest video). The subtitle source resolves like convert_subtitles's: the subtitle file an earlier call in this same turn produced (e.g. a transcribe_audio in the same plan), or the conversation's newest .vtt/.srt transcript artifact (this includes a subtitle file attached to this turn) — artifactId names a specific one. The video is re-encoded to H.264 with its audio kept; captions render in ffmpeg's default style (white text with a black outline, bottom-centered). The captioned video is attached to the assistant reply and becomes the conversation's newest video.",
		Example:     `{"name":"burn_subtitles"}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: burnSubtitlesParamSchema(),
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			return executeBurnSubtitles(ctx, tools, call)
		},
		Activity: ffmpegActivity("burn-subtitles"),
	}
}

// burnSubtitlesParamSchema mirrors the Validate contract for the native
// function-calling declaration: no required params, artifactId narrows the
// subtitle source like convert_subtitles's.
func burnSubtitlesParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"artifactId": stringParam(`Optional — the id of a specific transcript artifact in this conversation to burn (a full id like "trc_ab12cd34ef56ab78cd90ef12"; the short @-mention form as the user typed it, like "@trc_ab12cd34", is accepted too). Defaults to the newest .vtt/.srt artifact, or the subtitle file an earlier call in this turn produced.`),
		},
		"required": []string{},
	}
}

// executeBurnSubtitles resolves the video (the standard slot) and the subtitle
// file (resolveSubtitleSource's ladder: this turn's in-flight transcripts
// first, then the persisted record), validates the cues, and burns them in
// with one house re-encode.
func executeBurnSubtitles(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (ToolVideoResult, string, error) {
	video := firstAttachedVideo(tools.AttachedVideos)
	if video == "" {
		return ToolVideoResult{}, "subtitle burning requires an attached video clip", errors.New("burn_subtitles requires an attached video clip — ask the user to attach one first")
	}
	// The subtitles filter is libass's, not ffmpeg's core: a build compiled
	// without it parses no filtergraph and dies instantly (exit 234, the real
	// error drowned under the build banner — conv_84ff8fa9dea9621f290e31e8).
	// Refuse before staging a clip's worth of bytes, with the fix.
	if available, known := subtitlesFilterAvailable(ctx, tools.Config); known && !available {
		return ToolVideoResult{}, "subtitle burning needs an ffmpeg build with libass", errors.New(burnSubtitlesFilterMissingMessage)
	}
	data, _, sourceLabel, err := resolveSubtitleSource(tools, "burn_subtitles", strings.TrimSpace(call.ArtifactID))
	if err != nil {
		return ToolVideoResult{}, "subtitle burning failed", err
	}
	// A zero-cue source would re-encode the clip into an identical one and
	// claim success — refuse while the parser's error names the real problem.
	// Malformed blocks are counted, not fatal (parseSubtitles is lenient, the
	// convert_subtitles stance).
	cues, format, skipped, err := parseSubtitles(data)
	if err != nil {
		return ToolVideoResult{}, "subtitle burning failed", fmt.Errorf("the subtitle source is not usable: %w", err)
	}
	staging, err := os.MkdirTemp("", "atelier-ffmpeg-*")
	if err != nil {
		return ToolVideoResult{}, "subtitle burning failed", err
	}
	defer os.RemoveAll(staging)
	videoPath, err := stageMediaDataURL(staging, "video", video)
	if err != nil {
		return ToolVideoResult{}, "subtitle burning failed", err
	}
	subtitlePath := filepath.Join(staging, "subtitles"+map[string]string{subtitleFormatVTT: ".vtt", subtitleFormatSRT: ".srt"}[format])
	if err := os.WriteFile(subtitlePath, data, 0o644); err != nil {
		return ToolVideoResult{}, "subtitle burning failed", fmt.Errorf("staging the subtitle file failed: %w", err)
	}
	staged := filepath.Join(staging, "burned.mp4")
	burnArgv, err := runLocalFFmpeg(ctx, tools.Config, ffmpegBurnSubtitlesArgs(videoPath, subtitlePath, staged))
	if err != nil {
		return ToolVideoResult{}, "subtitle burning failed", err
	}
	tempPath, err := promoteStagedOutput(staged, "atelier-video-*", ".mp4")
	if err != nil {
		return ToolVideoResult{}, "subtitle burning failed", err
	}
	output := ToolVideoResult{
		Model:   ffmpegModelName,
		Prompt:  "the conversation's subtitles burned into the attached video",
		Count:   1,
		Videos:  []ToolVideoFile{{TempPath: tempPath, MimeType: "video/mp4"}},
		Command: burnArgv,
	}
	if skipped > 0 {
		output.Notices = append(output.Notices, fmt.Sprintf("%d malformed cue block(s) in the subtitle file were skipped.", skipped))
	}
	return output, fmt.Sprintf("Burned %d cues from %s into the clip; the captioned video is attached to the reply.", len(cues), sourceLabel), nil
}

// burnSubtitlesFilterMissingMessage is the refusal for an ffmpeg build without
// libass. Homebrew's core ffmpeg formula carries no libass dependency and no
// options, so "brew install ffmpeg" can never supply the filter — the fixes
// are the full-featured build or any other libass-bearing binary selected in
// Settings → Local Tools.
const burnSubtitlesFilterMissingMessage = "this ffmpeg build has no subtitles filter — it was compiled without libass, so captions cannot be rendered onto the frames. Install a build that includes libass (brew install ffmpeg-full, or a static build from ffmpeg.org) and select it in Settings → Local Tools, then try again."

// subtitlesFilterAvailable asks the resolved ffmpeg whether its subtitles
// filter is compiled in. The answer is PARSED, never read from the exit
// status: `ffmpeg -h filter=NAME` exits 0 for an unknown filter too (verified
// on Homebrew ffmpeg 9.0.1 — "Unknown filter 'subtitles'." followed by
// "Exiting with exit code 0"). known is false when ffmpeg is absent, could
// not run, or the help text matched neither shape — the burn then proceeds
// and lets ffmpeg's own error surface, the xfade check's fail-soft stance.
func subtitlesFilterAvailable(ctx context.Context, config AppConfig) (available, known bool) {
	resolved, ok := resolveLocalFFmpegBinary(config)
	if !ok {
		return false, false
	}
	help, _, err := runLocalMediaCLI(ctx, resolved, "ffmpeg", localFFmpegTimeout, []string{"-hide_banner", "-h", "filter=subtitles"})
	if err != nil {
		return false, false
	}
	return parseFilterHelpAvailable(help, "subtitles")
}

// parseFilterHelpAvailable reads `ffmpeg -h filter=NAME` output: an "Unknown
// filter 'NAME'" line is a definite no, the "Filter NAME" header a definite
// yes, anything else unknown.
func parseFilterHelpAvailable(helpOutput []byte, name string) (available, known bool) {
	text := string(helpOutput)
	if strings.Contains(text, "Unknown filter '"+name+"'") {
		return false, true
	}
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) == "Filter "+name {
			return true, true
		}
	}
	return false, false
}

// ffmpegBurnSubtitlesArgs paints the subtitles onto the frames through the
// house transform re-encode (a geometry op cannot stream-copy): H.264 CRF 18,
// audio to AAC — uniform, plays everywhere.
func ffmpegBurnSubtitlesArgs(video, subtitles, output string) []string {
	return ffmpegTransformArgs(video, "subtitles="+subtitleFilterFilename(subtitles), "", output)
}

// subtitleFilterFilename renders a staged subtitle path as the subtitles
// filter's filename option value. The filtergraph parser reads backslash,
// colon, and single-quote as metacharacters even inside an option value, so
// each is backslash-escaped — a staged temp path happens to be colon-free on
// macOS, but the escaping is the builder's contract, not the filesystem's.
func subtitleFilterFilename(path string) string {
	return strings.NewReplacer(`\`, `\\`, `:`, `\:`, `'`, `\'`).Replace(path)
}

func transformVideoToolDefinition() HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "transform_video",
		Title:       "Transform video",
		Description: "Use this when the user asks to change the shape or size of an attached video — crop it to an aspect ratio, convert it between shapes (e.g. a 16:9 clip to 9:16 vertical for Reels/Shorts/TikTok, or to 1:1), downscale or resize it to specific pixel dimensions (for example a clip too large for a video model's input limit), rotate a sideways clip, mirror it — to speed up or slow down its playback, in whole or in part, or to fade it in or out. It crops to a shape, not a region of time — cutting a segment out is split_video. Requires an attached video clip (one attached or @-mentioned this turn, or the conversation's newest video). aspectRatio changes the shape to a W:H ratio like \"1:1\", \"4:5\", \"9:16\", or \"16:9\"; mode picks how the new shape is reached — \"crop\" (the default) trims the longer side from the center, \"blur\" fills the added canvas with an enlarged, heavily blurred copy of the frame (the standard vertical-video background; keeps the whole frame visible), \"pad\" letterboxes with black bars; to have new scene content GENERATED in the added area instead of bars or blur, use reframe_video. width and height resize — both together lands on exactly those pixels (reaching them via the same mode: center-cropped by default, blur/pad-filled otherwise, never stretched), one alone preserves aspect; rotate is 90, 180, or 270 clockwise; flip is \"horizontal\" or \"vertical\"; speed is a playback multiplier — 3 plays three times as fast, 0.5 at half speed (slow motion), between 0.25 and 8, with the audio tempo-adjusted to stay in sync (pitch preserved). Alone, speed applies to the WHOLE clip; with the optional start and end bounds (timestamps in seconds or clock form, like split_video's) it applies to that PORTION only — speed 3 with start 10 and end 20 plays 10–20s at 3x while everything before and after keeps its normal speed (e.g. \"make the middle of this clip twice as fast\", \"slow-mo the dive between 3s and 7s\"). fadeIn and fadeOut (seconds, 0.1 to 30) are the single-clip fades: fadeIn eases the opening in from black with the sound rising from silence, fadeOut eases the ending out to black with the sound dipping to silence — \"fade to black at the end\", \"fade it in\", \"fade out the last 2 seconds\". By default both the picture and the soundtrack fade; fadeTarget \"video\" fades the picture alone (the music keeps playing) and \"audio\" dips the sound alone (the picture stays). Fades are timed on the finished clip (after any speed change), and one longer than half the clip is shortened with a notice; to fade a standalone audio recording, use transform_audio. At least one operation is required. The video is re-encoded to H.264 with its audio kept. The result is attached to the assistant reply and becomes the conversation's newest video.",
		Example:     `{"name":"transform_video","width":1280,"height":720}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: transformVideoParamSchema(),
		Validate: func(prefix string, call HarnessToolCall) []string {
			aspect := strings.TrimSpace(call.AspectRatio)
			if aspect != "" {
				if _, _, ok := parseAspectRatio(aspect); !ok {
					return []string{prefix + `.aspectRatio must be a W:H ratio like "1:1" or "16:9" for transform_video`}
				}
			}
			switch strings.TrimSpace(call.Mode) {
			case "", "crop", "blur", "pad":
			default:
				return []string{prefix + `.mode must be "crop", "blur", or "pad" for transform_video`}
			}
			if transformFillMode(call) && aspect == "" && (call.Width <= 0 || call.Height <= 0) {
				return []string{prefix + `.mode "blur" and "pad" need a shape target for transform_video — aspectRatio, or width and height together (a lone width or height only resizes)`}
			}
			if call.Width < 0 || call.Height < 0 {
				return []string{prefix + ".width and .height must be positive pixel counts for transform_video"}
			}
			if (call.Width > 0 && call.Width%2 != 0) || (call.Height > 0 && call.Height%2 != 0) {
				return []string{prefix + ".width and .height must be even pixel counts for transform_video (video encoders require even dimensions)"}
			}
			if call.Speed != 0 && (call.Speed < videoSpeedMin || call.Speed > videoSpeedMax) {
				return []string{prefix + ".speed must be a playback multiplier between 0.25 and 8 for transform_video (2 plays twice as fast, 0.5 at half speed)"}
			}
			if call.Speed == 1 {
				return []string{prefix + ".speed must not be 1 for transform_video — a multiplier of 1 leaves playback unchanged"}
			}
			startToken := strings.TrimSpace(call.Start)
			endToken := strings.TrimSpace(call.End)
			if startToken != "" || endToken != "" {
				if call.Speed == 0 {
					return []string{prefix + ".start and .end are only valid with speed for transform_video — to cut a segment out, use split_video"}
				}
				startSec, hasStart := parseMediaTimestamp(startToken)
				if startToken != "" && !hasStart {
					return []string{prefix + `.start must be a timestamp in seconds ("10") or clock ("00:01:30") for transform_video`}
				}
				endSec, hasEnd := parseMediaTimestamp(endToken)
				if endToken != "" && !hasEnd {
					return []string{prefix + `.end must be a timestamp in seconds ("20") or clock ("00:00:20") for transform_video`}
				}
				if hasStart && hasEnd && endSec <= startSec {
					return []string{prefix + ".end must be after start for transform_video"}
				}
			}
			if errs := validateFadeParams(prefix, "transform_video", call); len(errs) > 0 {
				return errs
			}
			if _, ok := normalizeFadeTarget(call.FadeTarget); !ok {
				return []string{prefix + `.fadeTarget must be "both", "video", or "audio" for transform_video — what the fades touch (omit it for both)`}
			}
			if strings.TrimSpace(call.FadeTarget) != "" && call.FadeIn == 0 && call.FadeOut == 0 {
				return []string{prefix + ".fadeTarget is only valid with fadeIn or fadeOut for transform_video — it picks what those fades touch"}
			}
			if call.Width == 0 && call.Height == 0 && aspect == "" && call.Rotate == 0 && strings.TrimSpace(call.Flip) == "" && call.Speed == 0 && call.FadeIn == 0 && call.FadeOut == 0 {
				return []string{prefix + ".transform_video needs at least one of aspectRatio, width, height, rotate, flip, speed, fadeIn, or fadeOut"}
			}
			switch call.Rotate {
			case 0, 90, 180, 270:
			default:
				return []string{prefix + ".rotate must be 90, 180, or 270 for transform_video"}
			}
			switch strings.TrimSpace(call.Flip) {
			case "", "horizontal", "vertical":
			default:
				return []string{prefix + `.flip must be "horizontal" or "vertical" for transform_video`}
			}
			return nil
		},
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			source := firstAttachedVideo(tools.AttachedVideos)
			if source == "" {
				return nil, "transform requires an attached video clip", errors.New("transform_video requires an attached video clip — ask the user to attach one first")
			}
			staging, err := os.MkdirTemp("", "atelier-ffmpeg-*")
			if err != nil {
				return nil, "transform failed", err
			}
			defer os.RemoveAll(staging)
			input, err := stageMediaDataURL(staging, "input", source)
			if err != nil {
				return nil, "transform failed", err
			}
			srcWidth, srcHeight := 0, 0
			if strings.TrimSpace(call.AspectRatio) != "" || transformFillMode(call) {
				srcWidth, srcHeight, err = transformVideoSourceDimensions(ctx, tools.Config, input, source)
				if err != nil {
					return nil, "transform failed", err
				}
			}
			staged := filepath.Join(staging, "transformed.mp4")
			var args []string
			var ops []string
			notices := []string{
				"the video was re-encoded (H.264, CRF 18) — crop, resize, rotate, flip, speed changes, and fades cannot stream-copy.",
			}
			// Portion speed change: the bounds resolve against the clip's
			// real duration — an end at/past the end clamps open (the tail
			// segment would be empty and break the concat), and only a
			// portion with a normal-speed head or tail remaining needs the
			// filter_complex; one covering the whole clip falls through to
			// the plain whole-clip run.
			startSec, endSec := 0.0, 0.0
			endBounded := false
			hasAudio, audioKnown := false, false
			srcDuration := 0.0
			if call.Speed != 0 && (strings.TrimSpace(call.Start) != "" || strings.TrimSpace(call.End) != "") {
				startSec, _ = parseMediaTimestamp(strings.TrimSpace(call.Start)) // validation guarantees these parse
				var hasEnd bool
				if endRaw := strings.TrimSpace(call.End); endRaw != "" {
					endSec, hasEnd = parseMediaTimestamp(endRaw)
				}
				duration, audio, factsErr := transformVideoClipFacts(ctx, tools.Config, input, source, "the portion speed change")
				if factsErr != nil {
					return nil, "transform failed", factsErr
				}
				srcDuration, hasAudio, audioKnown = duration, audio, true
				if startSec >= duration {
					return nil, "transform failed", fmt.Errorf("transform_video's start (%ss) is at or past the end of the attached clip (%ss)", formatPlaybackSpeed(startSec), formatPlaybackSpeed(duration))
				}
				if hasEnd && endSec >= duration {
					endBounded = false
					notices = append(notices, fmt.Sprintf("the requested end (%ss) is at or past the clip's end (%ss), so the speed change was applied through the end of the clip.", formatPlaybackSpeed(endSec), formatPlaybackSpeed(duration)))
				} else {
					endBounded = hasEnd
				}
			}
			portion := startSec > 0 || endBounded
			// Fades are timed on the OUTPUT timeline — they run after any
			// speed rescale and the geometry — so a fade-out needs the
			// rendered duration: the source's divided by a whole-clip
			// speed, or the portion arithmetic. The measurement fails closed
			// for a fade-out (nothing to time it against) and is best-effort
			// for a fade-in alone, which starts at zero and is only clamped
			// when the duration is known.
			fadeTarget, _ := normalizeFadeTarget(call.FadeTarget) // validation guarantees it parses
			var fades fadePlan
			if call.FadeIn > 0 || call.FadeOut > 0 {
				if srcDuration == 0 {
					duration, audio, factsErr := transformVideoClipFacts(ctx, tools.Config, input, source, "the fade out")
					if factsErr != nil && call.FadeOut > 0 {
						return nil, "transform failed", factsErr
					}
					if factsErr == nil {
						srcDuration, hasAudio, audioKnown = duration, audio, true
					}
				}
				// A silent clip has no sound to fade: a "both" fade is
				// honestly a picture fade, and an audio-only fade has nothing
				// to act on — the result must never claim a dip that didn't
				// happen.
				if audioKnown && !hasAudio && fadeTarget != "video" {
					if fadeTarget == "audio" {
						return nil, "transform failed", errors.New(`transform_video's fadeTarget "audio" has nothing to fade — the attached clip carries no audio track`)
					}
					fadeTarget = "video"
					notices = append(notices, "the clip carries no audio track, so only the picture was faded.")
				}
				outputDuration := srcDuration
				switch {
				case portion:
					outputDuration = portionOutputDuration(startSec, endSec, endBounded, srcDuration, call.Speed)
				case call.Speed != 0 && srcDuration > 0:
					outputDuration = srcDuration / call.Speed
				}
				fades = resolveFadePlan(call.FadeIn, call.FadeOut, outputDuration)
				notices = append(notices, fades.Clamped...)
			}
			videoFades, audioFades := fadeFilterChains(fades, fadeTarget)
			if portion {
				// Geometry ops and fades shape the WHOLE output (they run
				// after the concat), so the portion only rescales the
				// middle's timestamps; the speed op phrase lands after the
				// shape ops, the fades after it.
				geometryCall := call
				geometryCall.Speed = 0
				filters, geometryOps := videoTransformFilters(geometryCall, srcWidth, srcHeight)
				ops = append(ops, geometryOps...)
				ops = append(ops, portionSpeedPhrase(startSec, endSec, endBounded, call.Speed))
				ops = append(ops, fadeOpPhrases(fades, fadeTarget)...)
				audioFiltered := hasAudio && audioFades != ""
				filterComplex := videoPortionSpeedFilterComplex(appendFilterChain(filters, videoFades), startSec, endSec, endBounded, hasAudio, call.Speed, audioFades)
				args = ffmpegPortionSpeedArgs(input, filterComplex, hasAudio, audioFiltered, staged)
				notices = append(notices, "the normal-speed head and tail were re-encoded too — the joined segments must share one uniform stream.")
			} else {
				filters, transformOps := videoTransformFilters(call, srcWidth, srcHeight)
				ops = append(transformOps, fadeOpPhrases(fades, fadeTarget)...)
				audioFilters := ""
				if call.Speed != 0 {
					// atempo keeps the audio in sync with the setpts-rescaled
					// video; a clip with no audio stream simply ignores -af.
					audioFilters = atempoChain(call.Speed)
				}
				args = ffmpegTransformArgs(input, appendFilterChain(filters, videoFades), appendFilterChain(audioFilters, audioFades), staged)
			}
			transformArgv, err := runLocalFFmpeg(ctx, tools.Config, args)
			if err != nil {
				return nil, "transform failed", err
			}
			tempPath, err := promoteStagedOutput(staged, "atelier-video-*", ".mp4")
			if err != nil {
				return nil, "transform failed", err
			}
			output := ToolVideoResult{
				Model:   ffmpegModelName,
				Prompt:  "transform: " + strings.Join(ops, ", "),
				Count:   1,
				Videos:  []ToolVideoFile{{TempPath: tempPath, MimeType: "video/mp4"}},
				Notices: notices,
				Command: transformArgv,
			}
			return output, fmt.Sprintf("transformed the attached video with ffmpeg (%s)", strings.Join(ops, ", ")), nil
		},
		Activity: ffmpegActivity("transform"),
	}
}

// transformVideoSourceDimensions resolves the source clip's dimensions for an
// aspect-ratio crop: ffprobe when it resolves (any container), then the MP4
// tkhd read off the attached bytes — generation outputs are MP4, so the crop
// works even on a machine where ffprobe went missing.
func transformVideoSourceDimensions(ctx context.Context, config AppConfig, input, sourceDataURL string) (int, int, error) {
	width, height := 0, 0
	if _, ok := resolveLocalFFprobeBinary(config); ok {
		if probe, err := probeStagedMedia(ctx, config, input, "video"); err == nil {
			width, height = probe.Width, probe.Height
		}
	}
	if width <= 0 || height <= 0 {
		if data, _, err := decodeMediaDataURL(sourceDataURL); err == nil {
			if w, h, ok := mediasniff.MP4VideoDimensions(data); ok {
				width, height = int(w), int(h)
			}
		}
	}
	if width <= 0 || height <= 0 {
		return 0, 0, errors.New("transform_video could not read the attached clip's dimensions for the aspect-ratio crop — ffprobe is unavailable and the clip is not a readable MP4")
	}
	return width, height, nil
}

// transformAudioToolDefinition exposes transform_audio: fade an attached audio
// recording in from silence and/or out to silence — the single-clip fades
// transform_video gives a clip's soundtrack, for a standalone recording. Its
// own tool rather than a convert_audio param because convert_audio is
// deliberately probe-free and a fade-out needs the clip's duration; named for
// the ops transform_video already hosts rather than the one it ships with, so
// a later speed (atempoChain is audio-generic) lands here instead of in a
// third tool.
func transformAudioToolDefinition() HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "transform_audio",
		Title:       "Transform audio",
		Description: "Use this when the user asks to fade an attached AUDIO recording in or out — ease a podcast, voice memo, or music track in from silence at the start, fade it out (dip to silence) at the end, or both; \"fade out the last 3 seconds\", \"fade the song in\", \"dip the ending to silence\". For a video clip, use transform_video instead (its fadeIn/fadeOut take the picture and soundtrack together); to cut a segment out, split_audio; to change the format, convert_audio. Requires an attached audio file (one attached or @-mentioned this turn, or the conversation's newest audio). fadeIn (seconds) fades in from silence at the start; fadeOut (seconds) fades to silence over the recording's final stretch — each 0.1 to 30, at least one required; a fade longer than half the recording is shortened with a notice. The recording is re-encoded in its own format (a WAV stays WAV, an MP3 stays MP3; an unidentifiable codec becomes MP3 192kbps). The result is attached to the assistant reply and becomes the conversation's newest audio.",
		Example:     `{"name":"transform_audio","fadeOut":3}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: transformAudioParamSchema(),
		Validate: func(prefix string, call HarnessToolCall) []string {
			if errs := validateFadeParams(prefix, "transform_audio", call); len(errs) > 0 {
				return errs
			}
			if strings.TrimSpace(call.FadeTarget) != "" {
				return []string{prefix + ".fadeTarget is transform_video's — transform_audio fades the recording itself, so omit it"}
			}
			if call.FadeIn == 0 && call.FadeOut == 0 {
				return []string{prefix + ".transform_audio needs fadeIn, fadeOut, or both"}
			}
			return nil
		},
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			source := firstAttachedAudio(tools.AttachedAudios)
			if source == "" {
				return nil, "transform requires an attached audio file", errors.New("transform_audio requires an attached audio file — ask the user to attach one first")
			}
			staging, err := os.MkdirTemp("", "atelier-ffmpeg-*")
			if err != nil {
				return nil, "transform failed", err
			}
			defer os.RemoveAll(staging)
			input, err := stageMediaDataURL(staging, "input", source)
			if err != nil {
				return nil, "transform failed", err
			}
			// The fade-out is timed from the recording's end, so its
			// duration must be measurable (ffprobe, else the pure-Go sniff);
			// unlike the join there is no plain variant to degrade to, so an
			// unmeasurable fade-out fails closed. A fade-in alone starts at
			// zero and runs regardless — the measurement then only supplies
			// the codec and the clamp.
			fact, measured := joinAudioClipFactFor(ctx, tools.Config, input, source)
			if call.FadeOut > 0 && !measured {
				return nil, "transform failed", errors.New("transform_audio could not read the attached recording's duration for the fade out — ffprobe is unavailable and the file is not a readable WAV, MP3, FLAC, OGG, or M4A")
			}
			var notices []string
			fades := resolveFadePlan(call.FadeIn, call.FadeOut, fact.Duration)
			notices = append(notices, fades.Clamped...)
			ext, mimeType, codecArgs, targetNotice := transformAudioTarget(fact.Codec)
			if targetNotice != "" {
				notices = append(notices, targetNotice)
			}
			staged := filepath.Join(staging, "transformed"+ext)
			args := ffmpegTransformAudioArgs(input, strings.Join(audioFadeFilters(fades), ","), codecArgs, staged)
			transformArgv, err := runLocalFFmpeg(ctx, tools.Config, args)
			if err != nil {
				return nil, "transform failed", err
			}
			tempPath, err := promoteStagedOutput(staged, "atelier-audio-*", ext)
			if err != nil {
				return nil, "transform failed", err
			}
			ops := fadeOpPhrases(fades, "audio")
			return ToolAudioResult{
				Model:   ffmpegModelName,
				Prompt:  "transform: " + strings.Join(ops, ", "),
				Count:   1,
				Audios:  []ToolAudioFile{{TempPath: tempPath, MimeType: mimeType}},
				Notices: notices,
				Command: transformArgv,
			}, fmt.Sprintf("transformed the attached audio with ffmpeg (%s)", strings.Join(ops, ", ")), nil
		},
		Activity: ffmpegActivity("transform-audio"),
	}
}

// Silence-padding bounds. padAudioMaxSeconds (10 minutes) keeps a planner typo
// from writing a multi-hundred-megabyte PCM WAV; padAudioMinGapSeconds is the
// smallest gap worth re-encoding for — anything smaller is treated as already
// at the target length.
const (
	padAudioMaxSeconds    = 600.0
	padAudioMinGapSeconds = 0.01
)

// normalizePadAudioMode resolves pad_audio's side selector: "end" (the default,
// trailing silence), "start" (leading silence), or "both" (split evenly before
// and after so the recording sits centered in the target length).
func normalizePadAudioMode(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "end":
		return "end", true
	case "start":
		return "start", true
	case "both":
		return "both", true
	}
	return "", false
}

// parsePadAudioTargetSeconds reads pad_audio's target total length in seconds,
// accepting the same bare-decimal and unit forms normalizeDurationSeconds
// accepts ("5", "5s", "5.5 seconds") and rejecting non-finite or non-numeric
// strings.
func parsePadAudioTargetSeconds(raw string) (float64, bool) {
	normalized := normalizeDurationSeconds(raw)
	if normalized == "" {
		return 0, false
	}
	seconds, err := strconv.ParseFloat(normalized, 64)
	if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		return 0, false
	}
	return seconds, true
}

// padAudioSilenceFilters builds the -af chain for one pad_audio call.
// apad=whole_dur=<T> pads the tail to at least T; for leading or centered
// silence, adelay shifts every channel forward (all=1 covers mono, stereo, and
// multichannel alike) and apad closes any sub-millisecond remainder up to T
// before ffmpegPadAudioArgs' -t T caps the finished stream.
func padAudioSilenceFilters(mode string, targetSeconds, sourceSeconds float64) string {
	whole := "apad=whole_dur=" + formatJoinSeconds(targetSeconds)
	gap := targetSeconds - sourceSeconds
	var leadSeconds float64
	switch mode {
	case "start":
		leadSeconds = gap
	case "both":
		leadSeconds = gap / 2
	default:
		return whole
	}
	delayMs := int64(math.Round(leadSeconds * 1000))
	if delayMs <= 0 {
		return whole
	}
	return fmt.Sprintf("adelay=delays=%d:all=1,%s", delayMs, whole)
}

func padAudioModePhrase(mode string) string {
	switch mode {
	case "start":
		return "at the start"
	case "both":
		return "at the start and end"
	default:
		return "at the end"
	}
}

// padAudioToolDefinition exposes pad_audio: pad an attached audio recording
// with silence up to a stated total length using local ffmpeg (apad/adelay).
// Separate from transform_audio so the tool name is a clear routing target
// against cloud extend_audio when the user asks to "extend with silence /
// empty fillers".
func padAudioToolDefinition() HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "pad_audio",
		Title:       "Pad audio with silence",
		Description: "Use this when the user asks to lengthen or pad an attached AUDIO recording with SILENCE (empty filler, dead air, quiet padding) to reach a target total length — \"pad this audio to 5 seconds\", \"extend this clip to 5s with silence at the end\", \"add empty fillers at the end to make it 5s\", \"put a silent lead-in so it totals 10s\" — or by a stated amount — \"add 2s of silence at the end\", \"add 3 more seconds\". Nothing is generated — this runs locally with ffmpeg and adds pure silence, unlike extend_audio which generates new music or sound effects in the cloud. Requires an attached audio file (one attached or @-mentioned this turn, or the conversation's newest audio). duration is REQUIRED and is the FINISHED TOTAL length in seconds (e.g. \"5\"), NOT the amount of silence to add — up to 600s. When the user states an amount to ADD (\"add 2s of silence at the end\", \"add 3 more seconds\"), duration is the attached recording's current length plus that amount — the attachment note states the length (\"1 audio clip (4.376s)\"), so \"add 2s of silence\" on a 4.376s recording is duration \"6.376\", never \"2\". mode picks where the silence goes: \"end\" (the default, trailing silence), \"start\" (leading silence before the recording), or \"both\" (split evenly before and after). Fails when the recording is already at or longer than the requested total (use split_audio to trim instead). The recording is re-encoded in its own format (a WAV stays WAV, an MP3 stays MP3; an unidentifiable codec becomes MP3 192kbps). The result is attached to the assistant reply and becomes the conversation's newest audio.",
		Example:     `{"name":"pad_audio","duration":"5"}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: padAudioParamSchema(),
		Validate: func(prefix string, call HarnessToolCall) []string {
			if strings.TrimSpace(call.Duration) == "" {
				return []string{prefix + `.duration is required for pad_audio (finished total length in seconds, e.g. "5")`}
			}
			seconds, ok := parsePadAudioTargetSeconds(call.Duration)
			if !ok {
				return []string{prefix + `.duration must be a positive number of seconds for pad_audio (e.g. "5")`}
			}
			if seconds <= 0 || seconds > padAudioMaxSeconds {
				return []string{fmt.Sprintf("%s.duration must be greater than 0 and at most %v seconds for pad_audio", prefix, padAudioMaxSeconds)}
			}
			if _, ok := normalizePadAudioMode(call.Mode); !ok {
				return []string{prefix + `.mode must be "end", "start", or "both" for pad_audio`}
			}
			return nil
		},
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			source := firstAttachedAudio(tools.AttachedAudios)
			if source == "" {
				return nil, "pad requires an attached audio file", errors.New("pad_audio requires an attached audio file — ask the user to attach one first")
			}
			target, ok := parsePadAudioTargetSeconds(call.Duration)
			if !ok || target <= 0 || target > padAudioMaxSeconds {
				return nil, "pad failed", fmt.Errorf("pad_audio duration must be between 0 and %v seconds", padAudioMaxSeconds)
			}
			mode, ok := normalizePadAudioMode(call.Mode)
			if !ok {
				return nil, "pad failed", errors.New(`pad_audio mode must be "end", "start", or "both"`)
			}
			staging, err := os.MkdirTemp("", "atelier-ffmpeg-*")
			if err != nil {
				return nil, "pad failed", err
			}
			defer os.RemoveAll(staging)
			input, err := stageMediaDataURL(staging, "input", source)
			if err != nil {
				return nil, "pad failed", err
			}
			// Measure the source first: padding cannot silently truncate a file
			// that is already longer than the target (ffmpegPadAudioArgs passes
			// -t to cap apad's packet-sized tail), and leading/both padding
			// needs the real gap to size adelay. Fail closed when unmeasurable.
			fact, measured := joinAudioClipFactFor(ctx, tools.Config, input, source)
			if !measured {
				return nil, "pad failed", errors.New("pad_audio could not read the attached recording's duration — ffprobe is unavailable and the file is not a readable WAV, MP3, FLAC, OGG, or M4A")
			}
			// The executor's floor for an "add N seconds" request whose amount
			// rode as the total (pad_audio_recovery.go). A diagnostic, never a
			// notice: the result is exactly what the user asked for.
			var diagnostics []string
			if recovered, diagnostic := recoverPadAudioTarget(target, fact.Duration, tools.UserRequest, tools.TriageTask); recovered > 0 {
				target = recovered
				diagnostics = append(diagnostics, diagnostic)
			}
			if target-fact.Duration < padAudioMinGapSeconds {
				if fact.Duration > target {
					return nil, "pad failed", fmt.Errorf("pad_audio cannot pad the attached recording to %ss — it is already %ss long. duration is the finished total, not the amount of silence to add: to add %ss of silence, call pad_audio with duration %q; to shorten the recording, use split_audio instead", formatJoinSeconds(target), formatJoinSeconds(fact.Duration), formatJoinSeconds(target), formatJoinSeconds(fact.Duration+target))
				}
				return nil, "pad failed", fmt.Errorf("pad_audio has nothing to add — the attached recording is already %ss long (at the requested %ss target)", formatJoinSeconds(fact.Duration), formatJoinSeconds(target))
			}
			var notices []string
			ext, mimeType, codecArgs, targetNotice := padAudioTarget(fact.Codec)
			if targetNotice != "" {
				notices = append(notices, targetNotice)
			}
			filters := padAudioSilenceFilters(mode, target, fact.Duration)
			staged := filepath.Join(staging, "padded"+ext)
			args := ffmpegPadAudioArgs(input, filters, target, codecArgs, staged)
			padArgv, err := runLocalFFmpeg(ctx, tools.Config, args)
			if err != nil {
				return nil, "pad failed", err
			}
			tempPath, err := promoteStagedOutput(staged, "atelier-audio-*", ext)
			if err != nil {
				return nil, "pad failed", err
			}
			result := ToolAudioResult{
				Model:       ffmpegModelName,
				Prompt:      fmt.Sprintf("pad: to %ss with silence %s", formatJoinSeconds(target), padAudioModePhrase(mode)),
				Count:       1,
				Audios:      []ToolAudioFile{{TempPath: tempPath, MimeType: mimeType}},
				Notices:     notices,
				Diagnostics: diagnostics,
				Command:     padArgv,
			}
			result.measureAudioLength(ctx, tools.Config, tempPath, nil)
			if result.DurationSeconds == 0 {
				if outBytes, readErr := os.ReadFile(tempPath); readErr == nil {
					if seconds, ok := mediasniff.AudioDuration(outBytes); ok && seconds > 0 {
						result.DurationSeconds = seconds
					}
				}
			}
			if notice := soundLengthNotice(result, formatJoinSeconds(target)); notice != "" {
				result.Notices = append(result.Notices, notice)
			}
			delivered := formatJoinSeconds(target) + "s"
			if result.DurationSeconds > 0 {
				delivered = formatAudioLength(result.DurationSeconds)
			}
			summary := fmt.Sprintf("padded a %ss recording to %s with silence %s with ffmpeg",
				formatJoinSeconds(fact.Duration), delivered, padAudioModePhrase(mode))
			return result, summary, nil
		},
		Activity: ffmpegActivity("pad-audio"),
	}
}

// reverseVideoToolDefinition exposes reverse_video: play an attached clip
// backwards — the rewind/boomerang effect, and half of the reverse → extend →
// reverse pipeline that extends a clip's beginning (generation models only
// continue from the end).
func reverseVideoToolDefinition() HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "reverse_video",
		Title:       "Reverse video",
		Description: "Use this when the user asks to play an attached video backwards — reverse it, rewind it, a boomerang effect — delivering the same footage in reverse order. Requires an attached video clip (one attached or @-mentioned this turn, or the conversation's newest video). By default the audio plays backwards too, staying in sync with the picture; set mode \"mute\" to deliver the reversed clip with no sound — do that when the reversed clip will feed another generation step, because a backwards soundtrack is meaningless conditioning. That is also the recipe for extending a clip's BEGINNING, which video models cannot do directly (they only continue from the end): reverse_video the clip (mode \"mute\"), generate_video to extend the reversed clip, reverse_video the result, then join_videos. The video is re-encoded to H.264 — the reverse filter cannot stream-copy — and very long clips are refused, since reversing buffers every decoded frame in memory; split a long source with split_video and reverse the segments. The result is attached to the assistant reply and becomes the conversation's newest video.",
		Example:     `{"name":"reverse_video"}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: reverseVideoParamSchema(),
		Validate: func(prefix string, call HarnessToolCall) []string {
			switch strings.TrimSpace(call.Mode) {
			case "", "sound", "mute":
			default:
				return []string{prefix + `.mode must be "sound" or "mute" for reverse_video — whether the audio plays backwards or the clip is delivered silent`}
			}
			return nil
		},
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			source := firstAttachedVideo(tools.AttachedVideos)
			if source == "" {
				return nil, "reverse requires an attached video clip", errors.New("reverse_video requires an attached video clip — ask the user to attach one first")
			}
			staging, err := os.MkdirTemp("", "atelier-ffmpeg-*")
			if err != nil {
				return nil, "reverse failed", err
			}
			defer os.RemoveAll(staging)
			input, err := stageMediaDataURL(staging, "input", source)
			if err != nil {
				return nil, "reverse failed", err
			}
			duration, fps, width, height, hasAudio, err := reverseVideoSourceFacts(ctx, tools.Config, input, source)
			if err != nil {
				return nil, "reverse failed", err
			}
			if needed := reverseVideoMemoryEstimate(duration, fps, width, height); needed > reverseVideoMemoryBudgetBytes {
				return nil, "reverse failed", fmt.Errorf("reverse_video reverses in memory, and this clip (%ss at %dx%d, about %.1f GiB of decoded frames) exceeds the %d GiB budget — split_video it into shorter segments and reverse those, or use a shorter clip", formatPlaybackSpeed(duration), width, height, float64(needed)/(1<<30), reverseVideoMemoryBudgetBytes>>30)
			}
			mute := strings.TrimSpace(call.Mode) == "mute"
			staged := filepath.Join(staging, "reversed.mp4")
			reverseArgv, err := runLocalFFmpeg(ctx, tools.Config, ffmpegReverseVideoArgs(input, staged, mute))
			if err != nil {
				return nil, "reverse failed", err
			}
			tempPath, err := promoteStagedOutput(staged, "atelier-video-*", ".mp4")
			if err != nil {
				return nil, "reverse failed", err
			}
			notices := []string{
				"the video was re-encoded (H.264, CRF 18) — the reverse filter cannot stream-copy.",
			}
			prompt := "reverse: the clip plays backwards"
			summary := "reversed the attached video with ffmpeg (H.264, CRF 18, audio reversed)"
			if mute {
				notices = append(notices, "the audio track was dropped (mode \"mute\") — the reversed clip is silent.")
				prompt = "reverse: the clip plays backwards with no audio"
				summary = "reversed the attached video with ffmpeg (H.264, CRF 18, audio muted)"
			} else if !hasAudio {
				notices = append(notices, "the clip has no audio track, so the reversed clip is silent too.")
			}
			output := ToolVideoResult{
				Model:   ffmpegModelName,
				Prompt:  prompt,
				Count:   1,
				Videos:  []ToolVideoFile{{TempPath: tempPath, MimeType: "video/mp4"}},
				Notices: notices,
				Command: reverseArgv,
			}
			return output, summary, nil
		},
		Activity: ffmpegActivity("reverse"),
	}
}

// reverseVideoParamSchema frees the grammar to emit reverse_video's audio
// selector; the values are validated per-tool in the definition above.
func reverseVideoParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"mode": stringParam(`Optional — audio handling: "sound" (the default) plays the audio backwards in sync with the picture; "mute" delivers the reversed clip with no audio (use when the reversed clip will feed a video-generation step).`),
		},
		"required": []string{},
	}
}

// reverseVideoMemoryBudgetBytes caps the decoded-frame buffer one reverse_video
// call may need. The reverse filter holds EVERY frame until the clip ends —
// roughly width × height × 1.5 bytes each (yuv420p) at the clip's frame rate —
// so a minutes-long 4K source would buffer gigabytes before the first output
// frame. 4 GiB admits every AI-generated clip and most short creative ones
// (~43s of 1080p30) while refusing genuinely dangerous sources; the refusal
// names split_video so the planner can repair into bounded segments.
const reverseVideoMemoryBudgetBytes = int64(4) << 30

// reverseVideoDefaultFPS stands in for the frame rate when only the MP4 box
// sniff answers (no ffprobe): the sniffer reads no timing tables, and 30 sits
// at the upper-middle of typical sources — over-counting a 24fps clip is the
// safe direction for a memory guard.
const reverseVideoDefaultFPS = 30.0

// ffmpegReverseVideoArgs reverses playback: the frames play last-to-first and
// the audio with them (areverse), under the house re-encode preset — a stream
// copy cannot reverse. mode "mute" swaps the reversed audio for -an; a clip
// with no audio stream simply ignores -af (transform_video's speed path leans
// on the same tolerance).
func ffmpegReverseVideoArgs(input, output string, muteAudio bool) []string {
	args := []string{"-i", input, "-vf", "reverse"}
	if muteAudio {
		args = append(args, "-an")
	} else {
		args = append(args, "-af", "areverse")
	}
	return append(args,
		"-c:v", "libx264", "-preset", "veryfast", "-crf", "18",
		"-c:a", "aac", "-b:a", "192k", "-movflags", "+faststart", output)
}

// reverseVideoSourceFacts resolves what the memory guard needs about the
// attached clip: duration, frame rate, frame size, and audio presence.
// ffprobe answers for any container when it resolves; the MP4 box sniff
// (mvhd duration + tkhd dimensions) covers generation outputs without it,
// assuming 30fps since the sniffer reads no timing tables. Audio presence
// only feeds a notice, so a sniff without an mvhd audio marker is tolerated.
// The error fails closed and names the remedy: without a measurement the
// guard cannot size a buffer for a filter that decodes the whole clip.
func reverseVideoSourceFacts(ctx context.Context, config AppConfig, input, sourceDataURL string) (duration, fps float64, width, height int, hasAudio bool, err error) {
	if _, ok := resolveLocalFFprobeBinary(config); ok {
		if probe, probeErr := probeStagedMedia(ctx, config, input, "video"); probeErr == nil &&
			probe.Duration > 0 && probe.Width > 0 && probe.Height > 0 {
			probeFPS := probe.FPS
			if probeFPS <= 0 {
				probeFPS = reverseVideoDefaultFPS
			}
			return probe.Duration, probeFPS, probe.Width, probe.Height, probe.AudioCodec != "", nil
		}
	}
	if data, _, decodeErr := decodeMediaDataURL(sourceDataURL); decodeErr == nil {
		seconds, ok := mediasniff.MP4Duration(data)
		w, h, sizeOK := mediasniff.MP4VideoDimensions(data)
		if ok && sizeOK {
			return seconds, reverseVideoDefaultFPS, int(w), int(h), mediasniff.MP4HasAudioTrack(data), nil
		}
	}
	return 0, 0, 0, 0, false, errors.New("reverse_video could not measure the attached clip's length or frame size, and reversing buffers the whole decode in memory — Atelier refuses clips it cannot size. Install ffprobe (`brew install ffmpeg` includes it, or set both binaries in Settings → Local Tools) and re-attach the clip, or trim it to MP4 with split_video first")
}

// reverseVideoMemoryEstimate sizes the reverse filter's worst-case buffer:
// every frame of the clip decoded to yuv420p (1.5 bytes per pixel). It is a
// guard's approximation, not a quote — 10-bit or 4:2:2 sources decode larger,
// so the estimate errs small against those, which the 4 GiB budget's headroom
// absorbs.
func reverseVideoMemoryEstimate(duration, fps float64, width, height int) int64 {
	return int64(duration * fps * float64(width) * float64(height) * 1.5)
}

// probeMediaToolDefinition exposes probe_media: ffprobe facts of an attached
// clip as evidence — durations for split planning, codec facts for joins.
func probeMediaToolDefinition() HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "probe_media",
		Title:       "Probe media",
		Description: "Use this when the user asks about an attached clip's properties (how long is it, what resolution, what codecs, does it have audio) or when planning cuts and joins needs exact numbers. Runs the locally installed ffprobe on the newest attached video (or the attached audio when no video is attached) and returns duration, dimensions, frame rate, codecs, and container as evidence — flagging non-square-pixel clips that store frames at one size and display them larger (the display size and aspect ratio ride along). No parameters.",
		Example:     `{"name":"probe_media"}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: probeMediaParamSchema(),
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			source := firstAttachedVideo(tools.AttachedVideos)
			kind := "video"
			if source == "" {
				source = firstAttachedAudio(tools.AttachedAudios)
				kind = "audio"
			}
			if source == "" {
				return nil, "probe requires an attached clip", errors.New("probe_media requires an attached video or audio clip — ask the user to attach one first")
			}
			staging, err := os.MkdirTemp("", "atelier-ffmpeg-*")
			if err != nil {
				return nil, "probe failed", err
			}
			defer os.RemoveAll(staging)
			input, err := stageMediaDataURL(staging, "input", source)
			if err != nil {
				return nil, "probe failed", err
			}
			result, err := probeStagedMedia(ctx, tools.Config, input, kind)
			if err != nil {
				return nil, "probe failed", err
			}
			return result, probeSummary(result), nil
		},
		Activity: func(result HarnessToolResult) HarnessToolActivity {
			activity := defaultHarnessToolActivity(result)
			activity.Provider = "ffmpeg"
			activity.Command = []string{"ffprobe", "json"}
			return activity
		},
	}
}

// ToolTransitionListResult is list_video_transitions' payload: the xfade
// vocabulary the installed ffmpeg actually ships (join_videos' transition
// parameter accepts these names, with "crossfade" aliasing "fade"), the
// ffmpeg version they came from, and the substitution default.
type ToolTransitionListResult struct {
	Version     string   `json:"version"`
	Transitions []string `json:"transitions"`
	Default     string   `json:"default"`
	// Command records the executed ffmpeg argv behind the reported facts (the
	// CommandProvider contract).
	Command []string `json:"-"`
}

// ToolCommand names the executed argv of the local CLI run behind this result.
func (r ToolTransitionListResult) ToolCommand() []string { return r.Command }

// listVideoTransitionsToolDefinition exposes list_video_transitions: the
// installed ffmpeg's xfade vocabulary as evidence. Unlike the media tools it
// gates on ffmpeg resolving (the probe_media pattern) — its entire value is
// the report, and a planned call that can only fail helps no one.
func listVideoTransitionsToolDefinition() HarnessToolDefinition {
	return HarnessToolDefinition{
		Name:        "list_video_transitions",
		Title:       "List video transitions",
		Description: "Use this when the user asks which video transitions are available (crossfades, dissolves, wipes, slides) or before planning a join_videos call with an unusual transition. Reports the transitions the locally installed ffmpeg's xfade filter actually supports — the names join_videos' transition parameter accepts — along with the ffmpeg version. Requires a detected ffmpeg CLI. No parameters.",
		Example:     `{"name":"list_video_transitions"}`,
		Risk:        HarnessToolRiskRead,
		ParamSchema: listVideoTransitionsParamSchema(),
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			transitions, version, probeArgv, ok := installedXFadeTransitions(ctx, tools.Config)
			if !ok {
				return nil, "transition list failed", errors.New("list_video_transitions could not read the installed ffmpeg's xfade transitions — install ffmpeg (`brew install ffmpeg`, or set the binary in Settings → Local Tools) and try again")
			}
			result := ToolTransitionListResult{Version: version, Transitions: transitions, Default: "fade", Command: probeArgv}
			phrase := "the installed ffmpeg"
			if version != "" {
				phrase = "ffmpeg " + version
			}
			return result, fmt.Sprintf("%s supports %d video transitions (join_videos' transition parameter; default \"fade\")", phrase, len(transitions)), nil
		},
		Activity: ffmpegActivity("list-transitions"),
	}
}

func listVideoTransitionsParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           map[string]any{},
		"required":             []string{},
	}
}

// ffmpegActivity is the shared activity builder for the ffmpeg media tools:
// default media fields (kind/count/model ride the result type) plus the
// ffmpeg command and provider attribution. Provider is pre-filled so the
// engine layer's fal/ollama attribution (toolActivityFromResult) skips these —
// ffmpeg results are neither.
func ffmpegActivity(verb string) func(result HarnessToolResult) HarnessToolActivity {
	return func(result HarnessToolResult) HarnessToolActivity {
		activity := defaultHarnessToolActivity(result)
		activity.Provider = "ffmpeg"
		activity.Command = []string{"ffmpeg", verb}
		return activity
	}
}

// ---------------------------------------------------------------------------
// Summary phrases
// ---------------------------------------------------------------------------

func splitPrompt(start, end string) string {
	switch {
	case start != "" && end != "":
		return "segment " + start + "–" + end
	case start != "":
		return "segment from " + start
	case end != "":
		return "segment through " + end
	default:
		return "full clip"
	}
}

func splitRangePhrase(start, end string) string {
	phrase := splitPrompt(start, end)
	if phrase == "full clip" {
		return ""
	}
	return " " + phrase
}

func splitModePhrase(fast bool) string {
	if fast {
		return "fast stream copy"
	}
	return "re-encoded for an exact cut"
}

func joinModePhrase(streamCopy bool) string {
	if streamCopy {
		return "stream copy"
	}
	return "re-encoded"
}

func extractModePhrase(streamCopy bool, ext string) string {
	if streamCopy {
		if ext == ".m4a" {
			return "AAC copied without re-encoding"
		}
		return "MP3 copied without re-encoding"
	}
	return "converted to MP3"
}

func probeSummary(result ToolProbeResult) string {
	var parts []string
	if result.Duration > 0 {
		parts = append(parts, fmt.Sprintf("%gs", result.Duration))
	}
	if result.Width > 0 && result.Height > 0 {
		dims := fmt.Sprintf("%dx%d", result.Width, result.Height)
		if result.DisplayWidth > 0 && result.DisplayHeight > 0 {
			dims += fmt.Sprintf(" (displays as %dx%d", result.DisplayWidth, result.DisplayHeight)
			if result.DisplayAspectRatio != "" {
				dims += ", " + result.DisplayAspectRatio
			}
			dims += ")"
		}
		parts = append(parts, dims)
	}
	if result.Rotation != 0 {
		parts = append(parts, fmt.Sprintf("rotation %d°", result.Rotation))
	}
	if result.FPS > 0 {
		parts = append(parts, fmt.Sprintf("%ggfps", result.FPS))
	}
	codecs := result.VideoCodec
	if result.AudioCodec != "" {
		if codecs != "" {
			codecs += " + " + result.AudioCodec
		} else {
			codecs = result.AudioCodec
		}
	}
	if codecs != "" {
		parts = append(parts, codecs)
	}
	if result.Format != "" {
		parts = append(parts, "("+strings.SplitN(result.Format, ",", 2)[0]+")")
	}
	detail := strings.Join(parts, ", ")
	if detail == "" {
		return fmt.Sprintf("probed the attached %s with ffprobe (no streams reported)", result.Kind)
	}
	return fmt.Sprintf("probed the attached %s with ffprobe: %s", result.Kind, detail)
}

// ---------------------------------------------------------------------------
// Param schemas
// ---------------------------------------------------------------------------

func screenshotVideoParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"at":    stringParam(`The timestamp of the frame to capture — seconds ("42", "12.5") or clock ("00:01:30"); "0" is the first frame and "end" is the clip's final frame. May be a comma-separated list to capture several specific frames in one call ("0,9.08,18.17"). Either at or count is required; at wins when both are set.`),
			"count": intParam(fmt.Sprintf(`How many frames to capture at equal intervals across the whole clip (1–%d) — the tool reads the clip's duration itself, so no probe is needed. The batch form for "N screenshots at equal intervals"; omit at. Either at or count is required; at wins when both are set.`, screenshotTimestampsCap)),
		},
		"required": []string{},
	}
}

func contactSheetVideoParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"count":   intParam(fmt.Sprintf(`How many frames to tile (1–%d; omitted means the default %d) — captured at equal intervals across the whole clip, starting 10%% in so AI-generated clips' black opening frames are skipped. The tool reads the clip's duration itself, so no probe is needed. Omit when at is set.`, screenshotTimestampsCap, contactSheetDefaultCount)),
			"at":      stringParam(`Optional — explicit frame timestamps instead of equal intervals, in seconds ("42", "12.5") or clock ("00:01:30") or "end" for the clip's final frame; comma-separate for several ("0,9.08,18.17"), captured in that order. Wins when both at and count are set.`),
			"columns": intParam(fmt.Sprintf(`Optional — grid width in frames per row (1–%d); rows derive from the frame count. Omit for a near-square grid.`, screenshotTimestampsCap)),
		},
		"required": []string{},
	}
}

func splitVideoParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"start": stringParam("Optional — where the kept segment begins, in seconds (\"10\") or clock (\"00:01:30\"). Omit for the beginning of the clip."),
			"end":   stringParam("Optional — where the kept segment ends (exclusive), in seconds (\"25\") or clock (\"00:00:25\"). Omit for through the end."),
			"mode":  enumParam("Optional — \"accurate\" (the default) re-encodes for an exact cut; \"fast\" copies streams without re-encoding (instant, but cuts land on keyframes).", "fast", "accurate"),
		},
		"required": []string{},
	}
}

func joinVideosParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"mode":               enumParam("Optional — \"auto\" (the default) copies when every clip matches and re-encodes otherwise; \"copy\" forces a lossless stream copy; \"reencode\" forces re-encoding. A transition always re-encodes, so \"copy\" is invalid with one.", "auto", "copy", "reencode"),
			"transition":         enumParam("Optional — blend the clips through this transition at every junction instead of hard-cutting (\"crossfade\" is an alias for \"fade\"; \"iris\" for \"circleclose\" — the classic iris-out — and \"iris-in\" for \"circleopen\"). Re-encodes the join. Run list_video_transitions to see what the installed ffmpeg supports.", xfadeTransitionsEnum()...),
			"transitionDuration": numberParam("Optional — the transition's length in seconds, 0.1 to 10. Omit for 1 second. Ignored without transition."),
		},
		"required": []string{},
	}
}

// xfadeTransitionsEnum is the planner-facing transition vocabulary: the
// curated xfade list with the "crossfade" alias and the iris words spelled
// out up front (the grammar-constrained planner can only emit enum members).
func xfadeTransitionsEnum() []string {
	return append([]string{"fade", "crossfade", "iris", "iris-in"}, xfadeTransitions[1:]...)
}

func splitAudioParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"start": stringParam("Optional — where the kept segment begins, in seconds (\"10\") or clock (\"00:01:30\"). Omit for the beginning of the file."),
			"end":   stringParam("Optional — where the kept segment ends (exclusive), in seconds (\"25\") or clock (\"00:00:25\"). Omit for through the end."),
		},
		"required": []string{},
	}
}

func joinAudiosParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"mode":               enumParam("Optional — \"auto\" (the default) copies when every clip matches in codec, sample rate, and channel count, and re-encodes to the first clip's format otherwise; \"copy\" forces a lossless stream copy; \"reencode\" forces re-encoding. A crossfade always re-encodes, so \"copy\" is invalid with one.", "auto", "copy", "reencode"),
			"transition":         enumParam("Optional — join the clips through a transition at every junction instead of hard-cutting: \"crossfade\" (alias \"fade\") overlaps them through an equal-power blend and shortens the recording by one overlap per junction; \"dip\" (alias \"fadeblack\") fades the outgoing clip to silence and the incoming one in from silence at the cut with no overlap, keeping the combined length. Re-encodes the join into the first clip's format.", audioTransitions...),
			"transitionDuration": numberParam("Optional — the transition's length in seconds, 0.1 to 10 (a dip splits it: half fading out, half fading in). Omit for 1 second. Ignored without transition."),
		},
		"required": []string{},
	}
}

func extractAudioParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           map[string]any{},
		"required":             []string{},
	}
}

func removeAudioParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           map[string]any{},
		"required":             []string{},
	}
}

func convertAudioParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"format":  enumParam(`The output format: "mp3", "wav", "m4a", "flac", or "ogg".`, "mp3", "wav", "m4a", "flac", "ogg"),
			"quality": intParam(`Optional 1-100 for the lossy formats (mp3, m4a, ogg): higher means a higher bitrate (90+ ≈ 320 kbps, 70 ≈ 256, 40 ≈ 192 — the default, below ≈ 128). Omit for wav or flac — lossless has no quality knob.`),
		},
		"required": []string{"format"},
	}
}

func replaceAudioParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           map[string]any{},
		"required":             []string{},
	}
}

func transformVideoParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"aspectRatio": stringParam(`Optional — change the shape to a W:H ratio like "1:1", "4:5", "9:16", "16:9"; how the new shape is reached is set by mode. Applied before any resize.`),
			"mode":        stringParam(`Optional — how aspectRatio (or width+height together) is reached: "crop" (the default) trims the longer side from the center; "blur" fills the added canvas with an enlarged, heavily blurred copy of the frame (the standard vertical-video background); "pad" letterboxes with black bars. To have new scene content generated in the added area, use reframe_video.`),
			"width":       intParam("Optional — resize to this pixel width (with height, exactly those pixels via mode's shape rule; alone, aspect-preserving). Must be even."),
			"height":      intParam("Optional — resize to this pixel height (with width, exactly those pixels via mode's shape rule; alone, aspect-preserving). Must be even."),
			"rotate":      intParam(`Optional — rotate clockwise: 90, 180, or 270.`),
			"flip":        stringParam(`Optional — "horizontal" or "vertical".`),
			"speed":       numberParam("Optional — playback-speed multiplier: 3 plays three times as fast, 0.5 at half speed (slow motion). Between 0.25 and 8, not 1. The audio is tempo-adjusted to stay in sync. Alone it applies to the whole clip; with start/end it applies to that portion only."),
			"start":       stringParam(`Optional (requires speed) — portion bound in seconds ("10") or clock ("00:01:30"): the speed change applies from here; before it the clip plays at normal speed. Use split_video to cut a segment out instead.`),
			"end":         stringParam(`Optional (requires speed) — portion bound: the speed change applies until here; after it the clip plays at normal speed.`),
			"fadeIn":      numberParam("Optional — fade the opening in from black (with the sound rising from silence) over this many seconds, 0.1 to 30. Timed on the finished clip, after any speed change."),
			"fadeOut":     numberParam("Optional — fade the ending out to black (with the sound dipping to silence) over this many seconds, 0.1 to 30. A fade longer than half the clip is shortened."),
			"fadeTarget":  enumParam(`Optional (with fadeIn/fadeOut) — what the fades touch: "both" (the default: picture and soundtrack), "video" (picture only; the sound keeps playing), or "audio" (dip the sound only; the picture stays).`, "both", "video", "audio"),
		},
		"required": []string{},
	}
}

// transformAudioParamSchema declares transform_audio's fades: the same
// fadeIn/fadeOut transform_video takes, minus fadeTarget — a recording has only
// its sound to fade.
func transformAudioParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"fadeIn":  numberParam("Optional — fade in from silence over this many seconds at the start, 0.1 to 30."),
			"fadeOut": numberParam("Optional — fade out to silence over this many seconds at the end, 0.1 to 30. At least one of fadeIn/fadeOut is required; a fade longer than half the recording is shortened."),
		},
		"required": []string{},
	}
}

// padAudioParamSchema declares pad_audio's target total length and placement:
// both reuse existing HarnessToolCall fields (duration, mode) so the planner
// grammar needs no new slots.
func padAudioParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"duration": stringParam(`Required — the finished TOTAL length in seconds (e.g. "5"), not the amount of silence to add. When the user states an amount to add, pass the attached recording's length (stated in the attachment note) plus that amount. Must be greater than 0 and at most 600, and longer than the attached recording.`),
			"mode":     enumParam(`Optional — where the silence is placed: "end" (the default, trailing silence), "start" (leading silence before the recording), or "both" (split evenly before and after).`, "end", "start", "both"),
		},
		"required": []string{"duration"},
	}
}

func probeMediaParamSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           map[string]any{},
		"required":             []string{},
	}
}
