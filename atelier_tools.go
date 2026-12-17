package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/wailsapp/wails/v2/pkg/runtime"
)

// Atelier's own tools: the library/project tree the sidebar shows, driven
// from a chat message. A planner cannot see the sidebar, so before these
// existed "create a library with a project in it" could only be answered
// from knowledge — the reply described where to click. Each tool here is a
// declaration (defineTool): the parameter table is the whole contract, and
// the routing sentences ride the triage prompt while the tools are
// registered (HarnessToolRegistry.TriageHints).
//
// Containers are addressed by id or by name: a small planner rarely has the
// id, and it can always say "Films". A name that matches nothing, or more
// than one thing, comes back as an error listing the candidates — evidence
// the planner corrects from, never a guess.

// LibrariesChangedEvent is emitted after an app tool mutates the library
// tree, so the sidebar shows the change the moment the tool lands rather
// than when the turn ends (the chat:chunk refresh is the backstop).
type LibrariesChangedEvent struct {
	// Op is "created", "renamed", "notes", or "deleted".
	Op        string `json:"op"`
	LibraryID string `json:"libraryId"`
	// ProjectID names the project a project-scoped change touched.
	ProjectID string `json:"projectId,omitempty"`
}

const (
	libraryChangeCreated = "created"
	libraryChangeRenamed = "renamed"
	libraryChangeNotes   = "notes"
	libraryChangeDeleted = "deleted"
)

// emitLibrariesChangedEvent delivers a library-tree change to the UI.
// Advisory, unlike emitEditorLaunchEvent: the record is already on disk, so
// an undeliverable event (no Wails context — tests, early startup) costs only
// the early reveal.
func (a *App) emitLibrariesChangedEvent(event LibrariesChangedEvent) {
	if a.ctx == nil {
		return
	}
	runtime.EventsEmit(a.ctx, "atelier:libraries-changed", event)
}

// ToolLibrariesResult is list_libraries' evidence: the tree as the planner
// needs it — ids and names, and whether a project carries notes.
type ToolLibrariesResult struct {
	Libraries []ToolLibraryEntry `json:"libraries"`
}

type ToolLibraryEntry struct {
	ID       string             `json:"id"`
	Name     string             `json:"name"`
	Projects []ToolProjectEntry `json:"projects"`
}

type ToolProjectEntry struct {
	ID        string `json:"id"`
	LibraryID string `json:"libraryId"`
	Name      string `json:"name"`
	// Notes carries the project's instruction block, capped: the listing is
	// for identifying a project, not for reading a long block whole.
	Notes string `json:"notes,omitempty"`
}

const libraryListingNotesMaxChars = 200

