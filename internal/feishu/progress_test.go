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
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/conversation"
	"flashclaw/internal/turnprogress"
)

func TestProgressCardsStayWithTheirTurns(t *testing.T) {
	synctest.Test(t, testProgressCardsStayWithTheirTurns)
}

func testProgressCardsStayWithTheirTurns(t *testing.T) {
	type patch struct{ id, status string }
	created := make(chan string, 4)
	patches := make(chan patch, 8)
	replied := make(chan incoming, 4)
	releaseA, releaseB := make(chan struct{}), make(chan struct{})
	cfg := fixtureConfig
	cfg.GroupChatIDs = []string{"oc_A", "oc_B"}
	b := bot{
		cfg: cfg, storage: testChannels(t), logger: zap.NewNop(),
		model: modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
			conversation.ReportReasoningSummary(ctx, "合成过程")
			release := releaseA
			if messages[len(messages)-1].Content == "second" {
				release = releaseB
			}
			select {
			case <-release:
				return "answer", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}),
		cards: &progressCards{
			create: func(_ context.Context, _, source string, _ int, status string) (string, error) {
				assert.Equal(t, "08:00:00 💭 合成过程", status)
				created <- source
				return "card_" + source, nil
			},
			update: func(_ context.Context, id, status string) error {
				patches <- patch{id, status}
				return nil
			},
		},
		reply: func(_ context.Context, in incoming, content string) error {
			assert.JSONEq(t, `{"zh_cn":{"content":[[{"tag":"md","text":"answer"}]]}}`, content)
			replied <- in
			return nil
		},
	}
	q := newInbox(t.Context(), b.cfg, b.turn)
	defer q.close()
	event := fixtureEvent(t)
	fixtureGroup(event.Event.Message)
	event.Event.Message.ChatId = new("oc_A")
	event.Event.Message.MessageId = new("om_A")
	event.Event.Message.Content = new(`{"text":"@_user_1 first"}`)
	first, ok := accept(cfg, event)
	require.True(t, ok)
	event.Event.Message.ChatId = new("oc_B")
	event.Event.Message.MessageId = new("om_B")
	event.Event.Message.Content = new(`{"text":"@_user_1 second"}`)
	second, ok := accept(cfg, event)
	require.True(t, ok)
	require.NoError(t, q.submit(t.Context(), first))
	require.NoError(t, q.submit(t.Context(), first))
	require.NoError(t, q.submit(t.Context(), second))
	assert.ElementsMatch(t, []string{"om_A", "om_B"}, []string{receive(t, created), receive(t, created)})
	for _, turn := range []struct {
		release chan struct{}
		in      incoming
	}{
		{releaseB, incoming{chat: "oc_B", id: "om_B", text: "second", group: true, artifactText: true}},
		{releaseA, incoming{chat: "oc_A", id: "om_A", text: "first", group: true, artifactText: true}},
	} {
		close(turn.release)
		assert.Equal(t, turn.in, receive(t, replied))
	}

	synctest.Wait()
	q.close()
	assert.Empty(t, created)
	assert.Empty(t, patches)
	assert.Empty(t, replied)
}

