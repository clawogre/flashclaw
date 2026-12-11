package feishu

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/turnprogress"
	"flashclaw/internal/turnprogress/progresstest"
)

func TestFastTurnProgressCardRequiresPublicHistory(t *testing.T) {
	for _, tc := range []struct {
		name    string
		summary string
	}{
		{name: "no public event"},
		{name: "blank event", summary: " \n\t"},
		{name: "public event", summary: "检查已完成"},
		{name: "public event whitespace", summary: "    第一行\n\n    第二行\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Signal completion before the first refresh to exercise the fast path
			// without depending on SQLite or the scheduling of a real timer.
			history := new(progressHistory)
			history.append(time.Unix(0, 0), turnprogress.SummaryEntry(tc.summary), true)
			finishBy := make(chan time.Time, 1)
			finishBy <- time.Now().Add(turnprogress.FinishTimeout)
			var creates []string
			b := bot{logger: zap.NewNop(), cards: &progressCards{
				create: func(_ context.Context, _, source string, _ int, content string) (string, error) {
					assert.Equal(t, "om_fast", source)
					creates = append(creates, content)
					return "om_fast_card", nil
				},
				update: func(context.Context, string, string) error {
					t.Error("fast turn patched a card")
					return nil
				},
			}}
			b.runProgress(t.Context(), t.Context(), "oc_fast", "om_fast", history, finishBy, false)
			if strings.TrimSpace(tc.summary) == "" {
				assert.Empty(t, creates)
			} else {
				assert.Equal(t, []string{"08:00:00 🧠 " + tc.summary}, creates)
			}
		})
	}
}

func TestFeishuBufferedProgressKeepsBeijingSeconds(t *testing.T) {
	var history progressHistory
	first := time.Date(2026, time.December, 6, 13, 43, 7, 0, time.UTC)
	history.append(first, "🧠 first step", true)
	history.append(first.Add(5*time.Second), "🧠 second step", true)

	finishBy := make(chan time.Time, 1)
	finishBy <- time.Now().Add(turnprogress.FinishTimeout)
	var creates []string
	b := bot{logger: zap.NewNop(), cards: &progressCards{
		create: func(_ context.Context, _, _ string, _ int, content string) (string, error) {
			creates = append(creates, content)
			return "om_card", nil
		},
	}}
	b.runProgress(t.Context(), t.Context(), "oc_source", "om_source", &history, finishBy, false)
	assert.Equal(t, []string{"21:43:07 🧠 first step\n21:43:12 🧠 second step"}, creates)
}

func TestFeishuEventlessTurnNeverCreatesProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := bot{logger: zap.NewNop(), cards: &progressCards{
			create: func(context.Context, string, string, int, string) (string, error) {
				t.Error("eventless turn created a card")
				return "", io.ErrUnexpectedEOF
			},
		}}
		_, _, finish := b.startProgressHistory(t.Context(), "oc_empty", "om_empty", new(progressHistory), false)
		time.Sleep(3 * progressInterval)
		finish(nil)
	})
}

type progressFixtureModel struct{ modelFunc }

func (progressFixtureModel) Summarize(_ context.Context, _ string) (string, error) {
	return progresstest.Summary, nil
}

func TestFeishuPublicProgressHistoryThroughTurn(t *testing.T) {
	synctest.Test(t, testFeishuPublicProgressHistoryThroughTurn)
}

