package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// The authoring tools: save_skill and save_tool let a chat turn extend the
// harness itself — a reusable instruction file, or a command-backed tool —
// the way a user would by hand. Each writes the file its loader reads, and
// proves the file through that loader BEFORE it lands: the candidate is
// staged and run through readSkillIndexEntry or loadToolPackFile, so a file
// that would not load is refused with the loader's own error instead of being
// written and then skipped on every later turn. What it saves joins the next
// turn (the skill index and the tool registry are re-read per turn), which
// the summary says so the reply can.
//
// A name already taken is refused, never replaced silently: a tool pack never
// overrides a compiled tool, and a same-named skill elsewhere would shadow
// (or be shadowed by) the new one. overwrite:true replaces only the file at
// the exact target path.

const (
	authorScopeGlobal    = "global"
	authorScopeWorkspace = "workspace"
	// skillDescriptionMax bounds a saved skill's description: every skill's
	// description rides the selector prompt on every turn.
	skillDescriptionMax = 500
)

var (
	skillNamePattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	skillNameSeparator  = regexp.MustCompile(`[_\s]+`)
	skillNameStrayChars = regexp.MustCompile(`[^a-z0-9-]`)
	toolNameSeparator   = regexp.MustCompile(`[-\s]+`)
	// toolSaveParamTypes is what a saved tool's parameter may be — the
	// scalar and list shapes a pack declares (objectList needs item fields,
	// which the one-line paramSpecs row does not carry).
	toolSaveParamTypes = []string{"string", "integer", "number", "boolean", "stringList"}
)

// ToolSavedDoc is a save tool's evidence: the file it wrote.
type ToolSavedDoc struct {
	Kind  string `json:"kind"`
	Name  string `json:"name"`
	Path  string `json:"path"`
	Scope string `json:"scope"`
	// Replaced says an existing file was overwritten.
	Replaced bool `json:"replaced,omitempty"`
	Bytes    int  `json:"bytes"`
	// Params names a saved tool's parameters, for the reply to say them.
	Params []string `json:"params,omitempty"`
}

