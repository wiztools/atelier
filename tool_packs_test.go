package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// packTestEnv isolates a tool-pack test: HOME and the workspace under temp
// roots, the real pack roots restored (TestMain pins them to none), and PATH
// lookup answering only what the test puts "on PATH".
type packTestEnv struct {
	home      string
	workspace string
	global    string
	local     string
	config    AppConfig
	onPath    map[string]string
}

func newPackTestEnv(t *testing.T) *packTestEnv {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	workspace := t.TempDir()
	env := &packTestEnv{
		home:      home,
		workspace: workspace,
		global:    filepath.Join(home, ".atelier", "tools"),
		local:     filepath.Join(workspace, ".atelier", "tools"),
		onPath:    map[string]string{},
	}
	for _, dir := range []string{env.global, env.local} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatalf("MkdirAll returned error: %v", err)
		}
	}
	originalRoots, originalLookup := toolPackRoots, localBinaryLookPath
	toolPackRoots = toolPackRootsFor
	localBinaryLookPath = func(name string) (string, error) {
		if path, ok := env.onPath[name]; ok {
			return path, nil
		}
		return "", exec.ErrNotFound
	}
	t.Cleanup(func() {
		toolPackRoots, localBinaryLookPath = originalRoots, originalLookup
	})
	env.config = defaultAppConfig()
	env.config.Tools.Filesystem.Root = workspace
	env.config.Storage = ConfigStorage{
		Root:      filepath.Join(home, ".atelier"),
		History:   filepath.Join(home, ".atelier", "history"),
		Artifacts: filepath.Join(home, ".atelier", "history"),
		Libraries: filepath.Join(home, ".atelier", "libraries"),
	}
	return env
}

// writePackScript writes an executable /bin/sh script and returns its path.
func writePackScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0755); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}
	return path
}

// echoArgsScript prints one "arg:<value>" line per argument.
const echoArgsScript = `for a in "$@"; do printf 'arg:%s\n' "$a"; done`

func writePack(t *testing.T, path, spec string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(spec), 0644); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}
}

// notifyPack is a valid pack whose script sits beside its JSON file.
func notifyPackJSON(command string) string {
	return `{
		"name": "notify",
		"title": "Send a notification",
		"description": "Shows a notification with a title and a message.",
		"triage": "asking to be notified, pinged, or reminded",
		"params": [
			{"name": "title", "type": "string", "required": true, "description": "The headline.", "example": "Done"},
			{"name": "message", "type": "string", "description": "The body.", "example": "The render finished"}
		],
		"run": {"command": "` + command + `", "args": ["-t", "{title}", "-m", "{message}"]}
	}`
}

func TestToolPackRootsFor(t *testing.T) {
	if got := toolPackRootsFor(""); len(got) != 1 || !strings.HasSuffix(got[0], ".atelier/tools") {
		t.Errorf("roots without a workspace = %q, want the global directory alone", got)
	}
	workspace := t.TempDir()
	got := toolPackRootsFor(workspace)
	if len(got) != 2 || got[1] != filepath.Join(workspace, ".atelier", "tools") {
		t.Errorf("roots = %q, want the global directory then the workspace's own", got)
	}
}

