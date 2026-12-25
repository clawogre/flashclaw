package tools

import (
	"context"
	"errors"
)

// WithFeishuFileTools binds file access to an authorized Feishu turn.
func WithFeishuFileTools(ctx context.Context, registry *Registry, authorize func(context.Context) bool) context.Context {
	if registry == nil {
		return ctx
	}
	defs := []Definition{readFileDefinition, writeFileDefinition}
	if registry.memory != nil {
		defs = append(defs, readMemoryDefinition, searchMemoryDefinition)
	}
	for _, def := range defs {
		ctx = withTurnTool(ctx, turnTool{def: def, execute: func(ctx context.Context, args string) TurnResult {
			if ctx.Err() != nil {
				return TurnResult{Output: resultJSON(nil, errors.New("tool call canceled"))}
			}
			if !authorize(ctx) {
				return TurnResult{Output: resultJSON(nil, errors.New("file tool authorization unavailable in Feishu"))}
			}
			if def.Name == readMemoryDefinition.Name || def.Name == searchMemoryDefinition.Name {
				return TurnResult{Output: registry.Execute(ctx, def.Name, args)}
			}
			return TurnResult{Output: registry.executeFile(ctx, def.Name, args, false)}
		}})
	}
	return ctx
}

func (r *Registry) executeFile(ctx context.Context, name, args string, telegramInboundPaths bool) string {
	if ctx.Err() != nil {
		return resultJSON(nil, errors.New("tool call canceled"))
	}
	switch name {
	case readFileDefinition.Name:
		return invoke(ctx, args, func(a ReadArgs) (any, error) {
			if a.Path != "" {
				reportActivity(ctx, name, activityPreview(a.Path))
			}
			if telegramInboundPaths {
				a.Path = r.readPath(a.Path)
			}
			return readFile(r.workspace, a)
		})
	case writeFileDefinition.Name:
		return invoke(ctx, args, func(a WriteArgs) (any, error) {
			if a.Path != "" && a.Content != nil {
				reportActivity(ctx, name, activityPreview(a.Path))
			}
			r.writeMu.Lock()
			defer r.writeMu.Unlock()
			if err := ctx.Err(); err != nil {
				return nil, errors.New("tool call canceled")
			}
			return writeFile(r.workspace, r.dataDir, a)
		})
	default:
		return resultJSON(nil, errors.New("unknown file tool"))
	}
}
