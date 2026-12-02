package tools

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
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
	ctx      context.Context
	def      Definition
	terminal bool
	execute  func(context.Context, string) TurnResult
}

// withTurnTool binds a transport capability to one transport turn. It is
// never added to the workspace registry or advertised by a standalone ask.
func withTurnTool(ctx context.Context, tool turnTool) context.Context {
	bound, _ := ctx.Value(turnToolKey{}).([]turnTool)
	tool.ctx = ctx
	return context.WithValue(ctx, turnToolKey{}, append(slices.Clone(bound), tool))
}

func ForTurn(ctx context.Context, base ToolSet) *TurnTools {
	completionOnly, _ := ctx.Value(shellCompletionTurnKey{}).(bool)
	if completionOnly {
		base = nil
	}
	bound, _ := ctx.Value(turnToolKey{}).([]turnTool)
	var active []turnTool
	for _, tool := range bound {
		if tool.ctx.Err() == nil && (!completionOnly || tool.def.Name == shellStatus.Name || tool.def.Name == "do_nothing") {
			active = append(active, tool)
		}
	}
	if store := conversation.ImageStore(ctx); !completionOnly && store != nil && ctx.Err() == nil {
		active = append(active, turnTool{ctx: ctx, def: getImage, execute: func(ctx context.Context, args string) TurnResult {
			return retrieveImage(ctx, store, args)
		}}, turnTool{ctx: ctx, def: importImage, execute: func(ctx context.Context, args string) TurnResult {
			return importImageResult(ctx, store, base, args)
		}})
	}
	if base == nil && len(active) == 0 {
		return nil
	}
	return &TurnTools{base, active}
}

type shellCompletionTurnKey struct{}

// WithShellCompletion limits the turn to shell status and silent completion.
func WithShellCompletion(ctx context.Context) context.Context {
	return context.WithValue(ctx, shellCompletionTurnKey{}, true)
}

// WithDoNothing binds silent completion to a Telegram turn.
func WithDoNothing(ctx context.Context, finish func(string)) context.Context {
	var completed bool
	ctx = conversation.WithSilentCompletion(ctx, func() bool { return completed })
	def := Definition{
		Name:        "do_nothing",
		Description: "End the current Telegram turn without a final reply. Give a reason to show in progress. Call this tool on its own.",
		Parameters:  json.RawMessage(`{"type":"object","additionalProperties":false,"required":["reason"],"properties":{"reason":{"type":"string"}}}`),
	}
	return withTurnTool(ctx, turnTool{def: def, terminal: true, execute: func(_ context.Context, args string) TurnResult {
		var terminal *TerminalReply
		output := invoke(args, func(input struct {
			Reason string `json:"reason"`
		}) (any, error) {
			if strings.TrimSpace(input.Reason) == "" {
				return nil, errors.New("reason must be a nonblank string")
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
	base  ToolSet
	bound []turnTool
}

func (t *TurnTools) Definitions() []Definition {
	var defs []Definition
	if t.base != nil {
		defs = slices.Clone(t.base.Definitions())
	}
	for _, tool := range t.bound {
		defs = append(defs, tool.def)
	}
	return defs
}

func (t *TurnTools) IsTerminal(name string) bool {
	return t != nil && slices.ContainsFunc(t.bound, func(tool turnTool) bool {
		return tool.def.Name == name && tool.terminal
	})
}

func (t *TurnTools) Execute(ctx context.Context, name, args string) TurnResult {
	for _, tool := range t.bound {
		if name != tool.def.Name {
			continue
		}
		if tool.ctx.Err() != nil || ctx.Err() != nil {
			return TurnResult{Output: resultJSON(nil, errors.New("tool call canceled"))}
		}
		// Even a caller with an unrelated context cannot outlive the turn.
		callCtx, cancel := context.WithCancel(tool.ctx)
		defer cancel()
		stop := context.AfterFunc(ctx, cancel)
		defer stop()
		return tool.execute(callCtx, args)
	}
	if t.base != nil {
		return TurnResult{Output: t.base.Execute(ctx, name, args)}
	}
	return TurnResult{Output: resultJSON(nil, errors.New("unknown tool"))}
}
