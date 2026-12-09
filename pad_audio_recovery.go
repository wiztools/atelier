package main

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// Recovering the length a pad_audio call meant.
//
// pad_audio's duration is the finished TOTAL length, but a user naturally
// states the amount to ADD ("Add 2s silent padding to the end"), and turning
// one into the other takes the recording's own length — which neither triage
// nor the planner could see: the attachment note was counts only. In one
// conversation the conversion failed three turns running. "Add silent
// padding of 2.7s" padded a 1.071s clip to a 2.7s total (1.6s added). "Add 2s
// silent padding to the end" was answered with a total computed from a stale
// length — 4.7 = 2.7 + 2 on a clip a join had grown to 4.376s — so 0.32s of
// silence shipped under a reply that said 2s. And the retry passed the amount
// raw (duration "2"), which the executor refused as shorter than the clip,
// advising a trim: the opposite of the ask.
//
// The attachment note now carries each clip's length so the models can do the
// arithmetic, and both prompts teach the conversion. This is the executor's
// floor (the video_call_recovery.go stance): the executor measures the
// recording anyway, so it is the one party that can always turn "add N
// seconds" into the total the call needs. It recovers only on a clearly
// stated amount — one length, additive wording, no target phrasing — because
// here a wrong reading changes what the user is handed; anything less keeps
// the refusal, which now names the call that would have worked.

// padAudioRecoveryTolerance is how far a planned total may sit from the
// recording's length plus the stated amount and still count as the planner's
// own conversion: a total rounded to a clean number ("6.4" for 4.376 + 2)
// runs exactly as planned.
const padAudioRecoveryTolerance = 0.1

// padLengthCore is the shared "a number with a time unit" fragment — "2s",
// "2.7 s", "45 seconds", "1.5 min" — capturing the number and the unit.
const padLengthCore = `(\d+(?:\.\d+)?)\s*(ms|s\b|sec(?:ond)?s?\b|min(?:ute)?s?\b)`

// padLengthSource is padLengthCore behind a token boundary, so the number
// starts a token and the "3s" inside "mp3s" never reads as a length.
const padLengthSource = `(?:^|[^\w.])` + padLengthCore

var (
	padMentionPattern = regexp.MustCompile(`@[A-Za-z0-9_]+`)
	// padAddVerbPattern reads "add 2s", "add silent padding of 2.7s", "append
	// 2 seconds": an additive verb with the first stated length after it. The
	// stretch between them is captured so target wording there ("to make it",
	// "until") can veto the reading — padPadWithPattern ("pad it with 2
	// seconds", never "pad with silence to 10 seconds") and padExtendByPattern
	// ("extend by 2s") capture theirs for the same reason.
	padAddVerbPattern    = regexp.MustCompile(`\b(?:add|append|insert)(?:s|ed|ing)?\b([^.\n]{0,40}?)` + padLengthSource)
	padExtendByPattern   = regexp.MustCompile(`\bextend(?:s|ed|ing)?\b[^.\n]{0,40}?\bby\b([^.\n]{0,20}?)` + padLengthSource)
	padPadWithPattern    = regexp.MustCompile(`\bpad(?:s|ded|ding)?\b[^.\n]{0,40}?\bwith\b([^.\n]{0,20}?)` + padLengthSource)
	padAnotherPattern    = regexp.MustCompile(`\b(?:another|additional)\s+` + padLengthCore)
	padMorePattern       = regexp.MustCompile(`(?:^|[^\w.])(\d+(?:\.\d+)?)\s+(?:more|extra)\s+(ms|s\b|sec(?:ond)?s?\b|min(?:ute)?s?\b)`)
	padExtraAfterPattern = regexp.MustCompile(padLengthSource + `\s*(?:more|extra)\b`)
	padLongerPattern     = regexp.MustCompile(padLengthSource + `[^.\n]{0,12}?\blonger\b`)
	// padLengthPattern is every stated length in a text, for the exactness
	// check.
	padLengthPattern = regexp.MustCompile(padLengthSource)
	// padTargetBetweenPattern is target wording between an additive verb and
	// the length: "add silence to make it 5s" states a total, not an amount.
	// "Add silent padding of 2.7s" carries none of it; "add silence at each
	// end, 2s" is vetoed too — "each" names a per-side amount the call cannot
	// express.
	padTargetBetweenPattern = regexp.MustCompile(`\b(?:to|until|till|so|total|totals|reach|reaches|make|makes|making|into|up|length|each|per|every|apiece)\b|\b(?:for|as)\s+an?\b`)
	// padTargetAfterPattern is target wording right after a length: "5s
	// total", "5 seconds long".
	padTargetAfterPattern = regexp.MustCompile(`^\s*(?:(?:in\s+)?total|long|overall|altogether|combined)\b`)
)

// padAmountRead is what a request states about the silence to add.
type padAmountRead struct {
	seconds float64
	// exact reports that the request words an addition and states exactly one
	// length: "add 2s of silence", never "add a 3s fade and 2s of silence".
	exact bool
}

