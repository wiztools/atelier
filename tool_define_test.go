package main

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// sampleToolSpec is the declaration under test: one parameter of every shape.
func sampleToolSpec() ToolSpec {
	return ToolSpec{
		Name:        "sample_tool",
		Title:       "Sample tool",
		Description: "Use this when the user asks for a sample.",
		Params: []ToolParam{
			{Name: "libraryName", Type: ToolParamString, Description: "The library.", Required: true, Example: "Films"},
			{Name: "scope", Type: ToolParamString, Description: "Where it applies.", Enum: []string{"global", "workspace"}, Example: "global"},
			{Name: "retries", Type: ToolParamInteger, Description: "How many.", Example: "3"},
			{Name: "loud", Type: ToolParamBoolean, Description: "Say it loudly.", Example: "true"},
			{Name: "projects", Type: ToolParamStringList, Description: "Projects to create.", Example: `["Horror","Comedy"]`},
			{Name: "paramSpecs", Type: ToolParamObjectList, Description: "Declared parameters.", Fields: []ToolParamField{
				{Name: "name", Type: ToolParamString, Required: true},
				{Name: "type", Type: ToolParamString, Required: true, Enum: []string{"string", "stringList"}},
				{Name: "required", Type: ToolParamBoolean},
			}, Example: `[{"name":"title","type":"string","required":true}]`},
		},
		Risk: HarnessToolRiskWrite,
		Execute: func(_ context.Context, _ HarnessToolExecutionContext, _ HarnessToolCall) (any, string, error) {
			return map[string]string{"ok": "true"}, "sampled", nil
		},
	}
}

func mustDefineSampleTool(t *testing.T) HarnessToolDefinition {
	t.Helper()
	definition, err := defineTool(sampleToolSpec())
	if err != nil {
		t.Fatalf("defineTool returned error: %v", err)
	}
	return definition
}

// compiledToolRegistry is the built-in tool set alone — no Atelier tools and
// no packs — so the sample is the only tool declaring open parameters. On the
// default registry it would collide with save_tool's paramSpecs (a different
// item shape under the same name is a load error) and never register.
func compiledToolRegistry() HarnessToolRegistry {
	return newHarnessToolRegistry(builtinToolDefinitions(context.Background(), defaultAppConfig(), nil))
}

// A call's keys split in two on the way in: the ones a builtin field answers
// to land on the struct, and every other key becomes an open parameter with
// its JSON type intact.
func TestHarnessToolCallUnmarshalCollectsOpenParams(t *testing.T) {
	var call HarnessToolCall
	err := json.Unmarshal([]byte(`{"name":"sample_tool","path":"notes.txt","Duration":"8","libraryName":"Films","retries":3,"loud":true,`+
		`"projects":["Horror","Comedy"],"paramSpecs":[{"name":"title","type":"string"}],"ignored":null}`), &call)
	if err != nil {
		t.Fatalf("Unmarshal returned error: %v", err)
	}
	if call.Name != "sample_tool" || call.Path != "notes.txt" || call.Duration != "8" {
		t.Fatalf("builtin fields = name %q path %q duration %q, want the decoded values", call.Name, call.Path, call.Duration)
	}
	if _, open := call.Params["path"]; open {
		t.Errorf("path landed in Params; it is a builtin field")
	}
	if _, open := call.Params["duration"]; open {
		t.Errorf("Duration landed in Params; builtin keys match case-insensitively like encoding/json")
	}
	if _, open := call.Params["ignored"]; open {
		t.Errorf("a null for an undeclared key landed in Params; it is an unset optional")
	}
	want := map[string]any{
		"libraryName": "Films",
		"retries":     float64(3),
		"loud":        true,
		"projects":    []any{"Horror", "Comedy"},
		"paramSpecs":  []any{map[string]any{"name": "title", "type": "string"}},
	}
	if !reflect.DeepEqual(call.Params, want) {
		t.Errorf("Params = %#v, want %#v", call.Params, want)
	}
	if call.StringParam("libraryName") != "Films" || call.IntParam("retries") != 3 || !call.BoolParam("loud") {
		t.Errorf("typed accessors read %q %d %v, want Films 3 true", call.StringParam("libraryName"), call.IntParam("retries"), call.BoolParam("loud"))
	}
	if got := call.StringListParam("projects"); !reflect.DeepEqual(got, []string{"Horror", "Comedy"}) {
		t.Errorf("StringListParam = %#v", got)
	}
	if got := call.ObjectListParam("paramSpecs"); len(got) != 1 || got[0]["name"] != "title" {
		t.Errorf("ObjectListParam = %#v", got)
	}
	if call.StringParam("retries") != "" || call.IntParam("libraryName") != 0 || call.BoolParam("missing") {
		t.Errorf("a wrongly typed or missing parameter must read as the zero value")
	}
}

