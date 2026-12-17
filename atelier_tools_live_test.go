package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// The live checks run a real harness turn against a running Ollama when
// ATELIER_LIVE_APP_TOOLS=1 — the updater_e2e_test gating pattern, skipped
// otherwise, and local only: no cloud key is read and nothing is billed.
// They are the evidence that a real small planner, reading the catalog
// Example and the triage hint, routes Atelier asks onto the right tool; the
// scripted turns in atelier_tools_test.go can only prove the plumbing.
// ATELIER_LIVE_APP_TOOLS_MODEL picks the model (default: the harness-class
// local model the catalog lines were measured on).

func liveModel(t *testing.T) string {
	t.Helper()
	if os.Getenv("ATELIER_LIVE_APP_TOOLS") != "1" {
		t.Skip("set ATELIER_LIVE_APP_TOOLS=1 to run a real local turn (Ollama must be running)")
	}
	model := strings.TrimSpace(os.Getenv("ATELIER_LIVE_APP_TOOLS_MODEL"))
	if model == "" {
		model = "gemma4:e4b-mlx"
	}
	return model
}

// liveConfig isolates a live turn: a temp HOME (storage, libraries, the
// skill and tool-pack roots) and the real local server.
func liveConfig(t *testing.T, model string) AppConfig {
	t.Helper()
	config := telemetryTestConfig(t)
	config.Storage.Libraries = filepath.Join(config.Storage.Root, "libraries")
	config.Providers.Ollama.BaseURL = defaultOllamaBaseURL
	config.Providers.Ollama.Models.Primary = model
	config.Providers.Ollama.Models.Harness = model
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}
	return config
}

// runLiveTurn runs one turn with every approval card granted, and logs the
// calls the ledger recorded as the planner wrote them.
func runLiveTurn(t *testing.T, config AppConfig, model, ask string) {
	t.Helper()
	app := NewApp()
	app.toolPermission = func(_ context.Context, event ToolPermissionRequestEvent) ToolPermissionDecision {
		t.Logf("approval card: %s — %s", event.Title, event.Summary)
		return ToolPermissionDecision{Approved: true, Outcome: permissionOutcomeApproved}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	started := time.Now()
	app.runChatStream(ctx, "live-app-tools", ChatRequest{
		BaseURL:  defaultOllamaBaseURL,
		Model:    model,
		Messages: []ChatMessage{{Role: "user", Content: ask}},
	})
	t.Logf("the turn took %s", time.Since(started).Round(time.Second))
	steps, _ := persistedHarnessRun(t, config, 1)["steps"].([]any)
	for _, raw := range steps {
		step, _ := raw.(map[string]any)
		if step["kind"] != "tool_call" {
			continue
		}
		activities, _ := step["tools"].([]any)
		for _, activity := range activities {
			call, _ := json.Marshal(activity.(map[string]any)["call"])
			t.Logf("%s status=%v error=%v", call, activity.(map[string]any)["status"], activity.(map[string]any)["error"])
		}
	}
}

// TestLiveAppToolsTurn: a library ask routes onto create_library and carries
// the user's own names. The names asked for deliberately differ from the
// Example's, so a plan that copied the example fails here.
func TestLiveAppToolsTurn(t *testing.T) {
	model := liveModel(t)
	config := liveConfig(t, model)
	runLiveTurn(t, config, model, "Create a library in Atelier called Test Kitchen with two projects in it, Pasta and Bread.")

	// The records exist under the user's names.
	libraries, err := listLibraries(config.Storage)
	if err != nil || len(libraries) != 1 {
		t.Fatalf("libraries after the turn = %+v (%v), want exactly one", libraries, err)
	}
	if strings.ToLower(strings.TrimSpace(libraries[0].Name)) != "test kitchen" {
		t.Errorf("library name = %q, want Test Kitchen", libraries[0].Name)
	}
	// The listing is sorted by name, so the pair is compared as a set.
	names := []string{}
	for _, project := range libraries[0].Projects {
		names = append(names, strings.ToLower(strings.TrimSpace(project.Name)))
	}
	sort.Strings(names)
	if strings.Join(names, ",") != "bread,pasta" {
		t.Errorf("projects = %q, want Pasta and Bread", names)
	}
}

// TestLiveSaveToolTurn: a tool-authoring ask routes onto save_tool and the
// planner writes the parameter rows — the one nested shape the plan grammar
// carries. The ask supplies no examples (a user never does), which is why
// save_tool derives them for required parameters: without that, this turn
// wrote the whole call and the save still failed. The script is in place
// first, since a pack's command must exist to be saved.
func TestLiveSaveToolTurn(t *testing.T) {
	model := liveModel(t)
	config := liveConfig(t, model)
	dir := filepath.Join(config.Tools.Filesystem.Root, ".atelier", "tools")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatalf("MkdirAll returned error: %v", err)
	}
	writePackScript(t, dir, "count.sh", echoArgsScript)
	runLiveTurn(t, config, model, "Save a tool for this workspace named shout. Its title is Shout text and its description is: Repeats the given text in upper case. It takes one required string parameter called text (the text to repeat). It runs ./count.sh with the text as its only argument.")

	// The pack exists, shaped as asked.
	target := filepath.Join(dir, "shout.json")
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("the pack was not written: %v", err)
	}
	var spec toolPackSpec
	if err := json.Unmarshal(data, &spec); err != nil {
		t.Fatalf("the pack is not JSON: %v", err)
	}
	if spec.Name != "shout" || spec.Run.Command != "./count.sh" || len(spec.Params) != 1 || spec.Params[0].Name != "text" || !spec.Params[0].Required {
		t.Fatalf("pack = %s, want shout taking one required text parameter over ./count.sh", data)
	}

	// The next turn's registry loads it, and it runs.
	withPackRoots(t)
	registry := defaultHarnessToolRegistry(context.Background(), config, nil)
	if len(registry.LoadErrors) != 0 {
		t.Fatalf("registry load errors = %q", registry.LoadErrors)
	}
	definition, ok := registry.Get("shout")
	if !ok {
		t.Fatalf("the saved tool did not register: %q", registry.Names())
	}
	var call HarnessToolCall
	_ = json.Unmarshal([]byte(`{"name":"shout","text":"hello"}`), &call)
	output, _, err := definition.Execute(context.Background(), newHarnessToolExecutionContext(config), call)
	if err != nil {
		t.Fatalf("the saved tool failed to run: %v", err)
	}
	if got := output.(ToolCommandResult).Stdout; got != "arg:hello\n" {
		t.Errorf("stdout = %q, want the text as the script's argument", got)
	}
}