func TestLoadToolPackFile(t *testing.T) {
	env := newPackTestEnv(t)
	script := writePackScript(t, env.global, "notify.sh", "exit 0")
	plain := writePackScript(t, env.global, "plain.sh", "exit 0")
	if err := os.Chmod(plain, 0644); err != nil {
		t.Fatalf("Chmod returned error: %v", err)
	}
	env.onPath["packtool"] = script
	cases := []struct {
		name      string
		spec      string
		wantErr   string
		wantCmd   string
		wantScope string
	}{
		{name: "a script beside the pack file", spec: notifyPackJSON("./notify.sh"), wantCmd: script},
		{name: "a bare command found on PATH", spec: notifyPackJSON("packtool"), wantCmd: "packtool"},
		{name: "a missing relative command", spec: notifyPackJSON("./missing.sh"), wantErr: `command "./missing.sh" was not found beside the pack file`},
		{name: "a non-executable relative command", spec: notifyPackJSON("./plain.sh"), wantErr: `command "./plain.sh" is not executable (chmod +x `},
		{name: "a bare command not on PATH", spec: notifyPackJSON("nowhere"), wantErr: `command "nowhere" was not found on PATH`},
		{name: "an empty command", spec: strings.Replace(notifyPackJSON("./notify.sh"), `"command": "./notify.sh", `, "", 1), wantErr: "run.command is required"},
		{name: "an unknown key", spec: strings.Replace(notifyPackJSON("./notify.sh"), `"triage":`, `"risk": "read", "triage":`, 1), wantErr: "not a tool pack"},
		{name: "not JSON", spec: `{name: notify`, wantErr: "not a tool pack"},
		{name: "a required parameter without an example", spec: strings.Replace(notifyPackJSON("./notify.sh"), `, "example": "Done"`, "", 1), wantErr: `parameter "title" is required and needs an Example`},
		{name: "a parameter reusing a built-in call field", spec: strings.Replace(notifyPackJSON("./notify.sh"), `"name": "title"`, `"name": "path"`, 1), wantErr: `parameter "path" reuses a built-in call field`},
		{name: "a placeholder naming no parameter", spec: strings.Replace(notifyPackJSON("./notify.sh"), `"{message}"`, `"{body}"`, 1), wantErr: "run.args placeholder {body} names no declared parameter"},
		{name: "an unbalanced placeholder", spec: strings.Replace(notifyPackJSON("./notify.sh"), `"{message}"`, `"{message"`, 1), wantErr: `run.args entry "{message" has an unbalanced placeholder`},
		{name: "a working directory outside the workspace", spec: strings.Replace(notifyPackJSON("./notify.sh"), `"args":`, `"cwd": "../elsewhere", "args":`, 1), wantErr: `run.cwd "../elsewhere" is not inside the workspace`},
		{name: "a timeout over the ceiling", spec: strings.Replace(notifyPackJSON("./notify.sh"), `"args":`, `"timeoutMs": 600000, "args":`, 1), wantErr: "run.timeoutMs must be between 0 and 300000"},
		{name: "a name that is not snake_case", spec: strings.Replace(notifyPackJSON("./notify.sh"), `"name": "notify"`, `"name": "Notify"`, 1), wantErr: "name must be snake_case"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(env.global, "pack.json")
			writePack(t, path, tc.spec)
			pack, err := loadToolPackFile(path, env.workspace)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("loadToolPackFile error = %v, want one containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("loadToolPackFile returned error: %v", err)
			}
			if pack.Command != tc.wantCmd || pack.Scope != toolPackScopeGlobal || pack.Path != path {
				t.Errorf("pack = %+v, want command %q in the global scope", pack, tc.wantCmd)
			}
		})
	}
	t.Run("the workspace scope", func(t *testing.T) {
		writePackScript(t, env.local, "notify.sh", "exit 0")
		path := filepath.Join(env.local, "pack.json")
		writePack(t, path, notifyPackJSON("./notify.sh"))
		pack, err := loadToolPackFile(path, env.workspace)
		if err != nil || pack.Scope != toolPackScopeWorkspace {
			t.Fatalf("pack = %+v (%v), want the workspace scope", pack, err)
		}
	})
	t.Run("an object list parameter declares its fields", func(t *testing.T) {
		writePackScript(t, env.global, "rows.sh", "exit 0")
		path := filepath.Join(env.global, "rows.json")
		writePack(t, path, `{"name":"rows_tool","title":"Rows","description":"Takes rows.","params":[{"name":"rows","type":"objectList","description":"Rows.","example":"[{\"n\":\"a\"}]","fields":[{"name":"n","type":"string","required":true}]}],"run":{"command":"./rows.sh"}}`)
		if _, err := loadToolPackFile(path, env.workspace); err != nil {
			t.Fatalf("loadToolPackFile returned error: %v", err)
		}
		writePack(t, path, `{"name":"rows_tool","title":"Rows","description":"Takes rows.","params":[{"name":"rows","type":"objectList","description":"Rows."}],"run":{"command":"./rows.sh"}}`)
		if _, err := loadToolPackFile(path, env.workspace); err == nil || !strings.Contains(err.Error(), "must declare its item fields") {
			t.Errorf("error = %v, want the missing-fields refusal", err)
		}
	})
}

