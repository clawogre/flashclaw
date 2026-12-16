package tools

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

type readerFunc func(context.Context, string) (string, error)

func (f readerFunc) Read(ctx context.Context, uri string) (string, error)     { return f(ctx, uri) }
func (f readerFunc) Search(ctx context.Context, query string) (string, error) { return f(ctx, query) }
func TestReadMemoryBothChannels(t *testing.T) {
	r := New(t.TempDir()).WithMemoryReader(readerFunc(func(_ context.Context, u string) (string, error) {
		if u == "fixture query" {
			return "context digest", nil
		}
		if u == "viking://resources/missing" {
			return "", errors.New("missing")
		}
		return "full text", nil
	}))
	for _, platform := range []string{"telegram", "feishu"} {
		t.Run(platform, func(t *testing.T) {
			var activities []string
			ctx := WithActivitySink(t.Context(), func(name, detail string) { activities = append(activities, name); require.Empty(t, detail) })
			var base ToolSet = r
			if platform == "telegram" {
				ctx = WithTelegramTurn(ctx)
			} else {
				ctx = WithFeishuFileTools(ctx, r, func(context.Context) bool { return true })
				base = nil
			}
			tools := ForTurn(ctx, base)
			require.True(t, hasDefinition(tools.Definitions(), "read_memory"))
			res := tools.Execute(ctx, "read_memory", `{"uris":["viking://resources/missing","viking://resources/note"]}`)
			require.JSONEq(t, `[{"uri":"viking://resources/missing","error":"missing"},{"uri":"viking://resources/note","text":"full text"}]`, res.Output)
			require.True(t, hasDefinition(tools.Definitions(), "search_memory"))
			res = tools.Execute(ctx, "search_memory", `{"query":"fixture query"}`)
			require.JSONEq(t, `"context digest"`, res.Output)
			for _, bad := range []string{`{}`, `{"query":" "}`, `{"query":"fixture query","mode":"list"}`, `{"query":"fixture query","limit":3}`} {
				require.Contains(t, tools.Execute(ctx, "search_memory", bad).Output, `"error"`)
			}
			require.Equal(t, []string{"read_memory", "search_memory"}, activities)
		})
	}
}
