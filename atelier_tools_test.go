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

// appToolTestContext builds an execution context over a temp library storage
// with the change-event recorder and the guarded deletes wired the way the
// gateway wires them for a real App.
func appToolTestContext(t *testing.T) (HarnessToolExecutionContext, *[]LibrariesChangedEvent) {
	t.Helper()
	storage := libraryTestStorage(t)
	config := defaultAppConfig()
	config.Storage = storage
	tools := newHarnessToolExecutionContext(config)
	events := &[]LibrariesChangedEvent{}
	tools.LibrariesChanged = func(event LibrariesChangedEvent) { *events = append(*events, event) }
	app := NewApp()
	tools.DeleteLibrary = app.deleteLibraryGuarded
	tools.DeleteProject = app.deleteProjectGuarded
	return tools, events
}

// runAppTool validates a call the way plan validation would and executes it
// through a gateway whose permission gate approves, returning the result and
// the approval card the gate saw (zero when the tool is ungated).
func runAppTool(t *testing.T, tools HarnessToolExecutionContext, callJSON string) (HarnessToolResult, ToolPermissionRequestEvent) {
	t.Helper()
	definitions, problems := appToolDefinitions()
	if len(problems) != 0 {
		t.Fatalf("appToolDefinitions problems = %q", problems)
	}
	registry := newHarnessToolRegistry(definitions)
	var call HarnessToolCall
	if err := json.Unmarshal([]byte(callJSON), &call); err != nil {
		t.Fatalf("call %s is not JSON: %v", callJSON, err)
	}
	definition, ok := registry.Get(call.Name)
	if !ok {
		t.Fatalf("tool %q is not an Atelier tool", call.Name)
	}
	if problems := definition.Validate("toolCalls[0]", call); len(problems) > 0 {
		t.Fatalf("call %s failed validation: %q", callJSON, problems)
	}
	var permissionEvent ToolPermissionRequestEvent
	gateway := ToolGateway{
		registry: registry,
		tools:    tools,
		permissionRequester: func(_ context.Context, event ToolPermissionRequestEvent) ToolPermissionDecision {
			permissionEvent = event
			return ToolPermissionDecision{Approved: true, Outcome: permissionOutcomeApproved}
		},
	}
	result := gateway.Execute(context.Background(), ToolExecutionRequest{Name: call.Name, Call: call, Source: "test"})
	return result, permissionEvent
}

func appToolRegistry(t *testing.T) HarnessToolRegistry {
	t.Helper()
	definitions, problems := appToolDefinitions()
	if len(problems) != 0 {
		t.Fatalf("appToolDefinitions problems = %q", problems)
	}
	return newHarnessToolRegistry(definitions)
}

var appToolNames = []string{
	"list_libraries", "create_library", "create_project", "rename_library",
	"rename_project", "set_project_notes", "delete_library", "delete_project",
	"save_skill", "save_tool",
}

func TestAppToolDefinitionsAreValid(t *testing.T) {
	registry := appToolRegistry(t)
	if got := strings.Join(registry.Names(), ","); got != strings.Join(appToolNames, ",") {
		t.Errorf("Atelier's tools = %s, want %s", got, strings.Join(appToolNames, ","))
	}
	for _, name := range appToolNames {
		definition, ok := registry.Get(name)
		if !ok {
			t.Fatalf("tool %q is missing", name)
		}
		if definition.Triage == "" || definition.Source != toolSourceAtelier || definition.Execute == nil || definition.Activity == nil {
			t.Errorf("tool %q lacks a routing sentence, a source, an executor, or an activity: %+v", name, definition)
		}
		gated := definition.RequiresPermission()
		if gated != (name != "list_libraries") {
			t.Errorf("tool %q gated = %v; every mutation is gated and only list_libraries is not", name, gated)
		}
	}
	// And they are part of the default registry, loaded cleanly.
	definitions := defaultHarnessToolRegistry(context.Background(), defaultAppConfig(), nil)
	if len(definitions.LoadErrors) != 0 {
		t.Errorf("LoadErrors = %q, want none", definitions.LoadErrors)
	}
	for _, name := range appToolNames {
		if _, ok := definitions.Get(name); !ok {
			t.Errorf("tool %q is missing from the default registry", name)
		}
	}
}

