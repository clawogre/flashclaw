package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/busyturn"
	"flashclaw/internal/chatcommands"
	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/tracing"
)

func TestFeishuDebugDuringConcurrentTurns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		privateRelease, groupRelease := make(chan struct{}), make(chan struct{})
		groupDelivery := make(chan struct{})
		backend, err := model.NewOpenAI("https://fixture.invalid/v1", "fixture", "synthetic", "fixture prompt",
			&http.Client{Transport: traceTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				var req struct {
					Messages []struct{ Role, Content string }
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					return nil, err
				}
				if len(req.Messages) < 2 {
					return nil, errors.New("missing fixture input")
				}
				seconds, release := 51, privateRelease
				switch req.Messages[1].Content {
				case "synthetic private input":
				case "synthetic group input":
					seconds, release = 52, groupRelease
				default:
					return nil, errors.New("unexpected fixture input")
				}
				if len(req.Messages) == 2 {
					body := fmt.Sprintf(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"fixture_wait","type":"function","function":{"name":"wait_for","arguments":%q}}]}}]}`, fmt.Sprintf(`{"seconds":%d}`, seconds))
					return fixtureResponse(http.StatusOK, body), nil
				}
				select {
				case <-release:
					return fixtureResponse(http.StatusOK, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"synthetic answer"}}]}`), nil
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
			})})
		require.NoError(t, err)
		core, logs := observer.New(zap.InfoLevel)
		type delivery struct {
			in   incoming
			post string
		}
		posts := make(chan delivery, maxPerChat+4)
		b := bot{cfg: fixtureConfig, logger: zap.New(core), storage: testChannels(t), model: backend,
			telemetry: Telemetry{BuildVersion: "fixture-build"},
			reply: func(ctx context.Context, in incoming, post string) error {
				if in.id == "om_group" {
					select {
					case <-groupDelivery:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				posts <- delivery{in, post}
				return nil
			},
		}
		q := newInbox(ctx, b.cfg, b.turn)
		q.debug = b.debugCommand
		defer q.close()
		send := func(group bool, chat, id, text string) {
			t.Helper()
			require.NoError(t, b.receiver(q)(ctx, questionTextEvent(t, group, chat, id, "", text)))
		}
		sample := func(group bool, chat, id string) (string, map[string]any) {
			t.Helper()
			send(group, chat, id, "/debug")
			synctest.Wait()
			require.Len(t, posts, 1)
			reply := <-posts
			assert.Equal(t, chat, reply.in.chat)
			assert.Equal(t, id, reply.in.id)
			text := debugPostText(t, reply.post)
			entries := logs.FilterMessage("Feishu debug snapshot").FilterField(zap.String("debug_message_id", id)).All()
			require.Len(t, entries, 1)
			fields := entries[0].ContextMap()
			debugID, ok := fields["debug_id"].(string)
			require.True(t, ok)
			assert.True(t, strings.HasPrefix(debugID, "dbg_"))
			assert.Contains(t, text, debugID)
			assert.NotContains(t, text, "thread_id")
			assert.Contains(t, text, "版本：fixture-build")
			return text, fields
		}

		idle, _ := sample(false, "oc_private", "om_idle")
		assert.Contains(t, idle, "当前阶段：空闲")
		assert.Contains(t, idle, "回合关联：无")
		assert.Contains(t, idle, "SQLite 回合 ID：无")
		assert.Contains(t, idle, "最近函数调用：无")
		send(false, "oc_private", "om_private", "synthetic private input")
		send(true, "oc_group", "om_group", "synthetic group input")
		synctest.Wait()
		time.Sleep(11 * time.Second)

		denied := questionTextEvent(t, true, "oc_group", "om_denied", "", "/debug")
		denied.Event.Sender.SenderId.OpenId = new("ou_other")
		require.NoError(t, b.receiver(q)(ctx, denied))
		send(true, "oc_unlisted", "om_unlisted", "/debug")
		synctest.Wait()
		require.Empty(t, posts)

		private, privateFields := sample(false, "oc_private", "om_privateDebug")
		group, groupFields := sample(true, "oc_group", "om_groupDebug")
		for _, fixture := range []struct{ text, id, args, foreign string }{
			{private, "om_private", `{"seconds":51}`, "om_group"},
			{group, "om_group", `{"seconds":52}`, "om_private"},
		} {
			assert.Contains(t, fixture.text, "当前阶段：执行工具 wait_for · 11s")
			assert.Contains(t, fixture.text, "最近函数调用：wait_for")
			assert.Contains(t, fixture.text, "参数："+fixture.args)
			assert.Contains(t, fixture.text, "起始消息："+fixture.id)
			assert.Contains(t, fixture.text, "Langfuse Trace ID：未启用")
			assert.NotContains(t, fixture.text, fixture.foreign)
			assert.NotContains(t, fixture.text, "synthetic")
		}
		assert.NotContains(t, private, `{"seconds":52}`)
		assert.NotContains(t, group, `{"seconds":51}`)
		assert.Equal(t, false, privateFields["trace_enabled"])
		for _, fields := range []map[string]any{privateFields, groupFields} {
			row, ok := fields["sqlite_turn_id"].(int64)
			require.True(t, ok)
			assert.Positive(t, row)
		}
		assert.NotEqual(t, privateFields["turn_id"], groupFields["turn_id"])
		assert.NotEqual(t, privateFields["debug_id"], groupFields["debug_id"])
		assert.NotEqual(t, privateFields["sqlite_turn_id"], groupFields["sqlite_turn_id"])
		assert.Equal(t, int64(len(`{"seconds":51}`)), privateFields["tool_args_bytes"])
		assert.NotContains(t, fmt.Sprint(logs.All()), `{"seconds":51}`)
		assert.NotContains(t, fmt.Sprint(logs.All()), `{"seconds":52}`)

		send(true, "oc_group", "om_supplement", "synthetic follow-up")
		synctest.Wait()
		time.Sleep(2 * time.Second)
		for i := 0; i < maxPerChat-1; i++ {
			send(true, "oc_group", fmt.Sprintf("om_reset%d", i), "/new")
		}
		congested := questionTextEvent(t, true, "oc_group", "om_rejected", "", "/new")
		require.ErrorIs(t, b.receiver(q)(ctx, congested), errBusy)
		group, modelFields := sample(true, "oc_group", "om_modelDebug")
		assert.Contains(t, group, "当前阶段：等待模型 · 2s")
		assert.Contains(t, group, "最近函数调用：wait_for")
		assert.Contains(t, group, `参数：{"seconds":52}`)
		assert.Contains(t, group, "起始消息：om_group")
		assert.Contains(t, group, "最近出队：om_supplement")
		assert.Contains(t, group, fmt.Sprintf("排队：%d", maxPerChat-1))
		assert.Contains(t, group, "worker 暂存：0")
		assert.Equal(t, groupFields["turn_id"], modelFields["turn_id"])
		assert.Equal(t, groupFields["sqlite_turn_id"], modelFields["sqlite_turn_id"])

		close(groupRelease)
		synctest.Wait()
		time.Sleep(time.Second)
		sending, sendingFields := sample(true, "oc_group", "om_sendingDebug")
		assert.Contains(t, sending, "当前阶段：发送回复 · 1s")
		assert.Equal(t, groupFields["turn_id"], sendingFields["turn_id"])
		send(false, "oc_private", "om_privateSupplement", "synthetic follow-up")
		close(privateRelease)
		close(groupDelivery)
		q.workers.Wait()
		require.Len(t, posts, maxPerChat+1)
		for len(posts) != 0 {
			<-posts
		}
		acknowledged := logs.FilterMessage("Feishu reply acknowledged").All()
		require.Len(t, acknowledged, 2)
		assert.ElementsMatch(t, []any{privateFields["turn_id"], groupFields["turn_id"]},
			[]any{acknowledged[0].ContextMap()["turn_id"], acknowledged[1].ContextMap()["turn_id"]})

		idle, _ = sample(false, "oc_private", "om_recent")
		assert.Contains(t, idle, "回合关联：最近回合")
		assert.Contains(t, idle, `参数：{"seconds":51}`)
		reset, _ := sample(true, "oc_group", "om_afterReset")
		assert.Contains(t, reset, "当前阶段：空闲")
		assert.Contains(t, reset, "最近函数调用：无")
		assert.NotContains(t, reset, "参数：")
	})
}

