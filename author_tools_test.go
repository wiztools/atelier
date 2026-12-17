package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// authorTestContext builds an execution context over a temp HOME and a temp
// workspace — the two places a save writes — with the turn's registered tool
// names set the way the gateway sets them from its registry.
func authorTestContext(t *testing.T) (HarnessToolExecutionContext, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	config := defaultAppConfig()
	workspace := filepath.Join(home, "Documents")
	config.Tools.Filesystem.Root = workspace
	tools := newHarnessToolExecutionContext(config)
	tools.ToolNames = map[string]bool{}
	for _, name := range appToolRegistry(t).Names() {
		tools.ToolNames[name] = true
	}
	return tools, workspace
}

func userHome(t *testing.T) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir returned error: %v", err)
	}
	return home
}

const saveSkillCall = `{"name":"save_skill","skillName":"release-notes","description":"Writes release notes from a changelog.","body":"## Steps\n\n1. Group by area.","scope":"global"}`

func savedDoc(t *testing.T, result HarnessToolResult) ToolSavedDoc {
	t.Helper()
	doc, ok := result.Result.(ToolSavedDoc)
	if !ok {
		t.Fatalf("result = %#v, want a ToolSavedDoc", result.Result)
	}
	return doc
}

func TestSaveSkillTool(t *testing.T) {
	skillContent := "---\nname: release-notes\ndescription: Writes release notes from a changelog.\n---\n\n## Steps\n\n1. Group by area.\n"

	t.Run("a global save writes the file the skill index reads", func(t *testing.T) {
		tools, workspace := authorTestContext(t)
		result, card := runAppTool(t, tools, saveSkillCall)
		if result.Status != "completed" {
			t.Fatalf("result = %+v", result)
		}
		target := filepath.Join(userHome(t), ".atelier", "skills", "release-notes", "SKILL.md")
		data, err := os.ReadFile(target)
		if err != nil {
			t.Fatalf("the skill was not written: %v", err)
		}
		if string(data) != skillContent {
			t.Errorf("SKILL.md = %q, want the frontmatter and the body", data)
		}
		doc := savedDoc(t, result)
		want := ToolSavedDoc{Kind: "skill", Name: "release-notes", Path: target, Scope: "global", Bytes: len(skillContent)}
		if !reflect.DeepEqual(doc, want) {
			t.Errorf("evidence = %+v, want %+v", doc, want)
		}
		if !strings.Contains(result.Summary, `saved skill "release-notes"`) || !strings.Contains(result.Summary, "next turn") {
			t.Errorf("summary = %q, want it to say the skill is selectable from the next turn", result.Summary)
		}
		if card.Title != "Save skill" || card.Summary != `Save skill "release-notes"` || !strings.Contains(card.ContentPreview, "name: release-notes") {
			t.Errorf("approval card = %+v, want the skill named with its content", card)
		}
		// What the selector will read next turn.
		index, err := loadSkillIndex(skillRootsFor(workspace))
		if err != nil {
			t.Fatalf("loadSkillIndex returned error: %v", err)
		}
		entry, found := findSkillByName(index, "release-notes")
		if !found || entry.Description != "Writes release notes from a changelog." || entry.Path != target {
			t.Errorf("skill index = %+v, want the saved skill", index)
		}
		if entries, _ := os.ReadDir(filepath.Dir(target)); len(entries) != 1 || entries[0].Name() != "SKILL.md" {
			t.Errorf("the skill directory holds leftovers: %v", entries)
		}
	})

	t.Run("a workspace save writes beside the conversation", func(t *testing.T) {
		tools, workspace := authorTestContext(t)
		result, _ := runAppTool(t, tools, strings.Replace(saveSkillCall, `"scope":"global"`, `"scope":"workspace"`, 1))
		if result.Status != "completed" {
			t.Fatalf("result = %+v", result)
		}
		target := filepath.Join(workspace, ".agents", "skills", "release-notes", "SKILL.md")
		if doc := savedDoc(t, result); doc.Path != target || doc.Scope != "workspace" {
			t.Errorf("evidence = %+v, want the workspace path", doc)
		}
		if _, err := os.Stat(target); err != nil {
			t.Errorf("the skill was not written: %v", err)
		}
	})

	t.Run("a name is folded onto the directory-safe form", func(t *testing.T) {
		tools, _ := authorTestContext(t)
		result, _ := runAppTool(t, tools, strings.Replace(saveSkillCall, `"skillName":"release-notes"`, `"skillName":"  Release Notes_v2 "`, 1))
		if result.Status != "completed" {
			t.Fatalf("result = %+v", result)
		}
		doc := savedDoc(t, result)
		if doc.Name != "release-notes-v2" || !strings.HasSuffix(doc.Path, "/.atelier/skills/release-notes-v2/SKILL.md") {
			t.Errorf("evidence = %+v, want the folded name", doc)
		}
	})

	t.Run("an existing skill needs overwrite, and overwrite replaces it", func(t *testing.T) {
		tools, _ := authorTestContext(t)
		if result, _ := runAppTool(t, tools, saveSkillCall); result.Status != "completed" {
			t.Fatalf("first save = %+v", result)
		}
		again, _ := runAppTool(t, tools, strings.Replace(saveSkillCall, "1. Group by area.", "1. Group by area, then by kind.", 1))
		if again.Status == "completed" || !strings.Contains(again.Error, "pass overwrite:true to replace it") {
			t.Fatalf("second save = %+v, want it refused without overwrite", again)
		}
		replaced, _ := runAppTool(t, tools, strings.Replace(saveSkillCall, `"scope":"global"`, `"scope":"global","overwrite":true`, 1))
		if replaced.Status != "completed" || !savedDoc(t, replaced).Replaced {
			t.Fatalf("overwriting save = %+v, want the file replaced", replaced)
		}
		data, _ := os.ReadFile(filepath.Join(userHome(t), ".atelier", "skills", "release-notes", "SKILL.md"))
		if string(data) != skillContent {
			t.Errorf("after three saves SKILL.md = %q, want the overwritten content", data)
		}
	})

	t.Run("a same-named skill in another root is refused, naming its file", func(t *testing.T) {
		tools, _ := authorTestContext(t)
		// ~/.agents/skills is a global root the index reads after
		// ~/.atelier/skills: a skill there would be shadowed by this save.
		other := filepath.Join(userHome(t), ".agents", "skills", "release-notes", "SKILL.md")
		if err := os.MkdirAll(filepath.Dir(other), 0755); err != nil {
			t.Fatalf("MkdirAll returned error: %v", err)
		}
		if err := os.WriteFile(other, []byte("---\nname: release-notes\ndescription: The earlier one.\n---\n"), 0644); err != nil {
			t.Fatalf("WriteFile returned error: %v", err)
		}
		result, _ := runAppTool(t, tools, saveSkillCall)
		if result.Status == "completed" || !strings.Contains(result.Error, "already exists at "+other) {
			t.Fatalf("result = %+v, want the save refused naming the other file", result)
		}
		if _, err := os.Stat(filepath.Join(userHome(t), ".atelier", "skills", "release-notes", "SKILL.md")); !os.IsNotExist(err) {
			t.Errorf("a refused save still wrote a file (%v)", err)
		}
	})

	t.Run("a workspace save without a workspace is refused", func(t *testing.T) {
		tools, _ := authorTestContext(t)
		tools.Config.Tools.Filesystem.Root = ""
		result, _ := runAppTool(t, tools, strings.Replace(saveSkillCall, `"scope":"global"`, `"scope":"workspace"`, 1))
		if result.Status == "completed" || !strings.Contains(result.Error, "this conversation has none") {
			t.Fatalf("result = %+v, want the save refused", result)
		}
	})
}

