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
	"unicode/utf16"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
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
			assert.Contains(t, fixture.text, "参数：\n```json\n"+fixture.args+"\n```")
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
		for i := range maxPerChat - 1 {
			send(true, "oc_group", fmt.Sprintf("om_compact%d", i), "/compact")
		}
		congested := questionTextEvent(t, true, "oc_group", "om_rejected", "", "/compact")
		require.ErrorIs(t, b.receiver(q)(ctx, congested), errBusy)
		group, modelFields := sample(true, "oc_group", "om_modelDebug")
		assert.Contains(t, group, "当前阶段：等待模型 · 2s")
		assert.Contains(t, group, "最近函数调用：wait_for")
		assert.Contains(t, group, "参数：\n```json\n"+`{"seconds":52}`+"\n```")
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
		require.Len(t, posts, 3) // Two replies and one coalesced /compact receipt.
		for len(posts) != 0 {
			<-posts
		}
		completed := logs.FilterMessage("Feishu reply workflow completed").All()
		require.Len(t, completed, 2)
		assert.ElementsMatch(t, []any{privateFields["turn_id"], groupFields["turn_id"]},
			[]any{completed[0].ContextMap()["turn_id"], completed[1].ContextMap()["turn_id"]})

		idle, _ = sample(false, "oc_private", "om_recent")
		assert.Contains(t, idle, "回合关联：最近回合")
		assert.Contains(t, idle, "参数：\n```json\n"+`{"seconds":51}`+"\n```")
		send(true, "oc_group", "om_reset", "/new")
		q.workers.Wait()
		require.Len(t, posts, 1)
		assert.Contains(t, (<-posts).post, "本会话已重置。")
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

func TestFeishuDebugArgumentPost(t *testing.T) {
	for _, tc := range []struct {
		name, raw, escaped, fence string
	}{
		{name: "Markdown punctuation and backticks", raw: "{\n  \"text\": \"**bold** _italic_ # heading ~~~ ``` then `````\",\n  \"n\": 1\n}", fence: "``````"},
		{name: "ordinary punctuation and entities", raw: `{"text":"x < y &amp; wow! [label](custom:target)"}`, fence: "```"},
		{
			name:    "Feishu extension syntax",
			raw:     `{"text":"![image](img_fixture) !\\[image](img_fixture) &#33;&#91;image] <AT user_id=\"all\"> &lt;at user_id=\"all\"&gt; </at>"}`,
			escaped: `{"text":"\u0021[image](img_fixture) \u0021\\[image](img_fixture) \u0026#33;&#91;image] \u003cAT user_id=\"all\"> \u0026lt;at user_id=\"all\"&gt; \u003c/at>"}`,
			fence:   "```",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var tracker busyturn.Tracker[string]
			tracker.ToolStarted("fixture_tool", tc.raw)()
			s := debugSnapshot{Snapshot: tracker.Read(), at: time.Now()}
			in := incoming{id: "om_debug", chat: "oc_private", privateAuthorized: true}
			var post string
			b := bot{cfg: fixtureConfig, logger: zap.NewNop(),
				reply: func(_ context.Context, _ incoming, content string) error {
					post = content
					return nil
				},
			}
			b.debugCommand(t.Context(), in, s)
			nodes, err := decodePostNodes(post)
			require.NoError(t, err)
			require.Len(t, nodes, 1)
			assert.Equal(t, "md", nodes[0].Tag)
			_, args, found := strings.Cut(nodes[0].Text, "\n参数：\n")
			require.True(t, found)
			want := tc.escaped
			if want == "" {
				want = tc.raw
			}
			assert.Equal(t, tc.fence+"json\n"+want+"\n"+tc.fence, args)
			payload := strings.TrimSuffix(strings.TrimPrefix(args, tc.fence+"json\n"), "\n"+tc.fence)
			var original, sent map[string]any
			require.NoError(t, json.Unmarshal([]byte(tc.raw), &original))
			require.NoError(t, json.Unmarshal([]byte(payload), &sent))
			assert.Equal(t, original, sent)
		})
	}
}