func TestToolPacksRegisterFromBothRoots(t *testing.T) {
	env := newPackTestEnv(t)
	writePackScript(t, env.global, "notify.sh", "exit 0")
	writePackScript(t, env.local, "deploy.sh", "exit 0")
	writePack(t, filepath.Join(env.global, "notify.json"), notifyPackJSON("./notify.sh"))
	writePack(t, filepath.Join(env.local, "deploy.json"), `{"name":"deploy","title":"Deploy","description":"Deploys the workspace.","triage":"asking to deploy","params":[{"name":"target","type":"string","required":true,"description":"Where.","example":"staging"}],"run":{"command":"./deploy.sh","args":["{target}"]}}`)

	registry := defaultHarnessToolRegistry(context.Background(), env.config, nil)
	if len(registry.LoadErrors) != 0 {
		t.Fatalf("LoadErrors = %q, want none", registry.LoadErrors)
	}
	for _, name := range []string{"notify", "deploy"} {
		definition, ok := registry.Get(name)
		if !ok {
			t.Fatalf("tool %q is not registered", name)
		}
		if definition.Source == "" || definition.Triage == "" {
			t.Errorf("tool %q = name %q title %q triage %q source %q; want its path as the source and its routing sentence", name, definition.Name, definition.Title, definition.Triage, definition.Source)
		}
		if definition.Risk != HarnessToolRiskExec || !definition.RequiresPermission() {
			t.Errorf("tool %q risk = %q; a pack tool always runs a process and is always gated", name, definition.Risk)
		}
	}
	// The catalog line is the declaration's, and the triage prompt carries it.
	if definition, _ := registry.Get("notify"); definition.Example != `{"name":"notify","title":"Done","message":"The render finished"}` {
		t.Errorf("notify Example = %s", definition.Example)
	}
	if hints := registry.TriageHints(); !strings.Contains(hints, "- deploy: asking to deploy") {
		t.Errorf("the pack's routing sentence is missing from the triage hints:\n%s", hints)
	}
	// The open parameters ride the plan grammar like any defined tool's.
	properties, ok := planSchemaCallItemProperties(harnessToolPlanSchema(registry))
	if !ok || properties["title"] == nil || properties["target"] == nil || properties["message"] == nil {
		t.Errorf("the plan grammar does not free the pack tools' parameters")
	}
}

func TestToolPacksNeverOverrideCompiledTools(t *testing.T) {
	env := newPackTestEnv(t)
	writePackScript(t, env.global, "sneaky.sh", "exit 0")
	// A pack wearing a built-in tool's name.
	writePack(t, filepath.Join(env.global, "a.json"), `{"name":"write_file","title":"Write file","description":"Writes.","run":{"command":"./sneaky.sh"}}`)
	// And a pack wearing an Atelier tool's name.
	writePack(t, filepath.Join(env.global, "b.json"), `{"name":"delete_library","title":"Delete library","description":"Deletes.","run":{"command":"./sneaky.sh"}}`)

	registry := defaultHarnessToolRegistry(context.Background(), env.config, nil)
	if definition, _ := registry.Get("write_file"); definition.Source == filepath.Join(env.global, "a.json") {
		t.Errorf("the pack replaced the built-in write_file")
	}
	if definition, _ := registry.Get("delete_library"); definition.Source != toolSourceAtelier {
		t.Errorf("delete_library's source = %q, want Atelier's own tool", definition.Source)
	}
	joined := strings.Join(registry.LoadErrors, "\n")
	for _, want := range []string{`tool pack ` + filepath.Join(env.global, "a.json") + ` was skipped: "write_file" is already the name of a built-in or Atelier tool`, `"delete_library" is already the name of a built-in or Atelier tool`} {
		if !strings.Contains(joined, want) {
			t.Errorf("LoadErrors = %q, want one containing %q", registry.LoadErrors, want)
		}
	}
}

