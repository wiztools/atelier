package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type schemaKind int

const (
	schemaScalar schemaKind = iota
	schemaObject
	schemaArray
)

// SchemaConstOption is one {const, description} choice declared under a
// string property's anyOf/oneOf union. Runware's HeyGen Voice and Fish Audio
// schemas publish their voice catalogs this way — the machine ID rides in
// const while the human-friendly name and style ride in description (e.g.
// const:"fca00394b42949c2a939acd456e3291f", description:"Bram, calm and
// gentle."). Gemini TTS puts the name in const and gender/tone in description.
type SchemaConstOption struct {
	Value       string
	Title       string
	Description string
}

// SchemaProperty is a simplified view of one OpenAPI input property. One level
// of object nesting is captured in Nested; Default holds the property's default
// (used to seed nested-object merges so sibling defaults survive).
type SchemaProperty struct {
	Name string
	Kind schemaKind
	// Description is the property's OpenAPI description. Reference-input
	// models advertise their in-prompt @ImageN/@VideoN token syntax here
	// (e.g. seedance's image_urls), so the resolver gates its prompt legend on
	// the model's own documentation rather than a hardcoded model list. On
	// nullable-union fields the description lives on the parent property next
	// to anyOf — toSchemaProperty preserves it through the unwrap.
	Description string
	// Type is the raw OpenAPI scalar type ("string", "integer", "number",
	// "boolean") for scalars; the resolver uses it to coerce the canonical
	// (always-string) duration into the type fal's schema declares — an integer
	// duration must be sent as a JSON number, not a string (happy-horse 422'd
	// on "10" because it expects integer 10). Empty for the array/object kinds,
	// which carry their structure in Items/Nested instead.
	Type string
	Enum []string
	// ConstOptions holds string {const, title, description} choices declared
	// under a string property's anyOf/oneOf union (or a single string const).
	// Resolvers read this to map human-friendly names like "Bram" onto opaque
	// catalog IDs and to present compact voice lists to the planner.
	ConstOptions []SchemaConstOption
	// Patterns holds regex `pattern` constraints declared on a string property
	// or as a branch of its anyOf/oneOf union (e.g. HeyGen Voice's
	// ^[0-9a-f]{32}$ alongside its 24 public const voices for cloned org IDs).
	Patterns []string
	// Examples holds the property's OpenAPI `examples` array as strings. Unlike
	// Enum it is illustrative, never a closed set — the elevenlabs voice-changer
	// endpoint publishes its voice names this way (a plain string input with no
	// enum), which is the only place a tool can read the catalog its planner
	// should choose from. Nil when the property declares none.
	Examples []string
	Default  any
	Nested   map[string]SchemaProperty // populated when Kind == schemaObject
	Items    *SchemaProperty           // populated when Kind == schemaArray (may be nil)
	MaxItems int                       // populated when Kind == schemaArray; 0 = unset
	// MinItems is the array's declared lower bound (0 = unset) — the number of
	// speakers a dialogue endpoint insists on (Runware's Gemini TTS takes
	// exactly two: minItems and maxItems both 2).
	MinItems int
	// Minimum and Maximum carry the OpenAPI numeric bounds when declared, so a
	// free numeric duration (no enum) can be presented as its real range —
	// minimax/h3's integer 5–15 — instead of falling back to the generic
	// offline option set. Nil when the property declares no bound.
	Minimum *float64
	Maximum *float64
	// MinArea / MaxArea carry the property's declared output-area window (the
	// x-fal min_area/max_area fal stamps on image_size endpoints like
	// minimax/h3-image, whose enum presets individually resolve to sizes that
	// can sit below the floor). Nil when the property declares no window.
	MinArea *float64
	MaxArea *float64
}

