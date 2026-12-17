package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// ToolParamType names the closed set of parameter shapes a defined tool may
// declare. Each is a shape the plan grammar already carries for the builtin
// call fields, which is the point: the format-schema planner writes under a
// constrained grammar, so an open parameter has to be one that grammar — and
// OpenRouter's strict variant — renders predictably. The open-ended object the
// grammar deliberately withholds from run_command's env is not on offer.
type ToolParamType string

const (
	ToolParamString     ToolParamType = "string"
	ToolParamInteger    ToolParamType = "integer"
	ToolParamNumber     ToolParamType = "number"
	ToolParamBoolean    ToolParamType = "boolean"
	ToolParamStringList ToolParamType = "stringList"
	// ToolParamObjectList is a list of flat objects — the one nested shape,
	// and a closed one: every item field is declared, so the grammar stays
	// finite.
	ToolParamObjectList ToolParamType = "objectList"
)

// ToolParam declares one parameter of a defined tool. Everything the harness
// needs derives from this table — the JSON Schema native planners read, the
// plan-grammar slot, validation, and the catalog example — so a tool is a
// declaration plus one Execute (see defineTool).
type ToolParam struct {
	Name string
	Type ToolParamType
	// Description reaches native-mode planners through the tool's JSON Schema.
	// A format-schema planner never sees it: that planner reads only the
	// catalog Example and the tool Description.
	Description string
	Required    bool
	// Enum closes a string parameter to a fixed set.
	Enum []string
	// Fields declares an objectList parameter's item shape: scalars only.
	Fields []ToolParamField
	// Example is the parameter's value in the catalog Example: a string's is
	// written bare (Films) and every other type's as JSON (3, true,
	// ["Horror","Comedy"]). The Example is where a
	// format-schema planner learns a call's shape, so a required parameter
	// must carry one; an optional one appears in the Example only when it
	// does. Measured on a harness-class local model: terse tool lines whose
	// examples showed the parameters routed every ask, and the same catalog
	// with per-parameter documentation sentences in the Description made the
	// planner drop the call.
	Example string
}

// ToolParamField is one declared field of an objectList parameter's items.
type ToolParamField struct {
	Name     string
	Type     ToolParamType
	Required bool
	Enum     []string
}

// ToolSpec is a tool written as a declaration: defineTool turns it into a
// HarnessToolDefinition whose schema, validation, catalog example, and
// approval card all derive from Params — the one place a new tool's shape is
// written down.
type ToolSpec struct {
	Name  string
	Title string
	// Description says WHEN to call the tool, in a sentence or two. Keep it
	// terse: the Example teaches the parameters (see ToolParam.Example).
	Description string
	Params      []ToolParam
	Risk        HarnessToolRisk
	// Triage is the tool's routing sentence for the triage prompt, carried
	// only while the tool is registered (HarnessToolRegistry.TriageHints):
	// which asks route here, in the triage model's own vocabulary.
	Triage string
	// Source names where the tool came from, for load errors and listings
	// ("Atelier", a tool pack's path).
	Source string
	// Permission renders the approval card for one call — the one-line
	// summary and an optional detail (a delete's blast radius, the content a
	// save writes). A write/exec tool without it gets the title and nothing
	// more; a read tool never shows a card.
	Permission func(tools HarnessToolExecutionContext, call HarnessToolCall) (summary, detail string)
	// Validate adds checks beyond the schema's.
	Validate func(prefix string, call HarnessToolCall) []string
	// Execute runs the call and returns the evidence plus a one-line summary.
	Execute func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error)
	// Activity projects a result onto the telemetry record; nil uses
	// defaultToolActivity.
	Activity func(result HarnessToolResult) HarnessToolActivity
}

var (
	toolNamePattern      = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	toolParamNamePattern = regexp.MustCompile(`^[a-z][A-Za-z0-9]*$`)
)