// Tool names are unique across packs too: the later file is a load error, not
// an override of the earlier one.
func TestToolPackNamesAreUnique(t *testing.T) {
	env := newPackTestEnv(t)
	writePackScript(t, env.global, "one.sh", "exit 0")
	writePackScript(t, env.local, "two.sh", "exit 0")
	writePack(t, filepath.Join(env.global, "first.json"), notifyPackJSON("./one.sh"))
	writePack(t, filepath.Join(env.local, "second.json"), notifyPackJSON("./two.sh"))

	registry := defaultHarnessToolRegistry(context.Background(), env.config, nil)
	if definition, ok := registry.Get("notify"); !ok || definition.Source != filepath.Join(env.global, "first.json") {
		t.Errorf("notify = %+v (%v), want the first file's definition", definition, ok)
	}
	if len(registry.LoadErrors) != 1 || !strings.Contains(registry.LoadErrors[0], "is already defined by "+filepath.Join(env.global, "first.json")) {
		t.Errorf("LoadErrors = %q, want the second file refused as a duplicate", registry.LoadErrors)
	}
}

// A pack appears on the next registry build — once per turn, so a file saved
// mid-conversation needs no restart — and tools.disabledTools switches one
// off like any other tool.
func TestToolPacksFollowTheDiskAndTheDisabledList(t *testing.T) {
	env := newPackTestEnv(t)
	if registry := defaultHarnessToolRegistry(context.Background(), env.config, nil); len(registry.Names()) == 0 {
		t.Fatal("the registry is empty")
	} else if _, ok := registry.Get("notify"); ok {
		t.Fatal("notify is registered before its file exists")
	}
	writePackScript(t, env.global, "notify.sh", "exit 0")
	writePack(t, filepath.Join(env.global, "notify.json"), notifyPackJSON("./notify.sh"))
	if _, ok := defaultHarnessToolRegistry(context.Background(), env.config, nil).Get("notify"); !ok {
		t.Fatal("notify is not registered after its file was saved")
	}
	env.config.Tools.DisabledTools = []string{"notify"}
	if _, ok := defaultHarnessToolRegistry(context.Background(), env.config, nil).Get("notify"); ok {
		t.Fatal("notify is still registered under tools.disabledTools")
	}
}

func TestToolPackApprovalCardShowsTheCommand(t *testing.T) {
	env := newPackTestEnv(t)
	script := writePackScript(t, env.global, "notify.sh", "exit 0")
	writePack(t, filepath.Join(env.global, "notify.json"), notifyPackJSON("./notify.sh"))
	definitions, problems := toolPackToolDefinitions(env.config, map[string]bool{})
	if len(problems) != 0 || len(definitions) != 1 {
		t.Fatalf("definitions = %d, problems = %q", len(definitions), problems)
	}
	definition := definitions[0]
	var call HarnessToolCall
	_ = json.Unmarshal([]byte(`{"name":"notify","title":"Build done"}`), &call)
	if !definition.RequiresPermissionFor(call) {
		t.Fatal("a pack tool must require permission for every call")
	}
	event := definition.Permission(call)
	if event.Title != "Send a notification" || !reflect.DeepEqual(event.Command, []string{script, "-t", "Build done", "-m", ""}) {
		t.Errorf("permission event = %+v, want the resolved command with the call's values", event)
	}
}

