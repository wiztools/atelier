package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zalando/go-keyring"
)

func TestParseModelInputSchemaNesting(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "fal-schemas", "minimax-speech-02-hd.json"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	schema, err := parseModelInputSchema(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	text, ok := schema.property("text")
	if !ok || text.Kind != schemaScalar {
		t.Fatalf("expected scalar text property, got %+v (ok=%v)", text, ok)
	}
	vs, ok := schema.property("voice_setting")
	if !ok || vs.Kind != schemaObject {
		t.Fatalf("expected object voice_setting, got %+v (ok=%v)", vs, ok)
	}
	if _, ok := vs.Nested["voice_id"]; !ok {
		t.Fatalf("expected nested voice_id, got %+v", vs.Nested)
	}
	of, _ := schema.property("output_format")
	if len(of.Enum) != 2 || of.Enum[0] != "url" {
		t.Fatalf("expected output_format enum [url hex], got %+v", of.Enum)
	}
}

// TestParseModelInputSchemaRequired pins the required-list capture against the
// real luma/agent/ray/v3.2/reframe doc (captured 2026-11-21): its input
// declares prompt beside video_url/aspect_ratio as REQUIRED — the demand the
// prompt-less reframe body violated three rounds running
// (conv_def985b24422d39a7410f722). enable_safety_checker declares a default
// and must carry it through, since unfillableRequiredInputs skips
// defaulted properties.
func TestParseModelInputSchemaRequired(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "fal-schemas", "luma-agent-ray-v3.2-reframe.json"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	schema, err := parseModelInputSchema(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := []string{"prompt", "video_url", "aspect_ratio"}
	if len(schema.Required) != len(want) {
		t.Fatalf("required = %v, want %v", schema.Required, want)
	}
	for _, name := range want {
		if !contains(schema.Required, name) {
			t.Errorf("required = %v, want it to include %q", schema.Required, name)
		}
	}
	safety, ok := schema.property("enable_safety_checker")
	if !ok || safety.Default != true {
		t.Errorf("enable_safety_checker = %+v (ok=%v), want the declared true default", safety, ok)
	}
}

func minimaxFetch(ctx context.Context, model string) ([]byte, error) {
	return os.ReadFile(filepath.Join("testdata", "fal-schemas", "minimax-speech-02-hd.json"))
}

// TestParseModelInputSchemaArray verifies arrays (e.g. nano-banana/edit's
// image_urls) parse to Kind == schemaArray so resolveImageBody can wrap a
// scalar source-image value into a single-element slice. Without this the
// resolver cannot tell image_url (string) from image_urls (array).
func TestParseModelInputSchemaArray(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "fal-schemas", "nano-banana-edit.json"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	schema, err := parseModelInputSchema(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	urls, ok := schema.property("image_urls")
	if !ok {
		t.Fatalf("expected image_urls property, got ok=%v", ok)
	}
	if urls.Kind != schemaArray {
		t.Fatalf("image_urls.Kind = %v, want schemaArray", urls.Kind)
	}
	if urls.Items == nil {
		t.Fatalf("expected Items to be populated for array, got nil")
	}
	if urls.Items.Kind != schemaScalar {
		t.Fatalf("image_urls.Items.Kind = %v, want schemaScalar (string elements)", urls.Items.Kind)
	}
	// Sanity: the scalar sibling stays scalar.
	if prompt, _ := schema.property("prompt"); prompt.Kind != schemaScalar {
		t.Errorf("prompt.Kind = %v, want schemaScalar", prompt.Kind)
	}
}

// TestParseModelInputSchemaMaxItems verifies maxItems is captured on array
// properties so resolveVideoBody/resolveImageBody can reject requests that
// exceed a model's declared image cap. Properties without maxItems parse as 0
// (unset/unknown) — the guardrail treats 0 as "no cap declared".
func TestParseModelInputSchemaMaxItems(t *testing.T) {
	doc := `{"components":{"schemas":{"XInput":{"type":"object","properties":{
		"image_urls":{"type":"array","items":{"type":"string"},"maxItems":9},
		"unbounded_urls":{"type":"array","items":{"type":"string"}},
		"prompt":{"type":"string"}
	}}}}}`
	schema, err := parseModelInputSchema([]byte(doc))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	capped, ok := schema.property("image_urls")
	if !ok {
		t.Fatal("expected image_urls property")
	}
	if capped.MaxItems != 9 {
		t.Errorf("image_urls.MaxItems = %d, want 9", capped.MaxItems)
	}
	unbounded, _ := schema.property("unbounded_urls")
	if unbounded.MaxItems != 0 {
		t.Errorf("unbounded_urls.MaxItems = %d, want 0 (unset)", unbounded.MaxItems)
	}
	// Non-array properties don't carry maxItems.
	if prompt, _ := schema.property("prompt"); prompt.MaxItems != 0 {
		t.Errorf("prompt.MaxItems = %d, want 0 on a scalar", prompt.MaxItems)
	}
}

// TestToSchemaPropertyUnwrapsNullableArrayUnion is the regression for
// conv_9bbf4d6894859debe3430fdb: fal declares optional array fields as
// anyOf:[{type:array, items:{...}}, {type:null}] with no top-level "type". Before
// the unwrap, the property parsed as an empty scalar and the resolver dropped the
// attached image with "has no source-image input". The concrete array branch
// must surface so coerceImages builds the list fal's runtime requires.
func TestToSchemaPropertyUnwrapsNullableArrayUnion(t *testing.T) {
	doc := `{"components":{"schemas":{"XInput":{"type":"object","properties":{
		"image_urls":{"anyOf":[{"type":"array","items":{"type":"string"}},{"type":"null"}]}
	}}}}}`
	schema, err := parseModelInputSchema([]byte(doc))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	urls, ok := schema.property("image_urls")
	if !ok {
		t.Fatal("expected image_urls property")
	}
	if urls.Kind != schemaArray {
		t.Fatalf("image_urls.Kind = %v, want schemaArray (unwrapped from nullable union)", urls.Kind)
	}
	if urls.Type != "array" {
		t.Errorf("image_urls.Type = %q, want \"array\"", urls.Type)
	}
	if urls.Items == nil || urls.Items.Type != "string" {
		t.Errorf("image_urls.Items = %+v, want string element type", urls.Items)
	}
}

// TestParseModelInputSchemaDescription pins that property descriptions survive
// parsing — both on a plainly-typed field and on a nullable-union field, where
// fal documents the property at the parent level next to anyOf (the Kling
// o3/pro image_urls shape). The resolver gates its @ImageN/@VideoN prompt
// legend on these descriptions, so losing them would silently disable the
// legend for exactly the models that advertise the convention.
func TestParseModelInputSchemaDescription(t *testing.T) {
	doc := `{"components":{"schemas":{"XInput":{"type":"object","properties":{
		"image_urls":{"description":"Reference images. Refer to them in the prompt as @Image1, @Image2, etc.","anyOf":[{"type":"array","items":{"type":"string"}},{"type":"null"}]},
		"prompt":{"type":"string","description":"The prompt."},
		"duration":{"type":"string"}
	}}}}}`
	schema, err := parseModelInputSchema([]byte(doc))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	urls, ok := schema.property("image_urls")
	if !ok {
		t.Fatal("expected image_urls property")
	}
	if !strings.Contains(urls.Description, "@Image1") {
		t.Errorf("image_urls.Description = %q, want the parent-level description preserved through the union unwrap", urls.Description)
	}
	if p, _ := schema.property("prompt"); p.Description != "The prompt." {
		t.Errorf("prompt.Description = %q, want %q", p.Description, "The prompt.")
	}
	if d, _ := schema.property("duration"); d.Description != "" {
		t.Errorf("duration.Description = %q, want empty when undocumented", d.Description)
	}
}

// TestToSchemaPropertyUnwrapsNullableScalarUnion covers the nullable scalar
// shape (start_image_url, end_image_url, prompt on the Kling o3/pro schema):
// anyOf:[{type:string}, {type:null}] must surface as a string scalar.
func TestToSchemaPropertyUnwrapsNullableScalarUnion(t *testing.T) {
	doc := `{"components":{"schemas":{"XInput":{"type":"object","properties":{
		"start_image_url":{"anyOf":[{"type":"string"},{"type":"null"}]}
	}}}}}`
	schema, err := parseModelInputSchema([]byte(doc))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	p, ok := schema.property("start_image_url")
	if !ok {
		t.Fatal("expected start_image_url property")
	}
	if p.Kind != schemaScalar {
		t.Fatalf("start_image_url.Kind = %v, want schemaScalar", p.Kind)
	}
	if p.Type != "string" {
		t.Errorf("start_image_url.Type = %q, want \"string\"", p.Type)
	}
}

// TestParseModelInputSchemaExamples pins that a property's `examples` array
// survives the parse — on the plain scalar, beside a nullable union (where fal
// documents the examples on the parent), and through a $ref. The elevenlabs
// voice-changer lists its voice names ONLY as examples (a plain string input
// with no enum), so losing them would leave change_voice's planner with no
// catalog to choose from.
func TestParseModelInputSchemaExamples(t *testing.T) {
	doc := `{"components":{"schemas":{
		"Voice":{"type":"string","examples":["Darian","Talia"]},
		"XInput":{"type":"object","properties":{
			"voice":{"type":"string","default":"Rachel","examples":["Aria","Roger"]},
			"tone":{"anyOf":[{"type":"string"},{"type":"null"}],"examples":["warm"]},
			"target_voice":{"$ref":"#/components/schemas/Voice"},
			"seed":{"type":"integer"}
		}}}}}`
	schema, err := parseModelInputSchema([]byte(doc))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	voice, ok := schema.property("voice")
	if !ok {
		t.Fatal("expected a voice property")
	}
	if strings.Join(voice.Examples, ",") != "Aria,Roger" || len(voice.Enum) != 0 {
		t.Errorf("voice = examples %v enum %v, want the two examples and no enum", voice.Examples, voice.Enum)
	}
	if voice.Default != "Rachel" {
		t.Errorf("voice default = %v, want Rachel (the examples must not disturb it)", voice.Default)
	}
	tone, _ := schema.property("tone")
	if tone.Type != "string" || strings.Join(tone.Examples, ",") != "warm" {
		t.Errorf("tone = type %q examples %v, want the unwrapped string keeping its parent-level example", tone.Type, tone.Examples)
	}
	target, _ := schema.property("target_voice")
	if strings.Join(target.Examples, ",") != "Darian,Talia" {
		t.Errorf("target_voice examples = %v, want the resolved shape's examples", target.Examples)
	}
	seed, _ := schema.property("seed")
	if seed.Examples != nil {
		t.Errorf("seed examples = %v, want nil for a property that declares none", seed.Examples)
	}
}

// TestToSchemaPropertyUnwrapsMultiTypeUnionPrefersConcrete covers the seedream /
// ideogram image_size shape: anyOf:[{$ref:...}, {type:string, enum:[...]}]. The
// $ref branch can't be resolved without ref-following, so the parser must pick
// the concrete enum-string branch — surfacing both the type and the enum so the
// resolver's enum guard can validate presets it currently sends blind.
func TestToSchemaPropertyUnwrapsMultiTypeUnionPrefersConcrete(t *testing.T) {
	doc := `{"components":{"schemas":{"XInput":{"type":"object","properties":{
		"image_size":{"anyOf":[{"$ref":"#/components/schemas/ImageSize"},{"type":"string","enum":["square_hd","landscape_16_9","portrait_16_9"]}]}
	}}}}}`
	schema, err := parseModelInputSchema([]byte(doc))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	p, ok := schema.property("image_size")
	if !ok {
		t.Fatal("expected image_size property")
	}
	if p.Type != "string" {
		t.Errorf("image_size.Type = %q, want \"string\" (concrete branch)", p.Type)
	}
	if len(p.Enum) != 3 || p.Enum[0] != "square_hd" {
		t.Errorf("image_size.Enum = %v, want [square_hd landscape_16_9 portrait_16_9]", p.Enum)
	}
}

// TestToSchemaPropertyFallsBackOnUnionWithoutConcreteType pins the contract
// that a union with no usable branch (only null / $ref) parses as the old
// default — a scalar with empty type — rather than panicking or mis-routing.
// No surveyed fal schema hits this, but the parser must stay safe on unknown
// shapes.
func TestToSchemaPropertyFallsBackOnUnionWithoutConcreteType(t *testing.T) {
	doc := `{"components":{"schemas":{"XInput":{"type":"object","properties":{
		"weird":{"anyOf":[{"type":"null"},{"$ref":"#/components/schemas/X"}]}
	}}}}}`
	schema, err := parseModelInputSchema([]byte(doc))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	p, ok := schema.property("weird")
	if !ok {
		t.Fatal("expected weird property")
	}
	if p.Kind != schemaScalar {
		t.Errorf("weird.Kind = %v, want schemaScalar (fallback)", p.Kind)
	}
	if p.Type != "" {
		t.Errorf("weird.Type = %q, want empty (no concrete branch)", p.Type)
	}
}

// TestToSchemaPropertyUnwrapsOneOf confirms oneOf is treated identically to
// anyOf — both are OpenAPI union markers and fal uses anyOf, but the parser
// must not silently ignore oneOf if a schema uses it.
func TestToSchemaPropertyUnwrapsOneOf(t *testing.T) {
	doc := `{"components":{"schemas":{"XInput":{"type":"object","properties":{
		"ratio":{"oneOf":[{"type":"string","enum":["a","b"]},{"type":"null"}]}
	}}}}}`
	schema, err := parseModelInputSchema([]byte(doc))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	p, ok := schema.property("ratio")
	if !ok {
		t.Fatal("expected ratio property")
	}
	if p.Type != "string" {
		t.Errorf("ratio.Type = %q, want \"string\"", p.Type)
	}
	if len(p.Enum) != 2 || p.Enum[0] != "a" {
		t.Errorf("ratio.Enum = %v, want [a b]", p.Enum)
	}
}

// TestParseModelInputSchemaPicksPrimaryInput verifies the *Input selection is
// deterministic when a doc declares more than one. The Kling o3/pro doc also
// declares KlingV3ComboElementInput (a nested-element sub-schema with no
// image_urls); a plain first-match map scan picked either nondeterministically,
// so conv_9bbf4d6894859debe3430fdb intermittently resolved against the helper
// schema and dropped the attached image. The parser must pick the *Input with
// the most properties (the top-level request input).
func TestParseModelInputSchemaPicksPrimaryInput(t *testing.T) {
	doc := `{"components":{"schemas":{
		"KlingV3ComboElementInput":{"type":"object","properties":{"frontal_image_url":{"type":"string"},"voice_id":{"type":"string"}}},
		"KlingVideoO3ProReferenceToVideoInput":{"type":"object","properties":{"prompt":{"type":"string"},"image_urls":{"type":"array","items":{"type":"string"}},"start_image_url":{"type":"string"}}}
	}}}`
	schema, err := parseModelInputSchema([]byte(doc))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	// The primary input (3 props) must win over the element sub-schema (2 props).
	if _, ok := schema.property("image_urls"); !ok {
		t.Fatal("expected image_urls from the primary *Input; the element sub-schema was picked instead")
	}
	if _, ok := schema.property("prompt"); !ok {
		t.Fatal("expected prompt from the primary *Input")
	}
}

// TestParseModelInputSchemaKlingO3ProImageUrlsIsArray is the end-to-end
// regression for conv_9bbf4d6894859debe3430fdb against the real cached fal
// schema: image_urls must parse as schemaArray so resolveVideoBody sends a list,
// not the scalar string fal rejects. Skips when the live cache is absent (CI
// without a fal key), since the synthetic unit tests above cover the shape.
func TestParseModelInputSchemaKlingO3ProImageUrlsIsArray(t *testing.T) {
	path := filepath.Join(os.Getenv("HOME"), ".atelier", "schema-cache", "fal-ai_kling-video_o3_pro_reference-to-video.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Skipf("live schema cache not present at %s; skipping end-to-end parse", path)
	}
	var cached struct {
		Raw json.RawMessage `json:"raw"`
	}
	if err := json.Unmarshal(raw, &cached); err != nil {
		t.Fatalf("decode cache wrapper: %v", err)
	}
	schema, err := parseModelInputSchema(cached.Raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	urls, ok := schema.property("image_urls")
	if !ok {
		t.Fatal("expected image_urls property on Kling o3/pro reference-to-video")
	}
	if urls.Kind != schemaArray {
		t.Fatalf("image_urls.Kind = %v, want schemaArray (the runtime requires a list)", urls.Kind)
	}
	// The @ImageN token convention is documented at the union parent, so it must
	// survive the unwrap for the resolver's reference-token legend to fire.
	if !strings.Contains(urls.Description, "@Image1") {
		t.Errorf("image_urls.Description = %q, want it to carry the @Image1 convention from the union parent", urls.Description)
	}
}

func TestSchemaCacheFreshHitNoFetch(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1000, 0)
	fetches := 0
	fetch := func(ctx context.Context, model string) ([]byte, error) {
		fetches++
		return minimaxFetch(ctx, model)
	}
	cache := &SchemaCache{dir: dir, ttl: 7 * 24 * time.Hour, now: func() time.Time { return now }, fetch: fetch}
	if s := cache.Get(context.Background(), "fal-ai/minimax/speech-02-hd"); s == nil {
		t.Fatal("expected schema on first get")
	}
	now = now.Add(24 * time.Hour) // within TTL
	if s := cache.Get(context.Background(), "fal-ai/minimax/speech-02-hd"); s == nil {
		t.Fatal("expected cached schema")
	}
	if fetches != 1 {
		t.Fatalf("expected 1 fetch (second served from disk), got %d", fetches)
	}
}

func TestSchemaCacheExpiredRefetches(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1000, 0)
	fetches := 0
	fetch := func(ctx context.Context, model string) ([]byte, error) {
		fetches++
		return minimaxFetch(ctx, model)
	}
	cache := &SchemaCache{dir: dir, ttl: time.Hour, now: func() time.Time { return now }, fetch: fetch}
	cache.Get(context.Background(), "m")
	now = now.Add(2 * time.Hour) // past TTL
	cache.Get(context.Background(), "m")
	if fetches != 2 {
		t.Fatalf("expected refetch after expiry, got %d fetches", fetches)
	}
}

func TestSchemaCacheFetchFailUnavailable(t *testing.T) {
	dir := t.TempDir()
	cache := &SchemaCache{dir: dir, ttl: time.Hour, now: time.Now,
		fetch: func(ctx context.Context, model string) ([]byte, error) { return nil, errors.New("offline") }}
	if s := cache.Get(context.Background(), "m"); s != nil {
		t.Fatalf("expected nil schema when fetch fails and no cache, got %+v", s)
	}
}

func TestSchemaCacheCorruptFileIsMiss(t *testing.T) {
	dir := t.TempDir()
	fetches := 0
	cache := &SchemaCache{dir: dir, ttl: time.Hour, now: time.Now,
		fetch: func(ctx context.Context, model string) ([]byte, error) {
			fetches++
			return minimaxFetch(ctx, model)
		}}
	// Seed a corrupt cache file at the expected path.
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cache.pathFor("m"), []byte("{ not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if s := cache.Get(context.Background(), "m"); s == nil {
		t.Fatal("expected schema after refetching over corrupt file")
	}
	if fetches != 1 {
		t.Fatalf("expected corrupt file to force one fetch, got %d", fetches)
	}
}

// TestSchemaCacheFetchUsesConfiguredKey guards the regression where
// newFalSchemaCache built a keyless FalClient, so do()'s empty-key guard
// rejected every schema fetch before any network call — silently forcing the
// resolver's generic fallback and dropping loop/voice/duration on every request.
func TestSchemaCacheFetchUsesConfiguredKey(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	keyring.MockInit()
	if err := saveFalAPIKey("fal-test-key"); err != nil {
		t.Fatalf("saveFalAPIKey: %v", err)
	}
	t.Cleanup(func() { _ = clearFalAPIKey() })

	var gotAuth string
	httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotAuth = req.Header.Get("Authorization")
		return &http.Response{StatusCode: 200, Status: "200 OK",
			Body:   io.NopCloser(strings.NewReader(`{"components":{"schemas":{"SfxInput":{"type":"object","required":["text"],"properties":{"text":{"type":"string"},"loop":{"type":"boolean"}}}}}}`)),
			Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
	})}

	cache := newFalSchemaCache(httpClient, t.TempDir())
	schema := cache.Get(context.Background(), "fal-ai/elevenlabs/sound-effects/v2")
	if schema == nil {
		t.Fatal("expected a schema; fetch must succeed when a fal key is configured")
	}
	if _, ok := schema.property("loop"); !ok {
		t.Fatal("expected loop property parsed from the fetched schema")
	}
	if gotAuth != "Key fal-test-key" {
		t.Fatalf("expected request to carry the configured key, got Authorization=%q", gotAuth)
	}
}