func TestProgressSDKFailuresAllowFinalPost(t *testing.T) {
	for _, scenario := range []struct {
		name             string
		failCreate       bool
		emptyPostReceipt bool
		patchStatus      int
		patchBody        string
		retryAfter       string
		wantPatches      int
	}{
		{name: "success", patchStatus: 200, patchBody: `{"code":0}`, wantPatches: 1},
		{name: "empty final post receipt", emptyPostReceipt: true, patchStatus: 200, patchBody: `{"code":0}`, wantPatches: 2},
		{name: "create rejected", failCreate: true},
		{name: "patch rejected", patchStatus: 400, patchBody: `{"code":230027,"msg":"fixture-secret"}`, wantPatches: 1},
		{name: "message rate limited", patchStatus: 400, patchBody: `{"code":230020}`, wantPatches: 2},
		{name: "HTTP rate limited", patchStatus: 429, patchBody: "rate limited", wantPatches: 2},
		{name: "long retry hint", patchStatus: 429, patchBody: "rate limited", retryAfter: "60", wantPatches: 1},
		{name: "missing code", patchStatus: 200, patchBody: `{}`, wantPatches: 1},
		{name: "null code", patchStatus: 200, patchBody: `{"code":null}`, wantPatches: 1},
		{name: "malformed body", patchStatus: 200, patchBody: `{"code":0`, wantPatches: 1},
		{name: "zero code on HTTP error", patchStatus: 400, patchBody: `{"code":0}`, wantPatches: 1},
	} {
		test := func(t *testing.T) {
			created := make(chan struct{})
			patchStarted := make(chan struct{}, 1)
			postSent := make(chan struct{})
			var cardUUID, postUUID string
			var creates, patches, posts int
			api := lark.NewClient("cli_progressfixture", "fake-value",
				lark.WithOpenBaseUrl("https://feishu.example.invalid"),
				lark.WithLogger(quietSDK{}),
				lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
					assert.Equal(t, "feishu.example.invalid", req.URL.Host)
					status, data := http.StatusOK, `{"code":0}`
					header := http.Header{"Content-Type": {"application/json"}}
					switch req.URL.Path {
					case "/open-apis/auth/v3/tenant_access_token/internal":
						data = `{"code":0,"tenant_access_token":"synthetic-token","expire":7200}`
					case "/open-apis/im/v1/messages":
						assert.Equal(t, http.MethodPost, req.Method)
						assert.Equal(t, "chat_id", req.URL.Query().Get("receive_id_type"))
						var body map[string]string
						assert.NoError(t, json.NewDecoder(req.Body).Decode(&body))
						assert.Equal(t, "oc_fixture", body["receive_id"])
						assert.NotContains(t, body, "reply_in_thread")
						if body["msg_type"] == "interactive" {
							creates++
							cardUUID = body["uuid"]
							assert.JSONEq(t, progressContent("08:00:00 💭 合成过程"), body["content"])
							data = `{"code":0,"data":{"message_id":"om_card","chat_id":"oc_fixture"}}`
							if scenario.failCreate {
								status, data = 400, `{"code":230027,"msg":"fixture-secret"}`
							}
							close(created)
							break
						}
						assert.Equal(t, "post", body["msg_type"])
						assert.JSONEq(t, `{"zh_cn":{"content":[[{"tag":"md","text":"synthetic answer"}]]}}`, body["content"])
						posts++
						postUUID = body["uuid"]
						data = `{"code":0,"data":{"message_id":"om_answer"}}`
						if scenario.emptyPostReceipt {
							data = `{}`
						}
						close(postSent)
					case "/open-apis/im/v1/messages/om_card":
						patches++
						assert.Equal(t, http.MethodPatch, req.Method)
						var body map[string]string
						assert.NoError(t, json.NewDecoder(req.Body).Decode(&body))
						assert.Len(t, body, 1)
						want := "08:00:00 💭 合成过程\n08:00:01 💭 继续检查"
						if scenario.emptyPostReceipt && patches == 2 {
							want += "\n08:00:02 💭 末尾检查"
						}
						assert.JSONEq(t, progressContent(want), body["content"])
						if patches == 1 {
							patchStarted <- struct{}{}
							// The post must be sent while this update is still in flight.
							select {
							case <-postSent:
							case <-req.Context().Done():
								assert.Fail(t, "final post waited for the progress request")
								return nil, req.Context().Err()
							}
						}
						status, data = scenario.patchStatus, scenario.patchBody
						if !json.Valid([]byte(data)) {
							header.Set("Content-Type", "text/plain")
						}
						if scenario.retryAfter != "" {
							header.Set("Retry-After", scenario.retryAfter)
						}
					default:
						assert.Fail(t, "unexpected request", req.URL.Path)
					}
					return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(data)), Header: header}, nil
				})))
			b := bot{
				cfg: fixtureConfig, storage: testChannels(t), logger: zap.NewNop(), cards: newProgressCards(api),
				model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
					conversation.ReportReasoningSummary(ctx, "合成过程")
					select {
					case <-created:
					case <-ctx.Done():
						return "", ctx.Err()
					}
					if !scenario.failCreate {
						conversation.ReportReasoningSummary(ctx, "继续检查")
						select {
						case <-patchStarted:
						case <-ctx.Done():
							return "", ctx.Err()
						}
					}
					if scenario.emptyPostReceipt {
						conversation.ReportReasoningSummary(ctx, "末尾检查")
					}
					return "synthetic answer", nil
				}),
				reply: func(ctx context.Context, in incoming, content string) error {
					return sendPost(ctx, api, in, content)
				},
			}
			ctx, cancel := context.WithTimeout(t.Context(), 8*progressInterval)
			defer cancel()
			b.turn(ctx, incoming{chat: "oc_fixture", id: "om_fixture", text: "synthetic", privateAuthorized: true})
			assert.Equal(t, 1, creates)
			assert.Equal(t, 1, posts)
			assert.Equal(t, scenario.wantPatches, patches)
			assert.NotEmpty(t, cardUUID)
			assert.NotEmpty(t, postUUID)
			assert.NotEqual(t, cardUUID, postUUID)
		}
		t.Run(scenario.name, func(t *testing.T) {
			synctest.Test(t, test)
		})
	}
}