// ModelInputSchema is the parsed input model for one fal endpoint.
type ModelInputSchema struct {
	Properties map[string]SchemaProperty
	// Required lists the input schema's required property names (OpenAPI's
	// top-level `required` array). The parser historically kept only
	// properties, which left cross-field demands invisible — a body built
	// from the mapped canonicals could still violate the endpoint's own
	// contract and 422 only after the request left the app
	// (luma/agent/ray/v3.2/reframe requires `prompt` beside
	// video_url/aspect_ratio, and the prompt-less reframe body failed at fal
	// three rounds in a row). Resolvers read it through
	// unfillableRequiredInputs to refuse before any money moves.
	Required []string
	// AllOf keeps the input schema's cross-field rules verbatim (JSON Schema
	// `allOf`), which a property-level parse cannot express. Runware's
	// packagings state their real contracts there — a size forbidden beside a
	// start frame, sizes whitelisted beside frames, resolution requiring input
	// media — and an endpoint that enforces them answers a 400 before anything
	// is generated. Nil when the schema declares none; only runwareTaskValid
	// reads them.
	AllOf []json.RawMessage
	order []string
}

func (s *ModelInputSchema) property(name string) (SchemaProperty, bool) {
	if s == nil {
		return SchemaProperty{}, false
	}
	p, ok := s.Properties[name]
	return p, ok
}

// unfillableRequiredInputs returns the schema's required property names that
// declare no default and are absent from filled — the inputs an endpoint
// demands that the caller's canonical mapping did not write, the gap a
// downstream 422 "Field required" reports only after the request leaves the
// app. A required property WITH a declared default is satisfied by the
// endpoint itself (enable_safety_checker's true) and never counts.
func unfillableRequiredInputs(schema *ModelInputSchema, filled []string) []string {
	if schema == nil || len(schema.Required) == 0 {
		return nil
	}
	var missing []string
	for _, name := range schema.Required {
		if contains(filled, name) {
			continue
		}
		if prop, ok := schema.property(name); ok && prop.Default != nil {
			continue
		}
		missing = append(missing, name)
	}
	return missing
}

// objectProps returns object-typed properties in declared order (stable scan).
func (s *ModelInputSchema) objectProps() []SchemaProperty {
	if s == nil {
		return nil
	}
	out := make([]SchemaProperty, 0)
	for _, name := range s.order {
		if p := s.Properties[name]; p.Kind == schemaObject {
			out = append(out, p)
		}
	}
	return out
}

type openAPIDoc struct {
	Components struct {
		Schemas map[string]json.RawMessage `json:"schemas"`
	} `json:"components"`
}

type openAPIProp struct {
	Type       string                     `json:"type"`
	Const      any                        `json:"const"`
	Pattern    string                     `json:"pattern"`
	Enum       []any                      `json:"enum"`
	Examples   []any                      `json:"examples"`
	Default    json.RawMessage            `json:"default"`
	Properties map[string]json.RawMessage `json:"properties"`
	Items      json.RawMessage            `json:"items"`
	MaxItems   int                        `json:"maxItems"`
	MinItems   int                        `json:"minItems"`
	AnyOf      []json.RawMessage          `json:"anyOf"`
	OneOf      []json.RawMessage          `json:"oneOf"`
	AllOf      []json.RawMessage          `json:"allOf"`
	Minimum    *float64                   `json:"minimum"`
	Maximum    *float64                   `json:"maximum"`
	// XFal is fal's x-fal vendor extension. On an image_size property it
	// declares the endpoint's output-area window the enum presets must sit
	// inside — minimax/h3-image 422s the enum-legal "landscape_16_9" (1024x576
	// = 589,824 px) against its own 655,360-px minimum, and the constraint
	// lives only here and in the description. Carried onto SchemaProperty as
	// MinArea/MaxArea so the body builders can check a preset before sending.
	XFal struct {
		MinArea *float64 `json:"min_area"`
		MaxArea *float64 `json:"max_area"`
	} `json:"x-fal"`
	// Description is documented at the property level (not inside union
	// branches), so it must survive the union unwrap to stay usable.
	Description string `json:"description"`
	// Ref is a $ref to another component schema ("#/components/schemas/X").
	// fal's shared shapes (ImageSize, the standard enums) ride $refs — an
	// unresolved ref parses as an empty scalar, so the parser resolves them
	// against the doc's components (one level, depth-guarded).
	Ref string `json:"$ref"`
}