// TestParseModelInputSchemaSizeUnion verifies fal's standard ImageSize union
// (anyOf: preset enum | {width,height} object) parses as ONE object-capable
// property that keeps the enum presets. Collapsing such a union to its first
// branch (the enum) hid the object form, so the inpaint resolver refused to
// send exact pixels and qwen-image-edit/inpaint returned 1248x832 for a
// 1536x1024 source — a billed call the compositor then had to refuse.
func TestParseModelInputSchemaSizeUnion(t *testing.T) {
	doc := `{"components":{"schemas":{"XInput":{"type":"object","properties":{
		"image_size":{"anyOf":[
			{"type":"string","enum":["square_hd","square","auto"]},
			{"type":"object","properties":{"width":{"type":"integer"},"height":{"type":"integer"}}}
		]},
		"prompt":{"type":"string"}
	}}}}}`
	schema, err := parseModelInputSchema([]byte(doc))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	size, ok := schema.property("image_size")
	if !ok {
		t.Fatal("expected image_size property")
	}
	if size.Kind != schemaObject {
		t.Fatalf("image_size.Kind = %v, want schemaObject (the union is object-capable)", size.Kind)
	}
	if len(size.Enum) != 3 || size.Enum[0] != "square_hd" {
		t.Fatalf("image_size.Enum = %v, want the preset enum preserved", size.Enum)
	}
	if _, ok := size.Nested["width"]; !ok {
		t.Fatalf("expected nested width, got %+v", size.Nested)
	}
	if _, ok := size.Nested["height"]; !ok {
		t.Fatalf("expected nested height, got %+v", size.Nested)
	}

	// A nullable enum union without an object branch stays a scalar enum —
	// the qwen fix must not swallow the plain optional-field shape.
	doc2 := `{"components":{"schemas":{"YInput":{"type":"object","properties":{
		"resolution":{"anyOf":[
			{"type":"string","enum":["1K","2K"]},
			{"type":"null"}
		]}
	}}}}}`
	schema2, err := parseModelInputSchema([]byte(doc2))
	if err != nil {
		t.Fatalf("parse nullable union: %v", err)
	}
	res, ok := schema2.property("resolution")
	if !ok || res.Kind != schemaScalar || len(res.Enum) != 2 {
		t.Fatalf("nullable enum union = %+v (ok=%v), want scalar with enum preserved", res, ok)
	}
}

