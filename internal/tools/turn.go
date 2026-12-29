package tools

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"flashclaw/internal/conversation"
	"flashclaw/internal/tracing"
)

// ToolSet is the workspace function-calling surface shared by the providers.
type ToolSet interface {
	Definitions() []Definition
	Execute(context.Context, string, string) string
}

// TerminalReply finishes the assistant turn without another model request.
type TerminalReply struct {
	Text string
}

type TurnResult struct {
	Output   string
	Terminal *TerminalReply
	Image    *RetrievedImage
	Err      error
}

const SkippedForTerminal = `{"error":"skipped: ask_question must run on its own"}`

func SkipTerminalPeers(name string) string {
	return resultJSON(nil, errors.New("skipped: "+name+" must run on its own"))
}

type turnToolKey struct{}

type turnTool struct {
	ctx           context.Context
	def           Definition
	terminal      bool
	skillRegistry *Registry
	available     func(hasBase bool) bool
	execute       func(context.Context, string) TurnResult
}

// withTurnTool binds a transport capability to one transport turn. It is
// never added to the workspace registry.
func withTurnTool(ctx context.Context, tool turnTool) context.Context {
	bound, _ := ctx.Value(turnToolKey{}).([]turnTool)
	tool.ctx = ctx
	return context.WithValue(ctx, turnToolKey{}, append(slices.Clone(bound), tool))
}

type recoveryToolsKey struct{}

// WithRecoveryTools binds the transport's current ownership check to a trusted
// recovery turn. The restart envelope alone never enables these tools.
func WithRecoveryTools(ctx context.Context, owns func(context.Context) bool) context.Context {
	return context.WithValue(ctx, recoveryToolsKey{}, owns)
}

func ForTurn(ctx context.Context, base ToolSet) *TurnTools {
	// Incognito turns have no tool definitions, native bindings or skill discovery.
	if conversation.IsIncognito(ctx) {
		return nil
	}
	var recoveryOwner func(context.Context) bool
	if conversation.IsRestartTurn(ctx) {
		recoveryOwner, _ = ctx.Value(recoveryToolsKey{}).(func(context.Context) bool)
		if recoveryOwner != nil && !recoveryOwner(ctx) {
			return nil
		}
	}
	if conversation.IsRestartTurn(ctx) && recoveryOwner == nil {
		// A raw restart marker is not the transport's ownership check.
		bound, _ := ctx.Value(turnToolKey{}).([]turnTool)
		active := slices.DeleteFunc(slices.Clone(bound), func(tool turnTool) bool {
			return tool.ctx.Err() != nil || tool.def.Name != "wait_for" && tool.def.Name != doNothing.Name && tool.def.Name != manageTicker.Name
		})
		return &TurnTools{ctx: ctx, bound: active}
	}
	telegram, _ := ctx.Value(telegramTurnKey{}).(bool)
	completionOnly, _ := ctx.Value(shellCompletionTurnKey{}).(bool)
	completionOwner, _ := ctx.Value(completionOwnerKey{}).(func(context.Context) bool)
	if telegram && completionOnly && completionOwner != nil {
		// A completion gets scoped workspace tools only while its claimed
		// conversation still owns this generation, as on restart.
		recoveryOwner = completionOwner
		if !recoveryOwner(ctx) {
			return nil
		}
	} else if completionOnly {
		base = nil
	}
	bound, _ := ctx.Value(turnToolKey{}).([]turnTool)
	var active []turnTool
	for _, tool := range bound {
		if tool.ctx.Err() == nil && (!completionOnly || tool.def.Name == queryShell.Name || tool.def.Name == doNothing.Name || tool.def.Name == execShellDefinition.Name || tool.def.Name == manageTicker.Name) {
			active = append(active, tool)
		}
	}
	if bindingsOnly, _ := ctx.Value(nativeBindingsOnlyKey{}).(bool); bindingsOnly {
		base = nil
	}
	if store := conversation.ImageToolStore(ctx); !completionOnly && store != nil && ctx.Err() == nil {
		active = append(active, turnTool{ctx: ctx, def: getImage, execute: func(ctx context.Context, args string) TurnResult {
			return retrieveImage(ctx, store, args)
		}}, turnTool{ctx: ctx, def: importImage, execute: func(ctx context.Context, args string) TurnResult {
			return importImageResult(ctx, store, base, nil, args)
		}})
	}
	if recoveryOwner != nil && !telegram {
		// Feishu exposes only tools explicitly wrapped for its native mapping.
		base = nil
	}
	if !telegram && base == nil && len(active) == 0 {
		return nil
	}
	return &TurnTools{ctx: ctx, base: base, bound: active, telegram: telegram, recoveryOwner: recoveryOwner}
}

type telegramTurnKey struct{}