// schemaRefComponentsDepth bounds how deep a $ref chain is followed — a
// component referencing a component referencing... — so a cyclic doc cannot
// recurse forever.
const schemaRefComponentsDepth = 4

// schemaRefTarget resolves "#/components/schemas/ImageSize" against the doc's
// component schemas.
func schemaRefTarget(ref string, components map[string]json.RawMessage) (json.RawMessage, bool) {
	if components == nil {
		return nil, false
	}
	return components[strings.TrimPrefix(ref, "#/components/schemas/")], true
}

type openAPIModel struct {
	Properties map[string]json.RawMessage `json:"properties"`
	Required   []string                   `json:"required"`
	AllOf      []json.RawMessage          `json:"allOf"`
}

// parseModelInputSchema finds the single `*Input` schema in the doc and
// simplifies it. One level of object nesting is captured.
func parseModelInputSchema(raw []byte) (*ModelInputSchema, error) {
	var doc openAPIDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	// Find the primary *Input schema. Some fal OpenAPI docs declare more than
	// one (e.g. Kling o3/pro reference-to-video also declares
	// KlingV3ComboElementInput for a nested element shape). A plain map scan +
	// first-match break is nondeterministic across map iteration order, which
	// caused one recorded turn to intermittently select the helper schema (no
	// image_urls) and drop the attached image. Pick the *Input with the most
	// properties — the top-level request input carries all the user-facing
	// fields, while nested element/item sub-schemas are smaller — and tie-break
	// by name for stability.
	var inputRaw json.RawMessage
	var inputName string
	var inputPropCount int
	for name, body := range doc.Components.Schemas {
		if !strings.HasSuffix(name, "Input") {
			continue
		}
		// Count top-level properties without a full recursive parse: decode just
		// the property map's length. Cheap and order-independent.
		var probe struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		n := 0
		if json.Unmarshal(body, &probe) == nil {
			n = len(probe.Properties)
		}
		if n > inputPropCount || (n == inputPropCount && (inputName == "" || name < inputName)) {
			inputRaw = body
			inputName = name
			inputPropCount = n
		}
	}
	if len(inputRaw) == 0 {
		return nil, errors.New("no *Input schema found in openapi doc")
	}
	var model openAPIModel
	if err := json.Unmarshal(inputRaw, &model); err != nil {
		return nil, err
	}
	order := jsonKeyOrder(inputRaw, "properties")
	if len(order) == 0 {
		for name := range model.Properties {
			order = append(order, name)
		}
	}
	schema := &ModelInputSchema{Properties: map[string]SchemaProperty{}, Required: model.Required, AllOf: model.AllOf, order: order}
	for _, name := range order {
		schema.Properties[name] = toSchemaProperty(name, model.Properties[name], doc.Components.Schemas, 0)
	}
	return schema, nil
}