func TestProgressClosesOnCancellation(t *testing.T) {
	synctest.Test(t, testProgressClosesOnCancellation)
}

func testProgressClosesOnCancellation(t *testing.T) {
	created := make(chan struct{}, 1)
	statuses := make(chan string, 4)
	b := bot{
		cfg: fixtureConfig, storage: testChannels(t), logger: zap.NewNop(),
		cards: &progressCards{
			create: func(_ context.Context, _, _ string, _ int, text string) (string, error) {
				assert.Equal(t, "08:00:00 💭 合成过程", text)
				created <- struct{}{}
				return "om_fixturecard", nil
			},
			update: func(ctx context.Context, id, status string) error {
				assert.Equal(t, "om_fixturecard", id)
				assert.NoError(t, ctx.Err())
				_, bounded := ctx.Deadline()
				assert.True(t, bounded)
				statuses <- status
				return nil
			},
		},
		model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
			conversation.ReportReasoningSummary(ctx, "合成过程")
			<-ctx.Done()
			return "", ctx.Err()
		}),
		reply: func(context.Context, incoming, string) error {
			assert.Fail(t, "canceled turn sent a final post")
			return nil
		},
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.turn(ctx, incoming{chat: "oc_fixture", id: "om_fixture", text: "synthetic", privateAuthorized: true})
	}()
	receive(t, created)
	cancel()
	receive(t, done)
	assert.Empty(t, statuses)
}

func TestProgressCoalescesWhileCardIsBeingCreated(t *testing.T) {
	synctest.Test(t, testProgressCoalescesWhileCardIsBeingCreated)
}