func testFeishuPublicProgressHistoryThroughTurn(t *testing.T) {
	type cardCall struct {
		id, content string
		create      bool
	}
	cards := make(chan cardCall, 16)
	posted := make(chan incoming, 2)
	completed := make(chan string, 2)
	releaseA, releaseB := make(chan struct{}), make(chan struct{})
	const inputB = "private incoming B"
	registry := progresstest.Registry(t)
	api := lark.NewClient("cli_parityfixture", "fake-value",
		lark.WithOpenBaseUrl("https://feishu.example.invalid"),
		lark.WithLogger(quietSDK{}),
		lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
			const base = "/open-apis/im/v1/messages/"
			data := `{"code":0}`
			if req.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
				data = `{"code":0,"tenant_access_token":"synthetic-token","expire":7200}`
			} else {
				id := strings.TrimPrefix(req.URL.Path, base)
				var body map[string]any
				assert.NoError(t, json.NewDecoder(req.Body).Decode(&body))
				content, ok := body["content"].(string)
				assert.True(t, ok)
				markdown, ok := checkProgressCardBody(t, content)
				if !ok {
					return nil, io.ErrUnexpectedEOF
				}
				create := req.Method == http.MethodPost
				if create {
					assert.Equal(t, "interactive", body["msg_type"])
					assert.Equal(t, strings.TrimSuffix(base, "/"), req.URL.Path)
					assert.Equal(t, "chat_id", req.URL.Query().Get("receive_id_type"))
					assert.NotContains(t, body, "reply_in_thread")
					chat, _ := body["receive_id"].(string)
					id = map[string]string{"oc_private": "om_Acard", "oc_group": "om_Bcard"}[chat]
					assert.NotEmpty(t, id)
					data = `{"code":0,"data":{"message_id":"` + id + `","chat_id":"` + chat + `"}}`
				} else {
					assert.Equal(t, http.MethodPatch, req.Method)
				}
				cards <- cardCall{id: id, content: markdown, create: create}
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(data)),
				Header: http.Header{"Content-Type": {"application/json"}}}, nil
		})))

	_, channels := storetest.Open(t, t.TempDir())
	b := bot{
		cfg: fixtureConfig, storage: channels, logger: zap.NewNop(),
		model: progressFixtureModel{func(ctx context.Context, messages []conversation.Message) (string, error) {
			release := releaseB
			if messages[len(messages)-1].Content == progresstest.Input {
				release = releaseA
				if err := progresstest.Report(ctx, registry); err != nil {
					return "", err
				}
			} else {
				conversation.ReportReasoningSummary(ctx, "B 的过程")
			}
			select {
			case <-release:
				return progresstest.Finish(ctx), nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}},
		cards: newProgressCards(api),
		reply: func(_ context.Context, in incoming, content string) error {
			assert.JSONEq(t, `{"zh_cn":{"content":[[{"tag":"md","text":"synthetic answer"}]]}}`, content)
			posted <- in
			return nil
		},
	}
	ctx := t.Context()
	scope := scopeFor(b.cfg, incoming{chat: "oc_private"})
	bound := storetest.Bind(t, channels, feishuIdentity(scope), conversation.Key{})
	progresstest.Seed(t, bound.History, bound.Key)
	progresstest.Align()

	q := newInbox(ctx, b.cfg, func(ctx context.Context, in incoming) {
		b.turn(ctx, in)
		completed <- in.id
	})
	defer q.close()
	private := fixtureEvent(t)
	private.Event.Message.MessageId = new("om_A")
	private.Event.Message.Content = new(`{"text":"` + progresstest.Input + `"}`)
	group := fixtureEvent(t)
	fixtureGroup(group.Event.Message)
	group.Event.Message.MessageId = new("om_B")
	group.Event.Message.Content = new(`{"text":"@_user_1 private incoming B"}`)
	require.NoError(t, b.receiver(q)(ctx, private))
	require.NoError(t, b.receiver(q)(ctx, group))

	liveA := strings.ReplaceAll(progresstest.Live(t), "08:00:59 ", "`08:00:59` ")
	liveA = strings.Replace(liveA, "检查记录 <at id=all>", "[检查记录](https://fixture.invalid) \\<at id=all>", 1)
	wantLive := map[string]string{
		"om_Acard": liveA,
		"om_Bcard": "`08:00:59` 🧠 B 的过程",
	}
	created := map[string]int{}
	checkCall := func(call cardCall) {
		t.Helper()
		if call.create {
			created[call.id]++
		}
		assert.Contains(t, []string{"om_Acard", "om_Bcard"}, call.id)
		for _, private := range []string{progresstest.Input, inputB, progresstest.Arguments, "max_chars", progresstest.Result, progresstest.Summary} {
			assert.NotContains(t, call.content, private)
		}
	}
	// Let both fixtures report their events before virtual time advances to the
	// first refresh. A mismatched card should report its actual text immediately.
	synctest.Wait()
	for range len(wantLive) {
		call := receive(t, cards)
		checkCall(call)
		want, pending := wantLive[call.id]
		require.True(t, pending, "unexpected live card %s: %q", call.id, call.content)
		require.True(t, call.create, "first live card must be created for %s", call.id)
		require.Equal(t, want, call.content, "live card %s", call.id)
		delete(wantLive, call.id)
	}

	finishedAt := time.Now()
	close(releaseB)
	assert.Equal(t, incoming{chat: "oc_group", id: "om_B", text: inputB, group: true, artifactText: true}, receive(t, posted))
	assert.Equal(t, "om_B", receive(t, completed))
	close(releaseA)
	assert.Equal(t, incoming{chat: "oc_private", id: "om_A", text: progresstest.Input, group: false, privateAuthorized: true, artifactText: true}, receive(t, posted))
	assert.Equal(t, "om_A", receive(t, completed))
	assert.Equal(t, finishedAt, time.Now(), "final entries must flush before the next refresh")
	// Closing the inbox cancels live turns. Join each turn before shutting it down
	// so the assertions below observe successful completion on its own merits.
	q.close()

	final := map[string]string{}
	for len(cards) > 0 {
		call := <-cards
		checkCall(call)
		assert.False(t, call.create, "last events must patch the existing card")
		assert.NotContains(t, final, call.id)
		final[call.id] = call.content
	}
	assert.Equal(t, map[string]string{
		"om_Acard": liveA + "\n`08:01:00` " + progresstest.Last,
		"om_Bcard": "`08:00:59` 🧠 B 的过程\n`08:01:00` " + progresstest.Last,
	}, final)
	assert.Equal(t, map[string]int{"om_Acard": 1, "om_Bcard": 1}, created)
}

