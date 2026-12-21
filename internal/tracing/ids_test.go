package tracing

import (
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"

	"flashclaw/internal/config"
	"flashclaw/internal/generatedid"
)

func TestIndependentTraceIDs(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	r, err := New(config.Tracing{CaptureContent: true, Outputs: []string{"local"}}, t.TempDir(), nil, nil)
	require.NoError(t, err)
	t.Cleanup(r.Close)
	ctx := r.Context(t.Context())
	explicit := generatedid.New(generatedid.Turn)
	seen := map[trace.TraceID]bool{}
	for _, turnID := range []string{explicit, explicit, ""} {
		root, turn := StartTurn(ctx, "test", turnID)
		require.NotNil(t, turn)
		tid := turn.span.SpanContext().TraceID()
		require.True(t, tid.IsValid())
		assert.Equal(t, "trc_", string(tid[:4]))
		assert.Regexp(t, `^[0-9a-f]{32}$`, TurnTraceID(root))
		assert.False(t, seen[tid])
		seen[tid] = true
		if turnID != "" {
			assert.Equal(t, turnID, turn.id)
		}
		require.True(t, generatedid.Valid(generatedid.Turn, turn.id))
		assert.NotEqual(t, turn.id[4:], base64.RawURLEncoding.EncodeToString(tid[4:]))
		nested, owner := StartTurn(root, "nested", "")
		require.Nil(t, owner)
		assert.Equal(t, tid.String(), TurnTraceID(nested))
		ids := map[trace.SpanID]bool{turn.span.SpanContext().SpanID(): true}
		assert.True(t, turn.span.SpanContext().SpanID().IsValid())
		for range 2 {
			g := StartGeneration(nested, "fixture", "request", "model", nil)
			sc := g.span.SpanContext()
			assert.Equal(t, tid, sc.TraceID())
			assert.True(t, sc.SpanID().IsValid())
			assert.False(t, ids[sc.SpanID()])
			ids[sc.SpanID()] = true
			g.End("", "")
		}
		turn.End(nil)
	}
}