// defineTool builds a HarnessToolDefinition from a declaration. Every rule a
// declaration can break fails HERE, as an error naming the tool — never as a
// planner-visible surprise later: a parameter reusing a builtin call-field
// name would be shadowed by the struct field and never reach call.Params, a
// required parameter without an Example leaves a format-schema planner
// nothing to learn the call from, and an Example that is not the declared
// type would teach the wrong shape.
func defineTool(spec ToolSpec) (HarnessToolDefinition, error) {
	name := strings.TrimSpace(spec.Name)
	var problems []string
	if !toolNamePattern.MatchString(name) || len(name) > 48 {
		problems = append(problems, "name must be snake_case (lowercase letters, digits, underscores) and at most 48 characters")
	}
	title := strings.TrimSpace(spec.Title)
	if title == "" {
		problems = append(problems, "title is required")
	}
	description := strings.TrimSpace(spec.Description)
	if description == "" {
		problems = append(problems, "description is required")
	}
	if spec.Execute == nil {
		problems = append(problems, "execute is required")
	}
	switch spec.Risk {
	case HarnessToolRiskRead, HarnessToolRiskWrite, HarnessToolRiskExec:
	default:
		problems = append(problems, "risk must be read, write, or exec")
	}
	known := harnessToolCallJSONFields()
	seen := map[string]bool{}
	for _, param := range spec.Params {
		if !toolParamNamePattern.MatchString(param.Name) || len(param.Name) > 40 {
			problems = append(problems, fmt.Sprintf("parameter %q must be lowerCamelCase and at most 40 characters", param.Name))
			continue
		}
		if param.Name == "name" || known[param.Name] {
			// "name" is the tool's own name on the call, and a builtin field
			// would take the value before the decoder could collect it.
			problems = append(problems, fmt.Sprintf("parameter %q reuses a built-in call field — pick another name", param.Name))
		}
		if seen[param.Name] {
			problems = append(problems, fmt.Sprintf("parameter %q is declared twice", param.Name))
		}
		seen[param.Name] = true
		problems = append(problems, checkToolParamDeclaration(param)...)
	}
	if len(problems) > 0 {
		return HarnessToolDefinition{}, fmt.Errorf("tool %q: %s", name, strings.Join(problems, "; "))
	}
	definition := HarnessToolDefinition{
		Name:        name,
		Title:       title,
		Description: description,
		Example:     toolCatalogExample(name, spec.Params),
		Risk:        spec.Risk,
		ParamSchema: toolParamSchema(spec.Params),
		OpenParams:  spec.Params,
		Triage:      strings.TrimSpace(spec.Triage),
		Source:      strings.TrimSpace(spec.Source),
		Validate:    toolSchemaValidate(name, spec.Params, spec.Validate),
		Execute:     spec.Execute,
		Activity:    defaultToolActivity,
		Permission: func(call HarnessToolCall) ToolPermissionRequestEvent {
			return ToolPermissionRequestEvent{Title: title, Summary: title}
		},
		PermissionDetail: spec.Permission,
	}
	if spec.Activity != nil {
		definition.Activity = spec.Activity
	}
	return definition, nil
}