// The encoder flattens the open parameters back onto the call object, so a
// persisted call reads as the planner wrote it — and a call without any is
// encoded exactly as the plain struct always was.
func TestHarnessToolCallMarshalFlattensOpenParams(t *testing.T) {
	var call HarnessToolCall
	if err := json.Unmarshal([]byte(`{"name":"sample_tool","libraryName":"Films","retries":3,"projects":["Horror","Comedy"],"loud":true}`), &call); err != nil {
		t.Fatalf("Unmarshal returned error: %v", err)
	}
	encoded, err := json.Marshal(call)
	if err != nil {
		t.Fatalf("Marshal returned error: %v", err)
	}
	var flat map[string]any
	if err := json.Unmarshal(encoded, &flat); err != nil {
		t.Fatalf("encoded call is not JSON: %v (%s)", err, encoded)
	}
	if _, nested := flat["params"]; nested {
		t.Errorf("open parameters were nested: %s", encoded)
	}
	if flat["libraryName"] != "Films" || flat["retries"] != float64(3) || flat["loud"] != true || !reflect.DeepEqual(flat["projects"], []any{"Horror", "Comedy"}) {
		t.Errorf("flattened call = %s", encoded)
	}

	plain, err := json.Marshal(HarnessToolCall{Name: "read_file", Path: "a.txt", MaxBytes: 2000})
	if err != nil {
		t.Fatalf("Marshal returned error: %v", err)
	}
	if string(plain) != `{"name":"read_file","path":"a.txt","maxBytes":2000}` {
		t.Errorf("a call without open parameters encoded as %s", plain)
	}

	// A round trip is lossless.
	var again HarnessToolCall
	if err := json.Unmarshal(encoded, &again); err != nil {
		t.Fatalf("re-decode returned error: %v", err)
	}
	if !reflect.DeepEqual(again.Params, call.Params) {
		t.Errorf("round trip changed the parameters: %#v vs %#v", again.Params, call.Params)
	}
}

// The three planner dialects must hand a defined tool the same shape: native
// tool-call arguments, the format plan's flat keys, and the kwargs recovery.
func TestOpenParamsAcrossPlannerDialects(t *testing.T) {
	definition := mustDefineSampleTool(t)
	registry := newHarnessToolRegistry([]HarnessToolDefinition{definition})

	native, problems := mapNativeToolCalls([]ToolCall{{Function: ToolFunction{Name: "sample_tool", Arguments: json.RawMessage(`{"libraryName":"Films","retries":3,"loud":false}`)}}})
	if len(problems) != 0 || len(native) != 1 {
		t.Fatalf("native calls = %#v, problems = %v", native, problems)
	}
	plan, validationErrors := parseHarnessToolPlanWithRegistry(`{"brief":"b","needsTools":true,"reason":"r","toolCalls":[`+
		`{"name":"sample_tool","libraryName":"Films","retries":3,"loud":false}]}`, registry)
	if len(validationErrors) != 0 || len(plan.ToolCalls) != 1 {
		t.Fatalf("format plan errors = %v", validationErrors)
	}
	kwargs := toolCodeDialectToToolCalls("print(sample_tool(libraryName='Films', retries=3, loud=false))", registry)
	if len(kwargs) != 1 {
		t.Fatalf("kwargs dialect recovered %#v", kwargs)
	}
	for label, call := range map[string]HarnessToolCall{"native": native[0], "format": plan.ToolCalls[0], "kwargs": kwargs[0]} {
		if call.StringParam("libraryName") != "Films" || call.IntParam("retries") != 3 || call.BoolParam("loud") {
			t.Errorf("%s dialect read %q %d %v, want Films 3 false", label, call.StringParam("libraryName"), call.IntParam("retries"), call.BoolParam("loud"))
		}
	}
}