func TestProgressHistoryUsesSharedVisibleBudget(t *testing.T) {
	var history progressHistory
	at := time.Unix(0, 0)
	old := turnprogress.ToolRoundTextLine(strings.Repeat("甲", turnprogress.MaxUTF16))
	newer := turnprogress.ToolRoundTextLine(strings.Repeat("乙", turnprogress.MaxUTF16))
	history.append(at, old, false)
	history.append(at, newer, false)
	history.append(at, newer, false)
	content := history.snapshot()
	// Two maximal lines would exceed the shared visible budget.
	assert.Equal(t, "08:00:00 "+newer, content)
	history.append(at, "💬 保留重复条目", false)
	history.append(at, "💬 保留重复条目", false)
	content = history.snapshot()
	assert.Equal(t, "08:00:00 "+newer+"\n08:00:00 💬 保留重复条目\n08:00:00 💬 保留重复条目", content)
}

func TestFeishuProgressCardsFollowPersistedBatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const chat = "oc_private"
		const messagesPath = "/open-apis/im/v1/messages"
		type cardRequest struct {
			method, path, markdown string
		}
		var requests []cardRequest
		var keys []string
		api := lark.NewClient("cli_segmentsfixture", "fake-value",
			lark.WithOpenBaseUrl("https://feishu.example.invalid"),
			lark.WithLogger(quietSDK{}),
			lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
					return fixtureResponse(http.StatusOK, `{"code":0,"tenant_access_token":"synthetic-token","expire":7200}`), nil
				}
				var body map[string]string
				assert.NoError(t, json.NewDecoder(req.Body).Decode(&body))
				markdown, ok := checkProgressCardBody(t, body["content"])
				if !ok {
					return nil, io.ErrUnexpectedEOF
				}
				requests = append(requests, cardRequest{req.Method, req.URL.Path, markdown})
				if req.Method == http.MethodPatch {
					assert.Len(t, body, 1)
					return fixtureResponse(http.StatusOK, `{"code":0}`), nil
				}
				assert.Equal(t, http.MethodPost, req.Method)
				assert.Equal(t, messagesPath, req.URL.Path)
				assert.Equal(t, "chat_id", req.URL.Query().Get("receive_id_type"))
				assert.Equal(t, chat, body["receive_id"])
				assert.Equal(t, "interactive", body["msg_type"])
				assert.ElementsMatch(t, []string{"receive_id", "msg_type", "content", "uuid"}, slices.Collect(maps.Keys(body)))
				assert.NotEmpty(t, body["uuid"])
				assert.NotContains(t, keys, body["uuid"])
				keys = append(keys, body["uuid"])
				id := "om_card" + string(rune('A'+len(keys)-1))
				return fixtureResponse(http.StatusOK, `{"code":0,"data":{"message_id":"`+id+`","chat_id":"`+chat+`"}}`), nil
			})))

		ctx := t.Context()
		store, channels := storetest.Open(t, t.TempDir())
		in := incoming{chat: chat, id: "om_first", text: "initial", privateAuthorized: true}
		scope := scopeFor(fixtureConfig, in)
		bound := bindFeishuFixture(t, channels, scope)
		entered, checkpoint := make(chan struct{}), make(chan struct{})
		var modelCalls, finalReplies int
		b := bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop(), cards: newProgressCards(api),
			model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
				modelCalls++
				conversation.ReportReasoningSummary(ctx, "正在核对 **最新提交** 的 `CI` 结果")
				close(entered)
				<-checkpoint
				batch, err := conversation.TakeFollowUps(ctx)
				assert.Equal(t, []string{"first supplement", "second supplement"}, batch)
				if err != nil {
					return "", err
				}
				time.Sleep(progressInterval + time.Millisecond)
				record, err := conversation.RecordToolRound(ctx, "继续核对 **测试** 的 `结果`",
					[]conversation.ToolCall{{ID: "fixture", Name: "fixture", Arguments: "{}"}})
				if err != nil {
					return "", err
				}
				if err := record(0, `{"status":"ok"}`); err != nil {
					return "", err
				}
				time.Sleep(progressInterval)
				batch, err = conversation.TakeFollowUps(ctx)
				assert.Equal(t, []string{"third supplement"}, batch)
				return "answer", err
			}),
			reply: func(_ context.Context, target incoming, content string) error {
				finalReplies++
				assert.Equal(t, in.id, target.id)
				assert.Equal(t, richText("answer"), content)
				return nil
			},
		}
		q := newInbox(ctx, b.cfg, b.turn)
		defer q.close()
		release := sync.OnceFunc(func() { close(checkpoint) })
		defer release()
		require.NoError(t, q.submit(ctx, in))
		<-entered
		submit := func(id, text string) {
			require.NoError(t, q.submit(ctx, incoming{chat: chat, id: id, text: text, privateAuthorized: true}))
		}
		submit("om_followA", "first supplement")
		submit("om_followB", "second supplement")
		time.Sleep(2 * progressInterval)
		synctest.Wait()
		assert.Len(t, requests, 1, "queued input must leave the original card alone")
		release()
		time.Sleep(progressInterval)
		synctest.Wait()
		submit("om_followC", "third supplement")
		q.workers.Wait()

		assert.Equal(t, []cardRequest{
			{http.MethodPost, messagesPath, "`08:00:00` 🧠 正在核对 **最新提交** 的 `CI` 结果"},
			{http.MethodPost, messagesPath, "`08:00:02` ↪️ 已接入补充"},
			{http.MethodPatch, messagesPath + "/om_cardB", "`08:00:02` ↪️ 已接入补充\n`08:00:03` 💬 继续核对 **测试** 的 `结果`"},
			{http.MethodPost, messagesPath, "`08:00:04` ↪️ 已接入补充"},
		}, requests)
		assert.Equal(t, 1, modelCalls)
		assert.Equal(t, 1, finalReplies)
		turns := handoffFixtureTurns(t, store, feishuMapping{Key: bound.Key, Scope: scope})
		require.Len(t, turns, 1)
		assert.Equal(t, "initial\n\nfirst supplement\n\nsecond supplement\n\nthird supplement", turns[0].User)
	})
}

