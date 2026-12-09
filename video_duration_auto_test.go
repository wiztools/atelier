package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// === Video duration "auto" option ===
//
// Seedance supports duration "auto" (the model sizes the clip to the prompt),
// but other video models don't — Kling's duration enum is just ["5","10"]. The
// resolver must pass "auto" through to models that accept it and DROP it (with a
// notice) for models that don't, so the UI can offer "auto" unconditionally
// without 422ing on non-Seedance models.

// TestResolveVideoBodySeedanceAutoDurationPassesThrough asserts that against the
// Seedance schema (whose duration enum includes "auto"), the value is sent as-is
// with no notice — letting Seedance size the clip to fit narration.
func TestResolveVideoBodySeedanceAutoDurationPassesThrough(t *testing.T) {
	body, notices, _, _ := resolveVideoBody(loadSchema(t, "seedance-2.0-image-to-video"),
		VideoGenerateRequest{
			Model:    "bytedance/seedance-2.0/image-to-video",
			Prompt:   "a kid narrating a story",
			Duration: "auto",
		},
		builtinFalOverrides())
	if body["duration"] != "auto" {
		t.Fatalf("duration = %v, want \"auto\" passed through for Seedance", body["duration"])
	}
	if len(notices) != 0 {
		t.Fatalf("expected no notices when Seedance accepts the duration, got %v", notices)
	}
}

// TestResolveVideoBodyAutoDurationDroppedForKling is the safety regression: when
// "auto" is sent to a model whose duration enum doesn't include it (Kling:
// ["5","10"]), the resolver must drop it with a notice rather than passing it
// through and 422ing at fal. The request still runs — the model picks its own
// default duration.
func TestResolveVideoBodyAutoDurationDroppedForKling(t *testing.T) {
	body, notices, _, _ := resolveVideoBody(loadSchema(t, "kling-image-to-video"),
		VideoGenerateRequest{
			Model:    "fal-ai/kling-video/v2/master/image-to-video",
			Prompt:   "a drone shot over a forest",
			Duration: "auto",
		},
		builtinFalOverrides())
	if _, present := body["duration"]; present {
		t.Fatalf("duration must be dropped for Kling (no \"auto\" in enum), got %v", body["duration"])
	}
	if len(notices) != 1 {
		t.Fatalf("expected one duration-dropped notice, got %v", notices)
	}
	if !strings.Contains(notices[0], "no auto duration") {
		t.Fatalf("notice should explain the missing auto option, got %q", notices[0])
	}
}

// TestResolveVideoBodyNumericDurationStillWorksForKling asserts the enum-guard
// doesn't break the normal case: a numeric duration that IS in Kling's enum
// passes through unchanged with no notice.
func TestResolveVideoBodyNumericDurationStillWorksForKling(t *testing.T) {
	body, notices, _, _ := resolveVideoBody(loadSchema(t, "kling-image-to-video"),
		VideoGenerateRequest{
			Model:    "fal-ai/kling-video/v2/master/image-to-video",
			Prompt:   "a drone shot over a forest",
			Duration: "10",
		},
		builtinFalOverrides())
	if body["duration"] != "10" {
		t.Fatalf("duration = %v, want \"10\" passed through", body["duration"])
	}
	if len(notices) != 0 {
		t.Fatalf("expected no notices for a valid Kling duration, got %v", notices)
	}
}

// TestValueAllowedByEnumDirect covers the helper standalone. Matching is
// case-insensitive (enumValueFor underneath): planner-facing values and model
// enums disagree on casing for resolution tiers (lowercase "1080p" vs minimax's
// uppercase "1080P"), so a differing case is accepted, never rejected.
func TestValueAllowedByEnumDirect(t *testing.T) {
	enumProp := SchemaProperty{Enum: []string{"auto", "5", "10"}}
	noEnumProp := SchemaProperty{}
	cases := []struct {
		name string
		prop SchemaProperty
		in   string
		want bool
	}{
		{"auto in enum", enumProp, "auto", true},
		{"5 in enum", enumProp, "5", true},
		{"8 not in enum", enumProp, "8", false},
		{"empty enum accepts all", noEnumProp, "anything", true},
		{"case-insensitive match", enumProp, "AUTO", true},
		{"case cannot invent a member", enumProp, "5x", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := valueAllowedByEnum(c.prop, c.in); got != c.want {
				t.Fatalf("valueAllowedByEnum(%v) = %v, want %v", c.in, got, c.want)
			}
		})
	}
}