// checkToolParamDeclaration validates one parameter's shape and example.
func checkToolParamDeclaration(param ToolParam) []string {
	var problems []string
	if strings.TrimSpace(param.Description) == "" {
		problems = append(problems, fmt.Sprintf("parameter %q needs a description", param.Name))
	}
	scalar := param.Type
	if param.Type == ToolParamObjectList {
		scalar = ""
		if len(param.Fields) == 0 {
			problems = append(problems, fmt.Sprintf("parameter %q is an objectList and must declare its item fields", param.Name))
		}
		fieldNames := map[string]bool{}
		for _, field := range param.Fields {
			if !toolParamNamePattern.MatchString(field.Name) {
				problems = append(problems, fmt.Sprintf("parameter %q field %q must be lowerCamelCase", param.Name, field.Name))
			}
			if fieldNames[field.Name] {
				problems = append(problems, fmt.Sprintf("parameter %q declares field %q twice", param.Name, field.Name))
			}
			fieldNames[field.Name] = true
			switch field.Type {
			case ToolParamString, ToolParamInteger, ToolParamNumber, ToolParamBoolean:
			default:
				problems = append(problems, fmt.Sprintf("parameter %q field %q must be a scalar type (string, integer, number, boolean)", param.Name, field.Name))
			}
			if len(field.Enum) > 0 && field.Type != ToolParamString {
				problems = append(problems, fmt.Sprintf("parameter %q field %q has an enum but is not a string", param.Name, field.Name))
			}
		}
	}
	if len(param.Fields) > 0 && param.Type != ToolParamObjectList {
		problems = append(problems, fmt.Sprintf("parameter %q declares fields but is not an objectList", param.Name))
	}
	switch scalar {
	case "":
	case ToolParamString, ToolParamInteger, ToolParamNumber, ToolParamBoolean, ToolParamStringList:
	default:
		problems = append(problems, fmt.Sprintf("parameter %q has unknown type %q", param.Name, param.Type))
	}
	if len(param.Enum) > 0 && param.Type != ToolParamString {
		problems = append(problems, fmt.Sprintf("parameter %q has an enum but is not a string", param.Name))
	}
	if param.Required && param.Example == "" {
		problems = append(problems, fmt.Sprintf("parameter %q is required and needs an Example — the catalog example is how a format-schema planner learns the call", param.Name))
	}
	if param.Example != "" {
		encoded, problem := toolParamExampleJSON(param, param.Example)
		if problem != "" {
			problems = append(problems, fmt.Sprintf("parameter %q example is not a valid %s: %s", param.Name, param.Type, problem))
		} else if _, problem := parseToolParamExample(param, encoded); problem != "" {
			problems = append(problems, fmt.Sprintf("parameter %q example is not a valid %s: %s", param.Name, param.Type, problem))
		}
	}
	return problems
}

// toolParamExampleJSON renders an Example as the JSON text the catalog and the
// declaration check use. A string parameter's example is written bare (Films)
// and quoted here; every other type's example is already JSON
// (3, true, ["Horror","Comedy"]). Returns the text, or why it is unusable.
func toolParamExampleJSON(param ToolParam, example string) (string, string) {
	example = strings.TrimSpace(example)
	if param.Type == ToolParamString && !strings.HasPrefix(example, `"`) {
		var quoted bytes.Buffer
		encoder := json.NewEncoder(&quoted)
		// No HTML escaping: an example a planner reads should not say \u003c
		// for <.
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(example); err != nil {
			return "", "not quotable"
		}
		return strings.TrimRight(quoted.String(), "\n"), ""
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(example)); err != nil {
		return "", "not JSON"
	}
	return compact.String(), ""
}

// parseToolParamExample checks that an Example's JSON text has the parameter's
// declared shape, returning the decoded value.
func parseToolParamExample(param ToolParam, example string) (any, string) {
	var value any
	if err := json.Unmarshal([]byte(example), &value); err != nil {
		return nil, "not JSON"
	}
	if problem := checkToolParamValue(param.Name, param, value); problem != "" {
		return nil, problem
	}
	return value, ""
}

// toolParamSchema is the JSON Schema native-mode planners see for the tool's
// arguments (ollamaToolSpecs hands each definition's ParamSchema over).
func toolParamSchema(params []ToolParam) map[string]any {
	properties := make(map[string]any, len(params))
	required := []string{}
	for _, param := range params {
		properties[param.Name] = toolParamJSONSchema(param)
		if param.Required {
			required = append(required, param.Name)
		}
	}
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           properties,
		"required":             required,
	}
}

func toolParamJSONSchema(param ToolParam) map[string]any {
	switch param.Type {
	case ToolParamObjectList:
		return map[string]any{
			"type":        "array",
			"description": param.Description,
			"items":       toolParamItemSchema(param),
		}
	case ToolParamStringList:
		return map[string]any{
			"type":        "array",
			"description": param.Description,
			"items":       map[string]any{"type": "string"},
		}
	}
	schema := map[string]any{"type": string(param.Type), "description": param.Description}
	if len(param.Enum) > 0 {
		schema["enum"] = append([]string{}, param.Enum...)
	}
	return schema
}

// toolParamItemSchema is an objectList item's object schema — the same closed
// shape toolParamGrammarSchema gives the plan grammar, with descriptions.
func toolParamItemSchema(param ToolParam) map[string]any {
	properties := make(map[string]any, len(param.Fields))
	required := []string{}
	for _, field := range param.Fields {
		properties[field.Name] = toolParamFieldSchema(field)
		if field.Required {
			required = append(required, field.Name)
		}
	}
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           properties,
		"required":             required,
	}
}