// The catalog lines are the whole lesson a format-schema planner gets, and
// the terse ones are the ones that routed every ask on a harness-class local
// model — so they are pinned exactly, as is their length.
func TestAppToolCatalogExamples(t *testing.T) {
	registry := appToolRegistry(t)
	want := map[string]string{
		"list_libraries":    `{"name":"list_libraries"}`,
		"create_library":    `{"name":"create_library","libraryName":"Films","projects":["Horror","Comedy"]}`,
		"create_project":    `{"name":"create_project","library":"Films","projectName":"Horror"}`,
		"rename_library":    `{"name":"rename_library","library":"Films","newName":"Archive"}`,
		"rename_project":    `{"name":"rename_project","project":"Horror","newName":"Thriller","library":"Films"}`,
		"set_project_notes": `{"name":"set_project_notes","project":"Horror","notes":"Always render video at 9:16.","library":"Films"}`,
		"delete_library":    `{"name":"delete_library","library":"Scratch"}`,
		"delete_project":    `{"name":"delete_project","project":"Scratch","library":"Films"}`,
	}
	for name, example := range want {
		definition, _ := registry.Get(name)
		if definition.Example != example {
			t.Errorf("%s Example = %s, want %s", name, definition.Example, example)
		}
		if len(definition.Description) > 260 {
			t.Errorf("%s Description is %d characters; keep it terse — the example teaches the parameters", name, len(definition.Description))
		}
	}
}

func TestListLibrariesTool(t *testing.T) {
	tools, events := appToolTestContext(t)
	result, permission := runAppTool(t, tools, `{"name":"list_libraries"}`)
	if result.Status != "completed" || permission.ToolName != "" {
		t.Fatalf("result = %+v permission = %+v, want an ungated completion", result, permission)
	}
	if typed, ok := result.Result.(ToolLibrariesResult); !ok || len(typed.Libraries) != 0 {
		t.Fatalf("empty storage listed %+v", result.Result)
	}

	storage := tools.Config.Storage
	library, err := createLibrary(storage, "Films")
	if err != nil {
		t.Fatalf("createLibrary returned error: %v", err)
	}
	if _, err := setProjectNotes(storage, mustCreateProject(t, storage, library.ID, "Horror").ID, strings.Repeat("note ", 100)); err != nil {
		t.Fatalf("setProjectNotes returned error: %v", err)
	}
	if _, err := createLibrary(storage, "Archive"); err != nil {
		t.Fatalf("createLibrary returned error: %v", err)
	}
	result, _ = runAppTool(t, tools, `{"name":"list_libraries"}`)
	listed, ok := result.Result.(ToolLibrariesResult)
	if !ok || len(listed.Libraries) != 2 {
		t.Fatalf("listed %+v", result.Result)
	}
	var films ToolLibraryEntry
	for _, entry := range listed.Libraries {
		if entry.Name == "Films" {
			films = entry
		}
	}
	if films.ID != library.ID || len(films.Projects) != 1 || films.Projects[0].Name != "Horror" || films.Projects[0].ID == "" {
		t.Errorf("Films entry = %+v", films)
	}
	if notes := films.Projects[0].Notes; notes == "" || len([]rune(notes)) > libraryListingNotesMaxChars {
		t.Errorf("project notes in the listing = %q (%d characters), want the block capped at %d", notes, len([]rune(notes)), libraryListingNotesMaxChars)
	}
	if len(*events) != 0 {
		t.Errorf("listing emitted change events %v", *events)
	}
}

func mustCreateProject(t *testing.T, storage ConfigStorage, libraryID, name string) ProjectSummary {
	t.Helper()
	project, err := createProject(storage, libraryID, name)
	if err != nil {
		t.Fatalf("createProject returned error: %v", err)
	}
	return project
}

func libraryNamesOnDisk(t *testing.T, storage ConfigStorage) []string {
	t.Helper()
	libraries, err := listLibraries(storage)
	if err != nil {
		t.Fatalf("listLibraries returned error: %v", err)
	}
	names := make([]string, 0, len(libraries))
	for _, library := range libraries {
		names = append(names, library.Name)
	}
	return names
}