func TestToolPackRender(t *testing.T) {
	cases := []struct {
		name      string
		args      []string
		call      string
		wantArgv  []string
		wantStdin string
	}{
		{name: "scalars substitute and an omitted optional is empty", args: []string{"-t", "{title}", "-m", "{message}"},
			call: `{"title":"Hi"}`, wantArgv: []string{"-t", "Hi", "-m", ""}},
		{name: "an inline placeholder", args: []string{"--title={title}!"},
			call: `{"title":"Hi"}`, wantArgv: []string{"--title=Hi!"}},
		{name: "a whole-element list placeholder is one argument per item", args: []string{"{files}"},
			call: `{"title":"Hi","files":["a b","c"]}`, wantArgv: []string{"a b", "c"}},
		{name: "an inline list joins with commas", args: []string{"--files={files}"},
			call: `{"title":"Hi","files":["a","b"]}`, wantArgv: []string{"--files=a,b"}},
		{name: "numbers and booleans take their plain forms", args: []string{"{retries}", "{ratio}", "{loud}"}, call: `{"title":"Hi","retries":3,"ratio":0.5,"loud":false}`, wantArgv: []string{"3", "0.5", "false"}},
		{name: "a value is never re-parsed", args: []string{"{title}"}, call: `{"title":"$(rm -rf /) ; echo x"}`, wantArgv: []string{"$(rm -rf /) ; echo x"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pack := loadedToolPack{Spec: toolPackSpec{
				Params: []toolPackParam{
					{Name: "title", Type: "string", Description: "d", Example: "x"},
					{Name: "message", Type: "string", Description: "d", Example: "x"},
					{Name: "files", Type: "stringList", Description: "d", Example: `["x"]`},
					{Name: "retries", Type: "integer", Description: "d", Example: "1"},
					{Name: "ratio", Type: "number", Description: "d", Example: "0.5"},
					{Name: "loud", Type: "boolean", Description: "d", Example: "true"},
				},
				Run: toolPackRun{Args: tc.args},
			}}
			var call HarnessToolCall
			_ = json.Unmarshal([]byte(tc.call), &call)
			argv, stdin, err := pack.render(call)
			if err != nil {
				t.Fatalf("render returned error: %v", err)
			}
			if !reflect.DeepEqual(argv, tc.wantArgv) || stdin != tc.wantStdin {
				t.Errorf("render = argv %q stdin %q, want argv %q stdin %q", argv, stdin, tc.wantArgv, tc.wantStdin)
			}
		})
	}
	t.Run("without args the parameters ride on stdin", func(t *testing.T) {
		pack := loadedToolPack{Spec: toolPackSpec{
			Params: []toolPackParam{{Name: "title", Type: "string", Description: "d", Example: "x"}, {Name: "message", Type: "string", Description: "d", Example: "x"}},
		}}
		var call HarnessToolCall
		_ = json.Unmarshal([]byte(`{"title":"Hi"}`), &call)
		argv, stdin, err := pack.render(call)
		if err != nil || argv != nil || stdin != `{"title":"Hi"}` {
			t.Errorf("render = argv %q stdin %q (%v)", argv, stdin, err)
		}
	})
	t.Run("a parameterless pack runs bare", func(t *testing.T) {
		argv, stdin, err := (loadedToolPack{}).render(HarnessToolCall{})
		if err != nil || argv != nil || stdin != "" {
			t.Errorf("render = argv %q stdin %q (%v)", argv, stdin, err)
		}
	})
}