func toolParamFieldSchema(field ToolParamField) map[string]any {
	schema := map[string]any{"type": string(field.Type)}
	if len(field.Enum) > 0 {
		schema["enum"] = append([]string{}, field.Enum...)
	}
	return schema
}

// toolParamGrammarSchema is the parameter's slot in the format plan grammar
// (harnessToolPlanSchema): the JSON shape with none of the documentation.
// One name has ONE slot shared by every tool that declares it, which is why
// the registry refuses two tools whose same-named parameters differ.
func toolParamGrammarSchema(param ToolParam) map[string]any {
	switch param.Type {
	case ToolParamObjectList:
		properties := make(map[string]any, len(param.Fields))
		for _, field := range param.Fields {
			properties[field.Name] = toolParamFieldSchema(field)
		}
		return map[string]any{
			"type":  "array",
			"items": map[string]any{"type": "object", "additionalProperties": false, "properties": properties},
		}
	case ToolParamStringList:
		return map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
	case ToolParamString:
		if len(param.Enum) > 0 {
			return map[string]any{"type": "string", "enum": append([]string{}, param.Enum...)}
		}
	}
	return map[string]any{"type": string(param.Type)}
}

// toolCatalogExample renders the catalog Example: the tool name, then every
// parameter that has an Example, in declaration order.
func toolCatalogExample(tool string, params []ToolParam) string {
	var buffer bytes.Buffer
	buffer.WriteString(`{"name":`)
	encodedName, _ := json.Marshal(tool)
	buffer.Write(encodedName)
	for _, param := range params {
		if param.Example == "" {
			continue
		}
		encodedKey, _ := json.Marshal(param.Name)
		buffer.WriteByte(',')
		buffer.Write(encodedKey)
		buffer.WriteByte(':')
		example, _ := toolParamExampleJSON(param, param.Example)
		buffer.WriteString(example)
	}
	buffer.WriteByte('}')
	return buffer.String()
}

// toolSchemaValidate is the validation every defined tool gets from its
// parameter table: required, type, enum, and — the correction a guessing
// planner needs most — a key the tool does not declare. Format-mode plans
// cannot carry an undeclared key (the grammar closes the object), but native
// arguments and the kwargs dialect can. extra, when set, runs after.
func toolSchemaValidate(tool string, params []ToolParam, extra func(prefix string, call HarnessToolCall) []string) func(prefix string, call HarnessToolCall) []string {
	declared := map[string]bool{}
	names := make([]string, 0, len(params))
	for _, param := range params {
		declared[param.Name] = true
		names = append(names, param.Name)
	}
	return func(prefix string, call HarnessToolCall) []string {
		var problems []string
		for _, param := range params {
			value, present := call.Param(param.Name)
			if !present || isEmptyToolParamValue(value) {
				if param.Required {
					problems = append(problems, fmt.Sprintf("%s.%s is required for %s", prefix, param.Name, tool))
				}
				continue
			}
			if problem := checkToolParamValue(param.Name, param, value); problem != "" {
				problems = append(problems, prefix+"."+problem+" for "+tool)
			}
		}
		keys := make([]string, 0, len(call.Params))
		for key := range call.Params {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			if !declared[key] {
				if len(names) == 0 {
					problems = append(problems, fmt.Sprintf("%s.%s is not a parameter of %s (it takes no parameters)", prefix, key, tool))
				} else {
					problems = append(problems, fmt.Sprintf("%s.%s is not a parameter of %s (its parameters are: %s)", prefix, key, tool, strings.Join(names, ", ")))
				}
			}
		}
		if extra != nil {
			problems = append(problems, extra(prefix, call)...)
		}
		return problems
	}
}