func TestCreateLibraryTool(t *testing.T) {
	t.Run("creates an empty library", func(t *testing.T) {
		tools, events := appToolTestContext(t)
		result, permission := runAppTool(t, tools, `{"name":"create_library","libraryName":"  My   Films "}`)
		if result.Status != "completed" {
			t.Fatalf("result = %+v", result)
		}
		library, ok := result.Result.(LibrarySummary)
		if !ok || library.Name != "My Films" || !strings.HasPrefix(library.ID, "lib_") {
			t.Errorf("result = %+v, want the new library with a normalized name", result.Result)
		}
		if names := libraryNamesOnDisk(t, tools.Config.Storage); !reflect.DeepEqual(names, []string{"My Films"}) {
			t.Errorf("libraries on disk = %q", names)
		}
		if !strings.Contains(result.Summary, `created library "My Films"`) {
			t.Errorf("summary = %q", result.Summary)
		}
		if permission.Title != "Create library" || permission.Summary != `Create library "  My   Films "` || permission.ContentPreview != "" {
			t.Errorf("permission card = %+v", permission)
		}
		if want := ([]LibrariesChangedEvent{{Op: libraryChangeCreated, LibraryID: library.ID}}); !reflect.DeepEqual(*events, want) {
			t.Errorf("change events = %+v, want one created event", *events)
		}
	})

	t.Run("creates the named projects inside", func(t *testing.T) {
		tools, _ := appToolTestContext(t)
		result, permission := runAppTool(t, tools, `{"name":"create_library","libraryName":"Films","projects":["Horror","Comedy"]}`)
		if result.Status != "completed" {
			t.Fatalf("result = %+v", result)
		}
		library := result.Result.(LibrarySummary)
		if len(library.Projects) != 2 || library.Projects[0].Name != "Horror" || library.Projects[1].Name != "Comedy" || library.Projects[1].LibraryID != library.ID {
			t.Errorf("created projects = %+v", library.Projects)
		}
		if !strings.Contains(permission.ContentPreview, "Also creates 2 projects: Horror, Comedy") {
			t.Errorf("permission card detail = %q", permission.ContentPreview)
		}
		if !strings.Contains(result.Summary, `"Horror" (`) || !strings.Contains(result.Summary, `"Comedy" (`) {
			t.Errorf("summary = %q, want both projects named with their ids", result.Summary)
		}
	})

	t.Run("refuses a duplicate name and points at the existing library", func(t *testing.T) {
		tools, events := appToolTestContext(t)
		existing, err := createLibrary(tools.Config.Storage, "Films")
		if err != nil {
			t.Fatalf("createLibrary returned error: %v", err)
		}
		result, _ := runAppTool(t, tools, `{"name":"create_library","libraryName":"films"}`)
		if result.Status != "failed" || !strings.Contains(result.Error, `a library named "Films" already exists (`+existing.ID+`)`) {
			t.Errorf("result = %+v, want a refusal naming the existing library", result)
		}
		if names := libraryNamesOnDisk(t, tools.Config.Storage); len(names) != 1 || len(*events) != 0 {
			t.Errorf("libraries on disk = %q, events = %+v; a refused create changes nothing", names, *events)
		}
	})
}

func TestCreateProjectTool(t *testing.T) {
	seed := func(t *testing.T) (HarnessToolExecutionContext, LibrarySummary) {
		tools, _ := appToolTestContext(t)
		library, err := createLibrary(tools.Config.Storage, "Films")
		if err != nil {
			t.Fatalf("createLibrary returned error: %v", err)
		}
		return tools, library
	}
	t.Run("by library name", func(t *testing.T) {
		tools, library := seed(t)
		result, permission := runAppTool(t, tools, `{"name":"create_project","library":"films","projectName":"Horror"}`)
		if result.Status != "completed" {
			t.Fatalf("result = %+v", result)
		}
		project := result.Result.(ProjectSummary)
		if project.LibraryID != library.ID || project.Name != "Horror" || !strings.HasPrefix(project.ID, "proj_") {
			t.Errorf("result = %+v", project)
		}
		if permission.Summary != `Create project "Horror" in films` {
			t.Errorf("permission card = %+v", permission)
		}
	})
	t.Run("by library id", func(t *testing.T) {
		tools, library := seed(t)
		result, _ := runAppTool(t, tools, fmt.Sprintf(`{"name":"create_project","library":%q,"projectName":"Comedy"}`, library.ID))
		if result.Status != "completed" {
			t.Fatalf("result = %+v", result)
		}
		if project := result.Result.(ProjectSummary); project.LibraryID != library.ID {
			t.Errorf("result = %+v", project)
		}
	})
	t.Run("after the create_library call in the same round", func(t *testing.T) {
		// Calls in one round run in order, so a library the first call created
		// resolves by name for the second.
		tools, _ := appToolTestContext(t)
		if first, _ := runAppTool(t, tools, `{"name":"create_library","libraryName":"Films"}`); first.Status != "completed" {
			t.Fatalf("first call = %+v", first)
		}
		if result, _ := runAppTool(t, tools, `{"name":"create_project","library":"Films","projectName":"Horror"}`); result.Status != "completed" {
			t.Fatalf("second call = %+v", result)
		}
	})
	t.Run("refuses a duplicate project", func(t *testing.T) {
		tools, library := seed(t)
		existing := mustCreateProject(t, tools.Config.Storage, library.ID, "Horror")
		result, _ := runAppTool(t, tools, `{"name":"create_project","library":"Films","projectName":"horror"}`)
		if result.Status != "failed" || !strings.Contains(result.Error, `already has a project named "Horror" (`+existing.ID+`)`) {
			t.Errorf("result = %+v", result)
		}
	})
	t.Run("an unknown library lists what exists", func(t *testing.T) {
		tools, library := seed(t)
		result, _ := runAppTool(t, tools, `{"name":"create_project","library":"Books","projectName":"Novels"}`)
		if result.Status != "failed" || !strings.Contains(result.Error, `no library named "Books" exists (libraries: "Films" (`+library.ID+`))`) {
			t.Errorf("result = %+v", result)
		}
	})
}