func testProgressCoalescesWhileCardIsBeingCreated(t *testing.T) {
	createStarted := make(chan struct{})
	postStarted := make(chan struct{})
	releasePost := make(chan struct{})
	statuses := make(chan string, 4)
	b := bot{
		cfg: fixtureConfig, storage: testChannels(t), logger: zap.NewNop(),
		cards: &progressCards{
			create: func(ctx context.Context, _, _ string, _ int, _ string) (string, error) {
				close(createStarted)
				select {
				case <-postStarted:
					return "om_fixturecard", nil
				case <-ctx.Done():
					return "", ctx.Err()
				}
			},
			update: func(_ context.Context, _ string, status string) error {
				statuses <- status
				return nil
			},
		},
		model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
			conversation.ReportReasoningSummary(ctx, "合成过程")
			select {
			case <-createStarted:
				conversation.ReportReasoningSummary(ctx, "继续检查")
				return "synthetic answer", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}),
		reply: func(ctx context.Context, _ incoming, _ string) error {
			close(postStarted)
			select {
			case <-releasePost:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.turn(ctx, incoming{chat: "oc_fixture", id: "om_fixture", text: "synthetic", privateAuthorized: true})
	}()
	assert.Equal(t, "08:00:00 💭 合成过程\n08:00:01 💭 继续检查", receive(t, statuses))
	close(releasePost)
	receive(t, done)
	assert.Empty(t, statuses)
}

func TestProgressClosesAfterHTTPErrorOnCancellation(t *testing.T) {
	synctest.Test(t, testProgressClosesAfterHTTPErrorOnCancellation)
}

func testProgressClosesAfterHTTPErrorOnCancellation(t *testing.T) {
	created := make(chan struct{})
	patchStarted := make(chan struct{})
	var patches int
	api := lark.NewClient("cli_progresscancelfixture", "fake-value",
		lark.WithOpenBaseUrl("https://feishu.example.invalid"),
		lark.WithLogger(quietSDK{}),
		lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
			assert.Equal(t, "feishu.example.invalid", req.URL.Host)
			status, data := http.StatusOK, ""
			switch req.URL.Path {
			case "/open-apis/auth/v3/tenant_access_token/internal":
				data = `{"code":0,"tenant_access_token":"synthetic-token","expire":7200}`
			case "/open-apis/im/v1/messages":
				assert.Equal(t, http.MethodPost, req.Method)
				var body struct {
					Kind string `json:"msg_type"`
				}
				if !assert.NoError(t, json.NewDecoder(req.Body).Decode(&body)) ||
					!assert.Equal(t, "interactive", body.Kind) {
					return nil, io.ErrUnexpectedEOF
				}
				data = `{"code":0,"data":{"message_id":"om_fixturecard","chat_id":"oc_fixture"}}`
				close(created)
			case "/open-apis/im/v1/messages/om_fixturecard":
				assert.Equal(t, http.MethodPatch, req.Method)
				var body map[string]string
				assert.NoError(t, json.NewDecoder(req.Body).Decode(&body))
				patches++
				switch patches {
				case 1:
					assert.JSONEq(t, progressContent("08:00:00 💭 合成过程\n08:00:01 💭 继续检查"), body["content"])
					close(patchStarted)
					<-req.Context().Done()
					assert.ErrorIs(t, req.Context().Err(), context.Canceled)
					status, data = http.StatusBadRequest, `{"code":230027}`
				case 2:
					assert.JSONEq(t, progressContent("08:00:00 💭 合成过程\n08:00:01 💭 继续检查"), body["content"])
					assert.NoError(t, req.Context().Err())
					_, bounded := req.Context().Deadline()
					assert.True(t, bounded)
					data = `{"code":0}`
				default:
					assert.Fail(t, "unexpected extra card update")
					return nil, io.ErrUnexpectedEOF
				}
			default:
				assert.Fail(t, "unexpected request", req.URL.Path)
				return nil, io.ErrUnexpectedEOF
			}
			return &http.Response{StatusCode: status,
				Body: io.NopCloser(strings.NewReader(data)), Header: http.Header{"Content-Type": {"application/json"}}}, nil
		})))
	b := bot{
		cfg: fixtureConfig, storage: testChannels(t), logger: zap.NewNop(), cards: newProgressCards(api),
		model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
			conversation.ReportReasoningSummary(ctx, "合成过程")
			select {
			case <-created:
				conversation.ReportReasoningSummary(ctx, "继续检查")
			case <-ctx.Done():
				return "", ctx.Err()
			}
			<-ctx.Done()
			return "", ctx.Err()
		}),
		reply: func(ctx context.Context, in incoming, content string) error {
			return sendPost(ctx, api, in, content)
		},
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.turn(ctx, incoming{chat: "oc_fixture", id: "om_fixture", text: "synthetic", privateAuthorized: true})
	}()
	receive(t, patchStarted)
	cancel()
	receive(t, done)
	assert.Equal(t, 2, patches)
}

