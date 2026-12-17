package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Tool packs are tools that live on disk rather than in the binary: one JSON
// file per tool under ~/.atelier/tools/ (every conversation) or
// <workspace>/.atelier/tools/ (that conversation's workspace only), read
// again each time a registry is built — once per turn — so a pack appears
// without a restart. This is Atelier's answer to pi's "extensions are code":
// a pack names a command to run, in any language, and the harness gives it a
// name, a description, and a typed parameter table a small planner can call
// reliably.
//
// Two rules make that safe. Nothing shadows: a pack may not reuse a built-in
// or Atelier tool's name, and the registry never overrides a registered tool.
// And nothing a pack declares can lower a gate: every pack tool runs a
// process, so every pack tool is exec-risk and asks approval for every call,
// with the exact command on the card. A pack written into a project by
// someone else therefore cannot run anything the user has not seen, one call
// at a time.
//
// A pack declares its parameters in one of two ways, by whether run.args is
// present: with args, each "{param}" placeholder receives its parameter's
// value (a whole-element placeholder for a list parameter becomes one argument
// per item); without, the command reads every parameter as one JSON object on
// stdin — the shape a script parses in a line. Either way the command is
// exec'd directly: no shell, no re-parsing of a value.

const (
	toolPackFileMaxBytes   = 64 * 1024
	toolPackDescriptionMax = 600
)

// toolPackScope names which directory a pack came from.
const (
	toolPackScopeGlobal    = "global"
	toolPackScopeWorkspace = "workspace"
)

// toolPackSpec is one pack file. Decoded strictly — an unknown key is a load
// error, not a silently ignored setting.
type toolPackSpec struct {
	Name        string          `json:"name"`
	Title       string          `json:"title"`
	Description string          `json:"description"`
	Triage      string          `json:"triage,omitempty"`
	Params      []toolPackParam `json:"params,omitempty"`
	Run         toolPackRun     `json:"run"`
}

type toolPackParam struct {
	Name        string          `json:"name"`
	Type        string          `json:"type"`
	Description string          `json:"description"`
	Required    bool            `json:"required,omitempty"`
	Enum        []string        `json:"enum,omitempty"`
	Example     string          `json:"example,omitempty"`
	Fields      []toolPackField `json:"fields,omitempty"`
}

type toolPackField struct {
	Name     string   `json:"name"`
	Type     string   `json:"type"`
	Required bool     `json:"required,omitempty"`
	Enum     []string `json:"enum,omitempty"`
}

type toolPackRun struct {
	Command   string   `json:"command"`
	Args      []string `json:"args,omitempty"`
	Cwd       string   `json:"cwd,omitempty"`
	TimeoutMS int      `json:"timeoutMs,omitempty"`
}

// toolParam maps a pack parameter onto the harness's declaration. An
// objectList parameter declares its item fields; any other type must carry
// none (defineTool rejects it).
func (p toolPackParam) toolParam() ToolParam {
	param := ToolParam{
		Name:        p.Name,
		Type:        ToolParamType(p.Type),
		Description: p.Description,
		Required:    p.Required,
		Enum:        p.Enum,
		Example:     p.Example,
	}
	for _, field := range p.Fields {
		param.Fields = append(param.Fields, ToolParamField{Name: field.Name, Type: ToolParamType(field.Type), Required: field.Required, Enum: field.Enum})
	}
	return param
}

// loadedToolPack is a pack file that passed validation, with its command
// resolved: a relative command (one with a separator) is joined to the pack
// file's own directory, so a pack can ship its script beside its JSON; a bare
// name stays bare and resolves on PATH at run time.
type loadedToolPack struct {
	Spec    toolPackSpec
	Path    string
	Scope   string
	Command string
}

// toolPackRootsFor lists the directories tool packs load from: the user's
// global directory, then the conversation workspace's own. Both register and
// neither shadows (registryAssembly.add), so the order only decides which
// file a same-named pair's collision message names first.
// toolPackRoots is the seam tests pin so that registry-building tests stay
// hermetic: without it, every test that builds a registry would load whatever
// tool packs the developer's own ~/.atelier/tools holds. helpers_test.go pins
// it to no roots for the whole package; tool_packs_test.go restores the real
// roots per test — the localBinaryLookPath pattern.
var toolPackRoots = toolPackRootsFor