func TestResolveLibraryRef(t *testing.T) {
	tools, _ := appToolTestContext(t)
	storage := tools.Config.Storage
	films, err := createLibrary(storage, "Films")
	if err != nil {
		t.Fatalf("createLibrary returned error: %v", err)
	}
	archive, err := createLibrary(storage, "Archive")
	if err != nil {
		t.Fatalf("createLibrary returned error: %v", err)
	}
	twin, err := createLibrary(storage, "films")
	if err != nil {
		t.Fatalf("createLibrary returned error: %v", err)
	}
	cases := []struct {
		name    string
		ref     string
		wantID  string
		wantErr string
	}{
		{"by id", films.ID, films.ID, ""},
		{"by name", "Archive", archive.ID, ""},
		{"case-insensitive name", "ARCHIVE", archive.ID, ""},
		{"blank", "", "", "a library is required"},
		{"unknown id", "lib_missing", "", "library lib_missing not found"},
		{"ambiguous name", "Films", "", `"Films" matches 2 libraries — name one by id:`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			library, err := resolveLibraryRef(storage, tc.ref)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("resolveLibraryRef(%q) error = %v, want one containing %q", tc.ref, err, tc.wantErr)
				}
				return
			}
			if err != nil || library.ID != tc.wantID {
				t.Fatalf("resolveLibraryRef(%q) = %+v, %v, want library %s", tc.ref, library, err, tc.wantID)
			}
		})
	}
	// The ambiguous listing names every candidate with its id, so the planner
	// can pick one on the next call.
	if _, err := resolveLibraryRef(storage, "Films"); err == nil || !strings.Contains(err.Error(), films.ID) || !strings.Contains(err.Error(), twin.ID) {
		t.Errorf("ambiguous error = %v, want both candidate ids", err)
	}
	t.Run("an unknown name on an empty tree says so", func(t *testing.T) {
		empty := libraryTestStorage(t)
		_, err := resolveLibraryRef(empty, "Films")
		if err == nil || !strings.Contains(err.Error(), "Atelier has no libraries yet") {
			t.Errorf("error = %v", err)
		}
	})
}

func TestResolveProjectRef(t *testing.T) {
	tools, _ := appToolTestContext(t)
	storage := tools.Config.Storage
	films, _ := createLibrary(storage, "Films")
	books, _ := createLibrary(storage, "Books")
	horror := mustCreateProject(t, storage, films.ID, "Horror")
	novels := mustCreateProject(t, storage, books.ID, "Novels")
	shared := mustCreateProject(t, storage, books.ID, "Shared")
	filmsShared := mustCreateProject(t, storage, films.ID, "shared")
	cases := []struct {
		name      string
		project   string
		library   string
		wantID    string
		wantErr   string
		wantEvent string
	}{
		{name: "by id", project: horror.ID, wantID: horror.ID},
		{name: "by unique name", project: "Novels", wantID: novels.ID},
		{name: "by name within a library", project: "Horror", library: "Films", wantID: horror.ID},
		{name: "by ambiguous name with its library", project: "SHARED", library: "books", wantID: shared.ID},
		{name: "by ambiguous name without its library", project: "shared", wantErr: `"shared" matches 2 projects — name one by id, or name its library too`},
		{name: "blank", project: "", wantErr: "a project is required"},
		{name: "unknown id", project: "proj_missing", wantErr: "project proj_missing not found"},
		// The candidate listing is by library, then by project name — the
		// sidebar's order — never by the random ids the directories carry.
		{name: "unknown name", project: "Comedy", wantErr: `no project named "Comedy" exists (projects: "Novels" in "Books" (` + novels.ID + `); "Shared" in "Books" (` + shared.ID + `); "Horror" in "Films" (` + horror.ID + `); "shared" in "Films" (` + filmsShared.ID + `))`},
		{name: "unknown name within a library", project: "Comedy", library: "Films", wantErr: `library "Films" has no project named "Comedy" (its projects: "Horror" (` + horror.ID + `), "shared" (` + filmsShared.ID + `))`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			project, err := resolveProjectRef(storage, tc.project, tc.library)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want one containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || project.ID != tc.wantID {
				t.Fatalf("resolveProjectRef = %+v, %v, want project %s", project, err, tc.wantID)
			}
		})
	}
	t.Run("an empty tree says so", func(t *testing.T) {
		empty := libraryTestStorage(t)
		if _, err := resolveProjectRef(empty, "Horror", ""); err == nil || !strings.Contains(err.Error(), "Atelier has no projects yet") {
			t.Errorf("error = %v", err)
		}
		_, _ = createLibrary(empty, "Films")
		if _, err := resolveProjectRef(empty, "Horror", "Films"); err == nil || !strings.Contains(err.Error(), "it has no projects yet") {
			t.Errorf("error = %v", err)
		}
	})
}

