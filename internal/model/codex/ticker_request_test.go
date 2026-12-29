package codex

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tools"
)

func TestCodexTickerRequestRollbackAndRetry(t *testing.T) {
	ctx := t.Context()
	store, channels := storetest.Open(t, t.TempDir())
	identity := sqlite.Identity{Channel: "feishu", Connector: "cli_fixture", Principal: "ou_actor", ChatKind: "group", Chat: "oc_group", Thread: "root"}
	authorized := true
	authorize := func(_ context.Context, got sqlite.Identity) error {
		if !authorized || got != identity {
			return sqlite.ErrNotFound
		}
		return nil
	}
	sessionStore, err := channels.Bind(ctx, identity, nil, conversation.Key{}, nil, authorize, false)
	require.NoError(t, err)
	defer sessionStore.Close()
	bound, key := sessionStore.History, sessionStore.Key
	scope, err := store.Lookup(ctx, identity, authorize)
	require.NoError(t, err)
	prepare := bound.PrepareTickerTurn(nil)
	due := time.Now().UTC()
	require.NoError(t, bound.SetTicker(ctx, key, conversation.Ticker{
		Name: "report", Description: "synthetic report task", NextAt: due, IntervalMinutes: 3,
	}))
	fired, err := store.FireTickers(ctx, scope, due, 1)
	require.NoError(t, err)
	require.Equal(t, 1, fired)
	sessionID, err := bound.SessionID(ctx, key)
	require.NoError(t, err)

	var requests atomic.Int32
	m := syntheticCodex(t, false, func(w http.ResponseWriter, r *http.Request) {
		round := requests.Add(1)
		var req struct {
			Input    []map[string]any
			Tools    []map[string]any
			CacheKey string `json:"prompt_cache_key"`
		}
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req)) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		assert.Equal(t, sessionID, r.Header.Get("session-id"))
		assert.Equal(t, sessionID, req.CacheKey)
		if !assert.NotEmpty(t, req.Input) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		assert.Equal(t, "user", req.Input[0]["role"])
		batch, _ := json.Marshal(req.Input[0])
		assert.Contains(t, string(batch), "platform-generated")
		assert.Contains(t, string(batch), "synthetic report task")
		switch round {
		case 1:
			assert.Len(t, req.Input, 1)
			if assert.Len(t, req.Tools, 1) {
				assert.Equal(t, "manage_ticker", req.Tools[0]["name"])
			}
			emitCompletion(w, functionCall("remove", "manage_ticker", `{"action":"remove","name":"report"}`))
		case 2:
			if assert.Len(t, req.Input, 3) {
				assert.Equal(t, "function_call_output", req.Input[2]["type"])
				assert.Contains(t, req.Input[2]["output"], `"tickers":[]`)
			}
			emitCompletion(w, followUpTestAnswer("report finished"))
		default:
			t.Error("unexpected inference request")
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	const wireLimit = 2 << 20
	m.WithImageRequestBudget(model.ImageRequestBudget{MaxBytes: wireLimit})
	session := conversation.New(m, bound, key)

	for _, failure := range []string{"encoded batch too large", "revoked before commit"} {
		t.Run(failure, func(t *testing.T) {
			_, id, err := session.ReplyToTicker(ctx, func(ctx context.Context, key conversation.Key, limit int) (string, func(context.Context) (int64, error), error) {
				input, commit, err := prepare(ctx, key, limit)
				if err != nil || commit == nil {
					return input, commit, err
				}
				if failure == "encoded batch too large" {
					// The base history fits. The real encoder rejects its appended input.
					return input + strings.Repeat("x", wireLimit), commit, nil
				}
				return input, func(ctx context.Context) (int64, error) {
					authorized = false
					return commit(ctx)
				}, nil
			})
			authorized = true
			if failure == "encoded batch too large" {
				require.ErrorIs(t, err, model.ErrChatRequestTooLarge)
			} else {
				require.ErrorIs(t, err, sqlite.ErrNotFound)
			}
			assert.Empty(t, RequestFailureReason(err))
			assert.Zero(t, id)
			assert.Zero(t, requests.Load())
			pending, err := bound.HasPendingTickerEvents(ctx, key)
			require.NoError(t, err)
			assert.True(t, pending)
			state, err := bound.LoadContext(ctx, key)
			require.NoError(t, err)
			assert.Zero(t, state.LastID)
		})
	}

	ctx = tools.WithTickerManager(ctx, func(ctx context.Context, cmd conversation.TickerCommand) (conversation.TickerResult, error) {
		return cmd.Execute(ctx, bound, key, due)
	})
	reply, id, err := session.ReplyToTicker(ctx, prepare)
	require.NoError(t, err)
	require.Positive(t, id)
	assert.Equal(t, "report finished", reply)
	turns, err := bound.NewestTurns(ctx, key, 0, id, 2)
	require.NoError(t, err)
	require.Len(t, turns, 1)
	assert.Contains(t, turns[0].User, "synthetic report task")
	assert.Equal(t, reply, turns[0].Assistant)
	require.Len(t, turns[0].ToolRounds, 1)
	require.Len(t, turns[0].ToolRounds[0].Calls, 1)
	assert.Equal(t, "manage_ticker", turns[0].ToolRounds[0].Calls[0].Name)

	_, id, err = session.ReplyToTicker(ctx, prepare)
	require.ErrorIs(t, err, conversation.ErrTickerNoEvents)
	assert.Zero(t, id)
	assert.EqualValues(t, 2, requests.Load())
}