// TestEnumValueForCanonicalSpelling pins the canonical return: the body must
// carry the enum's own member (what the model documents), not the caller's
// casing, so a case-insensitive match is safe to send verbatim.
func TestEnumValueForCanonicalSpelling(t *testing.T) {
	cases := []struct {
		name          string
		prop          SchemaProperty
		in            string
		wantCanonical string
		wantOK        bool
	}{
		{"no enum echoes value", SchemaProperty{}, "1080p", "1080p", true},
		{"exact match returns member", SchemaProperty{Enum: []string{"480P", "1080P"}}, "1080P", "1080P", true},
		{"case-insensitive returns enum spelling", SchemaProperty{Enum: []string{"480P", "1080P"}}, "1080p", "1080P", true},
		{"uppercase request onto lowercase enum", SchemaProperty{Enum: []string{"auto"}}, "AUTO", "auto", true},
		{"rejected when no member matches", SchemaProperty{Enum: []string{"480P", "768P"}}, "720p", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			canonical, ok := enumValueFor(c.prop, c.in)
			if ok != c.wantOK || canonical != c.wantCanonical {
				t.Fatalf("enumValueFor(%q) = (%q, %v), want (%q, %v)", c.in, canonical, ok, c.wantCanonical, c.wantOK)
			}
		})
	}
}

// === Integer-typed duration ===
//
// happy-horse (alibaba/happy-horse/image-to-video) declares duration as an
// INTEGER enum [3..15], unlike Kling/Veo/Seedance which declare it as a string.
// Two bugs, both recorded in one conversation, stemmed from this: (1) "auto"
// was offered because numeric enum values were silently dropped during parsing,
// leaving the enum empty and bypassing the guard; (2) a valid "10" was sent as
// a JSON STRING and 422'd because fal wanted integer 10. These tests pin both
// fixes: numeric enums survive parsing (so the guard catches "auto"), and an
// integer-typed duration is coerced to a JSON number on the wire.

// TestResolveVideoBodyIntegerDurationSentAsNumber asserts that against the
// happy-horse schema (duration type: integer, enum [3..15]), a valid numeric
// duration string is coerced to a JSON int — not left as the string "10" that
// fal rejects. No notice, since 10 is in the enum.
func TestResolveVideoBodyIntegerDurationSentAsNumber(t *testing.T) {
	body, notices, _, _ := resolveVideoBody(loadSchema(t, "happy-horse-image-to-video"),
		VideoGenerateRequest{
			Model:    "alibaba/happy-horse/image-to-video",
			Prompt:   "a parent and child at dawn",
			Duration: "10",
			Images:   []string{"data:image/png;base64,AAAA"},
		},
		builtinFalOverrides())
	got, ok := body["duration"]
	if !ok {
		t.Fatalf("expected duration in body, got %v", body)
	}
	// Must be an int (JSON number), NOT the string "10". A string here is the
	// exact regression that 422'd at fal in a recorded turn.
	n, isInt := got.(int)
	if !isInt {
		t.Fatalf("duration must be int for an integer-typed schema, got %T (%v)", got, got)
	}
	if n != 10 {
		t.Fatalf("duration = %d, want 10", n)
	}
	if len(notices) != 0 {
		t.Fatalf("expected no notices for a valid integer duration, got %v", notices)
	}
}

// TestVideoDurationSendableRespectsNumericBounds pins the bounds leg of the
// duration guard: a bounded numeric duration with no enum (wan-2.7-i2v's
// integer 2–15) must reject an out-of-range value, so the picker's widened 30s
// ladder drops with a notice instead of sending a value the provider would
// 422 the whole generation on.
func TestVideoDurationSendableRespectsNumericBounds(t *testing.T) {
	min, max := 2.0, 15.0
	prop := SchemaProperty{Type: "integer", Minimum: &min, Maximum: &max}
	if videoDurationSendable(prop, "30") {
		t.Errorf("30 must be unsendable on an integer duration capped at %v", max)
	}
	if videoDurationSendable(prop, "1") {
		t.Errorf("1 must be unsendable on an integer duration floored at %v", min)
	}
	if !videoDurationSendable(prop, "15") {
		t.Errorf("15 must be sendable within [%v,%v]", min, max)
	}
	if !videoDurationSendable(prop, "8") {
		t.Errorf("8 must be sendable within [%v,%v]", min, max)
	}
}