// checkToolParamValue reports the first way value fails the parameter's
// shape, as "<path> must be …" with the path relative to the call
// ("libraryName", "paramSpecs[0]", "paramSpecs[0].type"), or "" when it
// conforms.
func checkToolParamValue(path string, param ToolParam, value any) string {
	switch param.Type {
	case ToolParamString:
		text, ok := value.(string)
		if !ok {
			return path + " must be a string"
		}
		if len(param.Enum) > 0 && !toolEnumLists(param.Enum, text) {
			return fmt.Sprintf("%s must be one of %s", path, strings.Join(param.Enum, ", "))
		}
	case ToolParamInteger:
		if _, ok := toolParamInt(value); !ok {
			return path + " must be an integer"
		}
	case ToolParamNumber:
		if _, ok := value.(float64); !ok {
			return path + " must be a number"
		}
	case ToolParamBoolean:
		if _, ok := value.(bool); !ok {
			return path + " must be a boolean"
		}
	case ToolParamStringList:
		items, ok := value.([]any)
		if !ok {
			return path + " must be a list of strings"
		}
		for index, item := range items {
			if _, ok := item.(string); !ok {
				return fmt.Sprintf("%s[%d] must be a string", path, index)
			}
		}
	case ToolParamObjectList:
		items, ok := value.([]any)
		if !ok {
			return path + " must be a list of objects"
		}
		for index, item := range items {
			object, ok := item.(map[string]any)
			if !ok {
				return fmt.Sprintf("%s[%d] must be an object", path, index)
			}
			for _, field := range param.Fields {
				fieldValue, present := object[field.Name]
				if !present || isEmptyToolParamValue(fieldValue) {
					if field.Required {
						return fmt.Sprintf("%s[%d].%s is required", path, index, field.Name)
					}
					continue
				}
				if problem := checkToolParamValue(fmt.Sprintf("%s[%d].%s", path, index, field.Name), ToolParam{Type: field.Type, Enum: field.Enum}, fieldValue); problem != "" {
					return problem
				}
			}
			keys := make([]string, 0, len(object))
			for key := range object {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			known := map[string]bool{}
			for _, field := range param.Fields {
				known[field.Name] = true
			}
			for _, key := range keys {
				if !known[key] {
					return fmt.Sprintf("%s[%d].%s is not a declared field", path, index, key)
				}
			}
		}
	}
	return ""
}

func toolParamInt(value any) (int, bool) {
	switch typed := value.(type) {
	case float64:
		if typed == float64(int(typed)) {
			return int(typed), true
		}
	case int:
		return typed, true
	}
	return 0, false
}

func isEmptyToolParamValue(value any) bool {
	switch typed := value.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(typed) == ""
	case []any:
		return len(typed) == 0
	}
	return false
}

func toolEnumLists(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

// defaultToolActivity is a defined tool's telemetry projection: the shared
// base, plus the command fields for the tools that run a process (the
// run_command mapping — a tool pack's script shows its argv, exit code, and
// output previews the same way).
func defaultToolActivity(result HarnessToolResult) HarnessToolActivity {
	activity := defaultHarnessToolActivity(result)
	if typed, ok := result.Result.(ToolCommandResult); ok {
		activity.Command = typed.Command
		activity.Path = typed.Cwd
		activity.ExitCode = typed.ExitCode
		activity.StdoutPreview = previewToolContent(typed.Stdout)
		activity.StderrPreview = previewToolContent(typed.Stderr)
		activity.DurationMS = typed.DurationMS
	}
	return activity
}

// harnessToolCallJSONFields is the set of JSON keys HarnessToolCall's own
// fields answer to (lower-cased, because encoding/json matches keys
// case-insensitively). Every other key on a call is an open parameter.
var harnessToolCallJSONFields = sync.OnceValue(func() map[string]bool {
	known := map[string]bool{}
	typ := reflect.TypeOf(HarnessToolCall{})
	for i := 0; i < typ.NumField(); i++ {
		name := strings.Split(typ.Field(i).Tag.Get("json"), ",")[0]
		if name != "" && name != "-" {
			known[strings.ToLower(name)] = true
		}
	}
	return known
})

// UnmarshalJSON decodes a call's builtin fields onto the struct and collects
// every other key into Params — so the native tool-calling path, the format
// plan path, and a strict-mode plan all hand a defined tool the same shape.
// A null for an undeclared key is an unset optional, not a parameter.
func (call *HarnessToolCall) UnmarshalJSON(data []byte) error {
	type declared HarnessToolCall
	var fields declared
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	*call = HarnessToolCall(fields)
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		return err
	}
	known := harnessToolCallJSONFields()
	for key, raw := range keys {
		if known[strings.ToLower(key)] || string(raw) == "null" {
			continue
		}
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return err
		}
		call.SetParam(key, value)
	}
	return nil
}