func toSchemaProperty(name string, raw json.RawMessage, components map[string]json.RawMessage, depth int) SchemaProperty {
	var p openAPIProp
	_ = json.Unmarshal(raw, &p)
	// Resolve $ref properties one level at a time (depth-guarded): fal's
	// shared shapes ride $refs, and an unresolved ref parses as an empty
	// scalar — qwen-image-edit/inpaint's image_size is anyOf[$ref ImageSize,
	// enum presets, null], and without resolution the object branch is
	// invisible so the exact-pixel form could never be sent.
	//
	// Cog wraps a shared enum in a component and references it through a
	// single-branch allOf — Replicate's idiom for every enum input (elevenlabs'
	// voice is allOf:[{$ref: voice}] with its 26 names on the component and
	// only the default on the property). Without this the property parses as
	// an unconstrained scalar and its catalog is invisible; with it the
	// component resolves exactly like a direct $ref below, the property's own
	// default/description/examples overlaid. Only that shape is touched: a
	// property carrying its own type or $ref, or a multi-branch allOf, parses
	// as before.
	cogEnum := false
	if p.Ref == "" && p.Type == "" && len(p.AllOf) == 1 {
		var branch openAPIProp
		if json.Unmarshal(p.AllOf[0], &branch) == nil {
			p.Ref = branch.Ref
			cogEnum = p.Ref != ""
		}
	}
	if p.Ref != "" && depth < schemaRefComponentsDepth {
		if target, ok := schemaRefTarget(p.Ref, components); ok {
			resolved := toSchemaProperty(name, target, components, depth+1)
			// A Cog enum's component description is boilerplate ("An
			// enumeration."); the property beside the allOf is where the input
			// documents itself, so there the property's words win. A direct
			// $ref's component is the shared shape's own documentation and
			// keeps precedence.
			if p.Description != "" && (resolved.Description == "" || cogEnum) {
				resolved.Description = p.Description
			}
			carryAreaBounds(&resolved, p)
			// Examples ride the parent or the resolved shape depending on the
			// doc; like the description and default, they survive the resolve.
			if len(resolved.Examples) == 0 {
				resolved.Examples = enumStrings(p.Examples)
			}
			if resolved.Default == nil && len(p.Default) > 0 {
				var d any
				if err := json.Unmarshal(p.Default, &d); err == nil {
					resolved.Default = d
				}
			}
			return resolved
		}
	}
	// Unwrap anyOf/oneOf before parsing. fal declares optional fields as
	// anyOf:[{<concrete type>}, {type:"null"}] (nullable unions); without this
	// unwrap, the property has no top-level "type" and parses as an empty
	// scalar, losing its array-ness/items/enum. One recorded turn dropped the
	// attached image this way (Kling o3/pro image_urls). Recursion terminates
	// because the chosen branch has a concrete type.
	if p.Type == "" {
		// A union mixing a preset enum with a {width,height} object — fal's
		// standard ImageSize shape — parses as OBJECT-CAPABLE with the enum
		// presets carried along. Collapsing to the first concrete branch (the
		// enum) hid the object form and made the inpaint resolver refuse to
		// send exact pixels, so qwen-image-edit/inpaint returned 1248x832 for
		// a 1536x1024 source and the composite failed after a billed call.
		if sp, ok := parseSizeUnion(name, p, components, depth); ok {
			return sp
		}
		if branch := unwrapUnion(p); branch != nil {
			unwrapped := toSchemaProperty(name, branch, components, depth)
			if unwrapped.Description == "" {
				unwrapped.Description = p.Description
			}
			// Bounds are documented on the branch or the parent depending on
			// the doc; either way the unwrapped property should carry them.
			if unwrapped.Minimum == nil {
				unwrapped.Minimum = p.Minimum
			}
			if unwrapped.Maximum == nil {
				unwrapped.Maximum = p.Maximum
			}
			carryAreaBounds(&unwrapped, p)
			// The same for a sibling default — fal declares it beside the
			// union (voice_setting's object default sits on the property that
			// $refs the shape), and setBodyPath's nested-default merge reads
			// it from here.
			if unwrapped.Default == nil && len(p.Default) > 0 {
				var d any
				if err := json.Unmarshal(p.Default, &d); err == nil {
					unwrapped.Default = d
				}
			}
			if len(unwrapped.Examples) == 0 {
				unwrapped.Examples = enumStrings(p.Examples)
			}
			return unwrapped
		}
	}
	sp := SchemaProperty{Name: name, Kind: schemaScalar, Type: p.Type, Description: p.Description, Enum: enumStrings(p.Enum), Examples: enumStrings(p.Examples), Minimum: p.Minimum, Maximum: p.Maximum, MinArea: p.XFal.MinArea, MaxArea: p.XFal.MaxArea}
	if pat := strings.TrimSpace(p.Pattern); pat != "" {
		sp.Patterns = append(sp.Patterns, pat)
	}
	if p.Type == "string" && len(sp.Enum) == 0 {
		if s, ok := p.Const.(string); ok && s != "" {
			sp.Enum = []string{s}
			sp.ConstOptions = []SchemaConstOption{{Value: s, Description: strings.TrimSpace(p.Description)}}
		} else if opts, pats, closed := parseStringConstUnion(p); len(opts) > 0 || len(pats) > 0 {
			sp.ConstOptions = opts
			sp.Patterns = append(sp.Patterns, pats...)
			if closed && len(opts) > 0 {
				sp.Enum = make([]string, len(opts))
				for i, opt := range opts {
					sp.Enum[i] = opt.Value
				}
			}
		}
	}
	if len(p.Default) > 0 {
		var d any
		if err := json.Unmarshal(p.Default, &d); err == nil {
			sp.Default = d
		}
	}
	// Arrays (e.g. fal-ai/nano-banana/edit's image_urls) get their own kind so
	// the resolver can wrap a scalar value into a slice at body-build time.
	// MaxItems is captured so a multi-image guardrail can reject requests that
	// exceed the model's declared cap; 0 means the model didn't declare one.
	if p.Type == "array" {
		sp.Kind = schemaArray
		sp.MaxItems = p.MaxItems
		sp.MinItems = p.MinItems
		if len(p.Items) > 0 {
			item := toSchemaProperty(name, p.Items, components, depth)
			sp.Items = &item
		}
		return sp
	}
	if p.Type == "object" || len(p.Properties) > 0 {
		sp.Kind = schemaObject
		sp.Nested = map[string]SchemaProperty{}
		for subName, subRaw := range p.Properties {
			sp.Nested[subName] = toSchemaProperty(subName, subRaw, components, depth)
		}
	}
	return sp
}