func TestRenameLibraryTool(t *testing.T) {
	tools, events := appToolTestContext(t)
	storage := tools.Config.Storage
	films, _ := createLibrary(storage, "Films")
	_, _ = createLibrary(storage, "Archive")

	result, permission := runAppTool(t, tools, `{"name":"rename_library","library":"films","newName":"Studio Films"}`)
	if result.Status != "completed" {
		t.Fatalf("result = %+v", result)
	}
	if renamed := result.Result.(LibrarySummary); renamed.ID != films.ID || renamed.Name != "Studio Films" {
		t.Errorf("result = %+v", result.Result)
	}
	if permission.Summary != `Rename library "films" to "Studio Films"` {
		t.Errorf("permission card = %+v", permission)
	}
	if want := ([]LibrariesChangedEvent{{Op: libraryChangeRenamed, LibraryID: films.ID}}); !reflect.DeepEqual(*events, want) {
		t.Errorf("change events = %+v", *events)
	}

	result, _ = runAppTool(t, tools, `{"name":"rename_library","library":"Studio Films","newName":"archive"}`)
	if result.Status != "failed" || !strings.Contains(result.Error, `a library named "Archive" already exists`) {
		t.Errorf("renaming onto an existing name = %+v", result)
	}
	// Renaming to its own name, in another case, is not a collision.
	if result, _ = runAppTool(t, tools, `{"name":"rename_library","library":"Studio Films","newName":"STUDIO FILMS"}`); result.Status != "completed" {
		t.Errorf("renaming to its own name = %+v", result)
	}
}

func TestRenameProjectTool(t *testing.T) {
	tools, events := appToolTestContext(t)
	storage := tools.Config.Storage
	films, _ := createLibrary(storage, "Films")
	horror := mustCreateProject(t, storage, films.ID, "Horror")
	_, _ = createProject(storage, films.ID, "Thriller")

	result, _ := runAppTool(t, tools, `{"name":"rename_project","project":"Horror","newName":"Psychological Horror","library":"Films"}`)
	if result.Status != "completed" {
		t.Fatalf("result = %+v", result)
	}
	if renamed := result.Result.(ProjectSummary); renamed.ID != horror.ID || renamed.Name != "Psychological Horror" {
		t.Errorf("result = %+v", result.Result)
	}
	if want := ([]LibrariesChangedEvent{{Op: libraryChangeRenamed, LibraryID: films.ID, ProjectID: horror.ID}}); !reflect.DeepEqual(*events, want) {
		t.Errorf("change events = %+v", *events)
	}
	result, _ = runAppTool(t, tools, `{"name":"rename_project","project":"Psychological Horror","newName":"Thriller"}`)
	if result.Status != "failed" || !strings.Contains(result.Error, `already has a project named "Thriller"`) {
		t.Errorf("renaming onto an existing name = %+v", result)
	}
}

func TestSetProjectNotesTool(t *testing.T) {
	tools, events := appToolTestContext(t)
	storage := tools.Config.Storage
	films, _ := createLibrary(storage, "Films")
	horror := mustCreateProject(t, storage, films.ID, "Horror")

	result, permission := runAppTool(t, tools, `{"name":"set_project_notes","project":"Horror","notes":"  Always render video at 9:16. "}`)
	if result.Status != "completed" {
		t.Fatalf("result = %+v", result)
	}
	if updated := result.Result.(ProjectSummary); updated.Notes != "Always render video at 9:16." {
		t.Errorf("result = %+v", result.Result)
	}
	if permission.Summary != `Replace the notes of project "Horror"` || permission.ContentPreview != "Always render video at 9:16." {
		t.Errorf("permission card = %+v", permission)
	}
	if want := ([]LibrariesChangedEvent{{Op: libraryChangeNotes, LibraryID: films.ID, ProjectID: horror.ID}}); !reflect.DeepEqual(*events, want) {
		t.Errorf("change events = %+v", *events)
	}

	result, permission = runAppTool(t, tools, `{"name":"set_project_notes","project":"Horror","clear":true}`)
	if result.Status != "completed" || result.Result.(ProjectSummary).Notes != "" {
		t.Fatalf("clear = %+v", result)
	}
	if permission.Summary != `Clear the notes of project "Horror"` || permission.ContentPreview != "" {
		t.Errorf("permission card = %+v", permission)
	}

	// An omitted notes never reads as "erase them", and the two forms do not
	// combine.
	definition, _ := appToolRegistry(t).Get("set_project_notes")
	for _, tc := range []struct{ name, call, want string }{
		{"neither", `{"name":"set_project_notes","project":"Horror"}`, "toolCalls[0].notes is required for set_project_notes unless clear is true"},
		{"blank notes", `{"name":"set_project_notes","project":"Horror","notes":"   "}`, "toolCalls[0].notes is required for set_project_notes unless clear is true"},
		{"both", `{"name":"set_project_notes","project":"Horror","notes":"x","clear":true}`, "toolCalls[0].notes and .clear are alternatives — pass the new notes or clear: true, not both for set_project_notes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var call HarnessToolCall
			_ = json.Unmarshal([]byte(tc.call), &call)
			if got := definition.Validate("toolCalls[0]", call); len(got) != 1 || got[0] != tc.want {
				t.Errorf("Validate = %q, want %q", got, tc.want)
			}
		})
	}
}