// WithTelegramTurn advertises the Telegram catalog independently of its bindings.
func WithTelegramTurn(ctx context.Context) context.Context {
	return context.WithValue(ctx, telegramTurnKey{}, true)
}

type nativeBindingsOnlyKey struct{}

// WithNativeBindingsOnly disables the provider's base registry while keeping
// tools explicitly bound for a validated native conversation.
func WithNativeBindingsOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, nativeBindingsOnlyKey{}, true)
}

type shellCompletionTurnKey struct{}

// WithShellCompletion restricts execution to the capabilities of a completion-only turn.
func WithShellCompletion(ctx context.Context) context.Context {
	return WithShellCompletionOnly(WithTelegramTurn(ctx))
}

type completionOwnerKey struct{}

// WithScopedShellCompletion uses the verified conversation's actual bindings.
func WithScopedShellCompletion(ctx context.Context, owns func(context.Context) bool) context.Context {
	return context.WithValue(WithShellCompletion(ctx), completionOwnerKey{}, owns)
}

// WithShellCompletionOnly disables the workspace tool set for a completion turn.
func WithShellCompletionOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, shellCompletionTurnKey{}, true)
}

var doNothing = Definition{
	Name:        "do_nothing",
	Description: "End the current turn without a final reply. Give a reason to show in progress. Call this tool on its own.",
	Parameters:  json.RawMessage(`{"type":"object","additionalProperties":false,"required":["reason"],"properties":{"reason":{"type":"string"}}}`),
}

var telegramDefinitions = slices.Concat(definitions, []Definition{
	doNothing, manageTicker, queryShell, telegramWait, telegramQuestion, getImage, importImage, queryAttachment,
})

// WithDoNothing binds silent completion to the current turn.
func WithDoNothing(ctx context.Context, finish func(string)) context.Context {
	var completed bool
	ctx = conversation.WithSilentCompletion(ctx, func() bool { return completed })
	return withTurnTool(ctx, turnTool{def: doNothing, terminal: true, execute: func(ctx context.Context, args string) TurnResult {
		var terminal *TerminalReply
		output := invoke(ctx, args, func(input struct {
			Reason string `json:"reason"`
		}) (any, error) {
			if strings.TrimSpace(input.Reason) == "" {
				return nil, invalidArgumentsError("reason must be a nonblank string")
			}
			completed = true
			finish(input.Reason)
			terminal = &TerminalReply{}
			return map[string]string{"status": "handled"}, nil
		})
		return TurnResult{Output: output, Terminal: terminal}
	}})
}

type TurnTools struct {
	ctx           context.Context
	base          ToolSet
	bound         []turnTool
	telegram      bool
	shellDisabled bool
	recoveryOwner func(context.Context) bool
}

// WithoutShell disables shell advertisement and dispatch for this turn.
func (t *TurnTools) WithoutShell(ctx context.Context) *TurnTools {
	if t == nil {
		return &TurnTools{ctx: ctx, shellDisabled: true}
	}
	filtered := *t
	filtered.shellDisabled = true
	return &filtered
}

func (t *TurnTools) Definitions() []Definition {
	defs := t.definitions()
	if t.shellDisabled {
		defs = slices.DeleteFunc(defs, func(def Definition) bool { return def.Name == ExecCommandName })
	}
	return defs
}

func (t *TurnTools) definitions() []Definition {
	if t.telegram && t.recoveryOwner == nil {
		defs := slices.Clone(telegramDefinitions)
		for _, def := range []Definition{readMemoryDefinition, searchMemoryDefinition} {
			if t.HasBaseTool(def.Name) {
				defs = append(defs, def)
			}
		}
		return defs
	}
	var defs []Definition
	if t.base != nil {
		defs = slices.Clone(t.base.Definitions())
	}
	if t.recoveryOwner != nil {
		// Recovery Shell must be bound to a durable channel scope, not the
		// bare workspace executor, even when a provider has a registry.
		defs = slices.DeleteFunc(defs, func(def Definition) bool { return def.Name == ExecCommandName })
	}
	for _, tool := range t.bound {
		if t.recoveryOwner != nil && (tool.ctx.Err() != nil || tool.available != nil && !tool.available(t.HasBaseTool(tool.def.Name))) {
			continue
		}
		if !hasDefinition(defs, tool.def.Name) {
			defs = append(defs, tool.def)
		}
	}
	return defs
}

// HasBaseTool reports whether a workspace capability is executable in this turn.
func (t *TurnTools) HasBaseTool(name string) bool {
	return t != nil && (!t.shellDisabled || name != ExecCommandName) &&
		t.base != nil && hasDefinition(t.base.Definitions(), name)
}

func hasDefinition(defs []Definition, name string) bool {
	return slices.ContainsFunc(defs, func(def Definition) bool { return def.Name == name })
}