// unwrapUnion picks the concrete branch from an anyOf/oneOf union on p so the
// property's real type/array-ness/items/enum survive parsing. Returns nil when
// p has no union or no branch qualifies, so callers behave as before.
//
// fal declares optional fields two ways, both handled here:
//
//  1. Nullable union (the common shape): anyOf:[{<concrete type>}, {type:"null"}].
//     Example: image_urls: anyOf:[{type:array, items:{type:string}}, {type:null}].
//  2. Multi-type union: anyOf:[{$ref:...}, {type:"string", enum:[...]}] (e.g.
//     seedream's image_size). No null branch; the $ref branch can't be resolved
//     without ref-following, so the enum-string branch is the usable one.
//
// In both shapes the right branch is the first carrying a concrete top-level
// "type" other than "null" — null-type and $ref-only (type-less) branches are
// skipped. Every fal union surveyed (17 live schemas + test fixtures) has at
// least one such branch.
// parseStringConstUnion extracts string {const, title, description} options
// and regex pattern branches from a string-typed property's anyOf/oneOf union.
// closed is true when every branch is a string const (no pattern or open
// branch), so the caller can also surface the values as a closed Enum.
func parseStringConstUnion(p openAPIProp) (opts []SchemaConstOption, patterns []string, closed bool) {
	branches := p.AnyOf
	if len(branches) == 0 {
		branches = p.OneOf
	}
	if len(branches) == 0 {
		return nil, nil, false
	}
	type unionBranch struct {
		Const       any    `json:"const"`
		Title       string `json:"title"`
		Description string `json:"description"`
		Pattern     string `json:"pattern"`
	}
	hasOther := false
	for _, raw := range branches {
		var b unionBranch
		if json.Unmarshal(raw, &b) != nil {
			hasOther = true
			continue
		}
		if s, ok := b.Const.(string); ok {
			opts = append(opts, SchemaConstOption{
				Value:       s,
				Title:       strings.TrimSpace(b.Title),
				Description: strings.TrimSpace(b.Description),
			})
			continue
		}
		if pat := strings.TrimSpace(b.Pattern); pat != "" {
			patterns = append(patterns, pat)
			continue
		}
		hasOther = true
	}
	closed = len(opts) > 0 && len(patterns) == 0 && !hasOther
	return opts, patterns, closed
}