// TestResolveVideoBodyAutoDroppedForIntegerEnum asserts that once numeric enum
// values survive parsing, the enum guard catches a non-numeric "auto" against
// an integer enum and drops it with a notice (rather than sending it and 422ing
// or, worse, coercing "auto" to a number). This is bug (1) from that recorded
// turn.
func TestResolveVideoBodyAutoDroppedForIntegerEnum(t *testing.T) {
	body, notices, _, _ := resolveVideoBody(loadSchema(t, "happy-horse-image-to-video"),
		VideoGenerateRequest{
			Model:    "alibaba/happy-horse/image-to-video",
			Prompt:   "a parent and child at dawn",
			Duration: "auto",
			Images:   []string{"data:image/png;base64,AAAA"},
		},
		builtinFalOverrides())
	if _, present := body["duration"]; present {
		t.Fatalf("duration must be dropped for an integer enum that doesn't list %q, got %v", "auto", body["duration"])
	}
	if len(notices) != 1 {
		t.Fatalf("expected one duration-dropped notice, got %v", notices)
	}
	if !strings.Contains(notices[0], "no auto duration") {
		t.Fatalf("notice should explain the missing auto option, got %q", notices[0])
	}
}

// TestNumericEnumSurvivesParsing pins the enumStrings fix standalone: a schema
// whose enum is JSON numbers [3,4,5] (decoded by encoding/json as float64)
// must parse to the string slice ["3","4","5"], not be silently dropped. This
// is the foundation that makes both the enum guard and the UI duration picker
// work for integer-typed models.
func TestNumericEnumSurvivesParsing(t *testing.T) {
	schema := loadSchema(t, "happy-horse-image-to-video")
	prop, ok := schema.property("duration")
	if !ok {
		t.Fatal("expected a duration property in the happy-horse schema")
	}
	if prop.Type != "integer" {
		t.Errorf("duration type = %q, want %q", prop.Type, "integer")
	}
	want := []string{"3", "4", "5", "6", "7", "8", "9", "10", "11", "12", "13", "14", "15"}
	if len(prop.Enum) != len(want) {
		t.Fatalf("numeric enum was not stringified: got %v (len %d), want %v", prop.Enum, len(prop.Enum), want)
	}
	for i, v := range want {
		if prop.Enum[i] != v {
			t.Errorf("enum[%d] = %q, want %q (full: %v)", i, prop.Enum[i], v, prop.Enum)
		}
	}
}

// === Duration clamp: bind, don't drop ===
//
// An out-of-range duration used to drop entirely, letting the model default
// land wherever it liked — for Kling's enum [5,10] (default 5) a 20s ask
// rendered at 5s when 10s was one honest step away. The clamp binds the
// request to the violated bound (numeric) or the nearest enum member (fixed
// enum, ties toward the smaller) under a notice naming the length the clip
// actually gets; only an unusable value ("auto" on an enum-less field,
// unreadable text) still drops.

// TestResolveVideoBodyDurationClampsToEnumNearest pins the enum snap: Kling's
// [5,10] enum turns a 20s ask into a 10s clip and a 3s ask into a 5s one,
// both under a notice; an exact member stays silent.
func TestResolveVideoBodyDurationClampsToEnumNearest(t *testing.T) {
	body, notices, _, _ := resolveVideoBody(loadSchema(t, "kling-image-to-video"),
		VideoGenerateRequest{
			Model:    "fal-ai/kling-video/v2/master/image-to-video",
			Prompt:   "a drone shot over a forest",
			Duration: "20",
		},
		builtinFalOverrides())
	if body["duration"] != "10" {
		t.Fatalf("duration = %v, want the nearest enum member \"10\"", body["duration"])
	}
	if len(notices) != 1 || !strings.Contains(notices[0], "nearest, 10") {
		t.Fatalf("the enum snap must say so, got %v", notices)
	}

	body, notices, _, _ = resolveVideoBody(loadSchema(t, "kling-image-to-video"),
		VideoGenerateRequest{
			Model:    "fal-ai/kling-video/v2/master/image-to-video",
			Prompt:   "a drone shot over a forest",
			Duration: "3",
		},
		builtinFalOverrides())
	if body["duration"] != "5" {
		t.Fatalf("duration = %v, want the nearest enum member \"5\"", body["duration"])
	}
	if len(notices) != 1 || !strings.Contains(notices[0], "nearest, 5") {
		t.Fatalf("the enum snap must say so, got %v", notices)
	}
}

