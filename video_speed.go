package main

// The Video Editor's deterministic speed contract. Ranges name the RETIMED
// stretches of an ALREADY canonical (zero-origin, square-pixel) source, in
// source seconds; footage outside every range plays at normal speed. Each
// range carries its own playback multiplier — a whole-clip change is one
// range over the full length, a slow-motion section one range over part of
// it — in transform_video's vocabulary (the setpts rescale for the picture,
// the pitch-preserving atempo chain for the sound). Session ownership and
// probing are separate concerns. Nothing here invokes the chat harness or a
// media provider.

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

const videoSpeedMaxRanges = 20

// videoSpeedMin/Max bound a range's multiplier — transform_video's validated
// range, shared so the chat tool and the editor cannot drift apart. The
// ceiling is also what atempoChain decomposes inside its [0.5, 2] envelope.
const (
	videoSpeedMin = 0.25
	videoSpeedMax = 8.0
)

// Every segment the render cuts the source into — a range, or the normal-speed
// gap between two — renders at least this long on the output timeline;
// anything shorter is a cut (the join transitions' and the fades' floor). The
// floor also keeps each concat segment long enough to hold a frame: a
// zero-frame video segment beside an audio one desyncs the joined output.
const videoSpeedMinRenderedSeconds = 0.1

// Ranges may touch (0–5s at 2x beside 5–10s at 4x is a stepped ramp), so a
// sub-millisecond overlap is the only degenerate shared edge.
const videoSpeedMinOverlapSeconds = 0.001

// VideoSpeedRange is one retimed stretch, in source seconds.
type VideoSpeedRange struct {
	StartSeconds float64 `json:"startSeconds"`
	EndSeconds   float64 `json:"endSeconds"`
	Speed        float64 `json:"speed"`
}

// VideoSpeedParams is the speed kind's payload. Source mirrors the reframe
// payload's stale-source guard: the submitter must name the copy it marked
// the ranges against.
type VideoSpeedParams struct {
	Version int                `json:"version"`
	Source  VideoReframeSource `json:"source"`
	Ranges  []VideoSpeedRange  `json:"ranges"`
}

// validateVideoSpeed returns an owned, chronologically sorted copy of the
// retime ranges.
func validateVideoSpeed(params VideoSpeedParams) (VideoSpeedParams, error) {
	if params.Version != 1 {
		return VideoSpeedParams{}, errors.New("unsupported speed version")
	}
	source := params.Source
	if !videoReframeDimension(source.Width) || !videoReframeDimension(source.Height) || !videoReframeFinite(source.DurationSeconds) || source.DurationSeconds <= 0 {
		return VideoSpeedParams{}, errors.New("speed requires valid source dimensions and a finite positive duration")
	}
	if len(params.Ranges) == 0 || len(params.Ranges) > videoSpeedMaxRanges {
		return VideoSpeedParams{}, fmt.Errorf("speed requires between 1 and %d ranges", videoSpeedMaxRanges)
	}
	params.Ranges = append([]VideoSpeedRange(nil), params.Ranges...)
	// Check finite bounds before sorting: NaN would violate the comparator.
	for _, entry := range params.Ranges {
		if !videoReframeFinite(entry.StartSeconds) || !videoReframeFinite(entry.EndSeconds) || !videoReframeFinite(entry.Speed) {
			return VideoSpeedParams{}, errors.New("speed range bounds must be finite")
		}
	}
	sort.Slice(params.Ranges, func(i, j int) bool { return params.Ranges[i].StartSeconds < params.Ranges[j].StartSeconds })
	var cursor float64
	for _, entry := range params.Ranges {
		if entry.StartSeconds < 0 || entry.EndSeconds > source.DurationSeconds || entry.StartSeconds >= entry.EndSeconds {
			return VideoSpeedParams{}, errors.New("speed ranges must be non-empty ranges inside the source duration")
		}
		if gap := entry.StartSeconds - cursor; gap < -videoSpeedMinOverlapSeconds {
			return VideoSpeedParams{}, errors.New("speed ranges must not overlap")
		} else if gap > 0 && gap < videoSpeedMinRenderedSeconds {
			return VideoSpeedParams{}, fmt.Errorf("the normal-speed gap before a speed range is too short — let the ranges touch or leave at least %gs between them", videoSpeedMinRenderedSeconds)
		}
		if entry.Speed < videoSpeedMin || entry.Speed > videoSpeedMax {
			return VideoSpeedParams{}, fmt.Errorf("speed must be a playback multiplier between %v and %v (2 plays twice as fast, 0.5 at half speed)", videoSpeedMin, videoSpeedMax)
		}
		if entry.Speed == 1 {
			return VideoSpeedParams{}, errors.New("a speed range must not use a multiplier of 1 — footage outside every range already plays at normal speed")
		}
		if (entry.EndSeconds-entry.StartSeconds)/entry.Speed < videoSpeedMinRenderedSeconds {
			return VideoSpeedParams{}, fmt.Errorf("a speed range must render at least %gs at its speed — lengthen it or lower the speed", videoSpeedMinRenderedSeconds)
		}
		cursor = entry.EndSeconds
	}
	return params, nil
}