// unwrapUnion returns the first branch with a concrete type.
func unwrapUnion(p openAPIProp) json.RawMessage {
	branches := p.AnyOf
	if len(branches) == 0 {
		branches = p.OneOf
	}
	for _, branch := range branches {
		var sub openAPIProp
		if json.Unmarshal(branch, &sub) != nil {
			continue
		}
		// Skip branches with no concrete type: the nullable {type:"null"} marker
		// and $ref-only branches both qualify (a $ref adds no top-level type).
		if sub.Type == "" || sub.Type == "null" {
			continue
		}
		return branch
	}
	return nil
}

// parseSizeUnion detects an anyOf/oneOf union that mixes a string-enum branch
// with an object branch declaring width and height — fal's standard ImageSize
// union — and renders it as ONE object-typed property that carries the enum
// presets. Preset guards (valueAllowedByEnum) keep working against Enum, and
// resolvers that need exact pixels (the inpaint image_size) can send the
// object form the model actually accepts. $ref branches are resolved against
// the doc's components before classification: qwen-image-edit/inpaint declares
// image_size as anyOf[$ref ImageSize, enum presets, null], and the ref'd
// ImageSize component IS the object branch. ok is false for every other union
// shape, which falls through to the first-branch unwrap.
func parseSizeUnion(name string, p openAPIProp, components map[string]json.RawMessage, depth int) (SchemaProperty, bool) {
	branches := make([]json.RawMessage, 0, len(p.AnyOf)+len(p.OneOf))
	branches = append(branches, p.AnyOf...)
	branches = append(branches, p.OneOf...)
	var enumBranch *openAPIProp
	var objectBranch json.RawMessage
	for _, branch := range branches {
		var sub openAPIProp
		if json.Unmarshal(branch, &sub) != nil {
			continue
		}
		branchRaw := branch
		if sub.Ref != "" && depth < schemaRefComponentsDepth {
			// A $ref branch (qwen's image_size → ImageSize) must be resolved
			// before classification: the ref itself carries no type or
			// properties.
			if target, ok := schemaRefTarget(sub.Ref, components); ok {
				var resolved openAPIProp
				if json.Unmarshal(target, &resolved) == nil {
					sub = resolved
					branchRaw = target
				}
			}
		}
		switch {
		case sub.Type == "object" || len(sub.Properties) > 0:
			if _, hasWidth := sub.Properties["width"]; hasWidth {
				if _, hasHeight := sub.Properties["height"]; hasHeight {
					objectBranch = branchRaw
				}
			}
		case sub.Type == "string" && len(sub.Enum) > 0:
			enumBranch = &sub
		}
	}
	if objectBranch == nil || enumBranch == nil {
		return SchemaProperty{}, false
	}
	sp := toSchemaProperty(name, objectBranch, components, depth+1)
	sp.Enum = enumStrings(enumBranch.Enum)
	// The window rides the parent property beside the union (h3-image's
	// x-fal), never on the branches themselves.
	carryAreaBounds(&sp, p)
	return sp, true
}

// carryAreaBounds copies the parent property's declared output-area window
// onto a parsed property that lacks its own. fal declares x-fal beside the
// union (not on the branches), so every unwrap path — $ref resolution, union
// unwrap, size union — must carry it the way Description and the numeric
// bounds already do.
func carryAreaBounds(sp *SchemaProperty, p openAPIProp) {
	if sp.MinArea == nil && p.XFal.MinArea != nil {
		sp.MinArea = p.XFal.MinArea
	}
	if sp.MaxArea == nil && p.XFal.MaxArea != nil {
		sp.MaxArea = p.XFal.MaxArea
	}
}