func appToolSpecs() []ToolSpec {
	return []ToolSpec{
		{
			Name:        "list_libraries",
			Title:       "List libraries",
			Description: "Lists Atelier's libraries and the projects in each, with their ids and names. Use when the user asks what libraries or projects exist, or which projects a library has.",
			Triage:      "asking what libraries or projects exist, or which projects a library has",
			Risk:        HarnessToolRiskRead,
			Source:      toolSourceAtelier,
			Execute: func(_ context.Context, tools HarnessToolExecutionContext, _ HarnessToolCall) (any, string, error) {
				libraries, err := listLibraries(tools.Config.Storage)
				if err != nil {
					return nil, "", err
				}
				result := ToolLibrariesResult{Libraries: make([]ToolLibraryEntry, 0, len(libraries))}
				projects := 0
				for _, library := range libraries {
					entry := ToolLibraryEntry{ID: library.ID, Name: library.Name, Projects: []ToolProjectEntry{}}
					for _, project := range library.Projects {
						entry.Projects = append(entry.Projects, ToolProjectEntry{
							ID:        project.ID,
							LibraryID: project.LibraryID,
							Name:      project.Name,
							Notes:     truncateRunesEllipsis(project.Notes, libraryListingNotesMaxChars, ""),
						})
					}
					projects += len(entry.Projects)
					result.Libraries = append(result.Libraries, entry)
				}
				return result, fmt.Sprintf("listed %d %s with %d %s", len(libraries), countNoun(len(libraries), "library", "libraries"), projects, countNoun(projects, "project", "projects")), nil
			},
		},
		{
			Name:        "create_library",
			Title:       "Create library",
			Description: "Creates a library in Atelier's sidebar — the container above projects — and optionally the named projects inside it. Use when the user asks to create, make, or add a library.",
			Triage:      "asking to create, make, or add a library (with or without projects to put in it)",
			Risk:        HarnessToolRiskWrite,
			Source:      toolSourceAtelier,
			Params: []ToolParam{
				{Name: "libraryName", Type: ToolParamString, Description: "The new library's name.", Required: true, Example: "Films"},
				{Name: "projects", Type: ToolParamStringList, Description: "Projects to create inside the new library, in order.", Example: `["Horror","Comedy"]`},
			},
			Permission: func(_ HarnessToolExecutionContext, call HarnessToolCall) (string, string) {
				projects := call.StringListParam("projects")
				if len(projects) == 0 {
					return fmt.Sprintf("Create library %q", call.StringParam("libraryName")), ""
				}
				return fmt.Sprintf("Create library %q", call.StringParam("libraryName")), fmt.Sprintf("Also creates %d %s: %s", len(projects), countNoun(len(projects), "project", "projects"), strings.Join(projects, ", "))
			},
			Execute: func(_ context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
				storage := tools.Config.Storage
				name, err := requireContainerName(call.StringParam("libraryName"), "library")
				if err != nil {
					return nil, "", err
				}
				if existing, taken := libraryNameTaken(storage, name); taken {
					return nil, "", fmt.Errorf("a library named %q already exists (%s) — create projects in it with create_project, or choose another name", existing.Name, existing.ID)
				}
				library, err := createLibrary(storage, name)
				if err != nil {
					return nil, "", err
				}
				created := make([]ProjectSummary, 0)
				for _, projectName := range call.StringListParam("projects") {
					project, err := createNamedProject(storage, library.ID, projectName)
					if err != nil {
						notifyLibrariesChanged(tools, LibrariesChangedEvent{Op: libraryChangeCreated, LibraryID: library.ID})
						return library, "", fmt.Errorf("the library was created, but project %q could not be: %w", projectName, err)
					}
					created = append(created, project)
				}
				library.Projects = created
				notifyLibrariesChanged(tools, LibrariesChangedEvent{Op: libraryChangeCreated, LibraryID: library.ID})
				return library, summarizeCreatedLibrary(library), nil
			},
		},
		{
			Name:        "create_project",
			Title:       "Create project",
			Description: "Creates a project inside a library. library is the library's name or id; a library an earlier call in this round created resolves by name. Use when the user asks to create, make, or add a project.",
			Triage:      "asking to create, make, or add a project",
			Risk:        HarnessToolRiskWrite,
			Source:      toolSourceAtelier,
			Params: []ToolParam{
				{Name: "library", Type: ToolParamString, Description: "The library to create the project in: its name or id (lib_…).", Required: true, Example: "Films"},
				{Name: "projectName", Type: ToolParamString, Description: "The new project's name.", Required: true, Example: "Horror"},
			},
			Permission: func(_ HarnessToolExecutionContext, call HarnessToolCall) (string, string) {
				return fmt.Sprintf("Create project %q in %s", call.StringParam("projectName"), call.StringParam("library")), ""
			},
			Execute: func(_ context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
				storage := tools.Config.Storage
				library, err := resolveLibraryRef(storage, call.StringParam("library"))
				if err != nil {
					return nil, "", err
				}
				project, err := createNamedProject(storage, library.ID, call.StringParam("projectName"))
				if err != nil {
					return nil, "", err
				}
				notifyLibrariesChanged(tools, LibrariesChangedEvent{Op: libraryChangeCreated, LibraryID: library.ID, ProjectID: project.ID})
				return project, fmt.Sprintf("created project %q (%s) in library %q", project.Name, project.ID, library.Name), nil
			},
		},
		{
			Name:        "rename_library",
			Title:       "Rename library",
			Description: "Renames a library. library is its current name or id. Use when the user asks to rename a library.",
			Triage:      "asking to rename a library",
			Risk:        HarnessToolRiskWrite,
			Source:      toolSourceAtelier,
			Params: []ToolParam{
				{Name: "library", Type: ToolParamString, Description: "The library to rename: its current name or id (lib_…).", Required: true, Example: "Films"},
				{Name: "newName", Type: ToolParamString, Description: "The new name.", Required: true, Example: "Archive"},
			},
			Permission: func(_ HarnessToolExecutionContext, call HarnessToolCall) (string, string) {
				return fmt.Sprintf("Rename library %q to %q", call.StringParam("library"), call.StringParam("newName")), ""
			},
			Execute: func(_ context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
				storage := tools.Config.Storage
				library, err := resolveLibraryRef(storage, call.StringParam("library"))
				if err != nil {
					return nil, "", err
				}
				name, err := requireContainerName(call.StringParam("newName"), "library")
				if err != nil {
					return nil, "", err
				}
				if existing, taken := libraryNameTaken(storage, name); taken && existing.ID != library.ID {
					return nil, "", fmt.Errorf("a library named %q already exists (%s)", existing.Name, existing.ID)
				}
				renamed, err := renameLibrary(storage, library.ID, name)
				if err != nil {
					return nil, "", err
				}
				notifyLibrariesChanged(tools, LibrariesChangedEvent{Op: libraryChangeRenamed, LibraryID: library.ID})
				return renamed, fmt.Sprintf("renamed library %q to %q", library.Name, renamed.Name), nil
			},
		},
		{
			Name:        "rename_project",
			Title:       "Rename project",
			Description: "Renames a project. project is its current name or id; library (its name or id) picks which library when two projects share the name. Use when the user asks to rename a project.",
			Triage:      "asking to rename a project",
			Risk:        HarnessToolRiskWrite,
			Source:      toolSourceAtelier,
			Params: []ToolParam{
				{Name: "project", Type: ToolParamString, Description: "The project to rename: its current name or id (proj_…).", Required: true, Example: "Horror"},
				{Name: "newName", Type: ToolParamString, Description: "The new name.", Required: true, Example: "Thriller"},
				{Name: "library", Type: ToolParamString, Description: "The project's library when its name alone is ambiguous: the library's name or id.", Example: "Films"},
			},
			Permission: func(_ HarnessToolExecutionContext, call HarnessToolCall) (string, string) {
				return fmt.Sprintf("Rename project %q to %q", call.StringParam("project"), call.StringParam("newName")), ""
			},
			Execute: func(_ context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
				storage := tools.Config.Storage
				project, err := resolveProjectRef(storage, call.StringParam("project"), call.StringParam("library"))
				if err != nil {
					return nil, "", err
				}
				name, err := requireContainerName(call.StringParam("newName"), "project")
				if err != nil {
					return nil, "", err
				}
				if existing, taken := projectNameTaken(storage, project.LibraryID, name); taken && existing.ID != project.ID {
					return nil, "", fmt.Errorf("this library already has a project named %q (%s)", existing.Name, existing.ID)
				}
				renamed, err := renameProject(storage, project.ID, name)
				if err != nil {
					return nil, "", err
				}
				notifyLibrariesChanged(tools, LibrariesChangedEvent{Op: libraryChangeRenamed, LibraryID: project.LibraryID, ProjectID: project.ID})
				return renamed, fmt.Sprintf("renamed project %q to %q", project.Name, renamed.Name), nil
			},
		},
		{
			Name:        "set_project_notes",
			Title:       "Set project notes",
			Description: "Replaces a project's standing instructions — the notes Atelier applies to every chat in that project. notes is the whole new block; clear: true removes them instead. Use when the user asks to set, write, change, or clear a project's notes or instructions.",
			Triage:      "asking to set, write, change, or clear a project's notes or standing instructions",
			Risk:        HarnessToolRiskWrite,
			Source:      toolSourceAtelier,
			Params: []ToolParam{
				{Name: "project", Type: ToolParamString, Description: "The project: its name or id (proj_…).", Required: true, Example: "Horror"},
				{Name: "notes", Type: ToolParamString, Description: "The complete new instruction block.", Example: "Always render video at 9:16."},
				// No Example on clear: the catalog example shows one valid call,
				// and notes with clear is not one. The Description names it.
				{Name: "clear", Type: ToolParamBoolean, Description: "True to remove the project's notes instead of replacing them."},
				{Name: "library", Type: ToolParamString, Description: "The project's library when its name alone is ambiguous: the library's name or id.", Example: "Films"},
			},
			// An omitted notes must never read as "erase them": exactly one of
			// notes and clear has to be stated.
			Validate: func(prefix string, call HarnessToolCall) []string {
				notes := strings.TrimSpace(call.StringParam("notes"))
				switch {
				case call.BoolParam("clear") && notes != "":
					return []string{prefix + ".notes and .clear are alternatives — pass the new notes or clear: true, not both for set_project_notes"}
				case !call.BoolParam("clear") && notes == "":
					return []string{prefix + ".notes is required for set_project_notes unless clear is true"}
				}
				return nil
			},
			Permission: func(_ HarnessToolExecutionContext, call HarnessToolCall) (string, string) {
				if call.BoolParam("clear") {
					return fmt.Sprintf("Clear the notes of project %q", call.StringParam("project")), ""
				}
				return fmt.Sprintf("Replace the notes of project %q", call.StringParam("project")), strings.TrimSpace(call.StringParam("notes"))
			},
			Execute: func(_ context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
				storage := tools.Config.Storage
				project, err := resolveProjectRef(storage, call.StringParam("project"), call.StringParam("library"))
				if err != nil {
					return nil, "", err
				}
				notes := strings.TrimSpace(call.StringParam("notes"))
				if call.BoolParam("clear") {
					notes = ""
				}
				updated, err := setProjectNotes(storage, project.ID, notes)
				if err != nil {
					return nil, "", err
				}
				notifyLibrariesChanged(tools, LibrariesChangedEvent{Op: libraryChangeNotes, LibraryID: project.LibraryID, ProjectID: project.ID})
				if updated.Notes == "" {
					return updated, fmt.Sprintf("cleared the notes of project %q", updated.Name), nil
				}
				return updated, fmt.Sprintf("replaced the notes of project %q (%d characters)", updated.Name, len([]rune(updated.Notes))), nil
			},
		},
		{
			Name:        "delete_library",
			Title:       "Delete library",
			Description: "Permanently deletes a library with its projects and every chat in them — there is no undo. Use only when the user asks to delete or remove a library.",
			Triage:      "asking to delete or remove a library",
			Risk:        HarnessToolRiskWrite,
			Source:      toolSourceAtelier,
			Params: []ToolParam{
				{Name: "library", Type: ToolParamString, Description: "The library to delete: its name or id (lib_…).", Required: true, Example: "Scratch"},
			},
			Permission: func(tools HarnessToolExecutionContext, call HarnessToolCall) (string, string) {
				summary := fmt.Sprintf("Delete library %q", call.StringParam("library"))
				library, err := resolveLibraryRef(tools.Config.Storage, call.StringParam("library"))
				if err != nil {
					return summary, ""
				}
				return fmt.Sprintf("Delete library %q", library.Name), describeLibraryBlast(tools.Config.Storage, library)
			},
			Execute: func(_ context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
				library, err := resolveLibraryRef(tools.Config.Storage, call.StringParam("library"))
				if err != nil {
					return nil, "", err
				}
				if tools.DeleteLibrary == nil {
					return nil, "", errors.New("deleting a library is not available in this context")
				}
				result, err := tools.DeleteLibrary(tools.Config.Storage, library.ID)
				if err != nil {
					return nil, "", err
				}
				notifyLibrariesChanged(tools, LibrariesChangedEvent{Op: libraryChangeDeleted, LibraryID: library.ID})
				return ToolDeletedContainer{Name: library.Name, Library: &result}, fmt.Sprintf("deleted library %q with %d %s and %d %s", library.Name, result.DeletedProjects, countNoun(result.DeletedProjects, "project", "projects"), result.DeletedConversations, countNoun(result.DeletedConversations, "conversation", "conversations")), nil
			},
		},
		{
			Name:        "delete_project",
			Title:       "Delete project",
			Description: "Permanently deletes a project with every chat in it — there is no undo. Use only when the user asks to delete or remove a project.",
			Triage:      "asking to delete or remove a project",
			Risk:        HarnessToolRiskWrite,
			Source:      toolSourceAtelier,
			Params: []ToolParam{
				{Name: "project", Type: ToolParamString, Description: "The project to delete: its name or id (proj_…).", Required: true, Example: "Scratch"},
				{Name: "library", Type: ToolParamString, Description: "The project's library when its name alone is ambiguous: the library's name or id.", Example: "Films"},
			},
			Permission: func(tools HarnessToolExecutionContext, call HarnessToolCall) (string, string) {
				summary := fmt.Sprintf("Delete project %q", call.StringParam("project"))
				project, err := resolveProjectRef(tools.Config.Storage, call.StringParam("project"), call.StringParam("library"))
				if err != nil {
					return summary, ""
				}
				return fmt.Sprintf("Delete project %q", project.Name), describeProjectBlast(tools.Config.Storage, project)
			},
			Execute: func(_ context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
				project, err := resolveProjectRef(tools.Config.Storage, call.StringParam("project"), call.StringParam("library"))
				if err != nil {
					return nil, "", err
				}
				if tools.DeleteProject == nil {
					return nil, "", errors.New("deleting a project is not available in this context")
				}
				result, err := tools.DeleteProject(tools.Config.Storage, project.ID)
				if err != nil {
					return nil, "", err
				}
				notifyLibrariesChanged(tools, LibrariesChangedEvent{Op: libraryChangeDeleted, LibraryID: project.LibraryID, ProjectID: project.ID})
				return ToolDeletedContainer{Name: project.Name, Project: &result}, fmt.Sprintf("deleted project %q with %d %s", project.Name, result.DeletedConversations, countNoun(result.DeletedConversations, "conversation", "conversations")), nil
			},
		},
	}
}