// videoSpeedOutputSeconds reports the expected render duration: the source
// length with each range's stretch replaced by that stretch divided by its
// speed.
func videoSpeedOutputSeconds(params VideoSpeedParams) (float64, error) {
	params, err := validateVideoSpeed(params)
	if err != nil {
		return 0, err
	}
	output := params.Source.DurationSeconds
	for _, entry := range params.Ranges {
		length := entry.EndSeconds - entry.StartSeconds
		output -= length
		output += length / entry.Speed
	}
	return output, nil
}

// videoSpeedSummary is the human-readable payload digest for adoption notes:
// "2x whole clip", or one phrase per range.
func videoSpeedSummary(params VideoSpeedParams) string {
	params, err := validateVideoSpeed(params)
	if err != nil {
		return "speed"
	}
	if len(params.Ranges) == 1 && params.Ranges[0].StartSeconds <= 0 && params.Ranges[0].EndSeconds >= params.Source.DurationSeconds {
		return formatPlaybackSpeed(params.Ranges[0].Speed) + "x whole clip"
	}
	phrases := make([]string, 0, len(params.Ranges))
	for _, entry := range params.Ranges {
		phrases = append(phrases, fmt.Sprintf("%sx from %ss to %ss", formatPlaybackSpeed(entry.Speed), videoReframeNumber(entry.StartSeconds), videoReframeNumber(entry.EndSeconds)))
	}
	return strings.Join(phrases, ", ")
}

// videoSpeedFFmpegArgs builds a local render that retimes exactly the
// validated ranges: the source is cut into consecutive segments at every
// range boundary, each segment trimmed and rebased to zero (the picture's
// timestamps divided by its speed, the sound riding the same rescale plus the
// atempo chain that keeps pitch and sync), and all concat'd in one pass. A
// normal-speed gap between ranges is an ordinary segment, so the output is one
// continuous timeline starting at 0. fps — the probed source frame rate, when
// known — pins every segment to a constant frame rate: a speed-up then drops
// frames and a slow motion repeats them, instead of the rescaled timestamps
// passing through to a variable-rate file. There is no motion interpolation.
// Inputs are normalized session copies, so -noautorotate keeps the decode at
// the probed dimensions like the reframe render; no -copyts.
func videoSpeedFFmpegArgs(params VideoSpeedParams, input, output string, hasAudio bool, fps float64) ([]string, error) {
	params, err := validateVideoSpeed(params)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(input) == "" || strings.TrimSpace(output) == "" || input == output {
		return nil, errors.New("speed requires distinct input/output paths")
	}
	type segment struct {
		start, end float64
		speed      float64 // 0 plays at normal speed
	}
	segments := []segment{}
	cursor := 0.0
	for _, entry := range params.Ranges {
		if entry.StartSeconds > cursor {
			segments = append(segments, segment{cursor, entry.StartSeconds, 0})
		}
		segments = append(segments, segment{entry.StartSeconds, entry.EndSeconds, entry.Speed})
		cursor = entry.EndSeconds
	}
	if cursor < params.Source.DurationSeconds {
		segments = append(segments, segment{cursor, params.Source.DurationSeconds, 0})
	}
	fpsStage := ""
	if videoReframeFinite(fps) && fps > 0 {
		fpsStage = ",fps=" + formatFilterFPS(fps)
	}
	videoChains := make([]string, 0, len(segments))
	audioChains := make([]string, 0, len(segments))
	concatInputs := make([]string, 0, len(segments)*2)
	for i, segment := range segments {
		bound := "start=" + videoReframeNumber(segment.start) + ":end=" + videoReframeNumber(segment.end)
		speedExpr, atempo := "PTS-STARTPTS", ""
		if segment.speed > 0 {
			speedExpr = "(PTS-STARTPTS)/" + formatPlaybackSpeed(segment.speed)
			atempo = "," + atempoChain(segment.speed)
		}
		videoChains = append(videoChains, fmt.Sprintf("[0:v]trim=%s,setpts=%s%s[v%d]", bound, speedExpr, fpsStage, i))
		if hasAudio {
			audioChains = append(audioChains, fmt.Sprintf("[0:a]atrim=%s,asetpts=%s%s[a%d]", bound, speedExpr, atempo, i))
		}
		concatInputs = append(concatInputs, fmt.Sprintf("[v%d]", i))
		if hasAudio {
			concatInputs = append(concatInputs, fmt.Sprintf("[a%d]", i))
		}
	}
	graph := strings.Join(append(videoChains, audioChains...), ";") +
		";" + strings.Join(concatInputs, "") + fmt.Sprintf("concat=n=%d:v=1:a=%d[outv]", len(segments), boolToInt(hasAudio))
	args := []string{"-nostdin", "-n", "-noautorotate", "-i", input, "-filter_complex", graph, "-map", "[outv]", "-fps_mode", "passthrough", "-c:v", "libx264", "-preset", "veryfast", "-crf", "18", "-pix_fmt", "yuv420p"}
	if hasAudio {
		args = append(args, "-c:a", "aac", "-b:a", "192k")
	} else {
		args = append(args, "-an")
	}
	return append(args, "-movflags", "+faststart", output), nil
}