// slowProgressCreate simulates an acknowledged request delayed by Feishu.
func slowProgressCreate(ctx context.Context, delay time.Duration) (string, error) {
	select {
	case <-time.After(delay):
		return "om_fixturecard", nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// Drive the worker with already laid-out full pages independently of the
// current preview size/cap. The public report path is covered separately.
func seedFullSummaryPages(history *progressHistory, count int) {
	const prefix = "💭 "
	body := prefix + strings.Repeat("甲", turnprogress.MaxUTF16-turnprogress.TimestampWidth-turnprogress.UTF16Units(prefix))
	for range count {
		history.append(time.Now(), body, true)
	}
}

func TestProgressFinalReplyDoesNotWaitForEveryOverflowCard(t *testing.T) {
	synctest.Test(t, testProgressFinalReplyDoesNotWaitForEveryOverflowCard)
}

func testProgressFinalReplyDoesNotWaitForEveryOverflowCard(t *testing.T) {
	const perCard = 1500 * time.Millisecond
	b := bot{logger: zap.NewNop(), cards: &progressCards{
		create: func(ctx context.Context, _, _ string, _ int, _ string) (string, error) {
			return slowProgressCreate(ctx, perCard)
		},
	}}
	run := func(pages int) time.Duration {
		history := new(progressHistory)
		_, _, finish := b.startProgressHistory(t.Context(), "oc_fixture", "om_fixture", history, false)
		seedFullSummaryPages(history, pages)
		start := time.Now()
		finish(nil)
		return time.Since(start)
	}

	// Two cards finish within budget. Eight would take 12s, but the budget
	// expires during the third write. The worker joins that write, then skips
	// the rest before handing over the receipt.
	assert.Equal(t, 2*perCard, run(2))
	assert.Equal(t, 3*perCard, run(8))
}

func TestProgressAbandonedCardsCountThoseNeverStarted(t *testing.T) {
	synctest.Test(t, testProgressAbandonedCardsCountThoseNeverStarted)
}

func testProgressAbandonedCardsCountThoseNeverStarted(t *testing.T) {
	// With three cards at 2.5s each, the second is in flight at the 4s
	// deadline. The only abandoned card is the still-open third segment.
	core, logs := observer.New(zap.WarnLevel)
	var created int
	b := bot{logger: zap.New(core), cards: &progressCards{
		create: func(ctx context.Context, _, _ string, _ int, _ string) (string, error) {
			created++
			return slowProgressCreate(ctx, 2500*time.Millisecond)
		},
	}}
	history := new(progressHistory)
	_, _, finish := b.startProgressHistory(t.Context(), "oc_fixture", "om_fixture", history, false)
	seedFullSummaryPages(history, 3)
	finish(nil)

	assert.Equal(t, 2, created)
	warnings := logs.FilterMessage("Feishu progress cards abandoned after the flush budget").All()
	require.Len(t, warnings, 1)
	assert.Equal(t, int64(1), warnings[0].ContextMap()["unsent_cards"])
}

func TestProgressFlushBudgetKeepsFollowUpNoticeCards(t *testing.T) {
	synctest.Test(t, testProgressFlushBudgetKeepsFollowUpNoticeCards)
}

func testProgressFlushBudgetKeepsFollowUpNoticeCards(t *testing.T) {
	// The fourth batch has not started at the 4s mark. It must still be
	// shown even without a body, rather than dropped as summary overflow.
	const perCard = 1500 * time.Millisecond
	var created []string
	b := bot{logger: zap.NewNop(), cards: &progressCards{
		create: func(ctx context.Context, _, _ string, _ int, content string) (string, error) {
			created = append(created, content)
			return slowProgressCreate(ctx, perCard)
		},
	}}
	history := new(progressHistory)
	_, _, finish := b.startProgressHistory(t.Context(), "oc_fixture", "om_fixture", history, false)
	start := time.Now()
	var expected []string
	for i := range 4 {
		at := start.Add(time.Duration(i) * time.Second)
		history.rotate(at)
		expected = append(expected, turnprogress.Timestamp(at, "↪️ 已接入补充"))
	}
	finish(nil)

	assert.Equal(t, expected, created)
	assert.Equal(t, 4*perCard, time.Since(start))
}

func TestProgressReceiptIsHandedOverAfterTheWorkerStops(t *testing.T) {
	synctest.Test(t, testProgressReceiptIsHandedOverAfterTheWorkerStops)
}

func testProgressReceiptIsHandedOverAfterTheWorkerStops(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	b := bot{logger: zap.NewNop(), cards: &progressCards{
		create: func(context.Context, string, string, int, string) (string, error) {
			return "om_fixturecard", nil
		},
		update: func(ctx context.Context, _, _ string) error {
			close(started)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}}
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	history := new(progressHistory)
	observed, _, finish := b.startProgressHistory(ctx, "oc_fixture", "om_fixture", history, false)
	conversation.ReportReasoningSummary(observed, "first")
	time.Sleep(progressInterval)
	synctest.Wait()
	first := history.acknowledged()
	require.Equal(t, "om_fixturecard", first.MessageID)

	conversation.ReportReasoningSummary(observed, "second")
	handedOver := make(chan conversation.RecoveryProgress, 1)
	go func() { handedOver <- finish(nil) }()
	select {
	case <-started:
	case <-handedOver:
		t.Fatal("finish returned without attempting the final update")
	}
	cancel(conversation.ErrShutdown)
	synctest.Wait()
	assert.Zero(t, len(handedOver), "shutdown must wait for the in-flight update")
	close(release)

	receipt := <-handedOver
	assert.Equal(t, first.MessageID, receipt.MessageID, "recovery can reuse the same card")
	assert.Contains(t, receipt.Text, "second", "recovery gets the acknowledged final update")
	assert.Equal(t, receipt, history.acknowledged())
}

func TestTimerProgressBudgetDoesNotCancelFollowUpNotice(t *testing.T) {
	const perCard = 1500 * time.Millisecond
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		batches int
		postAt  time.Duration
	}{
		{name: "short deadline", timeout: 2 * time.Second, batches: 1, postAt: time.Second},
		{name: "no deadline", batches: 4, postAt: turnprogress.FinishTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				if tc.timeout != 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.timeout)
					defer cancel()
				}
				var completed []string
				b := bot{logger: zap.NewNop(), cards: &progressCards{
					create: func(ctx context.Context, _, _ string, _ int, content string) (string, error) {
						id, err := slowProgressCreate(ctx, perCard)
						if err == nil {
							completed = append(completed, content)
						}
						return id, err
					},
				}}
				history := new(progressHistory)
				_, _, finish := b.startProgressHistory(ctx, "oc_fixture", "om_fixture", history, true)
				start := time.Now()
				expected := make([]string, 0, tc.batches)
				for i := range tc.batches {
					at := start.Add(time.Duration(i) * time.Second)
					history.rotate(at)
					expected = append(expected, turnprogress.Timestamp(at, "↪️ 已接入补充"))
				}
				var postedAt time.Time
				receipt := finish(func() { postedAt = time.Now() })
				assert.Equal(t, tc.postAt, postedAt.Sub(start))
				assert.Equal(t, time.Duration(tc.batches)*perCard, time.Since(start))
				assert.Equal(t, expected, completed)
				assert.Equal(t, "om_fixturecard", receipt.MessageID)
			})
		})
	}
}