func TestFeishuDebugTraceAndOversizedParameters(t *testing.T) {
	recorder, _ := traceFixture(t, true, false)
	var tracker busyturn.Tracker[string]
	ctx := tracker.Begin(recorder.Context(t.Context()), "om_fixture", "fixture-turn")
	in := incoming{id: "om_debug", chat: "oc_private"}
	s := debugSnapshot{Snapshot: tracker.Read(), at: time.Now()}
	text := s.text(in, "")
	assert.Contains(t, text, "SQLite 回合 ID：尚未生成")
	assert.Contains(t, text, "Langfuse Trace ID：尚未生成")

	ctx, turn := tracing.StartTurn(ctx, "feishu.turn", "fixture-turn")
	defer turn.End(nil)
	tracker.Trace(ctx)
	tracker.ObserveRow(97)
	for _, n := range []int{conversation.MaxTextUnits - 40, conversation.MaxTextUnits} {
		raw := `{"text":"oversized-fixture-` + strings.Repeat("a", n) + `"}`
		tracker.ToolStarted("fixture_tool", raw)()
		s.Snapshot, s.at = tracker.Read(), time.Now()
		text = s.text(in, "fixture-build")
		require.NotEmpty(t, tracing.TurnTraceID(ctx))
		assert.Contains(t, text, tracing.TurnTraceID(ctx))
		assert.Contains(t, text, "SQLite 回合 ID：97")
		assert.Contains(t, text, "参数：已省略")
		assert.NotContains(t, text, "oversized-fixture-")
		assert.Equal(t, len(raw), s.Args.Bytes)
	}
}

