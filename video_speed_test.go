package main

import (
	"math"
	"strings"
	"testing"
)

func speedTestParams() VideoSpeedParams {
	return VideoSpeedParams{
		Version: 1,
		Source:  VideoReframeSource{Width: 1920, Height: 1080, DurationSeconds: 10},
		Ranges: []VideoSpeedRange{
			{StartSeconds: 1, EndSeconds: 3, Speed: 0.5},
			{StartSeconds: 6, EndSeconds: 8, Speed: 2},
		},
	}
}

func TestVideoSpeedValidation(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*VideoSpeedParams)
		wantErr string
	}{
		{"valid", func(*VideoSpeedParams) {}, ""},
		{"wrong version", func(p *VideoSpeedParams) { p.Version = 2 }, "unsupported speed version"},
		{"zero dimensions", func(p *VideoSpeedParams) { p.Source.Width = 0 }, "valid source dimensions"},
		{"zero duration", func(p *VideoSpeedParams) { p.Source.DurationSeconds = 0 }, "valid source dimensions"},
		{"no ranges", func(p *VideoSpeedParams) { p.Ranges = nil }, "between 1 and"},
		{
			"too many ranges",
			func(p *VideoSpeedParams) {
				p.Ranges = nil
				for i := 0; i <= videoSpeedMaxRanges; i++ {
					p.Ranges = append(p.Ranges, VideoSpeedRange{StartSeconds: float64(i), EndSeconds: float64(i) + 0.5, Speed: 2})
				}
			},
			"between 1 and",
		},
		{"empty range", func(p *VideoSpeedParams) { p.Ranges[0] = VideoSpeedRange{StartSeconds: 1, EndSeconds: 1, Speed: 2} }, "non-empty ranges"},
		{"inverted range", func(p *VideoSpeedParams) { p.Ranges[0] = VideoSpeedRange{StartSeconds: 3, EndSeconds: 2, Speed: 2} }, "non-empty ranges"},
		{"past the end", func(p *VideoSpeedParams) { p.Ranges[1].EndSeconds = 11 }, "non-empty ranges"},
		{"negative start", func(p *VideoSpeedParams) { p.Ranges[0].StartSeconds = -0.5 }, "non-empty ranges"},
		{"nan bound", func(p *VideoSpeedParams) { p.Ranges[0].EndSeconds = math.NaN() }, "finite"},
		{"nan speed", func(p *VideoSpeedParams) { p.Ranges[0].Speed = math.NaN() }, "finite"},
		{"overlapping", func(p *VideoSpeedParams) { p.Ranges[1].StartSeconds = 2.5 }, "must not overlap"},
		{
			// Two retimes may share an edge — a stepped ramp.
			"touching", func(p *VideoSpeedParams) { p.Ranges[1].StartSeconds = 3 }, "",
		},
		{"sliver gap", func(p *VideoSpeedParams) { p.Ranges[1].StartSeconds = 3.05 }, "gap"},
		{"zero speed", func(p *VideoSpeedParams) { p.Ranges[0].Speed = 0 }, "playback multiplier"},
		{"too slow", func(p *VideoSpeedParams) { p.Ranges[0].Speed = 0.2 }, "playback multiplier"},
		{"too fast", func(p *VideoSpeedParams) { p.Ranges[0].Speed = 9 }, "playback multiplier"},
		{"normal speed", func(p *VideoSpeedParams) { p.Ranges[0].Speed = 1 }, "multiplier of 1"},
		{"renders under the floor", func(p *VideoSpeedParams) { p.Ranges[0].EndSeconds = 1.2; p.Ranges[0].Speed = 4 }, "must render at least"},
		{"unsorted input is sorted", func(p *VideoSpeedParams) {
			p.Ranges[0], p.Ranges[1] = p.Ranges[1], p.Ranges[0]
		}, ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			params := speedTestParams()
			test.mutate(&params)
			got, err := validateVideoSpeed(params)
			if test.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if got.Ranges[0].StartSeconds != 1 {
					t.Fatalf("ranges not sorted: %+v", got.Ranges)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("got %v, want error containing %q", err, test.wantErr)
			}
		})
	}
}

func TestVideoSpeedOutputSeconds(t *testing.T) {
	// 10s minus [1,3] and [6,8], plus 2s at 0.5x (4s) and 2s at 2x (1s).
	output, err := videoSpeedOutputSeconds(speedTestParams())
	if err != nil || math.Abs(output-11) > 1e-9 {
		t.Fatalf("got %g, %v; want 11", output, err)
	}
	if _, err := videoSpeedOutputSeconds(VideoSpeedParams{Version: 1}); err == nil {
		t.Fatal("invalid params must be refused")
	}
}