// enumStrings renders an OpenAPI enum (which may be strings OR numbers — fal's
// happy-horse declares duration as an integer enum [3..15]) into string form.
// Stringifying with %v rather than a type-assertion matters: encoding/json
// decodes JSON numbers into []any as float64, so v.(string) would silently drop
// every numeric enum value, leaving the enum empty and bypassing the
// valueAllowedByEnum guard. "%v" renders both "5" (from string) and "5" (from
// float64 5.0) identically, so callers compare against the canonical string
// form uniformly.
func enumStrings(vals []any) []string {
	if len(vals) == 0 {
		return nil
	}
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		out = append(out, fmt.Sprintf("%v", v))
	}
	return out
}

// jsonKeyOrder returns the keys of obj[field] in source order. Best-effort:
// returns nil if the shape is unexpected, and callers fall back to map order.
func jsonKeyOrder(raw json.RawMessage, field string) []string {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil
	}
	body, ok := top[field]
	if !ok {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil
	}
	var keys []string
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return keys
		}
		if key, ok := keyTok.(string); ok {
			keys = append(keys, key)
		}
		if err := skipJSONValue(dec); err != nil {
			return keys
		}
	}
	return keys
}

func skipJSONValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch tok {
	case json.Delim('{'), json.Delim('['):
		depth := 1
		for depth > 0 {
			t, err := dec.Token()
			if err != nil {
				return err
			}
			switch t {
			case json.Delim('{'), json.Delim('['):
				depth++
			case json.Delim('}'), json.Delim(']'):
				depth--
			}
		}
	}
	return nil
}

// --- Disk-cached schema provider ---

type cachedSchema struct {
	FetchedAt time.Time       `json:"fetchedAt"`
	Raw       json.RawMessage `json:"raw"`
}

// SchemaCache fetches and disk-caches fal model input schemas with a TTL.
type SchemaCache struct {
	dir   string
	ttl   time.Duration
	now   func() time.Time
	fetch func(ctx context.Context, model string) ([]byte, error)
}

func newFalSchemaCache(httpClient *http.Client, storageRoot string) *SchemaCache {
	return &SchemaCache{
		dir: filepath.Join(storageRoot, "schema-cache"),
		ttl: 7 * 24 * time.Hour,
		now: time.Now,
		fetch: func(ctx context.Context, model string) ([]byte, error) {
			// The OpenAPI endpoint is public, but the shared do() helper requires
			// a key, so load it the same way the generation calls do. A missing
			// key surfaces as an unavailable schema (generic body + notice).
			apiKey, err := loadFalAPIKey()
			if err != nil {
				return nil, err
			}
			return newFalClient(httpClient, apiKey).fetchOpenAPISchema(ctx, model)
		},
	}
}

// Get returns the parsed schema for model, or nil when unavailable (offline and
// no fresh cache). A fresh disk copy (within TTL) is served without a fetch; an
// expired or missing copy triggers a fetch, and a failed fetch returns nil (does
// NOT fall back to a stale copy — "generic immediately").
func (c *SchemaCache) Get(ctx context.Context, model string) *ModelInputSchema {
	path := c.pathFor(model)
	if raw, ok := c.readFresh(path); ok {
		if schema, err := parseModelInputSchema(raw); err == nil {
			return schema
		}
	}
	raw, err := c.fetch(ctx, model)
	if err != nil || len(raw) == 0 {
		return nil
	}
	c.write(path, raw)
	schema, err := parseModelInputSchema(raw)
	if err != nil {
		return nil
	}
	return schema
}

func (c *SchemaCache) pathFor(model string) string {
	return filepath.Join(c.dir, sanitizeModelID(model)+".json")
}