func TestFeishuDebugArgumentWrappingLimit(t *testing.T) {
	var tracker busyturn.Tracker[string]
	in := incoming{id: "om_debug", chat: "oc_private"}
	s := debugSnapshot{at: time.Now()}
	const sample = `{"text":"😀"}`
	const wrapper = "```json\n" + sample + "\n```"
	render := func(raw string) string {
		tracker.ToolStarted("fixture_tool", raw)()
		s.Snapshot = tracker.Read()
		require.False(t, s.Args.Omitted)
		return s.text(in, "fixture-build")
	}
	prefix, _, found := strings.Cut(render(sample), wrapper)
	require.True(t, found)
	padding := conversation.MaxTextUnits - len(utf16.Encode([]rune(prefix+wrapper)))
	require.Positive(t, padding)
	raw := strings.Replace(sample, "😀", "😀"+strings.Repeat("a", padding), 1)
	fits := render(raw)
	assert.Equal(t, conversation.MaxTextUnits, len(utf16.Encode([]rune(fits))))
	assert.Equal(t, prefix+"```json\n"+raw+"\n```", fits)

	overflow := strings.Replace(raw, "😀", "😀a", 1)
	require.True(t, withinTextLimit(strings.TrimSuffix(prefix, "\n")+overflow))
	assert.Equal(t, strings.TrimSuffix(prefix, "\n")+"已省略", render(overflow))

	extension := strings.Replace(raw, "😀aa", "😀![", 1)
	require.NotEqual(t, raw, extension)
	require.True(t, withinTextLimit(prefix+"```json\n"+extension+"\n```"))
	assert.Equal(t, strings.TrimSuffix(prefix, "\n")+"已省略", render(extension))
	assert.Equal(t, strings.TrimSuffix(prefix, "\n")+"已省略", render(`{"text":`))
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

type testPostNode struct {
	Tag  string
	Text string
}

func decodePostNodes(post string) ([]testPostNode, error) {
	var document map[string]struct {
		Content [][]testPostNode
	}
	if err := json.Unmarshal([]byte(post), &document); err != nil {
		return nil, err
	}
	rows := document["zh_cn"].Content
	if len(rows) != 1 {
		return nil, fmt.Errorf("expected one post row, got %d", len(rows))
	}
	return rows[0], nil
}

func debugPostText(t *testing.T, post string) string {
	t.Helper()
	nodes, err := decodePostNodes(post)
	require.NoError(t, err)
	var lines []string
	for _, node := range nodes {
		lines = append(lines, node.Text)
	}
	return strings.Join(lines, "\n")
}

func assertSingleMarkdownPost(t *testing.T, post string) string {
	t.Helper()
	nodes, err := decodePostNodes(post)
	if assert.NoError(t, err) && assert.Len(t, nodes, 1) {
		assert.Equal(t, "md", nodes[0].Tag)
		return nodes[0].Text
	}
	return ""
}

func TestFeishuDebugDuringAttachmentFailureDelivery(t *testing.T) {
	for _, tc := range []struct {
		name, kind, notice, phase string
		bindFailure, continuation bool
	}{
		{name: "image", kind: "image", notice: imageFailureNotice, phase: busyturn.Send},
		{name: "file", kind: "file", notice: fileFailureNotice, phase: busyturn.Send},
		{name: "file bind failure", kind: "file", notice: fileFailureNotice, phase: busyturn.Send, bindFailure: true},
		{name: "unverified quote without text", notice: fileFailureNotice, phase: busyturn.Send},
		{name: "unverified quote with text", notice: fileFailureNotice, phase: busyturn.Input, continuation: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, channels, closeStore := openTestStore(t, t.TempDir())
				if tc.bindFailure {
					closeStore()
				}
				const preparation = 5 * time.Second
				const delivery = time.Second
				core, logs := observer.New(zap.InfoLevel)
				logger := zap.New(core, zap.Hooks(func(entry zapcore.Entry) error {
					switch entry.Message {
					case "Feishu inbound image unavailable", "Feishu inbound file unavailable":
						time.Sleep(preparation)
					}
					return nil
				}))
				release := make(chan struct{})
				started := make(chan time.Time, 1)
				posts := make(chan string, 1)
				modelCalls := 0
				b := bot{cfg: fixtureConfig, storage: channels, logger: logger,
					model: modelFunc(func(context.Context, []conversation.Message) (string, error) {
						modelCalls++
						return "continued", nil
					}),
					reply: func(ctx context.Context, in incoming, post string) error {
						switch in.id {
						case "om_debug":
							posts <- post
						case "om_first":
							nodes, err := decodePostNodes(post)
							if assert.NoError(t, err) && len(nodes) == 1 && nodes[0].Text == tc.notice {
								assert.Equal(t, "md", nodes[0].Tag)
								assert.Equal(t, tc.phase, debugTracker(ctx).Read().Phase)
								started <- time.Now()
								select {
								case <-release:
								case <-ctx.Done():
									return ctx.Err()
								}
							}
						}
						return nil
					},
				}
				ctx := t.Context()
				q := newInbox(ctx, b.cfg, b.turn)
				defer q.close()
				q.debug = b.debugCommand
				evt := fixtureEvent(t)
				msg := evt.Event.Message
				switch tc.kind {
				case "image":
					msg.MessageType, msg.Content = new("image"), new(`{"image_key":"img_fixture"}`)
				case "file":
					msg.MessageType, msg.Content = new("file"), new(`{"file_key":"file_v3_fixture","file_name":"fixture.pdf"}`)
				default:
					fixtureGroup(msg)
					msg.ParentId = new("om_parent")
					if !tc.continuation {
						msg.Content = new(`{"text":"@_user_1"}`)
					}
				}
				before := time.Now()
				require.NoError(t, b.receiver(q)(ctx, evt))
				time.Sleep(preparation)
				synctest.Wait()
				require.Len(t, started, 1)
				sendAt := <-started
				assert.Equal(t, preparation, sendAt.Sub(before))
				time.Sleep(delivery)
				require.NoError(t, b.receiver(q)(ctx, questionTextEvent(t, tc.kind == "", *msg.ChatId, "om_debug", "", "/debug")))
				synctest.Wait()
				require.Len(t, posts, 1)
				elapsed := delivery
				phaseStart := sendAt
				if tc.continuation {
					elapsed += preparation
					phaseStart = before
				}
				assert.Contains(t, debugPostText(t, <-posts), "当前阶段："+tc.phase+" · "+elapsed.String())
				entries := logs.FilterMessage("Feishu debug snapshot").All()
				require.Len(t, entries, 1)
				fields := entries[0].ContextMap()
				assert.Equal(t, tc.phase, fields["phase"])
				assert.Equal(t, phaseStart, fields["phase_started_at"])
				assert.Equal(t, sendAt.Add(delivery), fields["sampled_at"])
				assert.Equal(t, "om_first", fields["turn_start_message_id"])
				assert.Equal(t, true, fields["turn_active"])
				assert.Zero(t, modelCalls)
				close(release)
				q.workers.Wait()
				if tc.continuation {
					assert.Equal(t, 1, modelCalls)
				} else {
					assert.Zero(t, modelCalls)
				}
			})
		})
	}
}