func TestVideoSpeedFFmpegArgs(t *testing.T) {
	params := speedTestParams()

	t.Run("silent clip", func(t *testing.T) {
		args, err := videoSpeedFFmpegArgs(params, "in.mp4", "out.mp4", false, 30)
		if err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(args, " ")
		for _, want := range []string{
			// The normal-speed head and the gap between the ranges are
			// ordinary segments, so the output is one continuous timeline.
			"[0:v]trim=start=0:end=1,setpts=PTS-STARTPTS,fps=30[v0]",
			"[0:v]trim=start=1:end=3,setpts=(PTS-STARTPTS)/0.5,fps=30[v1]",
			"[0:v]trim=start=3:end=6,setpts=PTS-STARTPTS,fps=30[v2]",
			"[0:v]trim=start=6:end=8,setpts=(PTS-STARTPTS)/2,fps=30[v3]",
			"[0:v]trim=start=8:end=10,setpts=PTS-STARTPTS,fps=30[v4]",
			"[v0][v1][v2][v3][v4]concat=n=5:v=1:a=0[outv]",
			"-noautorotate", "-map", "[outv]", "-an", "-c:v", "libx264", "-crf", "18",
		} {
			if !strings.Contains(joined, want) {
				t.Fatalf("args missing %q: %s", want, joined)
			}
		}
		if strings.Contains(joined, "atrim") {
			t.Fatalf("silent clip must have no audio chains: %s", joined)
		}
	})

	t.Run("audio clip", func(t *testing.T) {
		args, err := videoSpeedFFmpegArgs(params, "in.mp4", "out.mp4", true, 30)
		if err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(args, " ")
		for _, want := range []string{
			"[0:a]atrim=start=0:end=1,asetpts=PTS-STARTPTS[a0]",
			"[0:a]atrim=start=1:end=3,asetpts=(PTS-STARTPTS)/0.5,atempo=0.5[a1]",
			"[0:a]atrim=start=6:end=8,asetpts=(PTS-STARTPTS)/2,atempo=2[a3]",
			"[v0][a0][v1][a1][v2][a2][v3][a3][v4][a4]concat=n=5:v=1:a=1[outv]",
			"-c:a", "aac", "-b:a", "192k",
		} {
			if !strings.Contains(joined, want) {
				t.Fatalf("args missing %q: %s", want, joined)
			}
		}
	})

	t.Run("extremes and unknown frame rate", func(t *testing.T) {
		params := VideoSpeedParams{
			Version: 1,
			Source:  VideoReframeSource{Width: 1920, Height: 1080, DurationSeconds: 10},
			Ranges: []VideoSpeedRange{
				{StartSeconds: 0, EndSeconds: 5, Speed: 0.25},
				{StartSeconds: 5, EndSeconds: 10, Speed: 8},
			},
		}
		args, err := videoSpeedFFmpegArgs(params, "in.mp4", "out.mp4", true, 0)
		if err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(args, " ")
		// atempo tops out at 2x an instance, so the extremes ride a chain.
		for _, want := range []string{"atempo=0.5,atempo=0.5[a0]", "atempo=2.0,atempo=2.0,atempo=2[a1]", "concat=n=2:v=1:a=1[outv]"} {
			if !strings.Contains(joined, want) {
				t.Fatalf("args missing %q: %s", want, joined)
			}
		}
		if strings.Contains(joined, "fps=") {
			t.Fatalf("an unknown frame rate must pin none: %s", joined)
		}
	})

	t.Run("guards", func(t *testing.T) {
		if _, err := videoSpeedFFmpegArgs(speedTestParams(), "same.mp4", "same.mp4", false, 30); err == nil {
			t.Fatal("identical input/output must be refused")
		}
		if _, err := videoSpeedFFmpegArgs(VideoSpeedParams{Version: 1}, "in.mp4", "out.mp4", false, 30); err == nil {
			t.Fatal("invalid params must be refused")
		}
	})
}

func TestVideoSpeedSummary(t *testing.T) {
	if got := videoSpeedSummary(speedTestParams()); got != "0.5x from 1s to 3s, 2x from 6s to 8s" {
		t.Fatalf("got %q", got)
	}
	whole := VideoSpeedParams{Version: 1, Source: VideoReframeSource{Width: 1920, Height: 1080, DurationSeconds: 10},
		Ranges: []VideoSpeedRange{{StartSeconds: 0, EndSeconds: 10, Speed: 1.75}}}
	if got := videoSpeedSummary(whole); got != "1.75x whole clip" {
		t.Fatalf("got %q", got)
	}
	if got := videoSpeedSummary(VideoSpeedParams{Version: 1}); got != "speed" {
		t.Fatalf("got %q", got)
	}
}