// readPadAmount reads the seconds a request asks to ADD to a recording, from
// the texts describing it in order of authority (the user's own message, then
// triage's task): the first stating exactly one additive length wins. A
// request that words an addition but names several lengths, or names its
// length only as a total, states nothing recoverable.
func readPadAmount(texts ...string) padAmountRead {
	for _, text := range texts {
		if strings.TrimSpace(text) == "" {
			continue
		}
		lowered := strings.ToLower(padMentionPattern.ReplaceAllString(text, ""))
		seconds, ok := padAdditiveAmount(lowered)
		if !ok {
			continue
		}
		exact := true
		for _, match := range padLengthPattern.FindAllStringSubmatch(lowered, -1) {
			if value, unitOK := padLengthSeconds(match[1], match[2]); unitOK && math.Abs(value-seconds) > 0.0005 {
				exact = false
				break
			}
		}
		if !exact {
			continue
		}
		return padAmountRead{seconds: seconds, exact: true}
	}
	return padAmountRead{}
}

// padAdditiveAmount returns the length an additive construction states — the
// earliest match across the constructions, each with its target-wording veto.
func padAdditiveAmount(text string) (float64, bool) {
	seconds, start := 0.0, 0
	found := false
	consider := func(value float64, at int) {
		if !found || at < start {
			seconds, start, found = value, at, true
		}
	}
	// vetted reports whether the text right after a matched length carries
	// no target wording ("5s total").
	vetted := func(after string) bool {
		return !padTargetAfterPattern.MatchString(after)
	}
	for _, pattern := range []*regexp.Regexp{padAddVerbPattern, padPadWithPattern, padExtendByPattern} {
		if match := pattern.FindStringSubmatchIndex(text); len(match) >= 8 &&
			!padTargetBetweenPattern.MatchString(text[match[2]:match[3]]) &&
			vetted(text[match[1]:]) {
			if value, ok := padLengthSeconds(text[match[4]:match[5]], text[match[6]:match[7]]); ok {
				consider(value, match[0])
			}
		}
	}
	// The rest state their amount in a construction that is additive by
	// shape; each captures exactly its length's number and unit.
	for _, pattern := range []*regexp.Regexp{padAnotherPattern, padMorePattern, padExtraAfterPattern, padLongerPattern} {
		if match := pattern.FindStringSubmatchIndex(text); len(match) >= 6 && vetted(text[match[1]:]) {
			if value, ok := padLengthSeconds(text[match[2]:match[3]], text[match[4]:match[5]]); ok {
				consider(value, match[0])
			}
		}
	}
	return seconds, found
}

// padLengthSeconds converts a captured length — number and unit — to seconds.
func padLengthSeconds(number, unit string) (float64, bool) {
	value, err := strconv.ParseFloat(number, 64)
	if err != nil || value <= 0 {
		return 0, false
	}
	switch {
	case unit == "ms":
		return value / 1000, true
	case strings.HasPrefix(unit, "min"):
		return value * 60, true
	default:
		return value, true
	}
}

// recoverPadAudioTarget returns the total pad_audio should pad to when the
// planned duration cannot be the total the user meant, or zero when the plan
// stands. The recording's length is the executor's own measurement, so:
//
//   - A duration shorter than the recording is never a usable total — padding
//     cannot shorten — and on an "add N seconds" request it is the amount
//     passed raw: the target becomes the recording's length plus N.
//   - A usable total that is not the recording's length plus N was converted
//     from some other length (a stale clip from an earlier turn); it is
//     corrected the same way — and so is a total equal to N itself, the
//     amount passed raw on a recording shorter than it (the first shape above
//     only catches the recordings it exceeds). A request that names a total
//     never reaches here: its target wording ("to make it", "until") vetoes
//     the additive reading.
//
// The second return is the diagnostic recording what was read and run.
func recoverPadAudioTarget(callSeconds, sourceSeconds float64, texts ...string) (float64, string) {
	read := readPadAmount(texts...)
	if !read.exact {
		return 0, ""
	}
	want := sourceSeconds + read.seconds
	if math.Abs(callSeconds-want) <= padAudioRecoveryTolerance {
		return 0, ""
	}
	if want > padAudioMaxSeconds || want-sourceSeconds < padAudioMinGapSeconds {
		return 0, ""
	}
	amount, planned, source, target := formatJoinSeconds(read.seconds), formatJoinSeconds(callSeconds), formatJoinSeconds(sourceSeconds), formatJoinSeconds(want)
	if callSeconds < sourceSeconds {
		return want, fmt.Sprintf("The planned call asked for a %ss total, but the recording is already %ss long and the user asked to add %ss, so the call ran with duration %q (the recording's length plus the amount to add).", planned, source, amount, target)
	}
	return want, fmt.Sprintf("The planned call asked for a %ss total, but the user asked to add %ss to a %ss recording, so the call ran with duration %q (the recording's length plus the amount to add).", planned, amount, source, target)
}