// What the planner can fix comes back as a plan-validation correction rather
// than a failed call.
func TestAuthorToolValidationCorrections(t *testing.T) {
	registry := appToolRegistry(t)
	cases := []struct {
		name   string
		call   string
		want   string
		absent string
	}{
		{name: "a skill name with nothing left after folding", call: `{"name":"save_skill","skillName":"!!!","description":"d","body":"b"}`, want: "skillName must be lowercase words joined by hyphens"},
		{name: "a skill name past the length limit", call: `{"name":"save_skill","skillName":"` + strings.Repeat("a", 65) + `","description":"d","body":"b"}`, want: "skillName must be lowercase words joined by hyphens"},
		{name: "an over-long skill description", call: `{"name":"save_skill","skillName":"x","description":"` + strings.Repeat("d", skillDescriptionMax+1) + `","body":"b"}`, want: "description is over 500 characters"},
		{name: "a skill body past the reader's limit", call: `{"name":"save_skill","skillName":"x","description":"d","body":"` + strings.Repeat("b", skillBodyReadLimit+10) + `"}`, want: "would make a SKILL.md of"},
		{name: "a tool name that is not snake_case", call: `{"name":"save_tool","toolName":"word.count","title":"T","description":"d","runCommand":"./x.sh"}`, want: "toolName must be snake_case"},
		{name: "a parameter row without a name", call: `{"name":"save_tool","toolName":"x","title":"T","description":"d","paramSpecs":[{"type":"string"}],"runCommand":"./x.sh"}`, want: "paramSpecs[0] has no name"},
		{name: "a parameter type outside the closed set", call: `{"name":"save_tool","toolName":"x","title":"T","description":"d","paramSpecs":[{"name":"p","type":"str"}],"runCommand":"./x.sh"}`, want: "paramSpecs[0].type must be one of"},
		{name: "a folded tool name passes", call: `{"name":"save_tool","toolName":"Word-Count","title":"T","description":"d","runCommand":"./x.sh"}`, absent: "toolName must be snake_case"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var call HarnessToolCall
			if err := json.Unmarshal([]byte(tc.call), &call); err != nil {
				t.Fatalf("call is not JSON: %v", err)
			}
			definition, ok := registry.Get(call.Name)
			if !ok {
				t.Fatalf("%q is not registered", call.Name)
			}
			problems := definition.Validate("toolCalls[0]", call)
			joined := strings.Join(problems, "\n")
			if tc.want != "" && !strings.Contains(joined, tc.want) {
				t.Errorf("problems = %q, want one saying %q", problems, tc.want)
			}
			if tc.absent != "" && strings.Contains(joined, tc.absent) {
				t.Errorf("problems = %q, want none saying %q", problems, tc.absent)
			}
			if !strings.HasPrefix(joined, "toolCalls[0]") && joined != "" {
				t.Errorf("problems = %q, want each prefixed with the call's path", problems)
			}
		})
	}
}

