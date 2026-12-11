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
				assert.Equal(t, "08:00:00 🧠 合成过程", status)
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
							assert.JSONEq(t, progressContent("08:00:00 🧠 合成过程"), body["content"])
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
						want := "08:00:00 🧠 合成过程\n08:00:01 🧠 继续检查"
						if scenario.emptyPostReceipt && patches == 2 {
							want += "\n08:00:02 🧠 末尾检查"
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
				assert.Equal(t, "08:00:00 🧠 合成过程", text)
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
	assert.Equal(t, "08:00:00 🧠 合成过程\n08:00:01 🧠 继续检查", receive(t, statuses))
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
					assert.JSONEq(t, progressContent("08:00:00 🧠 合成过程\n08:00:01 🧠 继续检查"), body["content"])
					close(patchStarted)
					<-req.Context().Done()
					assert.ErrorIs(t, req.Context().Err(), context.Canceled)
					status, data = http.StatusBadRequest, `{"code":230027}`
				case 2:
					assert.JSONEq(t, progressContent("08:00:00 🧠 合成过程\n08:00:01 🧠 继续检查"), body["content"])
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

func TestProgressFinalReplyDoesNotWaitForEveryOverflowCard(t *testing.T) {
	synctest.Test(t, testProgressFinalReplyDoesNotWaitForEveryOverflowCard)
}

func testProgressFinalReplyDoesNotWaitForEveryOverflowCard(t *testing.T) {
	// Each card request takes a fixed time to succeed, as it would against a
	// slow Feishu. finish must return after one budget for the whole flush, not
	// after every overflow card, so a longer summary must not wait longer.
	const perCard = 1500 * time.Millisecond
	run := func(summary string) (waited time.Duration, sealed int) {
		b := bot{logger: zap.NewNop(), cards: &progressCards{
			create: func(ctx context.Context, _, _ string, _ int, _ string) (string, error) {
				select {
				case <-time.After(perCard):
					return "om_fixturecard", nil
				case <-ctx.Done():
					return "", ctx.Err()
				}
			},
			update: func(context.Context, string, string) error { return nil },
		}}
		history := new(progressHistory)
		observed, _, finish := b.startProgressHistory(t.Context(), "oc_fixture", "om_fixture", history, false)
		conversation.ReportReasoningSummary(observed, summary)
		// The card count is plain history state, set synchronously by the
		// report above; it does not depend on the worker's timing. A card is
		// sealed only once the next one does not fit, so the last card is
		// still the open current segment and must be counted as well.
		history.mu.Lock()
		sealed = len(history.sealed)
		if len(history.lines) != 0 {
			sealed++
		}
		history.mu.Unlock()

		start := time.Now()
		finish()
		waited = time.Since(start)
		// A card request in flight when the budget expires is not canceled. It
		// ends on its own and the worker then exits; sleeping past one request
		// keeps this goroutine blocked so the fake clock advances for it.
		time.Sleep(perCard + 100*time.Millisecond)
		return waited, sealed
	}

	// A card holds about MaxUTF16 units: 6k units seal two cards and 30k units
	// seal eight. Two cards take three seconds and fit inside the budget, so
	// finish waits for them.
	fewWait, fewSealed := run(strings.Repeat("甲", 6_000))
	assert.Equal(t, 2, fewSealed)
	assert.GreaterOrEqual(t, fewWait, 2*perCard)
	assert.Less(t, fewWait, turnprogress.FinishTimeout)

	// Eight cards would take twelve seconds. The budget ends the wait at about
	// four, so the longer summary does not delay the reply in proportion to
	// its card count. The card in flight completes and the rest are abandoned.
	manyWait, manySealed := run(strings.Repeat("甲", 30_000))
	assert.Equal(t, 8, manySealed)
	const slack = 100 * time.Millisecond // scheduling around the budget timer
	assert.GreaterOrEqual(t, manyWait, turnprogress.FinishTimeout-slack)
	assert.Less(t, manyWait, turnprogress.FinishTimeout+slack)
	assert.Less(t, manyWait, 4*perCard, "finish waited for every overflow card")
}

func TestProgressAbandonedCardsCountThoseNeverStarted(t *testing.T) {
	synctest.Test(t, testProgressAbandonedCardsCountThoseNeverStarted)
}

func testProgressAbandonedCardsCountThoseNeverStarted(t *testing.T) {
	// Three cards at 2.5s each: when the 4s budget expires the second card is
	// in flight and the third has not started. The abandoned count must be 1:
	// the card in flight is neither abandoned nor counted, and the third card
	// is still the open segment rather than a sealed one.
	const perCard = 2500 * time.Millisecond
	core, logs := observer.New(zap.WarnLevel)
	logger := zap.New(core)

	var created int
	b := bot{logger: logger, cards: &progressCards{
		create: func(ctx context.Context, _, _ string, _ int, _ string) (string, error) {
			created++
			select {
			case <-time.After(perCard):
				return "om_fixturecard", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		},
		update: func(context.Context, string, string) error { return nil },
	}}
	observed, _, finish := b.startProgressHistory(t.Context(), "oc_fixture", "om_fixture", new(progressHistory), false)
	conversation.ReportReasoningSummary(observed, strings.Repeat("甲", 3*turnprogress.MaxUTF16))
	synctest.Wait()
	finish()
	time.Sleep(perCard + 100*time.Millisecond)
	synctest.Wait()

	assert.Equal(t, 2, created, "only the cards started before the budget")
	assert.Equal(t, 1, logs.Len(), "exactly one warning")
	if logs.Len() != 1 {
		return
	}
	entry := logs.All()[0]
	assert.Equal(t, "Feishu progress cards abandoned after the flush budget", entry.Message)
	unsent, ok := entry.Context["unsent_cards"].(int)
	if assert.True(t, ok, "unsent_cards is recorded as an int") {
		assert.Equal(t, 1, unsent)
	}
}

func TestProgressFlushBudgetKeepsFollowUpNoticeCards(t *testing.T) {
	synctest.Test(t, testProgressFlushBudgetKeepsFollowUpNoticeCards)
}

func testProgressFlushBudgetKeepsFollowUpNoticeCards(t *testing.T) {
	// Three follow-up batches arrive in one ordinary turn and no long summary
	// is reported. At 1.5s per card the flush budget expires while the third
	// notice card is in flight. Notice cards are not summary overflow, so all
	// three must still be created and finish must wait for them.
	const perCard = 1500 * time.Millisecond
	var created int
	b := bot{logger: zap.NewNop(), cards: &progressCards{
		create: func(ctx context.Context, _, _ string, _ int, content string) (string, error) {
			created++
			select {
			case <-time.After(perCard):
				return "om_fixturecard", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		},
		update: func(context.Context, string, string) error { return nil },
	}}
	history := new(progressHistory)
	observed, _, finish := b.startProgressHistory(t.Context(), "oc_fixture", "om_fixture", history, false)
	for range 3 {
		history.rotate(time.Now())
		// Later progress fills the card opened by rotate, as a tool line would.
		history.append(time.Now(), "21:43:07 🔧 tool", false)
	}
	history.mu.Lock()
	sealed := len(history.sealed)
	history.mu.Unlock()
	assert.Equal(t, 3, sealed, "three notice cards are sealed")

	start := time.Now()
	finish()
	waited := time.Since(start)
	time.Sleep(100 * time.Millisecond)
	synctest.Wait()

	assert.Equal(t, 3, created, "every notice card is created")
	assert.GreaterOrEqual(t, waited, 3*perCard, "finish waits for the notice cards")
}

func TestProgressReceiptIsHandedOverAfterTheWorkerStops(t *testing.T) {
	synctest.Test(t, testProgressReceiptIsHandedOverAfterTheWorkerStops)
}

func testProgressReceiptIsHandedOverAfterTheWorkerStops(t *testing.T) {
	// A card write that has started uses a context that shutdown cannot
	// cancel, so it may complete after finish would otherwise return. The
	// receipt must not be handed over before such a write has ended: a late
	// update could replace the receipt the lane is about to persist, or edit
	// a card that shutdown has already reused for its own notice.
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	var writes int
	var writeEnded time.Time
	b := bot{logger: zap.NewNop(), cards: &progressCards{
		create: func(context.Context, string, string, int, string) (string, error) {
			return "om_fixturecard", nil
		},
		update: func(ctx context.Context, _, _ string) error {
			writes++
			if writes == 2 {
				started <- struct{}{}
				<-release
				writeEnded = time.Now()
			}
			return nil
		},
	}}
	ctx, cancel := context.WithCancel(t.Context())
	history := new(progressHistory)
	observed, _, finish := b.startProgressHistory(ctx, "oc_fixture", "om_fixture", history, false)
	conversation.ReportReasoningSummary(observed, "first")
	synctest.Wait()
	// Second write starts and blocks; the turn then ends and the parent context
	// is canceled, as it is when the process shuts down.
	conversation.ReportReasoningSummary(observed, "second")
	<-started
	cancel()
	handedOver := make(chan time.Time, 1)
	go func() {
		finish()
		handedOver <- time.Now()
	}()
	// finish must still be waiting: the blocked write has not ended.
	synctest.Wait()
	select {
	case at := <-handedOver:
		t.Fatalf("receipt handed over at %v while a card write was still in flight", at)
	default:
	}
	// Once the write is released it ends, and only then is the receipt handed
	// over: the handover time is not earlier than the time the write ended.
	close(release)
	synctest.Wait()
	at := <-handedOver
	assert.False(t, writeEnded.IsZero(), "the blocked write completed")
	assert.False(t, at.Before(writeEnded), "handover waits for the in-flight write")
}