func authorToolSpecs() []ToolSpec {
	return []ToolSpec{
		{
			Name:        "save_skill",
			Title:       "Save skill",
			Description: "Saves a SKILL.md — a reusable instruction file the harness selects per turn when its description fits the request. Use when the user asks to save, remember, or turn something into a skill. scope is global (~/.atelier/skills) or workspace (the conversation's .agents/skills). The skill is selectable from the next turn.",
			Triage:      "asking to save, remember, or turn instructions into a skill (a SKILL.md)",
			Risk:        HarnessToolRiskWrite,
			Source:      toolSourceAtelier,
			Params: []ToolParam{
				{Name: "skillName", Type: ToolParamString, Description: "The skill's name: lowercase words joined by hyphens.", Required: true, Example: "screenplay-format"},
				{Name: "description", Type: ToolParamString, Description: "One sentence on when the skill applies — what the harness matches a request against.", Required: true, Example: "Formats a scene as a screenplay."},
				{Name: "body", Type: ToolParamString, Description: "The instructions, in markdown.", Required: true, Example: "Use INT./EXT. scene headings, action lines in the present tense, and centered character names."},
				{Name: "scope", Type: ToolParamString, Description: "global saves it for every conversation; workspace only for this one.", Enum: []string{authorScopeGlobal, authorScopeWorkspace}, Example: `"global"`},
			},
			Permission: func(_ HarnessToolExecutionContext, call HarnessToolCall) (string, string) {
				content := renderSkillFile(strings.TrimSpace(call.StringParam("skillName")), call.StringParam("description"), call.StringParam("body"))
				return fmt.Sprintf("Save skill %q", strings.TrimSpace(call.StringParam("skillName"))), previewToolContent(content)
			},
			Validate: func(prefix string, call HarnessToolCall) []string {
				var problems []string
				if _, err := normalizeSkillName(call.StringParam("skillName")); err != nil {
					problems = append(problems, prefix+"."+err.Error()+" for save_skill")
				}
				if len([]rune(strings.TrimSpace(call.StringParam("description")))) > skillDescriptionMax {
					problems = append(problems, fmt.Sprintf("%s.description is over %d characters for save_skill — the skill selector reads it for every skill on every turn", prefix, skillDescriptionMax))
				}
				if size := len(renderSkillFile("x", call.StringParam("description"), call.StringParam("body"))); size > skillBodyReadLimit {
					problems = append(problems, fmt.Sprintf("%s.body would make a SKILL.md of %d bytes; the limit is %d for save_skill", prefix, size, skillBodyReadLimit))
				}
				return problems
			},
			Execute: func(_ context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
				return saveSkill(tools, call)
			},
		},
		{
			Name:        "save_tool",
			Title:       "Save tool",
			Description: "Saves a tool pack — a JSON file that adds a command-backed tool to chat, callable from the next turn (every call asks for approval). Use when the user asks to save, create, or add a tool. paramSpecs lists its parameters, one row each. runCommand is what it runs — a script path relative to the saved file, or a name on PATH — and must already exist: write the script into <workspace>/.atelier/tools first. A {param} in runArgs receives that parameter's value; with no runArgs the command reads the parameters as JSON on stdin.",
			Triage:      "asking to save, create, or add a tool (a command the chat can run)",
			Risk:        HarnessToolRiskWrite,
			Source:      toolSourceAtelier,
			Params: []ToolParam{
				{Name: "toolName", Type: ToolParamString, Description: "The tool's name: snake_case.", Required: true, Example: "wordcount"},
				{Name: "title", Type: ToolParamString, Description: "Short human name, shown on the approval card.", Required: true, Example: "Count words"},
				{Name: "description", Type: ToolParamString, Description: "What it does and when to call it, in a sentence.", Required: true, Example: "Counts the words in a text."},
				{Name: "paramSpecs", Type: ToolParamObjectList, Description: "The tool's parameters: name, type (string unless told otherwise; integer, number, boolean, stringList), required, description, example.",
					Fields: []ToolParamField{
						{Name: "name", Type: ToolParamString, Required: true},
						{Name: "type", Type: ToolParamString, Enum: toolSaveParamTypes},
						{Name: "required", Type: ToolParamBoolean},
						{Name: "description", Type: ToolParamString},
						{Name: "example", Type: ToolParamString},
					},
					Example: `[{"name":"text","type":"string","required":true,"description":"The text to count.","example":"one two three"}]`},
				{Name: "runCommand", Type: ToolParamString, Description: "The command to run, without arguments.", Required: true, Example: "./count.sh"},
				{Name: "runArgs", Type: ToolParamStringList, Description: "The command's arguments; {param} stands for one.", Example: `["{text}"]`},
				{Name: "triage", Type: ToolParamString, Description: "Which requests route to this tool, in one sentence."},
				{Name: "scope", Type: ToolParamString, Description: "global saves it for every conversation; workspace only for this one.", Enum: []string{authorScopeGlobal, authorScopeWorkspace}, Example: `"workspace"`},
			},
			Permission: func(_ HarnessToolExecutionContext, call HarnessToolCall) (string, string) {
				spec, problem := toolPackSpecFromCall(call)
				detail := problem
				if problem == "" {
					detail = renderToolPackFile(spec)
				}
				return fmt.Sprintf("Save tool %q", strings.TrimSpace(call.StringParam("toolName"))), previewToolContent(detail)
			},
			Validate: func(prefix string, call HarnessToolCall) []string {
				var problems []string
				if _, err := normalizeToolName(call.StringParam("toolName")); err != nil {
					problems = append(problems, prefix+"."+err.Error()+" for save_tool")
				}
				if _, problem := toolPackSpecFromCall(call); problem != "" {
					problems = append(problems, prefix+"."+problem+" for save_tool")
				}
				return problems
			},
			Execute: func(_ context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
				return saveTool(tools, call)
			},
		},
	}
}

// normalizeSkillName folds what a planner writes for a skill name onto the
// directory-safe form the skill index expects (lowercase words joined by
// hyphens): case, underscores, and whitespace are folded; anything else
// stray is dropped, and a name left empty or malformed is an error saying
// the form.
func normalizeSkillName(raw string) (string, error) {
	name := strings.ToLower(strings.TrimSpace(raw))
	name = skillNameSeparator.ReplaceAllString(name, "-")
	name = skillNameStrayChars.ReplaceAllString(name, "")
	name = strings.Trim(name, "-")
	if !skillNamePattern.MatchString(name) {
		return "", errors.New("skillName must be lowercase words joined by hyphens (screenplay-format)")
	}
	return name, nil
}