func TestDefineToolDerivesCatalogExampleAndSchema(t *testing.T) {
	definition := mustDefineSampleTool(t)
	wantExample := `{"name":"sample_tool","libraryName":"Films","scope":"global","retries":3,"loud":true,"projects":["Horror","Comedy"],` +
		`"paramSpecs":[{"name":"title","type":"string","required":true}]}`
	if definition.Example != wantExample {
		t.Errorf("Example = %s, want %s", definition.Example, wantExample)
	}
	if definition.Description != "Use this when the user asks for a sample." {
		t.Errorf("Description = %q, want the spec's text verbatim (terse: the example teaches the parameters)", definition.Description)
	}
	schema := definition.ParamSchema
	if schema["additionalProperties"] != false {
		t.Errorf("ParamSchema must close the object for strict-mode planners")
	}
	properties := schema["properties"].(map[string]any)
	if properties["scope"].(map[string]any)["enum"] == nil || properties["retries"].(map[string]any)["type"] != "integer" {
		t.Errorf("ParamSchema properties = %#v", properties)
	}
	item := properties["paramSpecs"].(map[string]any)["items"].(map[string]any)
	if item["additionalProperties"] != false || item["properties"].(map[string]any)["type"].(map[string]any)["enum"] == nil {
		t.Errorf("objectList item schema = %#v", item)
	}
	if required, _ := json.Marshal(schema["required"]); string(required) != `["libraryName"]` {
		t.Errorf("required = %s, want only libraryName", required)
	}
	if !reflect.DeepEqual(definition.OpenParams, sampleToolSpec().Params) {
		t.Errorf("OpenParams must carry the declaration for the registry's grammar union")
	}
	if definition.Activity == nil || definition.Validate == nil || definition.Permission == nil {
		t.Errorf("defineTool must fill Activity, Validate, and Permission")
	}
}

func TestDefineToolSchemaValidation(t *testing.T) {
	definition := mustDefineSampleTool(t)
	cases := []struct {
		name string
		call string
		want []string
	}{
		{"complete call decodes clean", `{"name":"sample_tool","libraryName":"Films"}`, nil},
		{"required missing", `{"name":"sample_tool"}`, []string{"toolCalls[0].libraryName is required for sample_tool"}},
		{"required blank", `{"name":"sample_tool","libraryName":"  "}`, []string{"toolCalls[0].libraryName is required for sample_tool"}},
		{"wrong type", `{"name":"sample_tool","libraryName":"Films","retries":"three"}`, []string{"toolCalls[0].retries must be an integer for sample_tool"}},
		{"non-integral integer", `{"name":"sample_tool","libraryName":"Films","retries":2.5}`, []string{"toolCalls[0].retries must be an integer for sample_tool"}},
		{"enum violation", `{"name":"sample_tool","libraryName":"Films","scope":"elsewhere"}`, []string{"toolCalls[0].scope must be one of global, workspace for sample_tool"}},
		{"list of non-strings", `{"name":"sample_tool","libraryName":"Films","projects":[1]}`, []string{"toolCalls[0].projects[0] must be a string for sample_tool"}},
		{"object list of non-objects", `{"name":"sample_tool","libraryName":"Films","paramSpecs":["x"]}`, []string{"toolCalls[0].paramSpecs[0] must be an object for sample_tool"}},
		{"object list field required", `{"name":"sample_tool","libraryName":"Films","paramSpecs":[{"name":"title"}]}`, []string{"toolCalls[0].paramSpecs[0].type is required for sample_tool"}},
		{"object list field enum", `{"name":"sample_tool","libraryName":"Films","paramSpecs":[{"name":"title","type":"object"}]}`, []string{"toolCalls[0].paramSpecs[0].type must be one of string, stringList for sample_tool"}},
		{"object list undeclared field", `{"name":"sample_tool","libraryName":"Films","paramSpecs":[{"name":"title","type":"string","why":"x"}]}`, []string{"toolCalls[0].paramSpecs[0].why is not a declared field for sample_tool"}},
		{"unknown parameter names the real ones", `{"name":"sample_tool","libraryName":"Films","project":"Horror"}`, []string{"toolCalls[0].project is not a parameter of sample_tool (its parameters are: libraryName, scope, retries, loud, projects, paramSpecs)"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var call HarnessToolCall
			if err := json.Unmarshal([]byte(tc.call), &call); err != nil {
				t.Fatalf("Unmarshal returned error: %v", err)
			}
			got := definition.Validate("toolCalls[0]", call)
			if strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
				t.Errorf("Validate = %q, want %q", got, tc.want)
			}
		})
	}
	// A tool that declares nothing says so, rather than listing an empty set.
	bare, err := defineTool(ToolSpec{Name: "bare_tool", Title: "Bare", Description: "d", Risk: HarnessToolRiskRead,
		Execute: func(_ context.Context, _ HarnessToolExecutionContext, _ HarnessToolCall) (any, string, error) {
			return nil, "", nil
		}})
	if err != nil {
		t.Fatalf("defineTool returned error: %v", err)
	}
	var call HarnessToolCall
	_ = json.Unmarshal([]byte(`{"name":"bare_tool","extra":"x"}`), &call)
	if got := bare.Validate("toolCalls[0]", call); strings.Join(got, "\n") != "toolCalls[0].extra is not a parameter of bare_tool (it takes no parameters)" {
		t.Errorf("Validate = %q", got)
	}
}