// TestParseModelInputSchemaSizeUnionWithRef pins the shape fal actually
// serves for qwen-image-edit/inpaint: image_size is
// anyOf[{$ref: ImageSize}, {enum presets}, {null}], and the object branch
// lives BEHIND the $ref. Without ref resolution the union collapses to the
// enum branch and exact pixels are never sent — the exact 1248x832-vs-
// 1536x1024 failure observed live.
func TestParseModelInputSchemaSizeUnionWithRef(t *testing.T) {
	doc := `{"components":{"schemas":{
		"QwenImageEditInpaintInput":{"type":"object","properties":{
			"prompt":{"type":"string"},
			"image_size":{"anyOf":[
				{"$ref":"#/components/schemas/ImageSize"},
				{"type":"string","enum":["square_hd","square","auto"]},
				{"type":"null"}
			]}
		}},
		"ImageSize":{"type":"object","properties":{
			"width":{"type":"integer","exclusiveMinimum":0,"default":512},
			"height":{"type":"integer","exclusiveMinimum":0,"default":512}
		}}
	}}}`
	schema, err := parseModelInputSchema([]byte(doc))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	size, ok := schema.property("image_size")
	if !ok {
		t.Fatal("expected image_size property")
	}
	if size.Kind != schemaObject {
		t.Fatalf("image_size.Kind = %v, want schemaObject (the $ref'd ImageSize is the object branch)", size.Kind)
	}
	if len(size.Enum) != 3 || size.Enum[0] != "square_hd" {
		t.Fatalf("image_size.Enum = %v, want the sibling preset enum preserved", size.Enum)
	}
	if _, ok := size.Nested["width"]; !ok {
		t.Fatalf("expected nested width from the resolved $ref, got %+v", size.Nested)
	}
	if _, ok := size.Nested["height"]; !ok {
		t.Fatalf("expected nested height from the resolved $ref, got %+v", size.Nested)
	}
}