// normalizeToolName is the tool-name counterpart: a tool's name is
// snake_case (defineTool's rule), so hyphens and spaces fold to underscores.
func normalizeToolName(raw string) (string, error) {
	name := strings.ToLower(strings.TrimSpace(raw))
	name = strings.Trim(toolNameSeparator.ReplaceAllString(name, "_"), "_")
	if !toolNamePattern.MatchString(name) || len(name) > 48 {
		return "", errors.New("toolName must be snake_case (word_count) and at most 48 characters")
	}
	return name, nil
}

// renderSkillFile is the SKILL.md a save writes: the frontmatter the index
// reads (name and description — parseSkillFrontmatter splits each line on
// its first colon), then the body.
func renderSkillFile(name, description, body string) string {
	var buffer bytes.Buffer
	buffer.WriteString("---\nname: ")
	buffer.WriteString(name)
	buffer.WriteString("\ndescription: ")
	buffer.WriteString(strings.Join(strings.Fields(description), " "))
	buffer.WriteString("\n---\n\n")
	buffer.WriteString(strings.TrimSpace(body))
	buffer.WriteString("\n")
	return buffer.String()
}

// toolPackSpecFromCall builds the pack a save_tool call describes. A problem
// here is one the call can fix (a parameter row without a name); the
// loader's own rules run on the result at save time.
func toolPackSpecFromCall(call HarnessToolCall) (toolPackSpec, string) {
	spec := toolPackSpec{
		Name:        strings.TrimSpace(call.StringParam("toolName")),
		Title:       strings.TrimSpace(call.StringParam("title")),
		Description: strings.TrimSpace(call.StringParam("description")),
		Triage:      strings.TrimSpace(call.StringParam("triage")),
		Run:         toolPackRun{Command: strings.TrimSpace(call.StringParam("runCommand")), Args: call.StringListParam("runArgs")},
	}
	for index, row := range call.ObjectListParam("paramSpecs") {
		name := strings.TrimSpace(authorStringValue(row["name"]))
		if name == "" {
			return toolPackSpec{}, fmt.Sprintf("paramSpecs[%d] has no name", index)
		}
		param := toolPackParam{
			Name:        name,
			Type:        strings.TrimSpace(authorStringValue(row["type"])),
			Description: strings.TrimSpace(authorStringValue(row["description"])),
			Required:    authorBoolValue(row["required"]),
			Example:     strings.TrimSpace(authorStringValue(row["example"])),
		}
		if param.Type == "" {
			param.Type = string(ToolParamString)
		}
		if param.Required && param.Example == "" {
			param.Example = derivedToolParamExample(param.Name, param.Type)
		}
		spec.Params = append(spec.Params, param)
	}
	return spec, ""
}

// derivedToolParamExample is the example save_tool writes for a required
// parameter whose row carried none. A user asking to save a tool does not
// supply examples — a real turn wrote the whole row (name, type, description)
// and left it out — and defineTool refuses a required parameter without one,
// so the save failed on a documentation detail. The placeholder says it is
// one and teaches the type, which is all the catalog example is for.
func derivedToolParamExample(name string, typ string) string {
	switch ToolParamType(typ) {
	case ToolParamInteger, ToolParamNumber:
		return "1"
	case ToolParamBoolean:
		return "true"
	case ToolParamStringList:
		return `["` + derivedToolParamExample(name, string(ToolParamString)) + `"]`
	default:
		return "example " + name
	}
}

// renderToolPackFile is the JSON a save writes — indented, since a person
// edits these by hand.
func renderToolPackFile(spec toolPackSpec) string {
	data, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return ""
	}
	return string(data) + "\n"
}

func authorStringValue(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case nil:
		return ""
	default:
		return fmt.Sprint(typed)
	}
}

// authorBoolValue reads a parameter row's required flag; a loose planner
// may spell it as a string.
func authorBoolValue(value any) bool {
	switch typed := value.(type) {
	case bool:
		return typed
	case string:
		return strings.EqualFold(strings.TrimSpace(typed), "true")
	default:
		return false
	}
}