// deleteLibraryFixture seeds a library with a project and a conversation in
// it (one image asset beside), so a delete has something to remove and to
// count.
func deleteLibraryFixture(t *testing.T, storage ConfigStorage, libraryName, projectName string) (LibrarySummary, ProjectSummary) {
	t.Helper()
	library, err := createLibrary(storage, libraryName)
	if err != nil {
		t.Fatalf("createLibrary returned error: %v", err)
	}
	project, err := createProject(storage, library.ID, projectName)
	if err != nil {
		t.Fatalf("createProject returned error: %v", err)
	}
	id := randomID("conv")
	writeSearchConversation(t, storage, "2026/08/"+id,
		libraryConversationFixture(id, "A chat", "2026-08-01T10:00:00Z", project.ID),
		searchTurnFixture("turn_000001", "user", "2026-08-01T10:00:00Z",
			HistoryContent{Type: "image", ArtifactID: "img_tool", Path: "artifacts/img_tool.png", MimeType: "image/png"}),
	)
	writeAssetFile(t, storage, "2026/08/"+id, "artifacts/img_tool.png", string(minimalPNG))
	return library, project
}

func TestDeleteLibraryTool(t *testing.T) {
	tools, events := appToolTestContext(t)
	library, _ := deleteLibraryFixture(t, tools.Config.Storage, "Scratch", "Drafts")

	result, permission := runAppTool(t, tools, `{"name":"delete_library","library":"scratch"}`)
	if result.Status != "completed" {
		t.Fatalf("result = %+v", result)
	}
	if _, err := os.Stat(filepath.Join(tools.Config.Storage.Libraries, library.ID)); !os.IsNotExist(err) {
		t.Errorf("the library directory is still on disk (%v)", err)
	}
	if !strings.Contains(permission.ContentPreview, "Permanently deletes 1 project, 1 conversation, and 1 asset. There is no undo.") {
		t.Errorf("permission card detail = %q", permission.ContentPreview)
	}
	deleted, ok := result.Result.(ToolDeletedContainer)
	if !ok || deleted.Name != "Scratch" || deleted.Library == nil || deleted.Library.DeletedProjects != 1 || deleted.Library.DeletedConversations != 1 {
		t.Errorf("result = %+v", result.Result)
	}
	if want := ([]LibrariesChangedEvent{{Op: libraryChangeDeleted, LibraryID: library.ID}}); !reflect.DeepEqual(*events, want) {
		t.Errorf("change events = %+v", *events)
	}
	// Deleting it again is an honest failure, not a second success.
	if result, _ = runAppTool(t, tools, `{"name":"delete_library","library":"scratch"}`); result.Status != "failed" {
		t.Errorf("deleting a deleted library = %+v", result)
	}
}

func TestDeleteProjectTool(t *testing.T) {
	tools, events := appToolTestContext(t)
	library, project := deleteLibraryFixture(t, tools.Config.Storage, "Films", "Scratch")

	result, permission := runAppTool(t, tools, `{"name":"delete_project","project":"Scratch","library":"Films"}`)
	if result.Status != "completed" {
		t.Fatalf("result = %+v", result)
	}
	if _, err := os.Stat(filepath.Join(tools.Config.Storage.Libraries, library.ID, "projects", project.ID)); !os.IsNotExist(err) {
		t.Errorf("the project directory is still on disk (%v)", err)
	}
	if !strings.Contains(permission.ContentPreview, "Permanently deletes 1 conversation and 1 asset. There is no undo.") {
		t.Errorf("permission card detail = %q", permission.ContentPreview)
	}
	if want := ([]LibrariesChangedEvent{{Op: libraryChangeDeleted, LibraryID: library.ID, ProjectID: project.ID}}); !reflect.DeepEqual(*events, want) {
		t.Errorf("change events = %+v", *events)
	}
	// The library itself stays.
	if names := libraryNamesOnDisk(t, tools.Config.Storage); !reflect.DeepEqual(names, []string{"Films"}) {
		t.Errorf("libraries on disk = %q", names)
	}
}