func TestFeishuDebugSeparatesWorkerReservation(t *testing.T) {
	ctx := t.Context()
	q := newInbox(ctx, fixtureConfig, func(context.Context, incoming) {})
	defer q.close()
	observed := make(chan debugSnapshot, 1)
	q.debug = func(_ context.Context, _ incoming, snapshot debugSnapshot) { observed <- snapshot }
	first := incoming{chat: "oc_private", id: "om_first", privateAuthorized: true}
	next := incoming{chat: first.chat, id: "om_next", privateAuthorized: true}
	command := incoming{chat: first.chat, id: "om_debug", privateAuthorized: true, command: chatcommands.Debug}
	scope := scopeFor(fixtureConfig, first)
	q.mu.Lock()
	q.enqueue(scope, laneWork{message: first})
	q.enqueue(scope, laneWork{message: next})
	err := q.submitDebug(command, admissionKey{scope: scope, id: command.id})
	q.mu.Unlock()
	require.NoError(t, err)
	q.workers.Wait()
	require.Len(t, observed, 1)
	s := <-observed
	assert.Equal(t, 1, s.held)
	assert.Equal(t, 1, s.queued)
	assert.Empty(t, s.lastID)
}

func TestFeishuDebugUsesLiveLangfuseTraceID(t *testing.T) {
	recorder, _ := traceFixture(t, true, false)
	seenTrace := make(chan string, 1)
	posts := make(chan string, 2)
	b := bot{cfg: fixtureConfig, logger: zap.NewNop(), storage: testChannels(t),
		telemetry: Telemetry{Recorder: recorder},
		model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
			seenTrace <- tracing.TurnTraceID(ctx)
			return "synthetic answer", nil
		}),
		reply: func(_ context.Context, _ incoming, post string) error {
			posts <- post
			return nil
		},
	}
	q := newInbox(t.Context(), b.cfg, b.turn)
	q.debug = b.debugCommand
	defer q.close()
	require.NoError(t, b.receiver(q)(t.Context(), questionTextEvent(t, false, "oc_private", "om_start", "", "synthetic input")))
	q.workers.Wait()
	require.Len(t, seenTrace, 1)
	traceID := <-seenTrace
	require.NotEmpty(t, traceID)
	require.Len(t, posts, 1)
	<-posts
	require.NoError(t, b.receiver(q)(t.Context(), questionTextEvent(t, false, "oc_private", "om_debug", "", "/debug")))
	q.workers.Wait()
	require.Len(t, posts, 1)
	assert.Contains(t, debugPostText(t, <-posts), "Langfuse Trace ID："+traceID)
}

// Extract visible text without requiring a particular tag or row layout.
func debugPostText(t *testing.T, post string) string {
	t.Helper()
	var document map[string]struct {
		Content [][]struct{ Text string }
	}
	require.NoError(t, json.Unmarshal([]byte(post), &document))
	var lines []string
	for _, row := range document["zh_cn"].Content {
		for _, node := range row {
			lines = append(lines, node.Text)
		}
	}
	return strings.Join(lines, "\n")
}