// skillSaveRoot is the directory a saved skill lands in for its scope: the
// first global root the index reads (~/.atelier/skills), or the workspace's
// own, which shadows it.
func skillSaveRoot(scope, workspace string) (string, error) {
	if scope != authorScopeWorkspace {
		return defaultSkillRoots()[0], nil
	}
	ws := normalizeStoragePath(workspace)
	if ws == "" {
		return "", errors.New("scope \"workspace\" needs a conversation workspace, and this conversation has none — use scope \"global\"")
	}
	return filepath.Join(ws, ".agents", "skills"), nil
}

// toolSaveRoot is the same for a saved tool, over the tool-pack roots.
func toolSaveRoot(scope, workspace string) (string, error) {
	roots := toolPackRootsFor(workspace)
	if scope != authorScopeWorkspace {
		return roots[0], nil
	}
	if len(roots) < 2 {
		return "", errors.New("scope \"workspace\" needs a conversation workspace, and this conversation has none — use scope \"global\"")
	}
	return roots[len(roots)-1], nil
}

// toolPackFilesNamed lists the pack files, other than except, that declare
// the named tool. Read leniently: a file that fails to load still holds its
// name, and two files naming one tool would make the registry skip the
// second.
func toolPackFilesNamed(workspace, name, except string) []string {
	var paths []string
	for _, root := range toolPackRootsFor(workspace) {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".json") {
				continue
			}
			path := filepath.Join(root, entry.Name())
			if path == except {
				continue
			}
			var named struct {
				Name string `json:"name"`
			}
			if data, err := os.ReadFile(path); err == nil && json.Unmarshal(data, &named) == nil && named.Name == name {
				paths = append(paths, path)
			}
		}
	}
	return paths
}

func saveSkill(tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
	name, err := normalizeSkillName(call.StringParam("skillName"))
	if err != nil {
		return nil, "", err
	}
	scope := authorScopeOf(call)
	root, err := skillSaveRoot(scope, tools.Config.Tools.Filesystem.Root)
	if err != nil {
		return nil, "", err
	}
	target := filepath.Join(root, name, "SKILL.md")
	content := renderSkillFile(name, call.StringParam("description"), call.StringParam("body"))
	// The index decides whether the name is taken: it is what the selector
	// reads, and a same-named skill in another root would shadow (or be
	// shadowed by) this one.
	index, _ := loadSkillIndex(skillRootsFor(tools.Config.Tools.Filesystem.Root))
	if entry, found := findSkillByName(index, name); found && filepath.Clean(entry.Path) != target {
		return nil, "", fmt.Errorf("a skill named %q already exists at %s — save under another name, or delete that file to replace it", name, entry.Path)
	}
	replaced, err := authorTargetExists(target)
	if err != nil {
		return nil, "", err
	}
	if replaced && !call.Overwrite {
		return nil, "", fmt.Errorf("skill %q already exists at %s — pass overwrite:true to replace it", name, target)
	}
	if err := proveSkillFile(name, content); err != nil {
		return nil, "", fmt.Errorf("the skill would not load: %v", err)
	}
	if err := writeFileThrough(target, []byte(content)); err != nil {
		return nil, "", err
	}
	doc := ToolSavedDoc{Kind: "skill", Name: name, Path: target, Scope: scope, Replaced: replaced, Bytes: len(content)}
	return doc, fmt.Sprintf("saved skill %q to %s (%s) — the harness can select it from the next turn", name, target, scope), nil
}