// The schema's validation runs first and the tool's own checks after it, in
// one list — a planner sees every problem in a single correction.
func TestDefineToolRunsExtraValidationAfterSchema(t *testing.T) {
	spec := sampleToolSpec()
	spec.Validate = func(prefix string, call HarnessToolCall) []string {
		if call.StringParam("libraryName") == "Films" {
			return []string{prefix + ".libraryName must not be the example value"}
		}
		return nil
	}
	definition, err := defineTool(spec)
	if err != nil {
		t.Fatalf("defineTool returned error: %v", err)
	}
	var call HarnessToolCall
	_ = json.Unmarshal([]byte(`{"name":"sample_tool","libraryName":"Films","retries":"x"}`), &call)
	got := definition.Validate("toolCalls[0]", call)
	want := []string{"toolCalls[0].retries must be an integer for sample_tool", "toolCalls[0].libraryName must not be the example value"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("Validate = %q, want %q", got, want)
	}
}

func TestDefineToolRejectsBrokenDeclarations(t *testing.T) {
	execute := func(_ context.Context, _ HarnessToolExecutionContext, _ HarnessToolCall) (any, string, error) {
		return nil, "", nil
	}
	base := func() ToolSpec {
		return ToolSpec{Name: "some_tool", Title: "Some", Description: "d", Risk: HarnessToolRiskRead, Execute: execute}
	}
	cases := []struct {
		name    string
		mutate  func(spec *ToolSpec)
		wantHas string
	}{
		{"not snake_case", func(spec *ToolSpec) { spec.Name = "SomeTool" }, "snake_case"},
		{"missing title", func(spec *ToolSpec) { spec.Title = " " }, "title is required"},
		{"missing description", func(spec *ToolSpec) { spec.Description = "" }, "description is required"},
		{"missing execute", func(spec *ToolSpec) { spec.Execute = nil }, "execute is required"},
		{"unknown risk", func(spec *ToolSpec) { spec.Risk = "admin" }, "risk must be read, write, or exec"},
		{"parameter named name", func(spec *ToolSpec) {
			spec.Params = []ToolParam{{Name: "name", Type: ToolParamString, Description: "d", Required: true, Example: "x"}}
		}, "reuses a built-in call field"},
		{"parameter reusing a builtin field", func(spec *ToolSpec) {
			spec.Params = []ToolParam{{Name: "content", Type: ToolParamString, Description: "d", Required: true, Example: "x"}}
		}, "reuses a built-in call field"},
		{"parameter not camelCase", func(spec *ToolSpec) {
			spec.Params = []ToolParam{{Name: "library_name", Type: ToolParamString, Description: "d", Required: true, Example: "x"}}
		}, "lowerCamelCase"},
		{"parameter declared twice", func(spec *ToolSpec) {
			spec.Params = []ToolParam{{Name: "title", Type: ToolParamString, Description: "d", Example: "x"}, {Name: "title", Type: ToolParamString, Description: "d"}}
		}, "declared twice"},
		{"required without example", func(spec *ToolSpec) {
			spec.Params = []ToolParam{{Name: "libraryName", Type: ToolParamString, Description: "d", Required: true}}
		}, "needs an Example"},
		{"example of the wrong type", func(spec *ToolSpec) {
			spec.Params = []ToolParam{{Name: "retries", Type: ToolParamInteger, Description: "d", Example: `"three"`}}
		}, "not a valid integer"},
		{"example that is not JSON", func(spec *ToolSpec) {
			spec.Params = []ToolParam{{Name: "retries", Type: ToolParamInteger, Description: "d", Example: `three`}}
		}, "not a valid integer"},
		{"enum on a non-string", func(spec *ToolSpec) {
			spec.Params = []ToolParam{{Name: "retries", Type: ToolParamInteger, Description: "d", Enum: []string{"1"}}}
		}, "has an enum but is not a string"},
		{"unknown type", func(spec *ToolSpec) {
			spec.Params = []ToolParam{{Name: "thing", Type: "map", Description: "d"}}
		}, "unknown type"},
		{"object list without fields", func(spec *ToolSpec) {
			spec.Params = []ToolParam{{Name: "rows", Type: ToolParamObjectList, Description: "d"}}
		}, "must declare its item fields"},
		{"object list with a nested field", func(spec *ToolSpec) {
			spec.Params = []ToolParam{{Name: "rows", Type: ToolParamObjectList, Description: "d", Fields: []ToolParamField{{Name: "inner", Type: ToolParamStringList}}}}
		}, "must be a scalar type"},
		{"object list field enum on a non-string", func(spec *ToolSpec) {
			spec.Params = []ToolParam{{Name: "rows", Type: ToolParamObjectList, Description: "d", Fields: []ToolParamField{{Name: "n", Type: ToolParamInteger, Enum: []string{"1"}}}}}
		}, "has an enum but is not a string"},
		{"fields on a scalar parameter", func(spec *ToolSpec) {
			spec.Params = []ToolParam{{Name: "rows", Type: ToolParamString, Description: "d", Fields: []ToolParamField{{Name: "n", Type: ToolParamString}}}}
		}, "declares fields but is not an objectList"},
		{"parameter without description", func(spec *ToolSpec) {
			spec.Params = []ToolParam{{Name: "retries", Type: ToolParamInteger, Example: "1"}}
		}, "needs a description"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := base()
			tc.mutate(&spec)
			_, err := defineTool(spec)
			if err == nil || !strings.Contains(err.Error(), tc.wantHas) {
				t.Errorf("defineTool error = %v, want one containing %q", err, tc.wantHas)
			}
			if err != nil && !strings.HasPrefix(err.Error(), `tool "`) {
				t.Errorf("the error must name the tool: %v", err)
			}
		})
	}
}