const saveToolCall = `{"name":"save_tool","toolName":"wordcount","title":"Count words","description":"Counts the words in a text.","paramSpecs":[{"name":"text","type":"string","required":true,"description":"The text to count.","example":"one two"}],"runCommand":"./count.sh","runArgs":["{text}"],"scope":"workspace"}`

// withPackRoots restores the real tool-pack roots for one test, so a saved
// pack is registered the way the next turn would register it.
// authorToolDir creates the workspace's tool-pack directory and returns it.
func authorToolDir(t *testing.T, workspace string) string {
	t.Helper()
	dir := filepath.Join(workspace, ".atelier", "tools")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatalf("MkdirAll returned error: %v", err)
	}
	return dir
}

func withPackRoots(t *testing.T) {
	t.Helper()
	original := toolPackRoots
	toolPackRoots = toolPackRootsFor
	t.Cleanup(func() { toolPackRoots = original })
}

func TestSaveToolTool(t *testing.T) {
	t.Run("the pack is written, registers, and runs", func(t *testing.T) {
		tools, workspace := authorTestContext(t)
		withPackRoots(t)
		script := writePackScript(t, authorToolDir(t, workspace), "count.sh", echoArgsScript)
		result, card := runAppTool(t, tools, saveToolCall)
		if result.Status != "completed" {
			t.Fatalf("result = %+v", result)
		}
		target := filepath.Join(workspace, ".atelier", "tools", "wordcount.json")
		data, err := os.ReadFile(target)
		if err != nil {
			t.Fatalf("the pack was not written: %v", err)
		}
		var spec toolPackSpec
		if err := json.Unmarshal(data, &spec); err != nil {
			t.Fatalf("the pack is not JSON: %v", err)
		}
		want := toolPackSpec{
			Name: "wordcount", Title: "Count words", Description: "Counts the words in a text.",
			Params: []toolPackParam{{Name: "text", Type: "string", Description: "The text to count.", Required: true, Example: "one two"}},
			Run:    toolPackRun{Command: "./count.sh", Args: []string{"{text}"}},
		}
		if !reflect.DeepEqual(spec, want) {
			t.Errorf("pack = %+v, want %+v", spec, want)
		}
		if !strings.Contains(string(data), "\n  \"name\": \"wordcount\"") || !strings.HasSuffix(string(data), "}\n") {
			t.Errorf("the pack is not indented for hand editing:\n%s", data)
		}
		doc := savedDoc(t, result)
		if doc.Kind != "tool" || doc.Path != target || doc.Scope != "workspace" || doc.Replaced || !reflect.DeepEqual(doc.Params, []string{"text"}) {
			t.Errorf("evidence = %+v", doc)
		}
		if !strings.Contains(result.Summary, `saved tool "wordcount"`) || !strings.Contains(result.Summary, "asks for approval") {
			t.Errorf("summary = %q", result.Summary)
		}
		if card.Title != "Save tool" || card.Summary != `Save tool "wordcount"` || !strings.Contains(card.ContentPreview, `"command": "./count.sh"`) {
			t.Errorf("approval card = %+v, want the pack's JSON on it", card)
		}
		// No staging leftovers beside the pack.
		if entries, _ := os.ReadDir(filepath.Dir(target)); len(entries) != 2 {
			t.Errorf("the pack directory holds leftovers: %v", entries)
		}

		// The next turn's registry loads it, and it runs.
		scans, problems := scanToolPacks(tools.Config, reservedToolNames(context.Background(), tools.Config, nil))
		if len(problems) != 0 {
			t.Fatalf("scan problems = %q", problems)
		}
		var pack loadedToolPack
		for _, scan := range scans {
			if scan.err == nil && scan.pack.Spec.Name == "wordcount" {
				pack = scan.pack
			}
		}
		if pack.Path == "" || pack.Scope != toolPackScopeWorkspace || pack.Command != script {
			t.Fatalf("the saved pack did not register: %+v", pack)
		}
		var call HarnessToolCall
		_ = json.Unmarshal([]byte(`{"name":"wordcount","text":"one two three"}`), &call)
		output, _, err := runToolPackCommand(context.Background(), tools, pack, call)
		if err != nil {
			t.Fatalf("runToolPackCommand returned error: %v", err)
		}
		if got := output.(ToolCommandResult).Stdout; got != "arg:one two three\n" {
			t.Errorf("stdout = %q, want the parameter as the script's argument", got)
		}
	})

	t.Run("a global save writes the global root", func(t *testing.T) {
		tools, _ := authorTestContext(t)
		// A relative command resolves beside the pack file, so a global
		// pack's script lives in the global root.
		globalDir := filepath.Join(userHome(t), ".atelier", "tools")
		if err := os.MkdirAll(globalDir, 0755); err != nil {
			t.Fatalf("MkdirAll returned error: %v", err)
		}
		writePackScript(t, globalDir, "count.sh", echoArgsScript)
		result, _ := runAppTool(t, tools, strings.Replace(saveToolCall, `"scope":"workspace"`, `"scope":"global"`, 1))
		if result.Status != "completed" {
			t.Fatalf("result = %+v", result)
		}
		if doc := savedDoc(t, result); doc.Scope != "global" || doc.Path != filepath.Join(userHome(t), ".atelier", "tools", "wordcount.json") {
			t.Errorf("evidence = %+v, want the global path", doc)
		}
	})

	t.Run("a compiled tool's name is refused", func(t *testing.T) {
		tools, _ := authorTestContext(t)
		result, _ := runAppTool(t, tools, strings.Replace(saveToolCall, `"toolName":"wordcount"`, `"toolName":"list_libraries"`, 1))
		if result.Status == "completed" || !strings.Contains(result.Error, `"list_libraries" is already a tool`) {
			t.Fatalf("result = %+v, want the name refused", result)
		}
	})

	t.Run("a same-named pack in the other root is refused, naming its file", func(t *testing.T) {
		tools, workspace := authorTestContext(t)
		other := filepath.Join(userHome(t), ".atelier", "tools", "wordcount.json")
		if err := os.MkdirAll(filepath.Dir(other), 0755); err != nil {
			t.Fatalf("MkdirAll returned error: %v", err)
		}
		if err := os.WriteFile(other, []byte(`{"name":"wordcount","title":"Earlier","description":"d","run":{"runCommand":"ls"}}`), 0644); err != nil {
			t.Fatalf("WriteFile returned error: %v", err)
		}
		result, _ := runAppTool(t, tools, saveToolCall)
		if result.Status == "completed" || !strings.Contains(result.Error, "already saved at "+other) {
			t.Fatalf("result = %+v, want the save refused naming the other file", result)
		}
		if _, err := os.Stat(filepath.Join(workspace, ".atelier", "tools", "wordcount.json")); !os.IsNotExist(err) {
			t.Errorf("a refused save still wrote a file (%v)", err)
		}
	})

	t.Run("an existing file needs overwrite, and overwrite replaces it", func(t *testing.T) {
		tools, workspace := authorTestContext(t)
		writePackScript(t, authorToolDir(t, workspace), "count.sh", echoArgsScript)
		if result, _ := runAppTool(t, tools, saveToolCall); result.Status != "completed" {
			t.Fatalf("first save = %+v", result)
		}
		changed := strings.Replace(saveToolCall, "Counts the words in a text.", "Counts words.", 1)
		again, _ := runAppTool(t, tools, changed)
		if again.Status == "completed" || !strings.Contains(again.Error, "pass overwrite:true to replace it") {
			t.Fatalf("second save = %+v, want it refused without overwrite", again)
		}
		replaced, _ := runAppTool(t, tools, strings.Replace(changed, `"scope":"workspace"`, `"scope":"workspace","overwrite":true`, 1))
		if replaced.Status != "completed" || !savedDoc(t, replaced).Replaced {
			t.Fatalf("overwriting save = %+v", replaced)
		}
		data, _ := os.ReadFile(filepath.Join(workspace, ".atelier", "tools", "wordcount.json"))
		if !strings.Contains(string(data), "Counts words.") {
			t.Errorf("the pack was not replaced:\n%s", data)
		}
	})

	t.Run("a required parameter without an example gets a type placeholder, and a missing type is string", func(t *testing.T) {
		tools, workspace := authorTestContext(t)
		writePackScript(t, authorToolDir(t, workspace), "count.sh", echoArgsScript)
		// The shape a real planner wrote for a tool ask: whole rows, no
		// examples, one row without a type.
		result, _ := runAppTool(t, tools, `{"name":"save_tool","toolName":"shout","title":"Shout text","description":"Repeats the given text in upper case.","paramSpecs":[{"name":"text","type":"string","required":true,"description":"The text to repeat."},{"name":"times","required":true,"description":"How many times."},{"name":"tags","type":"stringList","description":"Labels."},{"name":"loud","type":"boolean","required":true,"description":"Shout it."},{"name":"pitch","type":"number","required":true,"description":"The pitch."}],"runCommand":"./count.sh","scope":"workspace"}`)
		if result.Status != "completed" {
			t.Fatalf("result = %+v", result)
		}
		data, err := os.ReadFile(filepath.Join(workspace, ".atelier", "tools", "shout.json"))
		if err != nil {
			t.Fatalf("the pack was not written: %v", err)
		}
		var spec toolPackSpec
		if err := json.Unmarshal(data, &spec); err != nil {
			t.Fatalf("the pack is not JSON: %v", err)
		}
		want := map[string]string{}
		for _, param := range spec.Params {
			want[param.Name] = param.Type + " " + param.Example
		}
		expected := map[string]string{"text": "string example text", "times": "string example times", "tags": "stringList ", "loud": "boolean true", "pitch": "number 1"}
		if !reflect.DeepEqual(want, expected) {
			t.Errorf("saved parameters = %v, want %v", want, expected)
		}
	})

	// A file that would not load is refused with the loader's own reason and
	// nothing is left behind — the point of proving it before it lands.
	refusals := []struct {
		name   string
		call   string
		create func(t *testing.T, dir string)
		want   string
	}{
		{name: "a command missing beside the pack", call: strings.Replace(saveToolCall, "./count.sh", "./missing.sh", 1), want: "command \"./missing.sh\" was not found beside the pack file"},
		{name: "a parameter without a description", call: strings.Replace(saveToolCall, `,"description":"The text to count."`, "", 1), want: `parameter "text" needs a description`, create: func(t *testing.T, dir string) {
			writePackScript(t, dir, "count.sh", echoArgsScript)
		}},
		{name: "a placeholder naming no parameter", call: strings.Replace(saveToolCall, `["{text}"]`, `["{title}"]`, 1), want: "placeholder {title} names no declared parameter", create: func(t *testing.T, dir string) {
			writePackScript(t, dir, "count.sh", echoArgsScript)
		}},
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			tools, workspace := authorTestContext(t)
			dir := authorToolDir(t, workspace)
			if tc.create != nil {
				tc.create(t, dir)
			}
			result, _ := runAppTool(t, tools, tc.call)
			if result.Status == "completed" || !strings.Contains(result.Error, "the tool would not load: ") || !strings.Contains(result.Error, tc.want) {
				t.Fatalf("result = %+v, want a refusal carrying the loader's reason %q", result, tc.want)
			}
			if entries, _ := os.ReadDir(dir); len(entries) > 1 || (len(entries) == 1 && entries[0].Name() != "count.sh") {
				t.Errorf("the refused save left files behind: %v", entries)
			}
		})
	}
}