// Check the actual card payload, not a second call to the production encoder.
func checkProgressCardBody(t *testing.T, payload string) (string, bool) {
	t.Helper()
	var card struct {
		Body struct {
			Elements []struct {
				Content json.RawMessage `json:"content"`
			} `json:"elements"`
		} `json:"body"`
	}
	if !assert.NoError(t, json.Unmarshal([]byte(payload), &card)) || !assert.Len(t, card.Body.Elements, 1) {
		return "", false
	}
	raw := card.Body.Elements[0].Content
	var markdown string
	if !assert.NoError(t, json.Unmarshal(raw, &markdown)) {
		return "", false
	}
	// Assert the exact layout, including the absence of any color or padding overrides.
	ok := assert.JSONEq(t, `{"schema":"2.0","config":{"update_multi":true},"body":{"elements":[{"tag":"markdown","content":`+string(raw)+`}]}}`, payload)
	return markdown, ok
}

func TestFeishuProgressCardMarkdownExtensionsStayLiteral(t *testing.T) {
	content, ok := checkProgressCardBody(t, progressContent("17:54:01 💬 **最新提交** `CI` <person id='ou_fixture'></person> &lt;link url='fixture'&gt;cap&lt;/link&gt;"))
	require.True(t, ok)
	assert.Equal(t, "`17:54:01` 💬 **最新提交** `CI` \\<person id='ou_fixture'>\\</person> \\<link url='fixture'&gt;cap\\</link&gt;", content)
}