func (c *SchemaCache) readFresh(path string) ([]byte, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var entry cachedSchema
	if err := json.Unmarshal(data, &entry); err != nil {
		return nil, false // corrupt → miss
	}
	if c.now().Sub(entry.FetchedAt) > c.ttl {
		return nil, false
	}
	return entry.Raw, true
}

func (c *SchemaCache) write(path string, raw []byte) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	entry := cachedSchema{FetchedAt: c.now(), Raw: json.RawMessage(raw)}
	if data, err := json.Marshal(entry); err == nil {
		_ = os.WriteFile(path, data, 0o644)
	}
}

func sanitizeModelID(model string) string {
	return strings.NewReplacer("/", "_", ":", "_", " ", "_").Replace(model)
}

// durationOptionsSynthesisCap bounds the range a picker will list for an
// enum-less numeric duration: anything wider than a minute of seconds is a
// free-form input, not a choosable ladder, and stays on the generic fallback.
const durationOptionsSynthesisCap = 60

// durationOptionsForProperty renders the picker-facing duration values for a
// model's native duration property: the enum when one is declared (Seedance's
// "auto" plus seconds, Kling's fixed set), else the integer range synthesized
// from the declared bounds. The synthesis closes the gap that left minimax/h3
// — duration a bare integer 5–15, no enum — returning nil, which the frontend
// cannot distinguish from an unloaded schema and answers with the generic
// offline fallback: a picker and a "Supported clip lengths" hover that list
// "auto" the model rejects and seconds it doesn't offer. Nil when neither
// shape is available (no duration control, unbounded numeric, or a range too
// wide to list).
func durationOptionsForProperty(prop SchemaProperty) []string {
	if len(prop.Enum) > 0 {
		return prop.Enum
	}
	if prop.Type != "integer" && prop.Type != "number" {
		return nil
	}
	if prop.Minimum == nil || prop.Maximum == nil {
		return nil
	}
	lo, hi := int(math.Ceil(*prop.Minimum)), int(math.Floor(*prop.Maximum))
	if hi < lo || hi-lo > durationOptionsSynthesisCap {
		return nil
	}
	opts := make([]string, 0, hi-lo+1)
	for v := lo; v <= hi; v++ {
		opts = append(opts, strconv.Itoa(v))
	}
	return opts
}

// videoDurationOptions returns the duration values the given fal video model
// accepts. It mirrors the lookup resolveVideoBody performs at submit time, so
// the Settings duration picker can show exactly the values the selected model
// won't 422 on.
func videoDurationOptions(ctx context.Context, client *http.Client, storageRoot, model string) []string {
	return modelDurationOptions(ctx, client, storageRoot, model, "video")
}

// modelDurationOptions is the shared core behind the per-category duration
// listers: it reads the model's published input schema's duration input — the
// enum when one is declared (e.g. ["auto","4",...,"15"] for Seedance, ["5",
// "10"] for Kling), else the synthesized integer range for an enum-less
// numeric duration (minimax/h3's 5–15; elevenlabs sound-effects' 1–22) —
// through the same synonym table its resolver uses at submit time, so the
// Settings duration pickers show exactly the values the selected model won't
// 422 on. category selects that table ("video" or "audio").
//
// Returns nil when the schema is unavailable (offline, fetch failed, no key)
// or the model has no listable duration control — callers fall back to a
// generic option set rather than blocking the UI. Nil-safe throughout: a nil
// schema, nil app, or empty model all yield nil. findNative is nil-schema-safe
// (returns false).
func modelDurationOptions(ctx context.Context, client *http.Client, storageRoot, model, category string) []string {
	model = strings.TrimSpace(model)
	if model == "" {
		return nil
	}
	cache := newFalSchemaCache(client, storageRoot)
	overrides := loadFalOverrides(storageRoot)
	schema := cache.Get(ctx, model)
	if _, prop, ok := findNative(schema, overrides, category, model, "duration"); ok {
		return durationOptionsForProperty(prop)
	}
	return nil
}