// ToolDeletedContainer is a delete tool's evidence: what was removed.
type ToolDeletedContainer struct {
	Name    string               `json:"name"`
	Library *DeleteLibraryResult `json:"library,omitempty"`
	Project *DeleteProjectResult `json:"project,omitempty"`
}

// appToolDefinitions builds Atelier's own tools — the library tree (appToolSpecs)
// and the authoring pair (authorToolSpecs, author_tools.go). A broken declaration costs
// only itself — it comes back as a load error the registry records, never a
// panic at registry build — which TestAppToolDefinitionsAreValid pins to none.
func appToolDefinitions() ([]HarnessToolDefinition, []string) {
	specs := append(appToolSpecs(), authorToolSpecs()...)
	definitions := make([]HarnessToolDefinition, 0, len(specs))
	var problems []string
	for _, spec := range specs {
		definition, err := defineTool(spec)
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		definitions = append(definitions, definition)
	}
	return definitions, problems
}

func notifyLibrariesChanged(tools HarnessToolExecutionContext, event LibrariesChangedEvent) {
	if tools.LibrariesChanged != nil {
		tools.LibrariesChanged(event)
	}
}

func countNoun(count int, singular, plural string) string {
	if count == 1 {
		return singular
	}
	return plural
}

func summarizeCreatedLibrary(library LibrarySummary) string {
	if len(library.Projects) == 0 {
		return fmt.Sprintf("created library %q (%s)", library.Name, library.ID)
	}
	names := make([]string, 0, len(library.Projects))
	for _, project := range library.Projects {
		names = append(names, fmt.Sprintf("%q (%s)", project.Name, project.ID))
	}
	return fmt.Sprintf("created library %q (%s) with %s", library.Name, library.ID, strings.Join(names, ", "))
}

