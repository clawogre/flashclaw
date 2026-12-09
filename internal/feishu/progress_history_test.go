package feishu

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Signal completion before the first refresh to exercise the fast path
			// without depending on SQLite or the scheduling of a real timer.
			history := new(progressHistory)
			history.append(time.Unix(0, 0), turnprogress.SummaryEntry(tc.summary), true)
			finished := make(chan struct{})
			close(finished)
			var creates []string
			b := bot{logger: zap.NewNop(), cards: &progressCards{
				create: func(_ context.Context, source, content string) (string, error) {
					assert.Equal(t, "om_fast", source)
					creates = append(creates, content)
					return "om_fast_card", nil
				},
				update: func(context.Context, string, string) error {
					t.Error("fast turn patched a card")
					return nil
				},
			}}
			b.runProgress(t.Context(), "om_fast", history, finished, false)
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

	finished := make(chan struct{})
	close(finished)
	var creates []string
	b := bot{logger: zap.NewNop(), cards: &progressCards{
		create: func(_ context.Context, _, content string) (string, error) {
			creates = append(creates, content)
			return "om_card", nil
		},
	}}
	b.runProgress(t.Context(), "om_source", &history, finished, false)
	assert.Equal(t, []string{"21:43:07 🧠 first step\n21:43:12 🧠 second step"}, creates)
}

func TestFeishuEventlessTurnNeverCreatesProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := bot{logger: zap.NewNop(), cards: &progressCards{
			create: func(context.Context, string, string) (string, error) {
				t.Error("eventless turn created a card")
				return "", io.ErrUnexpectedEOF
			},
		}}
		_, _, finish := b.startProgressHistory(t.Context(), "om_empty", new(progressHistory), false)
		time.Sleep(3 * progressInterval)
		finish()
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
				var card struct {
					Elements []struct {
						Text map[string]string `json:"text"`
					} `json:"elements"`
				}
				assert.NoError(t, json.Unmarshal([]byte(content), &card))
				if !assert.Len(t, card.Elements, 1) {
					return nil, io.ErrUnexpectedEOF
				}
				text := card.Elements[0].Text
				assert.Equal(t, "plain_text", text["tag"])
				create := req.Method == http.MethodPost
				if create {
					assert.Equal(t, "interactive", body["msg_type"])
					assert.Equal(t, false, body["reply_in_thread"])
					assert.True(t, strings.HasSuffix(id, "/reply"))
					id = strings.TrimSuffix(id, "/reply") + "card"
					data = `{"code":0,"data":{"message_id":"` + id + `"}}`
				} else {
					assert.Equal(t, http.MethodPatch, req.Method)
				}
				cards <- cardCall{id: id, content: text["content"], create: create}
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

	liveA := progresstest.Live(t)
	wantLive := map[string]string{
		"om_Acard": liveA,
		"om_Bcard": "08:00:59 🧠 B 的过程",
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
		"om_Acard": liveA + "\n08:01:00 " + progresstest.Last,
		"om_Bcard": "08:00:59 🧠 B 的过程\n08:01:00 " + progresstest.Last,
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