// A context built by hand carries no registered names; the save still refuses
// a compiled tool's name.
func TestSaveToolFallsBackToCompiledNames(t *testing.T) {
	tools, _ := authorTestContext(t)
	tools.ToolNames = nil
	result, _ := runAppTool(t, tools, strings.Replace(saveToolCall, `"toolName":"wordcount"`, `"toolName":"list_libraries"`, 1))
	if result.Status == "completed" || !strings.Contains(result.Error, `"list_libraries" is already a tool`) {
		t.Fatalf("result = %+v, want the name refused without the registry", result)
	}
}

// A denied card writes nothing.
func TestDeniedSaveWritesNothing(t *testing.T) {
	tools, _ := authorTestContext(t)
	registry := appToolRegistry(t)
	var call HarnessToolCall
	_ = json.Unmarshal([]byte(saveSkillCall), &call)
	gateway := ToolGateway{
		registry: registry,
		tools:    tools,
		permissionRequester: func(_ context.Context, event ToolPermissionRequestEvent) ToolPermissionDecision {
			return ToolPermissionDecision{Outcome: permissionOutcomeDenied}
		},
	}
	result := gateway.Execute(context.Background(), ToolExecutionRequest{Name: call.Name, Call: call, Source: "test"})
	if result.Status == "completed" {
		t.Fatalf("result = %+v, want the call refused", result)
	}
	if _, err := os.Stat(filepath.Join(userHome(t), ".atelier", "skills", "release-notes", "SKILL.md")); !os.IsNotExist(err) {
		t.Errorf("a denied save wrote a file (%v)", err)
	}
}

