// Package tools implements the local tools advertised to model providers.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

type Definition struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

var shellParameters = json.RawMessage(`{"type":"object","additionalProperties":false,"required":["command","description"],"properties":{"command":{"type":"string","minLength":1},"description":{"type":"string","minLength":1,"maxLength":80,"description":"Briefly describe the purpose of this operation in one line. Do not include the command, output, or sensitive values."}}}`)

const ExecCommandName = "exec_command"

const execShellBaseDescription = "Execute one command requested by the user or needed to complete an already authorized task. Runs with Bash login startup in the workspace, using the service account and its inherited HOME. Returns the exit code and bounded stdout and stderr, or a job ID if still running after 8 seconds. If capacity is full, the command is not started."

var execShellDefinition = Definition{
	Name:        ExecCommandName,
	Description: execShellBaseDescription + " Use query_command with the job ID.",
	Parameters:  shellParameters,
}

var loadSkillDefinition = Definition{"load_skill", "Read the SKILL.md for a workspace skill by name. This does not execute the skill's scripts.", json.RawMessage(`{"type":"object","additionalProperties":false,"required":["name"],"properties":{"name":{"type":"string"},"max_chars":{"type":"integer","minimum":1,"maximum":20000,"default":5000}}}`)}

var readFileDefinition = Definition{"read_file", "Read a UTF-8 text file. Absolute paths are allowed; relative paths are based on the workspace. Choose at most one starting position. Returns a version (the first eight hex characters of the whole file's SHA-256) and a continuation position if truncated.", json.RawMessage(`{"type":"object","additionalProperties":false,"required":["path"],"properties":{"path":{"type":"string"},"start_line":{"type":"integer","minimum":1,"description":"One-based line number."},"start_char":{"type":"integer","minimum":1,"description":"One-based Unicode character position."},"start_text":{"type":"string","description":"Start at a literal string that occurs exactly once."},"max_chars":{"type":"integer","minimum":1,"maximum":20000,"default":5000}}}`)}

var writeFileDefinition = Definition{"write_file", "Edit a regular text file using the service account's filesystem permissions. Absolute and workspace-relative paths are allowed. Editing through a symbolic link updates its target. Choose one mode: insert before a position, create a missing file with create=true, or replace the entire file with overwrite=true. Editing an existing file requires the eight-character expected_version from read_file.", json.RawMessage(`{"type":"object","additionalProperties":false,"required":["path","content"],"properties":{"path":{"type":"string","description":"Absolute path or path relative to the workspace."},"content":{"type":"string"},"start_line":{"type":"integer","minimum":1},"start_char":{"type":"integer","minimum":1},"start_text":{"type":"string"},"create":{"type":"boolean"},"overwrite":{"type":"boolean"},"expected_version":{"type":"string","pattern":"^[0-9a-f]{8}$","description":"First eight lowercase hexadecimal characters of the whole-file SHA-256 returned as version by read_file."}}}`)}

var definitions = []Definition{
	readFileDefinition,
	writeFileDefinition,
	execShellDefinition,
	loadSkillDefinition,
}

// Registry is shared across conversations in the same process. Its mutex
// serializes read-check-replace writes made through these tools.
type Registry struct {
	memory    MemoryReader
	workspace string
	dataDir   string
	writeMu   sync.Mutex
}

func New(workspace string) *Registry {
	return NewWithData(workspace, "")
}

// NewWithData keeps existing inbound attachment references readable after
// moving the attachment directories out of the workspace.
func NewWithData(workspace, dataDir string) *Registry {
	return &Registry{workspace: workspace, dataDir: dataDir}
}

// Workspace returns the configured workspace for independently bound tools.
func (r *Registry) Workspace() string {
	return r.workspace
}

func (r *Registry) readPath(path string) string {
	if r.dataDir != "" {
		if name, ok := strings.CutPrefix(path, "media/inbound/"); ok && name != "." && fs.ValidPath(name) && !strings.ContainsRune(name, '\\') {
			return filepath.Join(r.dataDir, filepath.FromSlash(path))
		}
	}
	return path
}

func (r *Registry) Definitions() []Definition {
	if r.memory != nil {
		return append(slices.Clone(definitions), readMemoryDefinition, searchMemoryDefinition)
	}
	return definitions
}

// Execute returns a JSON tool result. Tool failures are data for the model,
// not failures of the provider transport.
func (r *Registry) Execute(ctx context.Context, name, args string) string {
	if ctx.Err() != nil {
		return resultJSON(nil, errors.New("tool call canceled"))
	}
	switch name {
	case searchMemoryDefinition.Name:
		return r.searchMemory(ctx, args)
	case readMemoryDefinition.Name:
		return r.readMemory(ctx, args)
	case readFileDefinition.Name, writeFileDefinition.Name:
		return r.executeFile(ctx, name, args, true)
	case execShellDefinition.Name:
		return invoke(ctx, args, func(a ShellArgs) (any, error) { return runShell(ctx, r.workspace, a) })
	case loadSkillDefinition.Name:
		return invoke(ctx, args, func(a LoadSkillArgs) (any, error) {
			if validSkillName(a.Name) {
				reportActivity(ctx, name, a.Name)
			}
			return loadSkill(r.workspace, a)
		})
	default:
		return resultJSON(nil, errors.New("unknown tool"))
	}
}

func invoke[T any](ctx context.Context, args string, run func(T) (any, error)) string {
	badArgs := errors.New("invalid tool arguments; use one JSON object matching the tool schema")
	if len(args) > 1<<20 {
		reportInvalidArguments(ctx)
		return resultJSON(nil, errors.New("tool arguments exceed 1 MiB"))
	}
	if !strings.HasPrefix(strings.TrimSpace(args), "{") {
		reportInvalidArguments(ctx)
		return resultJSON(nil, badArgs)
	}
	var input T
	dec := json.NewDecoder(strings.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&input); err != nil || dec.Decode(new(any)) != io.EOF {
		reportInvalidArguments(ctx)
		if mismatch, ok := errors.AsType[*json.UnmarshalTypeError](err); ok && mismatch.Field != "" {
			return resultJSON(nil, errors.New("invalid tool arguments: wrong type for "+mismatch.Field+"; use the tool schema"))
		}
		return resultJSON(nil, badArgs)
	}
	value, err := run(input)
	observeArgumentError(ctx, err)
	return resultJSON(value, err)
}

func resultJSON(value any, err error) string {
	if err != nil {
		value = map[string]string{"error": err.Error()}
	}
	b, err := json.Marshal(value)
	if err != nil {
		return `{"error":"cannot encode tool result"}`
	}
	return string(b)
}