// IsTerminal reserves an exclusive round for a bound terminal handler, even
// when its arguments fail validation. Unbound tools never reserve a round.
func (t *TurnTools) IsTerminal(name string) bool {
	return t != nil && slices.ContainsFunc(t.bound, func(tool turnTool) bool {
		return tool.def.Name == name && tool.terminal
	})
}

type executionObserverKey struct{}

// WithExecutionObserver observes actual tool dispatch, including in-flight calls.
func WithExecutionObserver(ctx context.Context, start func(name, args string) func()) context.Context {
	return context.WithValue(ctx, executionObserverKey{}, start)
}

func (t *TurnTools) Execute(ctx context.Context, name, args string) TurnResult {
	return t.execute(ctx, name, args, nil)
}

// ExecuteLogged ties dispatch decisions to the provider's original call ID.
func (t *TurnTools) ExecuteLogged(ctx context.Context, call conversation.ToolCall, position int) TurnResult {
	var finish func(string, bool)
	result := t.execute(ctx, call.Name, call.Arguments, func(outcome, reason string) {
		if outcome == "started" {
			finish = tracing.StartTool(ctx, call.Name, call.ID)
		}
		conversation.LogToolExecution(ctx, call, position, outcome, reason)
	})
	if finish != nil {
		finish(result.Output, result.Err != nil)
	}
	return result
}

func (t *TurnTools) execute(ctx context.Context, name, args string, log func(string, string)) TurnResult {
	reportInvalid := func() {
		if ctx.Err() == nil {
			ReportInvalidToolCall(t.ctx, name, args)
		}
	}
	skip := func(reason string, err error) TurnResult {
		if reason == "unknown_tool" || reason == "tool_unavailable" {
			reportInvalid()
		}
		if log != nil {
			log("skipped", reason)
		}
		return TurnResult{Output: resultJSON(nil, err)}
	}
	if ctx.Err() != nil || t.ctx.Err() != nil {
		return skip("context_ended", errors.New("tool call canceled"))
	}
	if t.recoveryOwner != nil && !t.recoveryOwner(t.ctx) {
		return skip("recovery_scope_unavailable", errors.New("the original conversation scope is no longer available"))
	}
	if t.shellDisabled && name == ExecCommandName {
		return skip("shell_session_unavailable", errors.New("shell execution is unavailable for this turn because its persistent session ID could not be resolved"))
	}
	start, _ := t.ctx.Value(executionObserverKey{}).(func(string, string) func())
	for _, tool := range t.bound {
		if name != tool.def.Name || (tool.available != nil && !tool.available(t.HasBaseTool(name))) {
			continue
		}
		if tool.ctx.Err() != nil {
			return skip("context_ended", errors.New("tool call canceled"))
		}
		// Even a caller with an unrelated context cannot outlive the turn.
		boundCtx := tool.ctx
		if name == execShellDefinition.Name {
			boundCtx = conversation.WithSessionIDFrom(boundCtx, t.ctx)
		}
		if name == execShellDefinition.Name || name == manageTicker.Name {
			boundCtx = conversation.WithBoundToolOrigin(boundCtx, t.ctx)
		}
		if name == queryShell.Name {
			if observer, ok := t.ctx.Value(turnInputObserverKey{}).(turnInputObserver); ok {
				boundCtx = context.WithValue(boundCtx, turnInputObserverKey{}, observer)
			}
		}
		callCtx, cancel := context.WithCancel(boundCtx)
		defer cancel()
		stop := context.AfterFunc(ctx, cancel)
		defer stop()
		if start != nil {
			defer start(name, args)()
		}
		if log != nil {
			log("started", "")
		}
		callCtx = withInvalidArgumentsReporter(callCtx, reportInvalid)
		result := tool.execute(callCtx, args)
		if log != nil {
			log("returned", "")
		}
		return result
	}
	if t.base != nil && (t.recoveryOwner == nil || name != ExecCommandName) && (!t.telegram || t.HasBaseTool(name)) {
		callCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(t.ctx, cancel)
		defer stop()
		if t.ctx.Err() != nil {
			return skip("context_ended", errors.New("tool call canceled"))
		}
		if start != nil {
			defer start(name, args)()
		}
		if log != nil {
			log("started", "")
		}
		callCtx = withInvalidArgumentsReporter(callCtx, reportInvalid)
		output := t.base.Execute(callCtx, name, args)
		if log != nil {
			log("returned", "")
		}
		return TurnResult{Output: output}
	}
	if t.telegram && hasDefinition(telegramDefinitions, name) {
		return skip("tool_unavailable", errors.New(name+" is unavailable in this Telegram turn; use an available tool or continue without it"))
	}
	return skip("unknown_tool", errors.New("unknown tool"))
}
