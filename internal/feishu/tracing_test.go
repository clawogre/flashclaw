package feishu

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/tracing"
)

type traceTransport func(*http.Request) (*http.Response, error)

func (f traceTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestFeishuTurnDoesNotExportInheritedTrace(t *testing.T) {
	parent := t.TempDir()
	var packets [][]byte
	recorder, err := tracing.New(config.Tracing{
		CaptureContent: true, PublicKey: "fixture-public", SecretKey: "fixture-secret",
		Endpoint: "https://traces.example.invalid/api/public/otel/v1/traces",
	}, parent, zap.NewNop(), &http.Client{Transport: traceTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		gz, err := gzip.NewReader(req.Body)
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		packet, err := io.ReadAll(gz)
		if err != nil {
			return nil, err
		}
		packets = append(packets, packet)
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})})
	require.NoError(t, err)
	t.Cleanup(recorder.Close)

	ctx, cancel := context.WithTimeout(recorder.Context(t.Context()), time.Minute)
	defer cancel()
	telegramCtx, telegramTurn := tracing.StartTurn(ctx, "telegram-fixture", "")
	require.NotNil(t, telegramTurn)
	telegramTraceID := tracing.TurnTraceID(telegramCtx)
	require.NotEmpty(t, telegramTraceID)

	calls := 0
	b := bot{cfg: fixtureConfig, history: testHistory(t, fixtureConfig), imageRoot: filepath.Join(t.TempDir(), "images"), logger: zap.NewNop(),
		loadMemory: func(context.Context) string { return "feishu-private-shared-fixture" },
		model: modelFunc(func(modelCtx context.Context, messages []conversation.Message) (string, error) {
			calls++
			require.Len(t, messages, 2*calls)
			assert.Contains(t, messages[0].Content, "feishu-private-shared-fixture")
			assert.False(t, tracing.Enabled(modelCtx))
			assert.Empty(t, tracing.TurnTraceID(modelCtx))
			deadline, ok := modelCtx.Deadline()
			want, _ := ctx.Deadline()
			assert.True(t, ok)
			assert.Equal(t, want, deadline)
			assert.Equal(t, ctx.Done(), modelCtx.Done())
			g := tracing.StartGeneration(modelCtx, "fixture", "inference", "fake", []byte(`{"input":"feishu-private-prompt-history"}`))
			assert.Nil(t, g)
			if g != nil {
				g.StreamOutput([]byte(`{"output":"feishu-private-reply"}`))
				g.End("", "")
			}
			return "feishu-private-reply", nil
		}),
		reply: func(replyCtx context.Context, _ incoming, _ string) error {
			assert.False(t, tracing.Enabled(replyCtx))
			assert.Empty(t, tracing.TurnTraceID(replyCtx))
			return nil
		},
	}
	b.turn(telegramCtx, incoming{chat: "oc_private", privateAuthorized: true, id: "om_traceone", text: "feishu-private-history"})
	b.turn(telegramCtx, incoming{chat: "oc_private", privateAuthorized: true, id: "om_tracetwo", text: "feishu-private-prompt"})
	require.Equal(t, 2, calls)
	assert.True(t, tracing.Enabled(telegramCtx))
	assert.Equal(t, telegramTraceID, tracing.TurnTraceID(telegramCtx))
	g := tracing.StartGeneration(telegramCtx, "fixture", "inference", "fake", []byte(`{"input":"telegram-public-fixture"}`))
	require.NotNil(t, g)
	g.End("", "")
	telegramTurn.End(nil)
	recorder.Close()
	require.Len(t, packets, 2) // The Telegram root and generation.
	for _, packet := range packets {
		assert.NotContains(t, string(packet), "feishu-private-")
	}
}