// With no defined tool registered the plan grammar is byte-identical to the
// builtin one; with one, every declared parameter gets a flat slot.
func TestPlanGrammarCarriesOpenParams(t *testing.T) {
	open := compiledToolRegistry()
	builtin := harnessToolPlanSchema(open)
	before, _ := json.Marshal(builtin)
	registry := newHarnessToolRegistry(append(open.definitions, mustDefineSampleTool(t)))
	if len(registry.LoadErrors) != 0 {
		t.Fatalf("registry load errors = %q", registry.LoadErrors)
	}
	properties, ok := planSchemaCallItemProperties(harnessToolPlanSchema(registry))
	if !ok {
		t.Fatal("plan grammar has no toolCalls item properties")
	}
	wantSlots := map[string]string{
		"libraryName": `{"type":"string"}`,
		"scope":       `{"type":"string","enum":["global","workspace"]}`,
		"retries":     `{"type":"integer"}`,
		"loud":        `{"type":"boolean"}`,
		"projects":    `{"type":"array","items":{"type":"string"}}`,
		"paramSpecs":  `{"type":"array","items":{"type":"object","additionalProperties":false,"properties":{"name":{"type":"string"},"required":{"type":"boolean"},"type":{"type":"string","enum":["string","stringList"]}}}}`,
	}
	for name, want := range wantSlots {
		var wantShape, gotShape any
		if err := json.Unmarshal([]byte(want), &wantShape); err != nil {
			t.Fatalf("test slot %s is not JSON: %v", name, err)
		}
		if err := json.Unmarshal(mustJSON(t, properties[name]), &gotShape); err != nil {
			t.Fatalf("grammar slot %s is not JSON: %v", name, err)
		}
		if !reflect.DeepEqual(gotShape, wantShape) {
			t.Errorf("grammar slot %s = %v, want %s", name, gotShape, want)
		}
	}
	// Declaring a parameter must not disturb any builtin slot. (The name slot
	// is the registry's tool enum, so it legitimately grows with the sample.)
	builtinProperties, _ := planSchemaCallItemProperties(builtin)
	for name, slot := range builtinProperties {
		if name == "name" {
			continue
		}
		if got, _ := json.Marshal(properties[name]); string(got) != string(mustJSON(t, slot)) {
			t.Errorf("builtin slot %s changed", name)
		}
	}
	// And with the sample tool removed the grammar is exactly what it was.
	again, _ := json.Marshal(harnessToolPlanSchema(open))
	if string(again) != string(before) {
		t.Errorf("a registry without open parameters must keep the builtin grammar byte-identical")
	}
	// The OpenRouter strict variant stays valid: each slot promoted to
	// required and nullable, like every optional builtin field.
	body := openRouterChatBody(ChatRequest{Model: "m", Format: harnessToolPlanSchema(registry)}, false)
	sent := body["response_format"].(map[string]any)["json_schema"].(map[string]any)["schema"].(map[string]any)
	items := sent["properties"].(map[string]any)["toolCalls"].(map[string]any)["items"].(map[string]any)
	strictProperties := items["properties"].(map[string]any)
	if encoded, _ := json.Marshal(strictProperties["libraryName"]); !strings.Contains(string(encoded), `"null"`) {
		t.Errorf("strict variant libraryName = %s, want a nullable string", encoded)
	}
	if required, _ := json.Marshal(items["required"]); !strings.Contains(string(required), `"paramSpecs"`) {
		t.Errorf("strict variant required = %s, want paramSpecs promoted to required", required)
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("Marshal returned error: %v", err)
	}
	return encoded
}