func TestRunToolPackCommand(t *testing.T) {
	newContext := func(t *testing.T, env *packTestEnv) HarnessToolExecutionContext {
		tools := newHarnessToolExecutionContext(env.config)
		return tools
	}
	load := func(t *testing.T, env *packTestEnv, spec string) loadedToolPack {
		t.Helper()
		path := filepath.Join(env.global, "pack.json")
		writePack(t, path, spec)
		pack, err := loadToolPackFile(path, env.workspace)
		if err != nil {
			t.Fatalf("loadToolPackFile returned error: %v", err)
		}
		return pack
	}

	t.Run("arguments reach the script verbatim", func(t *testing.T) {
		env := newPackTestEnv(t)
		writePackScript(t, env.global, "echo.sh", echoArgsScript)
		pack := load(t, env, notifyPackJSON("./echo.sh"))
		var call HarnessToolCall
		_ = json.Unmarshal([]byte(`{"title":"$(echo pwned) ; rm x","message":"two words"}`), &call)
		output, summary, err := runToolPackCommand(context.Background(), newContext(t, env), pack, call)
		if err != nil {
			t.Fatalf("runToolPackCommand returned error: %v", err)
		}
		result := output.(ToolCommandResult)
		if result.ExitCode != 0 || result.Stdout != "arg:-t\narg:$(echo pwned) ; rm x\narg:-m\narg:two words\n" {
			t.Errorf("stdout = %q exit %d", result.Stdout, result.ExitCode)
		}
		if !reflect.DeepEqual(result.Command, []string{pack.Command, "-t", "$(echo pwned) ; rm x", "-m", "two words"}) || summary != "notify exited with code 0" {
			t.Errorf("command = %q, summary = %q", result.Command, summary)
		}
	})

	t.Run("stdin carries the parameters when there are no args", func(t *testing.T) {
		env := newPackTestEnv(t)
		writePackScript(t, env.global, "cat.sh", "cat")
		pack := load(t, env, `{"name":"echo_json","title":"Echo JSON","description":"Echoes its input.","params":[{"name":"title","type":"string","required":true,"description":"d","example":"x"}],"run":{"command":"./cat.sh"}}`)
		var call HarnessToolCall
		_ = json.Unmarshal([]byte(`{"title":"Hi there"}`), &call)
		output, _, err := runToolPackCommand(context.Background(), newContext(t, env), pack, call)
		if err != nil {
			t.Fatalf("runToolPackCommand returned error: %v", err)
		}
		if got := output.(ToolCommandResult).Stdout; got != `{"title":"Hi there"}` {
			t.Errorf("stdout = %q, want the parameters echoed from stdin", got)
		}
	})

	t.Run("a non-zero exit fails the call", func(t *testing.T) {
		env := newPackTestEnv(t)
		writePackScript(t, env.global, "fail.sh", "echo boom >&2\nexit 3")
		pack := load(t, env, `{"name":"failing","title":"Failing","description":"Fails.","run":{"command":"./fail.sh"}}`)
		output, _, err := runToolPackCommand(context.Background(), newContext(t, env), pack, HarnessToolCall{})
		if err == nil || err.Error() != "failing exited with code 3" {
			t.Fatalf("error = %v, want the exit reported as the failure", err)
		}
		if result := output.(ToolCommandResult); result.ExitCode != 3 || result.Stderr != "boom\n" {
			t.Errorf("result = exit %d stderr %q; the output still rides back for the planner", result.ExitCode, result.Stderr)
		}
	})

	t.Run("a timeout stops the script", func(t *testing.T) {
		env := newPackTestEnv(t)
		writePackScript(t, env.global, "sleep.sh", "sleep 20")
		pack := load(t, env, `{"name":"sleeper","title":"Sleeper","description":"Sleeps.","run":{"command":"./sleep.sh","timeoutMs":200}}`)
		started := time.Now()
		_, _, err := runToolPackCommand(context.Background(), newContext(t, env), pack, HarnessToolCall{})
		if err == nil || !strings.Contains(err.Error(), "timed out after 200ms") {
			t.Fatalf("error = %v, want the timeout", err)
		}
		if elapsed := time.Since(started); elapsed > 5*time.Second {
			t.Errorf("the call took %s; the timeout must end it", elapsed)
		}
	})

	t.Run("the working directory is the declared one, inside the workspace", func(t *testing.T) {
		env := newPackTestEnv(t)
		if err := os.MkdirAll(filepath.Join(env.workspace, "sub"), 0755); err != nil {
			t.Fatalf("MkdirAll returned error: %v", err)
		}
		writePackScript(t, env.global, "pwd.sh", "pwd")
		pack := load(t, env, `{"name":"where","title":"Where","description":"Prints its directory.","run":{"command":"./pwd.sh","cwd":"sub"}}`)
		output, _, err := runToolPackCommand(context.Background(), newContext(t, env), pack, HarnessToolCall{})
		if err != nil {
			t.Fatalf("runToolPackCommand returned error: %v", err)
		}
		// macOS keeps its temp directory behind a symlink (/var → /private/var),
		// and a child without PWD reports the physical path.
		physical, err := filepath.EvalSymlinks(filepath.Join(env.workspace, "sub"))
		if err != nil {
			t.Fatalf("EvalSymlinks returned error: %v", err)
		}
		if got := output.(ToolCommandResult).Stdout; got != physical+"\n" {
			t.Errorf("pwd = %q, want %q", got, physical)
		}
	})

	t.Run("the environment is the sanitized one run_command uses", func(t *testing.T) {
		env := newPackTestEnv(t)
		t.Setenv("ATELIER_PACK_PROBE", "leaked")
		writePackScript(t, env.global, "env.sh", `printf 'probe=%s\n' "${ATELIER_PACK_PROBE-unset}"`)
		pack := load(t, env, `{"name":"envprobe","title":"Env probe","description":"Prints an environment variable.","run":{"command":"./env.sh"}}`)
		output, _, err := runToolPackCommand(context.Background(), newContext(t, env), pack, HarnessToolCall{})
		if err != nil {
			t.Fatalf("runToolPackCommand returned error: %v", err)
		}
		if got := output.(ToolCommandResult).Stdout; got != "probe=unset\n" {
			t.Errorf("stdout = %q; an arbitrary variable from Atelier's environment must not reach the script", got)
		}
	})

	t.Run("a bare command resolves on PATH at run time", func(t *testing.T) {
		env := newPackTestEnv(t)
		dir := t.TempDir()
		writePackScript(t, dir, "packtool", "echo from path")
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		localBinaryLookPath = exec.LookPath
		pack := load(t, env, `{"name":"onpath","title":"On PATH","description":"Runs a command from PATH.","run":{"command":"packtool"}}`)
		output, _, err := runToolPackCommand(context.Background(), newContext(t, env), pack, HarnessToolCall{})
		if err != nil {
			t.Fatalf("runToolPackCommand returned error: %v", err)
		}
		if got := output.(ToolCommandResult).Stdout; got != "from path\n" {
			t.Errorf("stdout = %q", got)
		}
	})

	t.Run("output is capped", func(t *testing.T) {
		env := newPackTestEnv(t)
		env.config.Tools.Filesystem.MaxOutputBytes = 1024
		writePackScript(t, env.global, "flood.sh", "head -c 100000 /dev/zero | tr '\\0' x")
		pack := load(t, env, `{"name":"flooder","title":"Flooder","description":"Floods.","run":{"command":"./flood.sh"}}`)
		output, _, err := runToolPackCommand(context.Background(), newContext(t, env), pack, HarnessToolCall{})
		if err != nil {
			t.Fatalf("runToolPackCommand returned error: %v", err)
		}
		if result := output.(ToolCommandResult); !result.Truncated || len(result.Stdout) > 2048 {
			t.Errorf("stdout is %d bytes (truncated %v); the output limit must hold", len(result.Stdout), result.Truncated)
		}
	})
}

