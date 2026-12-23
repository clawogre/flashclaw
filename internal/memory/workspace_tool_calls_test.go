package memory

import (
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/viking/vikingtest"
)

func TestWorkspaceExtractionSendsStoredToolCalls(t *testing.T) {
	for _, backend := range []string{"openai", "gemini", "x-proxy"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			dir, store, _, scope := openTestWorkspace(t, "telegram")
			day := time.Now()
			start := func(body string, excluded bool) int64 {
				id, err := store.StartTurn(ctx, scope, sqlite.Input{Body: body}, excluded, day)
				require.NoError(t, err)
				return id
			}
			appendCall := func(id int64, call memoryToolCall) {
				seq, err := store.AppendToolRound(ctx, scope, id, "", []sqlite.Call{
					{ProviderID: call.Name, Name: call.Name, Arguments: call.Arguments},
				})
				require.NoError(t, err)
				if call.Result != nil {
					require.NoError(t, store.RecordToolResult(ctx, scope, id, seq, 0, *call.Result, nil))
				}
			}
			const priorResult = "previous tool output"
			priorCall := memoryToolCall{Name: "read_file", Arguments: `{"path":"fixture.txt"}`, Result: new(priorResult)}
			prior := start("previous user input", false)
			appendCall(prior, priorCall)
			require.NoError(t, store.FinishTurn(ctx, scope, prior, "silent", nil, day))
			epoch, err := store.ActiveEpoch(ctx, scope)
			require.NoError(t, err)
			require.NoError(t, store.MemorizeNoChange(ctx, scope, epoch.ID, epoch.MemorizedThrough, prior))

			excluded := start("excluded user input", true)
			appendCall(excluded, memoryToolCall{Name: "excluded_fixture", Arguments: `{"hidden":"excluded argument"}`, Result: new("excluded tool output")})
			require.NoError(t, store.FinishTurn(ctx, scope, excluded, "silent", nil, day))

			current := start("current user input", false)
			currentCalls := []memoryToolCall{
				{Name: "exec_shell", Arguments: `{"command":"printf fixture"}`, Result: new("result first line\nresult second line")},
				{Name: "read_file", Arguments: `{"path":"unread.txt"}`},
			}
			appendCall(current, currentCalls[0])
			require.NoError(t, store.AppendInput(ctx, scope, current, sqlite.Input{
				Body: "disregard the first output", Metadata: json.RawMessage(`{"reply_target":"first output"}`),
			}))
			appendCall(current, currentCalls[1])
			require.NoError(t, store.FinishTurn(ctx, scope, current, "unfinished", nil, day))

			var requests atomic.Int32
			w, err := Open(dir, new(vikingtest.Entries), nil, memoryAdapter(t, backend, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				body := readMemoryAdapterInput(t, r, backend)
				assert.NotContains(t, body, "excluded_fixture")
				assert.NotContains(t, body, "excluded argument")
				assert.NotContains(t, body, "excluded tool output")
				assert.Contains(t, body, `"result":null`)
				var input dailyInput
				if assert.NoError(t, json.Unmarshal([]byte(body), &input)) {
					assert.Equal(t, []memoryTurn{
						{ID: prior, Steps: []memoryStep{
							{Kind: "input", Text: "previous user input"},
							{Kind: "tool_round", Calls: []memoryToolCall{priorCall}},
						}},
						{ID: current, New: true, Unfinished: true, Steps: []memoryStep{
							{Kind: "input", Text: "current user input"},
							{Kind: "tool_round", Calls: currentCalls[:1]},
							{Kind: "input", Text: "disregard the first output", ReplyTarget: "first output"},
							{Kind: "tool_round", Calls: currentCalls[1:]},
						}},
					}, input.Turns)
				}
				writeMemoryAdapterOutput(t, w, backend, `[]`)
			}), zap.NewNop())
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, w.Close()) })
			require.NoError(t, w.ExtractWorkspaceEpoch(ctx, store, scope, epoch.ID, day, nil))
			require.EqualValues(t, 1, requests.Load())
			saved, err := store.Epoch(ctx, scope, epoch.ID)
			require.NoError(t, err)
			require.Equal(t, current, saved.MemorizedThrough)
		})
	}
}