// TestToSchemaPropertyCarriesXFalAreaWindow pins the x-fal output-area carry:
// minimax/h3-image declares the window (min_area 655360, max_area 20000000)
// beside the anyOf union, never on the branches, so every parse path — the
// size union, a plain unwrap, and the direct scalar — must copy it onto the
// parsed property. The body builders consult these bounds before sending a
// preset enum whose pinned resolution can violate the endpoint's own floor
// (conv_2d4937338a9bd96d05420e98: the enum-legal "landscape_16_9" resolves to
// 1024x576 = 589,824 px, under the 655,360-px minimum, and 422s).
func TestToSchemaPropertyCarriesXFalAreaWindow(t *testing.T) {
	const window = `"x-fal":{"min_area":655360,"max_area":20000000}`
	docs := map[string]string{
		// The h3-image shape: anyOf[$ref ImageSize, enum presets] with the
		// window on the parent property (parseSizeUnion).
		"size union": `{"components":{"schemas":{
			"ImageSize":{"type":"object","properties":{
				"width":{"type":"integer"},"height":{"type":"integer"}
			}},
			"XInput":{"type":"object","properties":{
				"image_size":{"anyOf":[{"$ref":"#/components/schemas/ImageSize"},{"type":"string","enum":["square_hd","square","portrait_4_3","portrait_16_9","landscape_4_3","landscape_16_9"]}],` + window + `}
			}}
		}}}`,
		// A nullable union (unwrapUnion) with the window beside it.
		"nullable union": `{"components":{"schemas":{"XInput":{"type":"object","properties":{
			"image_size":{"anyOf":[{"type":"string","enum":["square_hd","landscape_16_9"]},{"type":"null"}],` + window + `}
		}}}}}`,
		// A direct scalar with no union at all.
		"plain scalar": `{"components":{"schemas":{"XInput":{"type":"object","properties":{
			"image_size":{"type":"string","enum":["square_hd","landscape_16_9"],` + window + `}
		}}}}}`,
	}
	for name, doc := range docs {
		t.Run(name, func(t *testing.T) {
			schema, err := parseModelInputSchema([]byte(doc))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			p, ok := schema.property("image_size")
			if !ok {
				t.Fatal("expected image_size property")
			}
			if name == "size union" && p.Kind != schemaObject {
				t.Fatalf("image_size.Kind = %v, want schemaObject (size union)", p.Kind)
			}
			if p.MinArea == nil || *p.MinArea != 655360 || p.MaxArea == nil || *p.MaxArea != 20000000 {
				t.Fatalf("image_size area window = %v/%v, want 655360/20000000 carried from the parent", p.MinArea, p.MaxArea)
			}
		})
	}
	schema, err := parseModelInputSchema([]byte(docs["size union"]))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	size, _ := schema.property("image_size")
	if len(size.Enum) != 6 {
		t.Fatalf("size union: image_size.Enum = %v, want the six presets", size.Enum)
	}
}