// createNamedProject creates a project under a normalized name, refusing a
// name the library already uses: a tool-created "Horror (2)" beside "Horror"
// would be a surprise, not a convenience.
func createNamedProject(storage ConfigStorage, libraryID, name string) (ProjectSummary, error) {
	normalizedName, err := requireContainerName(name, "project")
	if err != nil {
		return ProjectSummary{}, err
	}
	if existing, taken := projectNameTaken(storage, libraryID, normalizedName); taken {
		return ProjectSummary{}, fmt.Errorf("this library already has a project named %q (%s)", existing.Name, existing.ID)
	}
	return createProject(storage, libraryID, normalizedName)
}

// libraryNameTaken reports whether a library already carries this name,
// comparing the way the sidebar compares: case-insensitively, on normalized
// names.
func libraryNameTaken(storage ConfigStorage, name string) (Library, bool) {
	libraries, err := listLibraryRecords(storage)
	if err != nil {
		return Library{}, false
	}
	for _, library := range libraries {
		if strings.EqualFold(normalizeContainerName(library.Name), normalizeContainerName(name)) {
			return library, true
		}
	}
	return Library{}, false
}

func projectNameTaken(storage ConfigStorage, libraryID, name string) (Project, bool) {
	projects, err := listProjectRecords(storage, libraryID)
	if err != nil {
		return Project{}, false
	}
	for _, project := range projects {
		if strings.EqualFold(normalizeContainerName(project.Name), normalizeContainerName(name)) {
			return project, true
		}
	}
	return Project{}, false
}