type delayedStudioMenuSource struct {
	commandModelSource
	delay time.Duration
}

func (s *delayedStudioMenuSource) ModelProviders() []string {
	time.Sleep(s.delay)
	return s.commandModelSource.ModelProviders()
}

func (s *delayedStudioMenuSource) ProviderUsesAIStudio(id string) bool {
	time.Sleep(s.delay)
	return id == "fixture"
}

func TestFeishuDebugDuringProviderMenuDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const chat = "oc_private"
		const preparation = 5 * time.Second
		const delivery = time.Second

		ctx := t.Context()
		core, logs := observer.New(zap.InfoLevel)
		source := &delayedStudioMenuSource{delay: preparation}
		started := make(chan time.Time, 1)
		release := make(chan struct{})
		cards := make(chan testQuestionCard, 1)
		posts := make(chan string, 1)
		pause := func(ctx context.Context) error {
			started <- time.Now()
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		menus := newCommandMenus(fixtureConfig, func(ctx context.Context, in incoming, _ string, content string) (string, error) {
			assert.Equal(t, chat, in.chat)
			assert.Equal(t, "om_providers", in.id)
			assert.Equal(t, busyturn.Send, debugTracker(ctx).Read().Phase)
			cards <- testQuestionCard{chat: in.chat, id: "om_card", content: content}
			return "om_card", pause(ctx)
		})
		b := bot{cfg: fixtureConfig, storage: testChannels(t), logger: zap.New(core), menus: menus,
			telemetry: Telemetry{ModelMenus: source},
			reply: func(ctx context.Context, in incoming, post string) error {
				if in.id == "om_card" {
					assert.Equal(t, busyturn.Send, debugTracker(ctx).Read().Phase)
					assert.Contains(t, assertSingleMarkdownPost(t, post), chatcommands.AIStudioURL)
					return pause(ctx)
				}
				posts <- post
				return nil
			},
		}
		q := newInbox(ctx, b.cfg, b.turn)
		defer q.close()
		q.debug = b.debugCommand
		send := func(id, text string) {
			t.Helper()
			event := questionTextEvent(t, false, chat, id, "", text)
			_, accepted := accept(b.cfg, event)
			require.True(t, accepted, "fixture message %s must pass event admission", id)
			require.NoError(t, b.receiver(q)(ctx, event))
		}
		checkDelivery := func(before time.Time, debugID, turnID string) {
			t.Helper()
			time.Sleep(preparation)
			synctest.Wait()
			require.Len(t, started, 1)
			sendAt := <-started
			assert.Equal(t, preparation, sendAt.Sub(before))

			time.Sleep(delivery)
			send(debugID, "/debug")
			synctest.Wait()
			require.Len(t, posts, 1)
			assert.Contains(t, debugPostText(t, <-posts), "当前阶段："+busyturn.Send+" · "+delivery.String()+"\n")
			entries := logs.FilterMessage("Feishu debug snapshot").FilterField(zap.String("debug_message_id", debugID)).All()
			require.Len(t, entries, 1)
			fields := entries[0].ContextMap()
			assert.Equal(t, busyturn.Send, fields["phase"])
			assert.Equal(t, sendAt, fields["phase_started_at"])
			assert.Equal(t, sendAt.Add(delivery), fields["sampled_at"])
			assert.Equal(t, turnID, fields["turn_start_message_id"])
			assert.Equal(t, true, fields["turn_active"])

			release <- struct{}{}
			q.workers.Wait()
		}

		before := time.Now()
		send("om_providers", "/providers")
		checkDelivery(before, "om_debugcard", "om_providers")
		require.Len(t, cards, 1)
		card := <-cards
		choice := menuCardChoices(t, card.content, nil)["0"]
		require.NotEmpty(t, choice)

		before = time.Now()
		require.True(t, menus.accept(ctx, q, actionEvent(card, choice)))
		checkDelivery(before, "om_debuglink", "om_card")
		assert.Zero(t, source.usageCalls)

		send("om_debugidle", "/debug")
		synctest.Wait()
		require.Len(t, posts, 1)
		assert.Contains(t, debugPostText(t, <-posts), "当前阶段："+busyturn.Idle)
	})
}