// Nothing shadows: a repeated name is a load error naming both sources, a
// parameter that changes shape between tools is too, and the same shape is
// shared.
func TestRegistryAssemblyRejectsCollisions(t *testing.T) {
	first := mustDefineSampleTool(t)
	first.Source = "/packs/a.json"
	repeated := first
	repeated.Source = "/packs/b.json"

	narrower := sampleToolSpec()
	narrower.Name = "other_tool"
	narrower.Source = "/packs/c.json"
	narrower.Params = []ToolParam{{Name: "retries", Type: ToolParamString, Description: "d"}}
	other, err := defineTool(narrower)
	if err != nil {
		t.Fatalf("defineTool returned error: %v", err)
	}

	sameShape := sampleToolSpec()
	sameShape.Name = "same_shape_tool"
	sameShape.Source = "/packs/d.json"
	sameShape.Params = []ToolParam{{Name: "retries", Type: ToolParamInteger, Description: "d"}}
	sharing, err := defineTool(sameShape)
	if err != nil {
		t.Fatalf("defineTool returned error: %v", err)
	}

	registry := newHarnessToolRegistry([]HarnessToolDefinition{first, repeated, other, sharing})
	if names := strings.Join(registry.Names(), ","); names != "sample_tool,same_shape_tool" {
		t.Errorf("Names = %q, want the first definition and the shape-sharing one", names)
	}
	if len(registry.LoadErrors) != 2 {
		t.Fatalf("LoadErrors = %q, want two", registry.LoadErrors)
	}
	for _, want := range []string{`tool "sample_tool" from /packs/b.json was skipped: it is already registered from /packs/a.json`, `tool "other_tool" from /packs/c.json was skipped: its parameter "retries" is already declared with another shape`} {
		if !strings.Contains(strings.Join(registry.LoadErrors, "\n"), want) {
			t.Errorf("LoadErrors = %q, want one containing %q", registry.LoadErrors, want)
		}
	}
	// The registered tools' parameters are in the grammar union, once each.
	if !reflect.DeepEqual(registry.openParams["retries"], map[string]any{"type": "integer"}) {
		t.Errorf("retries slot = %#v, want the integer shape both registered tools declare", registry.openParams["retries"])
	}
	if len(registry.openParams) != len(sampleToolSpec().Params) {
		t.Errorf("the union carries %d slots, want exactly the registered declaration's %d", len(registry.openParams), len(sampleToolSpec().Params))
	}
}

