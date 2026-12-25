package tools

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

type readerFunc func(context.Context, string) (string, error)

func (f readerFunc) PrepareRead(ctx context.Context, uri string) (bool, func() (string, error), error) {
	if !strings.HasPrefix(uri, "viking://") {
		return false, nil, errors.New("expected a Viking URI")
	}
	if uri == "viking://resources/missing" {
		return false, nil, errors.New("missing")
	}
	isDir := uri == "viking://resources/xx" || uri == "viking://resources/yy" || uri == "viking://resources/legacy.md"
	return isDir, func() (string, error) { return f(ctx, uri) }, nil
}

func (f readerFunc) Search(ctx context.Context, query string) (string, error) { return f(ctx, query) }

func TestReadMemoryBothChannels(t *testing.T) {
	const query = " fixture\nquery "
	r := New(t.TempDir()).WithMemoryReader(readerFunc(func(_ context.Context, u string) (string, error) {
		if u == query {
			return "context digest", nil
		}
		return "full text", nil
	}))
	for _, platform := range []string{"telegram", "feishu"} {
		t.Run(platform, func(t *testing.T) {
			type activity struct{ name, detail string }
			var activities []activity
			ctx := WithActivitySink(t.Context(), func(name, detail string) {
				activities = append(activities, activity{name, detail})
			})
			var base ToolSet = r
			if platform == "telegram" {
				ctx = WithTelegramTurn(ctx)
			} else {
				ctx = WithFeishuFileTools(ctx, r, func(context.Context) bool { return true })
				base = nil
			}
			tools := ForTurn(ctx, base)
			require.True(t, hasDefinition(tools.Definitions(), "read_memory"))
			res := tools.Execute(ctx, "read_memory", `{"uris":["viking://resources/xx.md","viking://resources/xx","viking://resources/yy","viking://resources/yy.md"]}`)
			require.JSONEq(t, `[
				{"uri":"viking://resources/xx.md","text":"full text"},
				{"uri":"viking://resources/xx","text":"full text"},
				{"uri":"viking://resources/yy","text":"full text"},
				{"uri":"viking://resources/yy.md","text":"full text"}
			]`, res.Output)
			res = tools.Execute(ctx, "read_memory", `{"uris":["viking://resources/missing","viking://resources/legacy.md"]}`)
			require.JSONEq(t, `[{"uri":"viking://resources/missing","error":"missing"},{"uri":"viking://resources/legacy.md","text":"full text"}]`, res.Output)
			require.True(t, hasDefinition(tools.Definitions(), "search_memory"))
			res = tools.Execute(ctx, "search_memory", `{"query":" fixture\nquery "}`)
			require.JSONEq(t, `"context digest"`, res.Output)
			for _, bad := range []string{`{}`, `{"query":" "}`, `{"query":"fixture query","mode":"list"}`, `{"query":"fixture query","limit":3}`} {
				require.Contains(t, tools.Execute(ctx, "search_memory", bad).Output, `"error"`)
			}
			require.Equal(t, []activity{
				{"read_memory", "xx.md,xx/,yy/,yy.md"},
				{"read_memory", "missing,legacy.md/"},
				{"search_memory", "fixture query"},
			}, activities)
		})
	}
}

func TestReadMemoryActivityBoundsPreviewNotReads(t *testing.T) {
	const first = "viking://resources/"
	const last = "🧠note.md"
	longURI := first + strings.Repeat("x", 200) + last
	uris := []string{longURI, "viking://resources/folder/b.md", "viking://resources/folder/c.md", "viking://resources/folder/d.md"}
	var reads []string
	r := New(t.TempDir()).WithMemoryReader(readerFunc(func(_ context.Context, uri string) (string, error) {
		reads = append(reads, uri)
		return "text", nil
	}))
	var details []string
	ctx := WithActivitySink(t.Context(), func(_, detail string) {
		details = append(details, detail)
	})
	r.readMemory(ctx, `{"uris":["`+strings.Join(uris, `","`)+`"]}`)
	require.Equal(t, uris, reads)
	require.Len(t, details, 1)
	require.Equal(t, strings.Repeat("x", 50)+"…"+strings.Repeat("x", 50-utf8.RuneCountInString(last))+last+",b.md,c.md,d.md", details[0])
}

func TestReadMemoryReportsInvalidURIsOnce(t *testing.T) {
	var readURIs []string
	r := New(t.TempDir()).WithMemoryReader(readerFunc(func(_ context.Context, uri string) (string, error) {
		readURIs = append(readURIs, uri)
		if uri == "viking://resources/unavailable.md" {
			return "", errors.New("fixture network error")
		}
		return "fixture text", nil
	}))
	var reports [][2]string
	ctx := WithInvalidToolCallSink(t.Context(), func(name, args string) {
		reports = append(reports, [2]string{name, args})
	})
	turn := ForTurn(WithTelegramTurn(ctx), r)
	const mixed = `{"uris":["notes/a.md","viking://resources/ok.md","notes/b.md"]}`
	result := turn.Execute(ctx, "read_memory", mixed)
	require.JSONEq(t, `[
		{"uri":"notes/a.md","error":"expected a Viking URI"},
		{"uri":"viking://resources/ok.md","text":"fixture text"},
		{"uri":"notes/b.md","error":"expected a Viking URI"}
	]`, result.Output)
	require.Equal(t, [][2]string{{"read_memory", mixed}}, reports)
	result = turn.Execute(ctx, "read_memory", `{"uris":["viking://resources/unavailable.md"]}`)
	require.JSONEq(t, `[{"uri":"viking://resources/unavailable.md","error":"fixture network error"}]`, result.Output)
	require.Len(t, reports, 1)
	require.Equal(t, []string{"viking://resources/ok.md", "viking://resources/unavailable.md"}, readURIs)
}