// TestResolveVideoBodyDurationClampsIntegerEnum pins the clamp on an
// integer-typed enum (happy-horse's [3..15]): an under-ask rides the floor,
// an over-ask the ceiling, both as JSON numbers and both under a notice.
func TestResolveVideoBodyDurationClampsIntegerEnum(t *testing.T) {
	body, notices, _, _ := resolveVideoBody(loadSchema(t, "happy-horse-image-to-video"),
		VideoGenerateRequest{
			Model:    "alibaba/happy-horse/image-to-video",
			Prompt:   "a parent and child at dawn",
			Duration: "1",
			Images:   []string{"data:image/png;base64,AAAA"},
		},
		builtinFalOverrides())
	if got, ok := body["duration"].(int); !ok || got != 3 {
		t.Fatalf("duration = %+v, want the floor 3 as a JSON number", body["duration"])
	}
	// An integer ENUM snaps by member distance, so the notice reads "nearest",
	// not the bounds clamp's "at least".
	if len(notices) != 1 || !strings.Contains(notices[0], "nearest, 3") {
		t.Fatalf("the enum snap must say so, got %v", notices)
	}

	body, notices, _, _ = resolveVideoBody(loadSchema(t, "happy-horse-image-to-video"),
		VideoGenerateRequest{
			Model:    "alibaba/happy-horse/image-to-video",
			Prompt:   "a parent and child at dawn",
			Duration: "20",
			Images:   []string{"data:image/png;base64,AAAA"},
		},
		builtinFalOverrides())
	if got, ok := body["duration"].(int); !ok || got != 15 {
		t.Fatalf("duration = %+v, want the ceiling 15 as a JSON number", body["duration"])
	}
	if len(notices) != 1 || !strings.Contains(notices[0], "nearest, 15") {
		t.Fatalf("the enum snap must say so, got %v", notices)
	}
}

// TestResolveVideoBodyDurationRidesOnH3MaxReference is the pin for one recorded
// turn: minimax/h3-max/reference-to-video declares duration as a number
// (0.92–15, default 5), so a planner-passed "3" reaches fal as 3 and renders
// the requested 3s — the 10s that conversation saw was the planner dropping the
// length entirely, not this resolver. A 30s over-ask clamps to the 15s ceiling
// instead of falling to the default.
func TestResolveVideoBodyDurationRidesOnH3MaxReference(t *testing.T) {
	body, notices, _, _ := resolveVideoBody(loadSchema(t, "minimax-h3-max-reference-to-video"),
		VideoGenerateRequest{
			Model:    "minimax/h3-max/reference-to-video",
			Prompt:   "pixar 3d style octopus",
			Duration: "3",
			Images:   []string{"data:image/png;base64,AAAA", "data:image/png;base64,BBBB"},
		},
		builtinFalOverrides())
	got, ok := body["duration"].(float64)
	if !ok || got != 3 {
		t.Fatalf("duration = %+v, want 3 as a JSON number riding the 0.92–15 bounds", body["duration"])
	}
	if len(notices) != 0 {
		t.Fatalf("an in-range duration must ride silently, got %v", notices)
	}

	body, notices, _, _ = resolveVideoBody(loadSchema(t, "minimax-h3-max-reference-to-video"),
		VideoGenerateRequest{
			Model:    "minimax/h3-max/reference-to-video",
			Prompt:   "pixar 3d style octopus",
			Duration: "30",
			Images:   []string{"data:image/png;base64,AAAA", "data:image/png;base64,BBBB"},
		},
		builtinFalOverrides())
	if got, ok := body["duration"].(float64); !ok || got != 15 {
		t.Fatalf("duration = %+v, want the ceiling 15", body["duration"])
	}
	if len(notices) != 1 || !strings.Contains(notices[0], "at most 15") {
		t.Fatalf("the clamp must say so, got %v", notices)
	}
}