// resolveLibraryRef finds a library by id (lib_…) or by name. A name that
// matches nothing lists what does exist; one that matches several lists the
// candidates with their ids — a duplicate name is a state the sidebar allows,
// so the planner must disambiguate rather than have one picked for it.
func resolveLibraryRef(storage ConfigStorage, ref string) (Library, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return Library{}, errors.New("a library is required — its name or id")
	}
	if strings.HasPrefix(ref, "lib_") {
		return findLibrary(storage, ref)
	}
	libraries, err := listLibraryRecords(storage)
	if err != nil {
		return Library{}, err
	}
	sort.Slice(libraries, func(i, j int) bool {
		return lessByName(libraries[i].Name, libraries[i].ID, libraries[j].Name, libraries[j].ID)
	})
	var matches []Library
	for _, library := range libraries {
		if strings.EqualFold(normalizeContainerName(library.Name), normalizeContainerName(ref)) {
			matches = append(matches, library)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		if len(libraries) == 0 {
			return Library{}, fmt.Errorf("no library named %q exists — Atelier has no libraries yet", ref)
		}
		return Library{}, fmt.Errorf("no library named %q exists (libraries: %s)", ref, describeLibraryNames(libraries))
	}
	return Library{}, fmt.Errorf("%q matches %d libraries — name one by id: %s", ref, len(matches), describeLibraryNames(matches))
}