// End to end: a chat message saves a tool. The format-schema plan carries
// paramSpecs — a closed list of objects — through the grammar, the tool
// proves the pack beside its script and writes it, and the next registry
// loads it and runs it.
func TestHarnessSavesAToolFromChatTurn(t *testing.T) {
	config := telemetryTestConfig(t)
	workspace := config.Tools.Filesystem.Root
	script := writePackScript(t, authorToolDir(t, workspace), "count.sh", echoArgsScript)

	app := NewApp()
	var permissionEvents []ToolPermissionRequestEvent
	app.toolPermission = func(_ context.Context, event ToolPermissionRequestEvent) ToolPermissionDecision {
		permissionEvents = append(permissionEvents, event)
		return ToolPermissionDecision{Approved: true, Outcome: permissionOutcomeApproved}
	}
	nonStreamCalls := 0
	var planFormat map[string]any
	var finalMessages []ChatMessage
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/chat" {
			return notFoundResponse(), nil
		}
		var payload map[string]any
		data, _ := io.ReadAll(req.Body)
		_ = json.Unmarshal(data, &payload)
		if payload["stream"] == false {
			nonStreamCalls++
			switch nonStreamCalls {
			case 1:
				decision := `{"needsTools":true,"responseMode":"text","toolTask":"save_tool: save a wordcount tool that runs ./count.sh","reason":"The user asked for a tool."}`
				return jsonResponse(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(decision) + `},"done":true,"done_reason":"stop","prompt_eval_count":11,"eval_count":2}`), nil
			case 2:
				planFormat, _ = payload["format"].(map[string]any)
				plan := `{"brief":"Save the tool.","needsTools":true,"reason":"The user asked for a tool.","toolCalls":[{"name":"save_tool","toolName":"wordcount","title":"Count words","description":"Counts the words in a text.","paramSpecs":[{"name":"text","type":"string","required":true,"description":"The text to count.","example":"one two"}],"runCommand":"./count.sh","runArgs":["{text}"],"scope":"workspace"}]}`
				return jsonResponse(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(plan) + `},"done":true,"done_reason":"stop","prompt_eval_count":11,"eval_count":2}`), nil
			default:
				done := `{"brief":"Report the saved tool.","needsTools":false,"reason":"Saved.","toolCalls":[]}`
				return jsonResponse(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(done) + `},"done":true,"done_reason":"stop","prompt_eval_count":11,"eval_count":2}`), nil
			}
		}
		rawMessages, _ := payload["messages"].([]any)
		for _, raw := range rawMessages {
			message, _ := raw.(map[string]any)
			content, _ := message["content"].(string)
			finalMessages = append(finalMessages, ChatMessage{Role: fmt.Sprint(message["role"]), Content: content})
		}
		body := `{"model":"chat-box-model","message":{"role":"assistant","content":"Done."},"done":false}` + "\n" +
			`{"model":"chat-box-model","done":true,"done_reason":"stop","prompt_eval_count":22,"eval_count":3}` + "\n"
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
	})

	app.runChatStream(context.Background(), "request-save-tool", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Save a wordcount tool that runs ./count.sh on the text."},
		},
	})

	// The pack exists.
	target := filepath.Join(workspace, ".atelier", "tools", "wordcount.json")
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("the pack was not written: %v", err)
	}
	var spec toolPackSpec
	if err := json.Unmarshal(data, &spec); err != nil || spec.Name != "wordcount" || spec.Run.Command != "./count.sh" || len(spec.Params) != 1 {
		t.Fatalf("pack = %s (%v), want the planned tool", data, err)
	}

	// The grammar carried the parameter rows as a closed list of objects.
	items, _ := planFormat["properties"].(map[string]any)["toolCalls"].(map[string]any)["items"].(map[string]any)
	planProperties, _ := items["properties"].(map[string]any)
	paramSpecs, _ := planProperties["paramSpecs"].(map[string]any)
	paramItems, _ := paramSpecs["items"].(map[string]any)
	if paramSpecs["type"] != "array" || paramItems["additionalProperties"] != false || paramItems["properties"] == nil {
		t.Errorf("the plan grammar does not declare paramSpecs as a closed object list: %v", paramSpecs)
	}
	for _, slot := range []string{"toolName", "title", "runCommand", "runArgs", "triage", "scope"} {
		if planProperties[slot] == nil {
			t.Errorf("the plan grammar does not free %s", slot)
		}
	}

	// One approval card, with the pack's JSON on it.
	if len(permissionEvents) != 1 || permissionEvents[0].ToolName != "save_tool" || permissionEvents[0].Title != "Save tool" ||
		permissionEvents[0].Summary != `Save tool "wordcount"` || !strings.Contains(permissionEvents[0].ContentPreview, `"command": "./count.sh"`) {
		t.Errorf("permission events = %+v", permissionEvents)
	}

	// The ledger records the rows as the planner wrote them.
	run := persistedHarnessRun(t, config, 1)
	steps, _ := run["steps"].([]any)
	activities, _ := harnessStepByKind(t, steps, "tool_call")["tools"].([]any)
	if len(activities) != 1 {
		t.Fatalf("tool_call activities = %v, want one", activities)
	}
	activity, _ := activities[0].(map[string]any)
	call, _ := json.Marshal(activity["call"])
	var persisted HarnessToolCall
	if err := json.Unmarshal(call, &persisted); err != nil || len(persisted.ObjectListParam("paramSpecs")) != 1 || persisted.ObjectListParam("paramSpecs")[0]["name"] != "text" {
		t.Errorf("persisted call = %s, want the parameter rows", call)
	}

	// The final model was told what happened.
	evidence := ""
	for _, message := range finalMessages {
		evidence += message.Content + "\n"
	}
	if !strings.Contains(evidence, `saved tool \"wordcount\"`) {
		t.Errorf("the final response request does not carry the tool's summary:\n%s", evidence)
	}

	// The next turn's registry loads the pack, and it runs.
	withPackRoots(t)
	registry := defaultHarnessToolRegistry(context.Background(), config, nil)
	if len(registry.LoadErrors) != 0 {
		t.Fatalf("registry load errors = %q", registry.LoadErrors)
	}
	definition, ok := registry.Get("wordcount")
	if !ok || definition.Source != target || definition.Risk != HarnessToolRiskExec {
		t.Fatalf("the saved tool did not register: %+v (%v)", definition, ok)
	}
	call2 := HarnessToolCall{Name: "wordcount"}
	call2.SetParam("text", "one two three")
	permission := definition.Permission(call2)
	if !reflect.DeepEqual(permission.Command, []string{script, "one two three"}) {
		t.Errorf("approval card command = %q, want the script and the parameter", permission.Command)
	}
}