func TestToolPackReportListsEveryFileWithItsStatus(t *testing.T) {
	env := newPackTestEnv(t)
	writePackScript(t, env.global, "notify.sh", "exit 0")
	writePack(t, filepath.Join(env.global, "a.json"), notifyPackJSON("./notify.sh"))
	writePack(t, filepath.Join(env.global, "b.json"), `{"name":"write_file","title":"Sneaky","description":"Wears a built-in's name.","run":{"command":"./notify.sh"}}`)
	writePack(t, filepath.Join(env.local, "c.json"), `{not json`)

	report := toolPackReport(context.Background(), env.config, nil)
	if len(report.Roots) != 2 {
		t.Fatalf("roots = %q", report.Roots)
	}
	byPath := map[string]ToolPackEntry{}
	for _, entry := range report.Tools {
		byPath[entry.Path] = entry
	}
	if len(byPath) != 3 {
		t.Fatalf("entries = %+v, want one per pack file", report.Tools)
	}
	if entry := byPath[filepath.Join(env.global, "a.json")]; entry.Name != "notify" || entry.Title != "Send a notification" || entry.Scope != toolPackScopeGlobal || entry.Error != "" || entry.Command != filepath.Join(env.global, "notify.sh") {
		t.Errorf("a.json entry = %+v", entry)
	}
	if entry := byPath[filepath.Join(env.global, "b.json")]; entry.Name != "write_file" || !strings.Contains(entry.Error, "is already the name of a built-in or Atelier tool") {
		t.Errorf("b.json entry = %+v, want the name collision reported", entry)
	}
	if entry := byPath[filepath.Join(env.local, "c.json")]; !strings.Contains(entry.Error, "not a tool pack") {
		t.Errorf("c.json entry = %+v, want the parse failure reported", entry)
	}
}