// The delete tools only ever delete through the guarded hook. A context
// without one — no App wired — fails the call instead of deleting unguarded.
func TestDeleteToolsFailClosedWithoutTheGuardedHook(t *testing.T) {
	tools, _ := appToolTestContext(t)
	library, project := deleteLibraryFixture(t, tools.Config.Storage, "Scratch", "Drafts")
	tools.DeleteLibrary = nil
	tools.DeleteProject = nil
	for _, call := range []string{`{"name":"delete_library","library":"Scratch"}`, fmt.Sprintf(`{"name":"delete_project","project":%q}`, project.ID)} {
		result, _ := runAppTool(t, tools, call)
		if result.Status != "failed" || !strings.Contains(result.Error, "not available in this context") {
			t.Errorf("call %s = %+v, want a failure", call, result)
		}
	}
	if names := libraryNamesOnDisk(t, tools.Config.Storage); !reflect.DeepEqual(names, []string{"Scratch"}) {
		t.Errorf("libraries on disk = %q; nothing may be deleted without the guard", names)
	}
	if _, err := os.Stat(filepath.Join(tools.Config.Storage.Libraries, library.ID, "projects", project.ID)); err != nil {
		t.Errorf("the project is gone: %v", err)
	}
}

// The whole point, end to end: a chat message creates a library with a
// project in it. The scripted harness triages the ask onto create_library,
// the format-schema plan carries the open parameters flat, the tool writes
// the records, and the final model receives what actually happened.
func TestHarnessCreatesLibraryFromChatTurn(t *testing.T) {
	config := telemetryTestConfig(t)
	// telemetryTestConfig leaves the libraries dir to the merged default;
	// name it under the temp root so the test reads where the turn wrote.
	config.Storage.Libraries = filepath.Join(config.Storage.Root, "libraries")
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}
	if !strings.HasPrefix(config.Storage.Libraries, config.Storage.Root) {
		t.Fatalf("libraries dir %q is not under the temp root %q", config.Storage.Libraries, config.Storage.Root)
	}

	app := NewApp()
	var permissionEvents []ToolPermissionRequestEvent
	app.toolPermission = func(_ context.Context, event ToolPermissionRequestEvent) ToolPermissionDecision {
		permissionEvents = append(permissionEvents, event)
		return ToolPermissionDecision{Approved: true, Outcome: permissionOutcomeApproved}
	}
	nonStreamCalls := 0
	var triageSystem string
	var planFormat map[string]any
	var finalMessages []ChatMessage
	app.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/api/chat" {
			return notFoundResponse(), nil
		}
		var payload map[string]any
		data, _ := io.ReadAll(req.Body)
		if err := json.Unmarshal(data, &payload); err != nil {
			t.Fatalf("provider request body is not JSON: %v", err)
		}
		if payload["stream"] == false {
			nonStreamCalls++
			if raw, _ := payload["messages"].([]any); len(raw) > 0 {
				if first, _ := raw[0].(map[string]any); first["role"] == "system" {
					if nonStreamCalls == 1 {
						triageSystem, _ = first["content"].(string)
					}
				}
			}
			switch nonStreamCalls {
			case 1:
				decision := `{"needsTools":true,"responseMode":"text","toolTask":"create_library: create a library named Films with the project Horror in it","reason":"The user asked for a library."}`
				return jsonResponse(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(decision) + `},"done":true,"done_reason":"stop","prompt_eval_count":11,"eval_count":2}`), nil
			case 2:
				planFormat, _ = payload["format"].(map[string]any)
				plan := `{"brief":"Create the library and its project.","needsTools":true,"reason":"The user asked for a library with a project.","toolCalls":[{"name":"create_library","libraryName":"Films","projects":["Horror"]}]}`
				return jsonResponse(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(plan) + `},"done":true,"done_reason":"stop","prompt_eval_count":11,"eval_count":2}`), nil
			default:
				done := `{"brief":"The library and project exist now; report their ids.","needsTools":false,"reason":"Both records were created.","toolCalls":[]}`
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
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     http.Header{"Content-Type": []string{"application/x-ndjson"}},
		}, nil
	})

	app.runChatStream(context.Background(), "request-library", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Create a library called Films with a project named Horror in it."},
		},
	})

	// The records exist.
	libraries, err := listLibraries(config.Storage)
	if err != nil || len(libraries) != 1 || libraries[0].Name != "Films" || len(libraries[0].Projects) != 1 || libraries[0].Projects[0].Name != "Horror" {
		t.Fatalf("libraries after the turn = %+v (%v), want Films holding Horror", libraries, err)
	}

	// Triage learned the routing from the registry, and the plan grammar
	// carried the open parameters.
	if !strings.Contains(triageSystem, "- create_library: asking to create, make, or add a library") {
		t.Errorf("the triage prompt does not carry create_library's routing sentence")
	}
	items, _ := planFormat["properties"].(map[string]any)["toolCalls"].(map[string]any)["items"].(map[string]any)
	planProperties, _ := items["properties"].(map[string]any)
	if planProperties["libraryName"] == nil || planProperties["projects"] == nil {
		t.Errorf("the plan grammar does not free the open parameters: %v", planProperties)
	}

	// One approval card, naming the library and the project it creates.
	if len(permissionEvents) != 1 || permissionEvents[0].ToolName != "create_library" || permissionEvents[0].Title != "Create library" ||
		permissionEvents[0].Summary != `Create library "Films"` || !strings.Contains(permissionEvents[0].ContentPreview, "Horror") {
		t.Errorf("permission events = %+v", permissionEvents)
	}

	// The ledger records the call with its parameters flat, as the planner
	// wrote them.
	run := persistedHarnessRun(t, config, 1)
	steps, _ := run["steps"].([]any)
	toolStep := harnessStepByKind(t, steps, "tool_call")
	activities, _ := toolStep["tools"].([]any)
	if len(activities) != 1 {
		t.Fatalf("tool_call activities = %v, want one", activities)
	}
	activity, _ := activities[0].(map[string]any)
	if activity["name"] != "create_library" || activity["status"] != "completed" || activity["permission"] != permissionOutcomeApproved {
		t.Errorf("activity = %v", activity)
	}
	call, _ := json.Marshal(activity["call"])
	if string(call) != `{"libraryName":"Films","name":"create_library","projects":["Horror"]}` {
		t.Errorf("persisted call = %s, want the planner's flat parameters", call)
	}

	// The final model was told what actually happened, in the message stream.
	evidence := ""
	for _, message := range finalMessages {
		evidence += message.Content + "\n"
	}
	// The observation line is JSON, so the summary's quotes are escaped.
	if !strings.Contains(evidence, `created library \"Films\"`) || !strings.Contains(evidence, `\"Horror\" (proj_`) {
		t.Errorf("the final response request does not carry the tool's summary:\n%s", evidence)
	}
	if !strings.Contains(evidence, "Horror") {
		t.Errorf("the final response request does not name the created project")
	}
}