func TestRegistryAssemblyAppliesDisabledTools(t *testing.T) {
	definitions := filesystemToolDefinitions(defaultAppConfig().Tools.Filesystem)
	assembly := newRegistryAssembly([]string{" write_file ", "write_file", ""})
	for _, definition := range definitions {
		assembly.add(definition, toolSourceBuiltin)
	}
	registry := assembly.registry()
	if _, ok := registry.Get("write_file"); ok {
		t.Errorf("write_file is registered; tools.disabledTools named it")
	}
	if _, ok := registry.Get("read_file"); !ok {
		t.Errorf("read_file is missing; only write_file was disabled")
	}
	if len(registry.LoadErrors) != 0 {
		t.Errorf("disabling a tool is not a load error: %q", registry.LoadErrors)
	}
}

// TriageHints renders only the tools that carry a routing sentence, under
// the shared preamble, and nothing at all when none does.
func TestRegistryTriageHints(t *testing.T) {
	hinted := sampleToolSpec()
	hinted.Triage = " asking to sample something "
	definition, err := defineTool(hinted)
	if err != nil {
		t.Fatalf("defineTool returned error: %v", err)
	}
	plain := sampleToolSpec()
	plain.Name = "plain_tool"
	other, err := defineTool(plain)
	if err != nil {
		t.Fatalf("defineTool returned error: %v", err)
	}
	hints := newHarnessToolRegistry([]HarnessToolDefinition{other, definition}).TriageHints()
	if !strings.HasPrefix(hints, "The tools below act on Atelier itself or extend what it can do") {
		t.Errorf("hints must open with the shared preamble: %q", hints)
	}
	if !strings.HasSuffix(hints, "\n- sample_tool: asking to sample something") || strings.Contains(hints, "plain_tool") {
		t.Errorf("hints = %q, want one trimmed bullet for the hinted tool only", hints)
	}
	if empty := newHarnessToolRegistry([]HarnessToolDefinition{other}).TriageHints(); empty != "" {
		t.Errorf("a registry without hints rendered %q", empty)
	}
}

// The triage prompt carries the hints block only when a registered tool has
// one — without it the prompt is byte-identical to before the block existed.
func TestTriagePromptCarriesToolHints(t *testing.T) {
	hinted, err := defineTool(ToolSpec{Name: "list_libraries", Title: "List libraries", Description: "d", Risk: HarnessToolRiskRead,
		Triage: "asking what libraries or projects exist",
		Execute: func(_ context.Context, _ HarnessToolExecutionContext, _ HarnessToolCall) (any, string, error) {
			return nil, "", nil
		}})
	if err != nil {
		t.Fatalf("defineTool returned error: %v", err)
	}
	// The same registry without the hint: the two prompts differ by exactly
	// the hints block and nothing else.
	plain := hinted
	plain.Triage = ""
	registry := newHarnessToolRegistry([]HarnessToolDefinition{hinted})
	with := triageSystemPrompt(registry, nil, "/root", false)
	without := triageSystemPrompt(newHarnessToolRegistry([]HarnessToolDefinition{plain}), nil, "/root", false)
	if !strings.Contains(with, "\n- list_libraries: asking what libraries or projects exist") {
		t.Errorf("the triage prompt does not carry the hinted tool's routing sentence")
	}
	if strings.Contains(without, "The tools below act on Atelier itself") {
		t.Errorf("a registry without hints must not render the preamble")
	}
	if stripped := strings.Replace(with, "\n"+registry.TriageHints(), "", 1); stripped != without {
		t.Errorf("adding the hints block must leave the rest of the prompt byte-identical")
	}
}