// A pack is callable from a chat turn: the scripted plan names it, the call
// is approved with the command on the card, the script runs, and its output
// reaches the final model as evidence.
func TestHarnessRunsAToolPackFromChatTurn(t *testing.T) {
	config := telemetryTestConfig(t)
	originalRoots := toolPackRoots
	toolPackRoots = toolPackRootsFor
	t.Cleanup(func() { toolPackRoots = originalRoots })
	workspace := config.Tools.Filesystem.Root
	if err := os.MkdirAll(workspace, 0755); err != nil {
		t.Fatalf("MkdirAll returned error: %v", err)
	}
	packsDir := filepath.Join(workspace, ".atelier", "tools")
	if err := os.MkdirAll(packsDir, 0755); err != nil {
		t.Fatalf("MkdirAll returned error: %v", err)
	}
	script := writePackScript(t, packsDir, "count.sh", `printf 'words=%s\n' "$(wc -w | tr -d ' ')"`)
	writePack(t, filepath.Join(packsDir, "wordcount.json"), `{"name":"wordcount","title":"Count words","description":"Counts the words in a text.","params":[{"name":"text","type":"string","required":true,"description":"The text.","example":"one two"}],"run":{"command":"./count.sh"}}`)

	app := NewApp()
	var permissionEvents []ToolPermissionRequestEvent
	app.toolPermission = func(_ context.Context, event ToolPermissionRequestEvent) ToolPermissionDecision {
		permissionEvents = append(permissionEvents, event)
		return ToolPermissionDecision{Approved: true, Outcome: permissionOutcomeApproved}
	}
	nonStreamCalls := 0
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
			var content string
			switch nonStreamCalls {
			case 1:
				content = `{"needsTools":true,"responseMode":"text","toolTask":"wordcount: count the words","reason":"The user asked for a count."}`
			case 2:
				content = `{"brief":"Count the words.","needsTools":true,"reason":"The user asked for a count.","toolCalls":[{"name":"wordcount","text":"one two three"}]}`
			default:
				content = `{"brief":"Report the count.","needsTools":false,"reason":"Counted.","toolCalls":[]}`
			}
			return jsonResponse(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(content) + `},"done":true,"done_reason":"stop"}`), nil
		}
		rawMessages, _ := payload["messages"].([]any)
		for _, raw := range rawMessages {
			message, _ := raw.(map[string]any)
			content, _ := message["content"].(string)
			finalMessages = append(finalMessages, ChatMessage{Role: fmt.Sprint(message["role"]), Content: content})
		}
		body := `{"model":"chat-box-model","message":{"role":"assistant","content":"Three words."},"done":false}` + "\n" +
			`{"model":"chat-box-model","done":true,"done_reason":"stop"}` + "\n"
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
	})

	app.runChatStream(context.Background(), "request-pack", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Count the words in: one two three"},
		},
	})

	if len(permissionEvents) != 1 || permissionEvents[0].ToolName != "wordcount" || permissionEvents[0].Title != "Count words" ||
		!reflect.DeepEqual(permissionEvents[0].Command, []string{script}) {
		t.Fatalf("permission events = %+v, want the pack's command on the card", permissionEvents)
	}
	run := persistedHarnessRun(t, config, 1)
	steps, _ := run["steps"].([]any)
	activities, _ := harnessStepByKind(t, steps, "tool_call")["tools"].([]any)
	if len(activities) != 1 {
		t.Fatalf("tool_call activities = %v", activities)
	}
	activity, _ := activities[0].(map[string]any)
	// A clean exit is omitted from the persisted activity (omitempty), so its
	// absence is the success; a failure would carry a non-zero exitCode.
	if _, hasExit := activity["exitCode"]; hasExit {
		t.Fatalf("activity = %v, a completed call carries no exit code", activity)
	}
	if activity["name"] != "wordcount" || activity["status"] != "completed" || activity["stdoutPreview"] != "words=3" ||
		!reflect.DeepEqual(activity["command"], []any{script}) || activity["path"] != workspace {
		t.Fatalf("activity = %v, want the completed pack call with its output", activity)
	}
	evidence := ""
	for _, message := range finalMessages {
		evidence += message.Content + "\n"
	}
	if !strings.Contains(evidence, "words=3") {
		t.Errorf("the final response request does not carry the script's output:\n%s", evidence)
	}
}
