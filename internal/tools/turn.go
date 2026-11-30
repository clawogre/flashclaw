package tools

import (
	"context"
	"errors"
)

// ToolSet is the function-calling surface shared by the model providers.
type ToolSet interface {
	Definitions() []Definition
	Execute(context.Context, string, string) string
}

type turnToolKey struct{}
type turnTool struct {
	ctx     context.Context
	def     Definition
	execute func(context.Context, string) string
}

// withTurnTool binds a transport capability to one foreground turn. It is
// never added to the workspace registry or advertised by a standalone ask.
func withTurnTool(ctx context.Context, def Definition, execute func(context.Context, string) string) context.Context {
	return context.WithValue(ctx, turnToolKey{}, turnTool{ctx, def, execute})
}

func ForTurn(ctx context.Context, base ToolSet) ToolSet {
	tool, ok := ctx.Value(turnToolKey{}).(turnTool)
	if !ok || tool.ctx.Err() != nil {
		return base
	}
	return turnTools{base, tool}
}

type turnTools struct {
	base ToolSet
	tool turnTool
}

func (t turnTools) Definitions() []Definition {
	if t.base == nil {
		return []Definition{t.tool.def}
	}
	return append(append([]Definition(nil), t.base.Definitions()...), t.tool.def)
}

func (t turnTools) Execute(ctx context.Context, name, args string) string {
	if name == t.tool.def.Name {
		if t.tool.ctx.Err() != nil || ctx.Err() != nil {
			return resultJSON(nil, errors.New("tool call canceled"))
		}
		// Even a caller with an unrelated context cannot outlive the turn.
		callCtx, cancel := context.WithCancel(t.tool.ctx)
		defer cancel()
		stop := context.AfterFunc(ctx, cancel)
		defer stop()
		return t.tool.execute(callCtx, args)
	}
	if t.base != nil {
		return t.base.Execute(ctx, name, args)
	}
	return resultJSON(nil, errors.New("unknown tool"))
}