// TestVideoDurationClampedLenientEnumSpelling pins the enum-snap spelling
// strip standalone: Veo-style string members ("8s") read as seconds, so a
// bare "8" snaps onto the schema's own spelling with no notice, and a value
// no member can express still refuses.
func TestVideoDurationClampedLenientEnumSpelling(t *testing.T) {
	prop := SchemaProperty{Type: "string", Enum: []string{"5s", "6s", "8s"}}
	value, notice, ok := videoDurationClamped("veo", prop, "8")
	if !ok || value != "8s" || notice != "" {
		t.Fatalf("videoDurationClamped(8) = (%v, %q, %v), want (\"8s\", \"\", true)", value, notice, ok)
	}
	value, notice, ok = videoDurationClamped("veo", prop, "7")
	if !ok || value != "6s" || notice == "" {
		t.Fatalf("videoDurationClamped(7) = (%v, %q, %v), want (\"6s\", notice, true)", value, notice, ok)
	}
	if _, _, ok = videoDurationClamped("veo", prop, "auto"); ok {
		t.Fatal("\"auto\" must refuse against a seconds-suffixed enum")
	}
}

// === Picker options for enum-less numeric durations ===
//
// minimax/h3's duration is a bare integer (5–15, no enum), so the picker
// lookup used to return nil and the Settings screen fell back to the generic
// offline option set — advertising "auto" (which the model 422s on) and a
// 5/10/15/30 ladder that isn't the model's range. The synthesis below lists
// the declared integer range instead.

// TestDurationOptionsForProperty pins the synthesis rules standalone: an enum
// lists its members; an enum-less numeric duration with declared bounds lists
// its integer range; anything unlistable stays nil so callers keep the
// generic fallback.
func TestDurationOptionsForProperty(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	cases := []struct {
		name string
		prop SchemaProperty
		want []string
	}{
		{"enum wins", SchemaProperty{Enum: []string{"auto", "5", "10"}}, []string{"auto", "5", "10"}},
		{"integer range", SchemaProperty{Type: "integer", Minimum: f(5), Maximum: f(15)},
			[]string{"5", "6", "7", "8", "9", "10", "11", "12", "13", "14", "15"}},
		{"fractional bounds floor to integers", SchemaProperty{Type: "number", Minimum: f(2.5), Maximum: f(7.5)},
			[]string{"3", "4", "5", "6", "7"}},
		{"unbounded numeric", SchemaProperty{Type: "number"}, nil},
		{"string without enum", SchemaProperty{Type: "string"}, nil},
		{"range too wide to list", SchemaProperty{Type: "integer", Minimum: f(0), Maximum: f(120)}, nil},
		{"inverted bounds", SchemaProperty{Type: "integer", Minimum: f(15), Maximum: f(5)}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := durationOptionsForProperty(c.prop)
			if len(got) != len(c.want) {
				t.Fatalf("durationOptionsForProperty = %v, want %v", got, c.want)
			}
			for i := range got {
				if got[i] != c.want[i] {
					t.Fatalf("durationOptionsForProperty = %v, want %v", got, c.want)
				}
			}
		})
	}
}

// TestVideoDurationOptionsSynthesizesIntegerRange drives the Settings-picker
// lookup end to end for minimax/h3's published duration shape — a bare integer
// with bounds and no enum — seeded through the real disk cache. The picker must
// list the model's true 5–15 range and must NOT offer "auto", which the nil
// return's generic fallback used to advertise.
func TestVideoDurationOptionsSynthesizesIntegerRange(t *testing.T) {
	doc := `{"components":{"schemas":{"H3ReferenceToVideoInput":{"type":"object","required":["prompt"],"properties":{
		"prompt":{"type":"string"},
		"duration":{"type":"integer","minimum":5,"maximum":15,"default":5,"description":"The duration of the video in seconds."}
	}}}}}`
	root := t.TempDir()
	entry, err := json.Marshal(cachedSchema{FetchedAt: time.Now(), Raw: json.RawMessage(doc)})
	if err != nil {
		t.Fatalf("marshal cache entry: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(root, "schema-cache"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "schema-cache", "minimax_h3_reference-to-video.json"), entry, 0o644); err != nil {
		t.Fatalf("seed cache: %v", err)
	}
	// The seeded copy is fresh, so the transport must never fire.
	httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		t.Fatalf("unexpected fetch: %s %s", req.Method, req.URL)
		return nil, nil
	})}
	opts := videoDurationOptions(context.Background(), httpClient, root, "minimax/h3/reference-to-video")
	want := []string{"5", "6", "7", "8", "9", "10", "11", "12", "13", "14", "15"}
	if len(opts) != len(want) {
		t.Fatalf("opts = %v, want %v (the model's real range, no \"auto\")", opts, want)
	}
	for i := range want {
		if opts[i] != want[i] {
			t.Fatalf("opts = %v, want %v", opts, want)
		}
	}
}
