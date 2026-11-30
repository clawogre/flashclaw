package tools

import (
	"context"
	"errors"
	"slices"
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
	previous, _ := ctx.Value(turnToolKey{}).([]turnTool)
	return context.WithValue(ctx, turnToolKey{}, append(slices.Clone(previous), turnTool{ctx, def, execute}))
}

func WithTurnFunction[T any](ctx context.Context, def Definition, execute func(context.Context, T) (any, error)) context.Context {
	return withTurnTool(ctx, def, func(ctx context.Context, args string) string {
		return invoke(args, func(input T) (any, error) { return execute(ctx, input) })
	})
}

func ForTurn(ctx context.Context, base ToolSet) ToolSet {
	tools, _ := ctx.Value(turnToolKey{}).([]turnTool)
	for _, tool := range tools {
		if tool.ctx.Err() == nil {
			return turnTools{base, tools}
		}
	}
	return base
}

type turnTools struct {
	base  ToolSet
	tools []turnTool
}

func (t turnTools) Definitions() []Definition {
	var definitions []Definition
	if t.base != nil {
		definitions = slices.Clone(t.base.Definitions())
	}
	for _, tool := range t.tools {
		if tool.ctx.Err() == nil {
			definitions = append(definitions, tool.def)
		}
	}
	return definitions
}

func (t turnTools) Execute(ctx context.Context, name, args string) string {
	for _, tool := range t.tools {
		if name != tool.def.Name {
			continue
		}
		if tool.ctx.Err() != nil || ctx.Err() != nil {
			return resultJSON(nil, errors.New("tool call canceled"))
		}
		// Even a caller with an unrelated context cannot outlive the turn.
		callCtx, cancel := context.WithCancel(tool.ctx)
		defer cancel()
		stop := context.AfterFunc(ctx, cancel)
		defer stop()
		return tool.execute(callCtx, args)
	}
	if t.base != nil {
		return t.base.Execute(ctx, name, args)
	}
	return resultJSON(nil, errors.New("unknown tool"))
}