func TestFeishuLongSummarySegmentsAreNotDroppedByCardBudget(t *testing.T) {
	var history progressHistory
	head := strings.Repeat("甲", 100)
	tail := strings.Repeat("乙", 5000) + "末尾"
	summary := head + "\n" + tail
	require.GreaterOrEqual(t, len(turnprogress.SummaryEntries(summary)), 2)

	// Use the same sink path as a live turn: overflow entries are sealed into
	// separate cards instead of being dropped from the bounded current card.
	history.appendSummary(time.Unix(0, 0), summary)

	var cards []string
	for {
		_, card, sealed := history.next()
		if card.content != "" {
			cards = append(cards, card.content)
		}
		if !sealed {
			break
		}
	}
	require.GreaterOrEqual(t, len(cards), 2)
	require.Contains(t, cards[0], head)

	var visible strings.Builder
	for _, card := range cards {
		for line := range strings.SplitSeq(card, "\n") {
			line = strings.TrimPrefix(line, "08:00:00 ")
			line = strings.TrimPrefix(line, "🧠 ")
			visible.WriteString(line)
		}
	}
	require.Equal(t, head+tail, visible.String())
}

func TestFeishuHeaderCardLaysSummaryOutOfBodyBudget(t *testing.T) {
	var history progressHistory
	at := time.Unix(0, 0)
	history.append(at, "🧠 prior turn line", true)
	// rotate seals the prior card and installs the follow-up header, which
	// reserves part of the 4096 budget and must shrink the summary body budget.
	history.rotate(at)

	summary := "HEAD标记" + strings.Repeat("甲", 4100) + "TAIL标记"
	require.GreaterOrEqual(t, len(turnprogress.SummaryEntriesWithin(summary, history.bodyBudget())), 2)
	history.appendSummary(at, summary)

	var cards []string
	for {
		_, card, sealed := history.next()
		if card.content != "" {
			cards = append(cards, card.content)
		}
		if !sealed {
			break
		}
	}
	// First card is the sealed prior turn; the split summary fills later cards.
	require.GreaterOrEqual(t, len(cards), 3)

	headCard, tailCard := -1, -1
	var body strings.Builder
	for i, card := range cards {
		require.LessOrEqual(t, turnprogress.UTF16Units(card), turnprogress.MaxUTF16)
		if strings.Contains(card, "HEAD标记") {
			headCard = i
		}
		if strings.Contains(card, "TAIL标记") {
			tailCard = i
		}
		for line := range strings.SplitSeq(card, "\n") {
			if !strings.Contains(line, "🧠") {
				continue
			}
			line = strings.TrimPrefix(line, "08:00:00 ")
			line = strings.TrimPrefix(line, "🧠 ")
			body.WriteString(line)
		}
	}
	// The markers on both sides of the split boundary survive on distinct cards.
	require.GreaterOrEqual(t, headCard, 1)
	require.NotEqual(t, headCard, tailCard)
	// Every source rune is retained: the old serialization-time LimitLine clip
	// would drop the tail of the budget-filling segment and lose runes/markers.
	rebuilt := body.String()
	require.Equal(t, 4100, strings.Count(rebuilt, "甲"))
	require.Contains(t, rebuilt, "HEAD标记")
	require.Contains(t, rebuilt, "TAIL标记")
}