// TestParseModelInputSchemaStringConstUnion pins that string properties whose
// choices live in anyOf/oneOf {const, description} branches (Runware's HeyGen
// Voice, Fish Audio, and Gemini TTS schemas) keep their ConstOptions and
// pattern branches. A pure-const union also populates Enum; a mixed
// const+pattern union leaves Enum open so cloned voice IDs still validate.
func TestParseModelInputSchemaStringConstUnion(t *testing.T) {
	doc := `{"components":{"schemas":{"XInput":{"type":"object","properties":{
		"heygen_voice":{"type":"string","anyOf":[
			{"const":"fca00394b42949c2a939acd456e3291f","description":"Bram, calm and gentle."},
			{"const":"aa9746e325ff46d482a54fe5bc87890f","description":"Meredith, serious and composed."},
			{"pattern":"^[0-9a-f]{32}$","description":"Cloned org voice."}
		]},
		"fish_voice":{"type":"string","oneOf":[
			{"const":"bf322df2096a46f18c579d0baa36f41d","description":"Adrian, a steady and reliable narrator."},
			{"const":"b347db033a6549378b48d00acb0d06cd","description":"Selene, a meditative female voice."}
		]},
		"fixed_voice":{"type":"string","const":"design","description":"Design mode"},
		"audio_ref":{"type":"string","anyOf":[{"format":"uuid"},{"format":"uri"}]}
	}}}}}`
	schema, err := parseModelInputSchema([]byte(doc))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	heygen, ok := schema.property("heygen_voice")
	if !ok {
		t.Fatal("expected heygen_voice property")
	}
	if len(heygen.ConstOptions) != 2 || heygen.ConstOptions[0].Value != "fca00394b42949c2a939acd456e3291f" || heygen.ConstOptions[0].Description != "Bram, calm and gentle." {
		t.Fatalf("heygen ConstOptions = %+v", heygen.ConstOptions)
	}
	if len(heygen.Patterns) != 1 || heygen.Patterns[0] != "^[0-9a-f]{32}$" {
		t.Fatalf("heygen Patterns = %v, want [^[0-9a-f]{32}$]", heygen.Patterns)
	}
	if len(heygen.Enum) != 0 {
		t.Fatalf("heygen Enum = %v, want empty (open via pattern branch)", heygen.Enum)
	}

	fish, ok := schema.property("fish_voice")
	if !ok {
		t.Fatal("expected fish_voice property")
	}
	if len(fish.ConstOptions) != 2 || len(fish.Enum) != 2 || fish.Enum[0] != "bf322df2096a46f18c579d0baa36f41d" {
		t.Fatalf("fish = constOptions=%+v enum=%v", fish.ConstOptions, fish.Enum)
	}

	fixed, _ := schema.property("fixed_voice")
	if len(fixed.Enum) != 1 || fixed.Enum[0] != "design" {
		t.Fatalf("fixed_voice Enum = %v, want [design]", fixed.Enum)
	}

	audioRef, _ := schema.property("audio_ref")
	if len(audioRef.ConstOptions) != 0 || len(audioRef.Patterns) != 0 || len(audioRef.Enum) != 0 {
		t.Fatalf("audio_ref should have no const/pattern/enum, got %+v", audioRef)
	}
}