// MarshalJSON flattens the open parameters back onto the call object, so a
// persisted call reads exactly as the planner wrote it (the builtin fields
// keep their tags; a Params key can never collide with one, defineTool
// refuses the declaration).
func (call HarnessToolCall) MarshalJSON() ([]byte, error) {
	type declared HarnessToolCall
	base, err := json.Marshal(declared(call))
	if err != nil || len(call.Params) == 0 {
		return base, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(base, &fields); err != nil {
		return nil, err
	}
	for key, value := range call.Params {
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		fields[key] = raw
	}
	return json.Marshal(fields)
}

// Param returns an open parameter's value — one that rode the call under its
// own key rather than a builtin call field — and whether the planner sent it.
func (call HarnessToolCall) Param(name string) (any, bool) {
	value, ok := call.Params[name]
	return value, ok
}

// StringParam reads a string parameter; "" when absent or not a string.
func (call HarnessToolCall) StringParam(name string) string {
	if text, ok := call.Params[name].(string); ok {
		return text
	}
	return ""
}

// IntParam reads an integer parameter; 0 when absent or not integral.
func (call HarnessToolCall) IntParam(name string) int {
	if value, ok := toolParamInt(call.Params[name]); ok {
		return value
	}
	return 0
}

// NumberParam reads a number parameter; 0 when absent or not numeric.
func (call HarnessToolCall) NumberParam(name string) float64 {
	if value, ok := call.Params[name].(float64); ok {
		return value
	}
	return 0
}

// BoolParam reads a boolean parameter; false when absent or not a boolean.
func (call HarnessToolCall) BoolParam(name string) bool {
	if value, ok := call.Params[name].(bool); ok {
		return value
	}
	return false
}

// StringListParam reads a string-list parameter; nil when absent or not a
// list. Validation has already rejected a list carrying a non-string.
func (call HarnessToolCall) StringListParam(name string) []string {
	items, ok := call.Params[name].([]any)
	if !ok {
		return nil
	}
	values := make([]string, 0, len(items))
	for _, item := range items {
		if text, ok := item.(string); ok {
			values = append(values, text)
		}
	}
	return values
}

// ObjectListParam reads an object-list parameter; nil when absent or not a
// list. Validation has already rejected a list carrying a non-object.
func (call HarnessToolCall) ObjectListParam(name string) []map[string]any {
	items, ok := call.Params[name].([]any)
	if !ok {
		return nil
	}
	objects := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if object, ok := item.(map[string]any); ok {
			objects = append(objects, object)
		}
	}
	return objects
}

// SetParam stores an open parameter.
func (call *HarnessToolCall) SetParam(name string, value any) {
	if call.Params == nil {
		call.Params = map[string]any{}
	}
	call.Params[name] = value
}

// setUnrecognizedParam stores a key none of the builtin call fields answer
// to. The kwargs dialects hand values over as text, so the JSON scalars are
// typed here and a defined tool's validation sees what a JSON plan would
// have given it.
func setUnrecognizedParam(call *HarnessToolCall, key, raw string) {
	switch strings.TrimSpace(raw) {
	case "true":
		call.SetParam(key, true)
		return
	case "false":
		call.SetParam(key, false)
		return
	}
	// Only a plainly numeric token becomes a number: ParseFloat alone would
	// also accept "nan" and "inf", which are words a string parameter can
	// legitimately carry.
	if toolNumberPattern.MatchString(strings.TrimSpace(raw)) {
		if number, err := strconv.ParseFloat(strings.TrimSpace(raw), 64); err == nil {
			call.SetParam(key, number)
			return
		}
	}
	call.SetParam(key, raw)
}

var toolNumberPattern = regexp.MustCompile(`^-?\d+(\.\d+)?([eE][-+]?\d+)?$`)