// A denied card means nothing was created: the tool result says so and the
// final model is told the call was not approved.
func TestHarnessRespectsDeniedLibraryCreation(t *testing.T) {
	config := telemetryTestConfig(t)
	config.Storage.Libraries = filepath.Join(config.Storage.Root, "libraries")
	if err := writeAppConfig(config); err != nil {
		t.Fatalf("writeAppConfig returned error: %v", err)
	}
	app := NewApp()
	app.toolPermission = func(_ context.Context, event ToolPermissionRequestEvent) ToolPermissionDecision {
		return ToolPermissionDecision{Outcome: permissionOutcomeDenied}
	}
	nonStreamCalls := 0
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
				return jsonResponse(`{"model":"harness-model","message":{"role":"assistant","content":"{\"needsTools\":true,\"responseMode\":\"text\",\"toolTask\":\"create_library\",\"reason\":\"r\"}"},"done":true,"done_reason":"stop"}`), nil
			case 2:
				plan := `{"brief":"b","needsTools":true,"reason":"r","toolCalls":[{"name":"create_library","libraryName":"Films"}]}`
				return jsonResponse(`{"model":"harness-model","message":{"role":"assistant","content":` + strconv.Quote(plan) + `},"done":true,"done_reason":"stop"}`), nil
			default:
				return jsonResponse(`{"model":"harness-model","message":{"role":"assistant","content":"{\"brief\":\"b\",\"needsTools\":false,\"reason\":\"r\",\"toolCalls\":[]}"},"done":true,"done_reason":"stop"}`), nil
			}
		}
		body := `{"model":"chat-box-model","message":{"role":"assistant","content":"Not done."},"done":false}` + "\n" +
			`{"model":"chat-box-model","done":true,"done_reason":"stop"}` + "\n"
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/x-ndjson"}}}, nil
	})

	app.runChatStream(context.Background(), "request-denied", ChatRequest{
		BaseURL: "http://ollama.test",
		Model:   "chat-box-model",
		Messages: []ChatMessage{
			{Role: "user", Content: "Create a library called Films."},
		},
	})

	if names := libraryNamesOnDisk(t, config.Storage); len(names) != 0 {
		t.Errorf("libraries on disk = %q; a denied call must create nothing", names)
	}
	run := persistedHarnessRun(t, config, 1)
	steps, _ := run["steps"].([]any)
	activities, _ := harnessStepByKind(t, steps, "tool_call")["tools"].([]any)
	if len(activities) != 1 {
		t.Fatalf("tool_call activities = %v", activities)
	}
	activity, _ := activities[0].(map[string]any)
	if activity["status"] != "denied" || activity["permission"] != permissionOutcomeDenied {
		t.Errorf("activity = %v, want a denied call", activity)
	}
}