// resolveProjectRef finds a project by id (proj_…), or by name — within
// libraryRef when given, otherwise by a name unique across every library.
func resolveProjectRef(storage ConfigStorage, projectRef, libraryRef string) (Project, error) {
	projectRef = strings.TrimSpace(projectRef)
	if projectRef == "" {
		return Project{}, errors.New("a project is required — its name or id")
	}
	if strings.HasPrefix(projectRef, "proj_") {
		project, _, err := findProject(storage, projectRef)
		return project, err
	}
	if strings.TrimSpace(libraryRef) != "" {
		library, err := resolveLibraryRef(storage, libraryRef)
		if err != nil {
			return Project{}, err
		}
		return projectByName(storage, library, projectRef)
	}
	libraries, err := listLibraryRecords(storage)
	if err != nil {
		return Project{}, err
	}
	sort.Slice(libraries, func(i, j int) bool {
		return lessByName(libraries[i].Name, libraries[i].ID, libraries[j].Name, libraries[j].ID)
	})
	var matches []Project
	var listing []string
	for _, library := range libraries {
		projects, err := listProjectRecords(storage, library.ID)
		if err != nil {
			continue
		}
		projects = sortProjects(projects)
		for _, project := range projects {
			listing = append(listing, fmt.Sprintf("%q in %q (%s)", project.Name, library.Name, project.ID))
			if strings.EqualFold(normalizeContainerName(project.Name), normalizeContainerName(projectRef)) {
				matches = append(matches, project)
			}
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		if len(listing) == 0 {
			return Project{}, fmt.Errorf("no project named %q exists — Atelier has no projects yet", projectRef)
		}
		return Project{}, fmt.Errorf("no project named %q exists (projects: %s)", projectRef, strings.Join(listing, "; "))
	}
	return Project{}, fmt.Errorf("%q matches %d projects — name one by id, or name its library too: %s", projectRef, len(matches), describeProjects(matches))
}

func projectByName(storage ConfigStorage, library Library, name string) (Project, error) {
	projects, err := listProjectRecords(storage, library.ID)
	if err != nil {
		return Project{}, err
	}
	projects = sortProjects(projects)
	for _, project := range projects {
		if strings.EqualFold(normalizeContainerName(project.Name), normalizeContainerName(name)) {
			return project, nil
		}
	}
	if len(projects) == 0 {
		return Project{}, fmt.Errorf("library %q has no project named %q — it has no projects yet", library.Name, name)
	}
	return Project{}, fmt.Errorf("library %q has no project named %q (its projects: %s)", library.Name, name, describeProjects(projects))
}

// sortProjects orders projects by name — the sidebar's order — because the
// record listing comes back in directory order, which is by (random) id. A
// candidate list a planner reads should read the same twice.
func sortProjects(projects []Project) []Project {
	sort.Slice(projects, func(i, j int) bool {
		return lessByName(projects[i].Name, projects[i].ID, projects[j].Name, projects[j].ID)
	})
	return projects
}

func describeLibraryNames(libraries []Library) string {
	names := make([]string, 0, len(libraries))
	for _, library := range libraries {
		names = append(names, fmt.Sprintf("%q (%s)", library.Name, library.ID))
	}
	return strings.Join(names, ", ")
}

func describeProjects(projects []Project) string {
	projects = sortProjects(projects)
	names := make([]string, 0, len(projects))
	for _, project := range projects {
		names = append(names, fmt.Sprintf("%q (%s)", project.Name, project.ID))
	}
	return strings.Join(names, ", ")
}

// describeLibraryBlast states what deleting a library removes, for the
// approval card — the counts the sidebar's own confirm shows.
func describeLibraryBlast(storage ConfigStorage, library Library) string {
	projectIDs, err := libraryProjectIDs(storage, library.ID)
	if err != nil {
		return ""
	}
	dirs, assets, err := projectConversationDirs(storage, projectIDs)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("Permanently deletes %d %s, %d %s, and %d %s. There is no undo.",
		len(projectIDs), countNoun(len(projectIDs), "project", "projects"),
		len(dirs), countNoun(len(dirs), "conversation", "conversations"),
		assets, countNoun(assets, "asset", "assets"))
}

func describeProjectBlast(storage ConfigStorage, project Project) string {
	dirs, assets, err := projectConversationDirs(storage, map[string]bool{project.ID: true})
	if err != nil {
		return ""
	}
	return fmt.Sprintf("Permanently deletes %d %s and %d %s. There is no undo.",
		len(dirs), countNoun(len(dirs), "conversation", "conversations"),
		assets, countNoun(assets, "asset", "assets"))
}