// The default registry is the shipped one: every tool source loads cleanly.
func TestDefaultRegistryLoadsWithoutLoadErrors(t *testing.T) {
	config := defaultAppConfig()
	registry := defaultHarnessToolRegistry(context.Background(), config, nil)
	if len(registry.LoadErrors) != 0 {
		t.Errorf("LoadErrors = %q, want none for the default registry", registry.LoadErrors)
	}
	if len(registry.definitions) != len(registry.byName) {
		t.Errorf("the default registry carries a duplicate tool name")
	}
}

// A defined write tool's approval card carries the tool's title and whatever
// its Permission hook says about the call, read with the execution context.
func TestGatewayRendersPermissionDetailForDefinedTools(t *testing.T) {
	spec := sampleToolSpec()
	spec.Permission = func(tools HarnessToolExecutionContext, call HarnessToolCall) (string, string) {
		return "Sample " + call.StringParam("libraryName"), "writes 3 records"
	}
	definition, err := defineTool(spec)
	if err != nil {
		t.Fatalf("defineTool returned error: %v", err)
	}
	var permissionEvent ToolPermissionRequestEvent
	gateway := ToolGateway{
		registry: newHarnessToolRegistry([]HarnessToolDefinition{definition}),
		tools:    newHarnessToolExecutionContext(AppConfig{}),
		permissionRequester: func(_ context.Context, event ToolPermissionRequestEvent) ToolPermissionDecision {
			permissionEvent = event
			return ToolPermissionDecision{Outcome: permissionOutcomeDenied}
		},
	}
	result := gateway.Execute(context.Background(), ToolExecutionRequest{
		Name: "sample_tool", Call: HarnessToolCall{Name: "sample_tool", Params: map[string]any{"libraryName": "Films"}},
		RequestID: "request-1", ConversationID: "conversation-1", Source: "test",
	})
	if result.Status != "denied" {
		t.Fatalf("status = %q, want denied (a write tool is gated)", result.Status)
	}
	if permissionEvent.Title != "Sample tool" || permissionEvent.Summary != "Sample Films" || permissionEvent.ContentPreview != "writes 3 records" {
		t.Errorf("permission event = %+v, want the title, the detail summary, and the detail line", permissionEvent)
	}

	// Without a Permission hook the card is the title alone.
	plain := mustDefineSampleTool(t)
	gateway.registry = newHarnessToolRegistry([]HarnessToolDefinition{plain})
	permissionEvent = ToolPermissionRequestEvent{}
	gateway.Execute(context.Background(), ToolExecutionRequest{Name: "sample_tool", Call: HarnessToolCall{Name: "sample_tool", Params: map[string]any{"libraryName": "Films"}}})
	if permissionEvent.Title != "Sample tool" || permissionEvent.Summary != "Sample tool" || permissionEvent.ContentPreview != "" {
		t.Errorf("permission event = %+v, want the title as the summary and no detail", permissionEvent)
	}
}

func TestMergeAppConfigKeepsDisabledTools(t *testing.T) {
	if got := mergeAppConfig(AppConfig{}).Tools.DisabledTools; got != nil {
		t.Errorf("defaults disabled %q, want nothing disabled until the user names a tool", got)
	}
	config := mergeAppConfig(AppConfig{Tools: ConfigTools{DisabledTools: []string{" delete_library ", "delete_library", ""}}})
	if got := config.Tools.DisabledTools; !reflect.DeepEqual(got, []string{"delete_library"}) {
		t.Errorf("DisabledTools = %#v, want trimmed and deduplicated", got)
	}
}
