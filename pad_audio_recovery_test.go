package main

import (
	"math"
	"strings"
	"testing"
)

// TestReadPadAmount pins what counts as a clearly stated amount to add — the
// only reading recoverPadAudioTarget acts on. The additive rows are the
// phrasings a user actually writes for "add N seconds"; the rest are totals,
// multi-number requests, and per-side amounts, none of which may be read as
// one amount.
func TestReadPadAmount(t *testing.T) {
	cases := []struct {
		name  string
		text  string
		want  float64
		exact bool
	}{
		// The three requests from the recorded conversation.
		{"amount first, with a mention", "Add 2s silent padding to the end of @aud_1a2b3c4d", 2, true},
		{"amount first, bare", "Add 2s silent padding to the end.", 2, true},
		{"amount after the noun", "Add silent padding of 2.7s to the audio.", 2.7, true},
		{"seconds spelled out", "Please add 2 seconds of silence at the end.", 2, true},
		{"append", "append 3 seconds of silence", 3, true},
		{"pad with", "pad it with 3 seconds of silence", 3, true},
		{"extend by", "extend the recording by 1.5 seconds with silence", 1.5, true},
		{"another", "another 2s of silence at the end", 2, true},
		{"more before the unit", "2 more seconds of silence", 2, true},
		{"extra after the unit", "add silence, 2s extra", 2, true},
		{"longer", "make it 2 seconds longer with silence", 2, true},
		{"purpose clause after the amount", "add 30 seconds of silence so it doesn't cut off abruptly", 30, true},
		{"minutes", "add 1 minute of silence", 60, true},
		{"upper case", "ADD 2S SILENCE", 2, true},
		{"polite phrasing", "I'd like to add 2 seconds of silence", 2, true},
		{"question", "can you add another 2 seconds of silence?", 2, true},
		{"two mentions", "Add 2s silent padding to the end of @aud_1a2b3c4d and @aud_9f8e7d6c", 2, true},
		{"the amount after a colon", "add silence at the end: 2 seconds", 2, true},
		{"milliseconds", "append 500ms of silence", 0.5, true},
		{"a number without a unit is not a length", "add 10s of silence to the 2x version", 10, true},
		{"word amount names nothing numeric", "add two seconds of silence", 0, false},
		// Totals: an additive verb with target wording is a total, not an amount.
		{"pad to a total", "pad this audio to 5 seconds", 0, false},
		{"add … to make it", "add empty fillers at the end to make it 5s", 0, false},
		{"add … until", "add silence until the clip is 5s long", 0, false},
		{"add … so it reaches", "add silence so the recording reaches 10s", 0, false},
		{"extend to", "extend this clip to 5s with silence at the end", 0, false},
		{"add … for a", "add silence for a 10s clip", 0, false},
		{"total stated after the amount", "add 5 seconds in total", 0, false},
		// Several lengths: no single amount.
		{"compound edit", "add a 3s fade and 2s of silence", 0, false},
		{"amount and the clip's own length", "add 2s of silence to the 30s clip", 0, false},
		// A per-side amount is not the total the call adds.
		{"per side", "add silence at each end, 2s", 0, false},
		{"a negated addition next to a total", "don't add silence, pad to exactly 2s", 0, false},
		{"amount and a later cut point", "add 3s of silence and then split at 6s", 0, false},
		// Nothing additive.
		{"trim ask", "trim this to 2s", 0, false},
		{"plain pad to", "pad with silence to 10 seconds", 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := readPadAmount(tc.text)
			if got.exact != tc.exact || (got.exact && math.Abs(got.seconds-tc.want) > 0.0005) {
				t.Fatalf("readPadAmount(%q) = %+v, want exact=%v seconds=%v", tc.text, got, tc.exact, tc.want)
			}
		})
	}
}

// TestReadPadAmountFallsBackToTriageTask covers the authority order: the
// user's own message wins when it states an amount, and triage's task stands
// in when the user's wording names no number.
func TestReadPadAmountFallsBackToTriageTask(t *testing.T) {
	if got := readPadAmount("do it", "pad_audio: add 2s of silence at the end"); !got.exact || got.seconds != 2 {
		t.Fatalf("readPadAmount(user, triage) = %+v, want triage's 2s", got)
	}
	if got := readPadAmount("Add 3s of silence", "pad_audio: add 2s of silence at the end"); !got.exact || got.seconds != 3 {
		t.Fatalf("the user's own amount must outrank triage's paraphrase, got %+v", got)
	}
	if got := readPadAmount("", ""); got.exact {
		t.Fatalf("no text states an amount, got %+v", got)
	}
}

// TestRecoverPadAudioTarget pins the three recorded failure shapes and
// everything that must be left alone.
func TestRecoverPadAudioTarget(t *testing.T) {
	const lastTurn = "Add 2s silent padding to the end of @aud_1a2b3c4d"
	cases := []struct {
		name       string
		call       float64
		source     float64
		texts      []string
		want       float64
		diagnostic string
	}{
		{"amount passed raw, shorter than the recording", 2, 4.376, []string{lastTurn}, 6.376, `asked for a 2s total, but the recording is already 4.376s long and the user asked to add 2s, so the call ran with duration "6.376"`},
		{"a total converted from a stale length", 4.7, 4.376, []string{"Add 2s silent padding to the end."}, 6.376, `asked for a 4.7s total, but the user asked to add 2s to a 4.376s recording, so the call ran with duration "6.376"`},
		{"amount passed raw, longer than the recording", 2.7, 1.071, []string{"Add silent padding of 2.7s to the audio."}, 3.771, `the user asked to add 2.7s to a 1.071s recording`},
		{"a total rounded down is corrected", 6, 4.376, []string{"add 2s of silence"}, 6.376, ""},
		{"triage's task supplies the amount", 2, 4.376, []string{"go on", "pad_audio: add 2s of silence at the end"}, 6.376, ""},
		{"a clean rounded total stands", 6.4, 4.376, []string{"add 2s of silence"}, 0, ""},
		{"the exact total stands", 6.376, 4.376, []string{"add 2s of silence"}, 0, ""},
		{"a target-phrased request stands", 5, 3, []string{"pad this audio to 5 seconds"}, 0, ""},
		{"a target-phrased request shorter than the clip is not recovered", 5, 10, []string{"add empty fillers at the end to make it 5s"}, 0, ""},
		{"no stated amount is not recovered", 2, 4.376, []string{"tidy this clip up"}, 0, ""},
		{"several lengths are not recovered", 2, 4.376, []string{"add a 3s fade and 2s of silence"}, 0, ""},
		{"no text at all (a direct caller)", 2, 4.376, nil, 0, ""},
		{"past the ten-minute cap is not recovered", 5, 599, []string{"add 5s of silence"}, 0, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target, diagnostic := recoverPadAudioTarget(tc.call, tc.source, tc.texts...)
			if math.Abs(target-tc.want) > 0.0005 {
				t.Fatalf("recoverPadAudioTarget(%v, %v, %q) target = %v, want %v (diagnostic %q)", tc.call, tc.source, tc.texts, target, tc.want, diagnostic)
			}
			if tc.diagnostic != "" && !strings.Contains(diagnostic, tc.diagnostic) {
				t.Fatalf("diagnostic = %q, want it to contain %q", diagnostic, tc.diagnostic)
			}
			if tc.want == 0 && diagnostic != "" {
				t.Fatalf("a standing plan must carry no diagnostic, got %q", diagnostic)
			}
			if tc.want != 0 && diagnostic == "" {
				t.Fatal("a recovered target must carry a diagnostic")
			}
		})
	}
}