func TestProgressKeepsFullSummaryBeforeToolActivity(t *testing.T) {
	for _, tc := range []struct {
		name             string
		alreadyPublished bool
	}{{name: "batched"}, {name: "visible", alreadyPublished: true}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var creates []string
				b := bot{logger: zap.NewNop(), cards: &progressCards{
					create: func(_ context.Context, _, _ string, segment int, text string) (string, error) {
						assert.Equal(t, len(creates), segment)
						creates = append(creates, text)
						return "om_progress", nil
					},
					update: func(context.Context, string, string) error {
						t.Error("overwrote previously published summary")
						return nil
					},
				}}
				history := new(progressHistory)
				observed, _, finish := b.startProgressHistory(t.Context(), "oc_fixture", "om_fixture", history, false)
				first, last := "首", "尾"
				for range 19 {
					conversation.ReportReasoningSummary(observed, first+strings.Repeat("🙂", 98)+last)
				}
				// Fill exactly the 88 UTF-16 units still available on page one.
				conversation.ReportReasoningSummary(observed, strings.Repeat("a", 74)+last)
				if tc.alreadyPublished {
					time.Sleep(progressInterval + time.Millisecond)
					synctest.Wait()
					require.Len(t, creates, 1)
				}
				history.append(time.Now(), turnprogress.ToolActivityLine("read_file", "fixture.go"), false)
				conversation.ReportReasoningSummary(observed, "next summary")
				finish(nil)
				require.Len(t, creates, 2)
				assert.Contains(t, creates[0], first)
				assert.True(t, strings.HasSuffix(creates[0], last))
				assert.Contains(t, creates[1], "🔍 查看 fixture.go\n")
				assert.True(t, strings.HasSuffix(creates[1], "💭 next summary"))
			})
		})
	}
}

func TestFeishuInvalidToolProgressRendersInlineCode(t *testing.T) {
	line := turnprogress.InvalidToolCallLine("unknown_tool", "{\"x\":\"`tag` <at id=all>\"}\n")
	var card struct {
		Body struct{ Elements []struct{ Content string } }
	}
	require.NoError(t, json.Unmarshal([]byte(progressContent("11:11:11 "+line)), &card))
	require.Len(t, card.Body.Elements, 1)
	assert.Equal(t, "`11:11:11` ❌ unknown\\_tool ``{\"x\":\"`tag` \\u003cat id=all\\u003e\"}``", card.Body.Elements[0].Content)
}