func toolPackRootsFor(workspace string) []string {
	roots := []string{normalizeStoragePath("~/.atelier/tools")}
	if ws := normalizeStoragePath(workspace); ws != "" {
		roots = append(roots, filepath.Join(ws, ".atelier", "tools"))
	}
	return roots
}

var toolPackPlaceholderPattern = regexp.MustCompile(`\{([A-Za-z0-9]+)\}`)

// loadToolPackFile reads and validates one pack file. Every problem is an
// error naming what to change: a declaration rule comes from defineTool (the
// same rule a built-in tool is held to), a placeholder that names no declared
// parameter, a working directory outside the workspace, or a command that
// does not exist.
func loadToolPackFile(path, workspace string) (loadedToolPack, error) {
	info, err := os.Stat(path)
	if err != nil {
		return loadedToolPack{}, err
	}
	if info.IsDir() {
		return loadedToolPack{}, errors.New("not a file")
	}
	if info.Size() > toolPackFileMaxBytes {
		return loadedToolPack{}, fmt.Errorf("the file is %d bytes; a tool pack may be at most %d", info.Size(), toolPackFileMaxBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return loadedToolPack{}, err
	}
	var spec toolPackSpec
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&spec); err != nil {
		return loadedToolPack{}, fmt.Errorf("not a tool pack: %v", err)
	}
	if err := validateToolPackSpec(spec, path, workspace); err != nil {
		return loadedToolPack{}, err
	}
	command := strings.TrimSpace(spec.Run.Command)
	if strings.ContainsAny(command, `/\`) {
		resolved := filepath.Join(filepath.Dir(path), filepath.FromSlash(command))
		resolvedInfo, err := os.Stat(resolved)
		if err != nil {
			return loadedToolPack{}, fmt.Errorf("command %q was not found beside the pack file (%s)", command, resolved)
		}
		if resolvedInfo.IsDir() {
			return loadedToolPack{}, fmt.Errorf("command %q is a directory", command)
		}
		if resolvedInfo.Mode()&0o111 == 0 {
			return loadedToolPack{}, fmt.Errorf("command %q is not executable (chmod +x %s)", command, resolved)
		}
		command = resolved
	} else if _, err := localBinaryLookPath(command); err != nil {
		return loadedToolPack{}, fmt.Errorf("command %q was not found on PATH", command)
	}
	scope := toolPackScopeGlobal
	if strings.HasPrefix(path, filepath.Join(normalizeStoragePath(workspace), ".atelier", "tools")+string(filepath.Separator)) && normalizeStoragePath(workspace) != "" {
		scope = toolPackScopeWorkspace
	}
	return loadedToolPack{Spec: spec, Path: path, Scope: scope, Command: command}, nil
}

// validateToolPackSpec checks the declaration and the run block: the
// parameter table through defineTool (a dummy executor stands in for the one
// the loader builds later), then the placeholders, the working directory, and
// the timeout.
func validateToolPackSpec(spec toolPackSpec, path, workspace string) error {
	params := make([]ToolParam, 0, len(spec.Params))
	for _, param := range spec.Params {
		params = append(params, param.toolParam())
	}
	if _, err := defineTool(ToolSpec{
		Name:        spec.Name,
		Title:       spec.Title,
		Description: spec.Description,
		Params:      params,
		Risk:        HarnessToolRiskExec,
		Execute: func(context.Context, HarnessToolExecutionContext, HarnessToolCall) (any, string, error) {
			return nil, "", nil
		},
	}); err != nil {
		return err
	}
	if strings.TrimSpace(spec.Run.Command) == "" {
		return errors.New("run.command is required")
	}
	if len([]rune(strings.TrimSpace(spec.Description))) > toolPackDescriptionMax {
		return fmt.Errorf("the description is over %d characters; the catalog carries it on every planning call", toolPackDescriptionMax)
	}
	declared := map[string]bool{}
	for _, param := range spec.Params {
		declared[param.Name] = true
	}
	for _, template := range spec.Run.Args {
		for _, match := range toolPackPlaceholderPattern.FindAllStringSubmatch(template, -1) {
			if !declared[match[1]] {
				return fmt.Errorf("run.args placeholder {%s} names no declared parameter", match[1])
			}
		}
		if strings.Count(template, "{") != strings.Count(template, "}") {
			return fmt.Errorf("run.args entry %q has an unbalanced placeholder", template)
		}
	}
	if cwd := strings.TrimSpace(spec.Run.Cwd); cwd != "" {
		if _, err := newFilesystemToolLayer(ConfigFilesystemTool{Root: normalizeStoragePath(workspace)}).resolvePath(cwd); err != nil {
			return fmt.Errorf("run.cwd %q is not inside the workspace: %v", cwd, err)
		}
	}
	if spec.Run.TimeoutMS < 0 || spec.Run.TimeoutMS > maxToolTimeoutMS {
		return fmt.Errorf("run.timeoutMs must be between 0 and %d", maxToolTimeoutMS)
	}
	return nil
}

// toolPackDefinition turns a validated pack into a registry definition. The
// risk is not the file's to set: it runs a process, so it is exec.
func toolPackDefinition(pack loadedToolPack) (HarnessToolDefinition, error) {
	params := make([]ToolParam, 0, len(pack.Spec.Params))
	for _, param := range pack.Spec.Params {
		params = append(params, param.toolParam())
	}
	definition, err := defineTool(ToolSpec{
		Name:        pack.Spec.Name,
		Title:       pack.Spec.Title,
		Description: pack.Spec.Description,
		Params:      params,
		Risk:        HarnessToolRiskExec,
		Triage:      pack.Spec.Triage,
		Source:      pack.Path,
		Execute: func(ctx context.Context, tools HarnessToolExecutionContext, call HarnessToolCall) (any, string, error) {
			return runToolPackCommand(ctx, tools, pack, call)
		},
	})
	if err != nil {
		return HarnessToolDefinition{}, err
	}
	// The approval card shows the exact command this call will run, the way
	// run_command's does.
	permission := definition.Permission
	definition.Permission = func(call HarnessToolCall) ToolPermissionRequestEvent {
		event := permission(call)
		if argv, _, err := pack.render(call); err == nil {
			event.Command = append([]string{pack.Command}, argv...)
			event.Cwd = pack.workingDirectory()
		}
		return event
	}
	return definition, nil
}

// toolPackScan is one pack file's load result, for the registry and the
// Settings listing alike.
type toolPackScan struct {
	pack loadedToolPack
	path string
	err  error
}

// scanToolPacks loads every pack file under the roots, in file order, and
// holds each one's result. reserved is the set of tool names already
// registered by other sources; a pack reusing one is a load error rather than
// a definition that would shadow it. A root that cannot be read is reported
// and the scan continues.
func scanToolPacks(config AppConfig, reserved map[string]bool) ([]toolPackScan, []string) {
	var scans []toolPackScan
	var problems []string
	seen := map[string]string{}
	for _, root := range toolPackRoots(config.Tools.Filesystem.Root) {
		entries, err := os.ReadDir(root)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				problems = append(problems, fmt.Sprintf("tool packs in %s could not be read: %v", root, err))
			}
			continue
		}
		names := []string{}
		for _, entry := range entries {
			if !entry.IsDir() && strings.HasSuffix(strings.ToLower(entry.Name()), ".json") {
				names = append(names, entry.Name())
			}
		}
		sort.Strings(names)
		for _, name := range names {
			path := filepath.Join(root, name)
			pack, err := loadToolPackFile(path, config.Tools.Filesystem.Root)
			if err == nil {
				if reserved[pack.Spec.Name] {
					err = fmt.Errorf("%q is already the name of a built-in or Atelier tool; a pack never overrides one — choose another name", pack.Spec.Name)
				} else if other, exists := seen[pack.Spec.Name]; exists {
					err = fmt.Errorf("the tool %q is already defined by %s; tool names are unique", pack.Spec.Name, other)
				}
			}
			if err != nil {
				problems = append(problems, fmt.Sprintf("tool pack %s was skipped: %v", path, err))
				scans = append(scans, toolPackScan{path: path, err: err})
				continue
			}
			seen[pack.Spec.Name] = path
			scans = append(scans, toolPackScan{pack: pack, path: path})
		}
	}
	return scans, problems
}

// toolPackToolDefinitions is the registry's pack source.
func toolPackToolDefinitions(config AppConfig, reserved map[string]bool) ([]HarnessToolDefinition, []string) {
	scans, problems := scanToolPacks(config, reserved)
	definitions := make([]HarnessToolDefinition, 0, len(scans))
	for _, scan := range scans {
		if scan.err != nil {
			continue
		}
		definition, err := toolPackDefinition(scan.pack)
		if err != nil {
			problems = append(problems, fmt.Sprintf("tool pack %s was skipped: %v", scan.path, err))
			continue
		}
		definitions = append(definitions, definition)
	}
	return definitions, problems
}

// ToolPackReport is the Settings listing: where packs are read from, and each
// file's status, so a pack that failed to load is visible rather than simply
// absent from the catalog.
type ToolPackReport struct {
	Roots []string        `json:"roots"`
	Tools []ToolPackEntry `json:"tools"`
}

type ToolPackEntry struct {
	Name    string `json:"name,omitempty"`
	Title   string `json:"title,omitempty"`
	Path    string `json:"path"`
	Scope   string `json:"scope"`
	Command string `json:"command,omitempty"`
	Error   string `json:"error,omitempty"`
}

// reservedToolNames is the set of tool names the compiled sources register —
// the built-ins behind their gates plus Atelier's own — which no pack may
// reuse.
func reservedToolNames(ctx context.Context, config AppConfig, app *App) map[string]bool {
	names := map[string]bool{}
	for _, definition := range builtinToolDefinitions(ctx, config, app) {
		names[definition.Name] = true
	}
	appDefinitions, _ := appToolDefinitions()
	for _, definition := range appDefinitions {
		names[definition.Name] = true
	}
	return names
}

// toolPackReport lists the pack files for Settings. reserved is the same set
// scanToolPacks checks names against; for a failed load the entry carries the
// file path and the reason.
func toolPackReport(ctx context.Context, config AppConfig, app *App) ToolPackReport {
	reserved := reservedToolNames(ctx, config, app)
	scans, problems := scanToolPacks(config, reserved)
	report := ToolPackReport{Roots: toolPackRoots(config.Tools.Filesystem.Root), Tools: []ToolPackEntry{}}
	for _, scan := range scans {
		entry := ToolPackEntry{Path: scan.path, Scope: toolPackScopeGlobal}
		if scan.err != nil {
			entry.Error = scan.err.Error()
			// The name is worth showing even on a failed load, so the row can
			// be told apart; a file that did not parse has none.
			var partial struct {
				Name string `json:"name"`
			}
			if data, err := os.ReadFile(scan.path); err == nil {
				_ = json.Unmarshal(data, &partial)
				entry.Name = partial.Name
			}
			report.Tools = append(report.Tools, entry)
			continue
		}
		entry.Name = scan.pack.Spec.Name
		entry.Title = scan.pack.Spec.Title
		entry.Scope = scan.pack.Scope
		entry.Command = scan.pack.Command
		report.Tools = append(report.Tools, entry)
	}
	if len(problems) > 0 {
		// A root that could not be read has no file to attach to.
		for _, problem := range problems {
			if strings.HasPrefix(problem, "tool packs in ") {
				report.Tools = append(report.Tools, ToolPackEntry{Error: problem, Scope: toolPackScopeGlobal})
			}
		}
	}
	return report
}

// render builds the command's argv and stdin for one call. With run.args, each
// placeholder is replaced by its parameter's value; without, the parameters
// ride as one JSON object on stdin.
func (pack loadedToolPack) render(call HarnessToolCall) ([]string, string, error) {
	if len(pack.Spec.Run.Args) == 0 {
		if len(pack.Spec.Params) == 0 {
			return nil, "", nil
		}
		object := map[string]any{}
		for _, param := range pack.Spec.Params {
			if value, present := call.Param(param.Name); present {
				object[param.Name] = value
			}
		}
		encoded, err := json.Marshal(object)
		if err != nil {
			return nil, "", err
		}
		return nil, string(encoded), nil
	}
	argv := make([]string, 0, len(pack.Spec.Run.Args))
	for _, template := range pack.Spec.Run.Args {
		if names := toolPackPlaceholderPattern.FindAllStringSubmatch(template, -1); len(names) == 1 && template == "{"+names[0][1]+"}" {
			// A whole-element placeholder for a list is one argument per item.
			if items, ok := call.Params[names[0][1]].([]any); ok {
				for _, item := range items {
					argv = append(argv, fmt.Sprint(item))
				}
				continue
			}
		}
		argv = append(argv, toolPackExpand(template, call))
	}
	return argv, "", nil
}

// toolPackExpand replaces every placeholder in one argv template with its
// parameter's string form. Validation has already checked that each names a
// declared parameter, so an absent value is an omitted optional: empty.
func toolPackExpand(template string, call HarnessToolCall) string {
	return toolPackPlaceholderPattern.ReplaceAllStringFunc(template, func(placeholder string) string {
		name := strings.Trim(placeholder, "{}")
		value, present := call.Param(name)
		if !present {
			return ""
		}
		return toolParamString(value)
	})
}

// toolParamString is a parameter value's argv form: text as itself, a number
// without a trailing .0, a boolean as its word, a list comma-joined.
func toolParamString(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case bool:
		return strconv.FormatBool(typed)
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case []any:
		items := make([]string, 0, len(typed))
		for _, item := range typed {
			items = append(items, toolParamString(item))
		}
		return strings.Join(items, ",")
	case nil:
		return ""
	}
	return fmt.Sprint(value)
}

func (pack loadedToolPack) workingDirectory() string {
	if cwd := strings.TrimSpace(pack.Spec.Run.Cwd); cwd != "" {
		return cwd
	}
	return "."
}

// runToolPackCommand is a pack tool's executor. It reuses the pieces
// run_command runs on — the process-group kill (a cancelled turn takes the
// script with it), the sanitized environment, the output caps, the timeout
// ceiling — but not run_command's allowlist policy, which is written for the
// read-only command family; the pack itself is the user's explicit approval
// of this one command. A non-zero exit fails the call: a script that exits
// nonzero is reporting a failure, and the final model must not read it as
// success.
func runToolPackCommand(ctx context.Context, tools HarnessToolExecutionContext, pack loadedToolPack, call HarnessToolCall) (any, string, error) {
	argv, stdin, err := pack.render(call)
	if err != nil {
		return nil, "", err
	}
	layer := tools.Filesystem
	if layer == nil {
		layer = newFilesystemToolLayer(tools.Config.Tools.Filesystem)
	}
	cwd, err := layer.resolvePath(pack.workingDirectory())
	if err != nil {
		return nil, "", err
	}
	timeoutMS := pack.Spec.Run.TimeoutMS
	if timeoutMS <= 0 {
		timeoutMS = defaultToolTimeoutMS
	}
	if timeoutMS > maxToolTimeoutMS {
		timeoutMS = maxToolTimeoutMS
	}
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMS)*time.Millisecond)
	defer cancel()

	cmd := commandContext(runCtx, pack.Command, argv...)
	cmd.Dir = cwd
	cmd.Env = buildToolEnv()
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	stdout := &limitedBuffer{limit: layer.outputLimit()}
	stderr := &limitedBuffer{limit: layer.outputLimit()}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	startedAt := time.Now()
	err = cmd.Run()
	result := ToolCommandResult{
		Command:    append([]string{pack.Command}, argv...),
		Cwd:        cwd,
		ExitCode:   0,
		Stdout:     stdout.String(),
		Stderr:     stderr.String(),
		DurationMS: time.Since(startedAt).Milliseconds(),
		Truncated:  stdout.truncated || stderr.truncated,
	}
	if runCtx.Err() == context.DeadlineExceeded {
		result.ExitCode = -1
		result.Error = fmt.Sprintf("%s timed out after %dms", pack.Spec.Name, timeoutMS)
		return result, result.Error, errors.New(result.Error)
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			result.ExitCode = exitErr.ExitCode()
		} else {
			result.Error = err.Error()
			return result, pack.Spec.Name + " could not start", errors.New(result.Error)
		}
	}
	if result.ExitCode != 0 {
		result.Error = fmt.Sprintf("%s exited with code %d", pack.Spec.Name, result.ExitCode)
		return result, result.Error, errors.New(result.Error)
	}
	return result, fmt.Sprintf("%s exited with code 0", pack.Spec.Name), nil
}