func saveTool(tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
	name, err := normalizeToolName(call.StringParam("toolName"))
	if err != nil {
		return nil, "", err
	}
	spec, problem := toolPackSpecFromCall(call)
	if problem != "" {
		return nil, "", errors.New(problem)
	}
	spec.Name = name
	scope := authorScopeOf(call)
	workspace := tools.Config.Tools.Filesystem.Root
	root, err := toolSaveRoot(scope, workspace)
	if err != nil {
		return nil, "", err
	}
	target := filepath.Join(root, name+".json")
	// A pack never overrides a compiled tool. ToolNames is the turn's own
	// registry; a context built by hand carries none, so the compiled names
	// are rebuilt (a nil app is safe there — it only degrades wording).
	registered := tools.ToolNames
	if len(registered) == 0 {
		registered = reservedToolNames(context.Background(), tools.Config, nil)
	}
	if registered[name] {
		return nil, "", fmt.Errorf("%q is already a tool — a saved tool never overrides one; choose another name", name)
	}
	if others := toolPackFilesNamed(workspace, name, target); len(others) > 0 {
		return nil, "", fmt.Errorf("a tool named %q is already saved at %s — two files cannot define one tool; overwrite that file or choose another name", name, strings.Join(others, ", "))
	}
	replaced, err := authorTargetExists(target)
	if err != nil {
		return nil, "", err
	}
	if replaced && !call.Overwrite {
		return nil, "", fmt.Errorf("tool %q already exists at %s — pass overwrite:true to replace it", name, target)
	}
	content := renderToolPackFile(spec)
	if len(content) > toolPackFileMaxBytes {
		return nil, "", fmt.Errorf("the tool pack would be %d bytes; the limit is %d", len(content), toolPackFileMaxBytes)
	}
	if err := os.MkdirAll(root, 0755); err != nil {
		return nil, "", err
	}
	// Prove the file where it will live: a relative command resolves beside
	// the pack file, so the candidate is staged in the target directory —
	// under a name the pack scan does not read.
	if err := proveToolPackFile(content, root, workspace); err != nil {
		return nil, "", fmt.Errorf("the tool would not load: %v", err)
	}
	if err := writeFileThrough(target, []byte(content)); err != nil {
		return nil, "", err
	}
	doc := ToolSavedDoc{Kind: "tool", Name: name, Path: target, Scope: scope, Replaced: replaced, Bytes: len(content)}
	for _, param := range spec.Params {
		doc.Params = append(doc.Params, param.Name)
	}
	return doc, fmt.Sprintf("saved tool %q to %s (%s) — it is callable from the next turn, and every call asks for approval", name, target, scope), nil
}

func authorScopeOf(call HarnessToolCall) string {
	if strings.TrimSpace(call.StringParam("scope")) == authorScopeWorkspace {
		return authorScopeWorkspace
	}
	return authorScopeGlobal
}

// authorTargetExists reports whether a save's target is already there — the
// file an overwrite:true call replaces. An unreadable target is an error,
// not a free name.
func authorTargetExists(target string) (bool, error) {
	if _, err := os.Stat(target); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// proveSkillFile runs a candidate SKILL.md through the index's own reader,
// staged in a scratch directory of the skill's name (the directory name is
// the fallback the reader reads when the frontmatter carries no name).
func proveSkillFile(name, content string) error {
	dir, err := os.MkdirTemp("", "atelier-skill-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, name, "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		return err
	}
	entry, err := readSkillIndexEntry(path)
	if err != nil {
		return err
	}
	if entry.Name != name {
		return fmt.Errorf("its frontmatter names it %q, not %q", entry.Name, name)
	}
	return nil
}

// proveToolPackFile runs a candidate pack through the registry's own loader,
// staged beside its final place so a relative command resolves as it will
// after the save.
func proveToolPackFile(content, root, workspace string) error {
	staged, err := os.CreateTemp(root, ".atelier-pack-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(staged.Name())
	if _, err := staged.WriteString(content); err != nil {
		staged.Close()
		return err
	}
	if err := staged.Close(); err != nil {
		return err
	}
	_, err = loadToolPackFile(staged.Name(), workspace)
	return err
}

// writeFileThrough writes data to path through a staged sibling and a
// rename, so the skill index and the pack scan — both run between turns —
// never read a half-written file.
func writeFileThrough(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	staged, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return err
	}
	stagedPath := staged.Name()
	if _, err := staged.Write(data); err != nil {
		staged.Close()
		os.Remove(stagedPath)
		return err
	}
	if err := staged.Close(); err != nil {
		os.Remove(stagedPath)
		return err
	}
	if err := os.Chmod(stagedPath, 0644); err != nil {
		os.Remove(stagedPath)
		return err
	}
	if err := os.Rename(stagedPath, path); err != nil {
		os.Remove(stagedPath)
		return err
	}
	return nil
}
