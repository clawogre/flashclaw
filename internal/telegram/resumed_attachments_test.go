package telegram

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/conversation/conversationtest"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/storage/sqlite"
)

func TestTelegramIndependentShellCompletionDeliversOriginalArtifact(t *testing.T) {
	for _, tc := range []struct {
		name, newer                                       string
		pendingHold, priorAttempt, referenceOnly, revoked bool
		reviewedUnrelated                                 bool
		originFollowUp                                    string
		incompleteOrigin                                  bool
	}{
		{name: "delivery without new message"},
		{name: "reference beside original request does not withdraw it", originFollowUp: "> 先别发（引用）"},
		{name: "original turn long native hold", originFollowUp: strings.Repeat("补充 ", 3000) + "先别发。", incompleteOrigin: true},
		{name: "unrelated completed message", newer: "现在是什么版本？", reviewedUnrelated: true},
		{name: "queued hold overrides reviewed unrelated message", newer: "现在是什么版本？", reviewedUnrelated: true, pendingHold: true},
		{name: "receipt unknown despite reviewed unrelated message", newer: "现在是什么版本？", reviewedUnrelated: true, priorAttempt: true},
		{name: "saved path only instruction", newer: "只给路径"},
		{name: "saved recipient change", newer: "发到另一个话题"},
		{name: "queued hold", pendingHold: true},
		{name: "earlier uncertain attempt", priorAttempt: true},
		{name: "reference only", referenceOnly: true},
		{name: "revoked during generation", revoked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := tickerTestKey
			lane := openTestLane(t, key)
			store := lane.History
			ctx := withTopicShellCompletions(t.Context(), store, key)
			generation, err := store.ShellGeneration(ctx, key)
			require.NoError(t, err)
			scope := conversation.ShellJobScope{Key: key, Generation: generation}
			var jobs sqlite.ChannelJobs
			jobs.Bind(lane.ChannelSession)
			jobID := generatedid.New(generatedid.Job)
			initial := conversation.UserInput{Text: "Prepare a report."}
			if !tc.referenceOnly {
				initial.Authored = &conversation.AuthoredInput{MessageID: "17", Text: initial.Text}
			}
			session := conversation.New(testTimerModel{func(ctx context.Context, _ []conversation.Message) (string, error) {
				created, err := jobs.CreateShellJob(ctx, scope, jobID, "synthetic fixture")
				require.NoError(t, err)
				require.True(t, created)
				if tc.originFollowUp != "" {
					row := conversation.PersistedToolTurn(ctx, key)
					require.Positive(t, row)
					in := conversation.UserInput{Text: tc.originFollowUp}
					if tc.incompleteOrigin {
						in.Authored = &conversation.AuthoredInput{MessageID: "19", Text: tc.originFollowUp}
					}
					require.NoError(t, store.AddUserInputs(ctx, key, row, []conversation.UserInput{in}))
				}
				return "Started", nil
			}}, store, key)
			_, err = session.ReplyWithInput(ctx, initial)
			require.NoError(t, err)
			if tc.newer != "" {
				row, err := store.BeginUserTurn(ctx, key, conversation.UserInput{Text: tc.newer,
					Authored: &conversation.AuthoredInput{MessageID: "18", Text: tc.newer}}, "")
				require.NoError(t, err)
				require.NoError(t, store.FinishTurn(ctx, key, row, "收到"))
			}
			if tc.priorAttempt {
				require.NoError(t, store.ClaimTelegramArtifactAttempt(ctx, scope, []int64{17}))
			}
			require.NoError(t, jobs.SaveShellJob(ctx, scope, conversation.ShellJob{ID: jobID, State: conversation.ShellExited, ExitCode: new(0)}))
			notice, err := shellCompletionsIn(ctx).claimNext(ctx)
			require.NoError(t, err)
			require.NotNil(t, notice)
			queue := newTopicInbox()
			allowed := true
			ctx = context.WithValue(ctx, recoveryWorkKey{}, recoveryWork{authorized: func(context.Context) bool { return allowed }})
			media := attachmentTestWorkspace(t, map[string]string{"report.txt": "original bytes"})
			var sent atomic.Int32
			bot := attachmentTestBot(t, func(method string, req *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				receipt := models.Message{ID: 50, Chat: models.Chat{ID: key.ChatID}, IsTopicMessage: key.ThreadID > 0, MessageThreadID: key.ThreadID}
				if method == "sendDocument" {
					checkAttachmentTopic(t, method, req, key)
					assert.Equal(t, "original bytes", testMultipartFile(t, req, "document").content)
					sent.Add(1)
					receipt.Document = &models.Document{FileID: "document_fixture"}
				}
				telegramOK(w, receipt)
				return w.Result(), nil
			})
			model := testTimerModel{func(ctx context.Context, messages []conversation.Message) (string, error) {
				evidence := messages[len(messages)-1].Content
				assert.Equal(t, !tc.referenceOnly && !tc.incompleteOrigin, strings.Contains(evidence, "Original texts (JSON):"))
				_, control, hasReview := strings.Cut(evidence, "\n<!-- flashclaw:delivery-review ")
				assert.Equal(t, tc.newer != "", hasReview)
				if hasReview {
					assert.Contains(t, evidence, tc.newer)
				}
				if tc.pendingHold {
					require.True(t, queue.enqueue(incoming{messageID: 18, text: "先别发"}))
				}
				if tc.revoked {
					allowed = false
				}
				conversation.MarkValidatedFinal(ctx)
				text := "Report ready.\n\n" + testAttachmentMarker("document", "media/outbound/report.txt", "")
				if tc.reviewedUnrelated {
					text = "<!-- flashclaw:delivery-review " + control + "\n" + text
				}
				final := conversation.FilterFinalReply(ctx, text)
				assert.NotContains(t, final, "flashclaw:delivery-review")
				return final, nil
			}}
			serveShellCompletion(ctx, bot, conversation.New(model, store, key), queue, notice, nil, zap.NewNop(), media)
			var want int32
			if (tc.newer == "" || tc.reviewedUnrelated) && !tc.pendingHold && !tc.priorAttempt && !tc.referenceOnly && !tc.revoked && !tc.incompleteOrigin {
				want = 1
				require.ErrorIs(t, store.ClaimTelegramArtifactAttempt(ctx, scope, []int64{17}), sqlite.ErrTelegramArtifactAttemptExists)
			}
			assert.Equal(t, want, sent.Load())
		})
	}
}

func TestTelegramRestartDeliversOriginalArtifact(t *testing.T) {
	for _, tc := range []struct {
		name, followUp, later string
		reviewed              bool
		hold, reset, tried    bool
	}{
		{name: "original topic"},
		{name: "unrelated saved message", later: "现在是什么版本？", reviewed: true},
		{name: "saved hold is not unrelated", later: "先别发"},
		{name: "already queued explicit continuation", followUp: "Please still send the report here."},
		{name: "processed hold", followUp: "先别发"},
		{name: "explicit continuation cannot replay unknown receipt", followUp: "Please still send the report here.", tried: true},
		{name: "hold admitted during restart", hold: true},
		{name: "reset before restart", reset: true},
		{name: "uncertain previous send", tried: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := tickerTestKey
			lane := openTestLane(t, key)
			store := lane.History
			ctx := withTopicShellCompletions(t.Context(), store, key)
			input := conversation.UserInput{Text: "Prepare today's report.", Authored: &conversation.AuthoredInput{MessageID: "17", Text: "Prepare today's report."}}
			origin, err := store.BeginUserTurn(ctx, key, input, "")
			require.NoError(t, err)
			require.NoError(t, store.FinalizeUnfinishedEpochTurn(ctx, key, origin))
			if tc.later != "" {
				row, err := store.BeginUserTurn(ctx, key, conversation.UserInput{Text: tc.later,
					Authored: &conversation.AuthoredInput{MessageID: "19", Text: tc.later}}, "")
				require.NoError(t, err)
				require.NoError(t, store.FinishTurn(ctx, key, row, "收到"))
			}
			generation, err := store.ShellGeneration(ctx, key)
			require.NoError(t, err)
			if tc.reset {
				require.NoError(t, store.ResetContext(ctx, key))
			}
			if tc.tried {
				require.NoError(t, store.ClaimTelegramArtifactAttempt(ctx, conversation.ShellJobScope{Key: key, Generation: generation}, []int64{17}))
			}
			marker := &conversation.Recovery{Claim: func(context.Context) (conversation.RecoveryProgress, bool, error) {
				return conversation.RecoveryProgress{InterruptedTurnRowID: origin, InterruptedGeneration: generation}, true, nil
			}}
			owns := func(context.Context) bool { return true }
			ctx = context.WithValue(ctx, recoveryWorkKey{}, recoveryWork{state: marker, authorized: owns})
			queue := newTopicInbox()
			if tc.followUp != "" {
				require.True(t, queue.enqueue(incoming{messageID: 18, text: tc.followUp, artifactBody: tc.followUp, directText: true}))
			}
			media := attachmentTestWorkspace(t, map[string]string{"report.txt": "original bytes"})
			var sent atomic.Int32
			bot := attachmentTestBot(t, func(method string, req *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				receipt := models.Message{ID: 50, Chat: models.Chat{ID: key.ChatID}, IsTopicMessage: key.ThreadID > 0, MessageThreadID: key.ThreadID}
				if method == "sendDocument" {
					checkAttachmentTopic(t, method, req, key)
					assert.Equal(t, "original bytes", testMultipartFile(t, req, "document").content)
					receipt.Document = &models.Document{FileID: "document_fixture"}
					sent.Add(1)
				}
				telegramOK(w, receipt)
				return w.Result(), nil
			})
			model := testTimerModel{func(ctx context.Context, messages []conversation.Message) (string, error) {
				last := messages[len(messages)-1]
				assert.Equal(t, "system", last.Role)
				assert.Equal(t, conversation.ActiveRestartEvent(ctx), last.Content)
				var control string
				if !tc.reset && tc.followUp == "" {
					prior := messages[len(messages)-2]
					assert.Equal(t, "user", prior.Role)
					assert.Contains(t, prior.Content, "Original texts (JSON):")
					var hasReview bool
					_, control, hasReview = strings.Cut(prior.Content, "\n<!-- flashclaw:delivery-review ")
					assert.Equal(t, tc.later != "", hasReview)
				}
				if tc.hold {
					require.True(t, queue.enqueue(incoming{messageID: 18, text: "Hold the delivery."}))
				}
				if tc.followUp != "" {
					batch, err := conversationtest.TakeFollowUpTexts(ctx)
					require.NoError(t, err)
					require.Equal(t, []string{tc.followUp}, batch)
				}
				conversation.MarkValidatedFinal(ctx)
				if tc.followUp == "先别发" {
					return conversation.FilterFinalReply(ctx, "收到，先不发。"), nil
				}
				text := "Report ready.\n\n" + testAttachmentMarker("document", "media/outbound/report.txt", "")
				if tc.reviewed {
					text = "<!-- flashclaw:delivery-review " + control + "\n" + text
				}
				return conversation.FilterFinalReply(ctx, text), nil
			}}
			logger := zap.NewNop()
			marker.Resume(ctx, logger, owns, func(context.Context, conversation.RecoveryProgress) (conversation.RecoveryProgress, error) {
				return conversation.RecoveryProgress{}, nil
			}, func(ctx context.Context) {
				serveTurn(ctx, bot, key, conversation.New(model, store, key), queue, incoming{restart: true}, logger, media, nil)
			})
			var want int32
			if (tc.later == "" || tc.reviewed) && !tc.hold && !tc.reset && !tc.tried && tc.followUp != "先别发" {
				want = 1
			}
			assert.Equal(t, want, sent.Load())
		})
	}
}

func TestTelegramIndependentTickerDeliversAlreadyRequestedArtifact(t *testing.T) {
	for _, tc := range []struct {
		name, newer, followUp               string
		referenceOnly, priorAttempt, revoke bool
		reviewed                            bool
	}{
		{name: "original request"},
		{name: "unrelated saved message", newer: "现在是什么版本？", reviewed: true},
		{name: "continue with same reviewed snapshot", newer: "现在是什么版本？", reviewed: true, followUp: "Please still send the report here."},
		{name: "review does not replay unknown receipt", newer: "现在是什么版本？", reviewed: true, priorAttempt: true},
		{name: "processed continuation", followUp: "Please still send the report here."},
		{name: "processed correction", followUp: "先别发"},
		{name: "processed continuation cannot replay unknown receipt", followUp: "Please still send the report here.", priorAttempt: true},
		{name: "later hold", newer: "先别发"},
		{name: "later path only", newer: "只给路径"},
		{name: "later recipient change", newer: "改发到另一个话题"},
		{name: "no verified user request", referenceOnly: true},
		{name: "previous uncertain upload", priorAttempt: true},
		{name: "revoked after reading the original request", revoke: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := tickerTestKey
			lane := openTestLane(t, key)
			store := lane.History
			ctx := withTopicTickers(t.Context(), store, key, func() time.Time { return tickerTestStart })
			var allowed atomic.Bool
			allowed.Store(true)
			ctx = context.WithValue(ctx, recoveryWorkKey{}, recoveryWork{authorized: func(context.Context) bool { return allowed.Load() }})
			setup := testTimerModel{func(ctx context.Context, _ []conversation.Message) (string, error) {
				_, err := (conversation.TickerCommand{Action: "set", Name: "fixture", Description: "check report", Interval: "3m", ExpiresIn: "3m"}).Execute(ctx, store, key, tickerTestStart)
				return "Scheduled", err
			}}
			initial := conversation.UserInput{Text: "Make my report"}
			if !tc.referenceOnly {
				initial.Authored = &conversation.AuthoredInput{MessageID: "17", Text: initial.Text}
			}
			_, err := conversation.New(setup, store, key).ReplyWithInput(ctx, initial)
			require.NoError(t, err)
			if tc.newer != "" {
				row, err := store.BeginUserTurn(ctx, key, conversation.UserInput{Text: tc.newer,
					Authored: &conversation.AuthoredInput{MessageID: "18", Text: tc.newer}}, "")
				require.NoError(t, err)
				require.NoError(t, store.FinishTurn(ctx, key, row, "收到"))
			}
			if tc.priorAttempt {
				generation, err := store.ShellGeneration(ctx, key)
				require.NoError(t, err)
				require.NoError(t, store.ClaimTelegramArtifactAttempt(ctx, conversation.ShellJobScope{Key: key, Generation: generation}, []int64{17}))
			}
			lane.fire(t, ctx, tickerTestStart.Add(3*time.Minute), 1, 1)
			media := attachmentTestWorkspace(t, map[string]string{"report.txt": "original bytes"})
			var sent atomic.Int32
			bot := attachmentTestBot(t, func(method string, req *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				receipt := models.Message{ID: 50, Chat: models.Chat{ID: key.ChatID}, IsTopicMessage: true, MessageThreadID: key.ThreadID}
				if method == "sendDocument" {
					checkAttachmentTopic(t, method, req, key)
					assert.Equal(t, "original bytes", testMultipartFile(t, req, "document").content)
					receipt.Document = &models.Document{FileID: "document_fixture"}
					sent.Add(1)
				}
				telegramOK(w, receipt)
				return w.Result(), nil
			})
			queue := newTopicInbox()
			model := testTimerModel{func(ctx context.Context, messages []conversation.Message) (string, error) {
				require.NotEmpty(t, messages)
				evidence := messages[len(messages)-1].Content
				assert.Equal(t, !tc.referenceOnly, strings.Contains(evidence, "Original texts (JSON):"))
				_, control, hasReview := strings.Cut(evidence, "\n<!-- flashclaw:delivery-review ")
				assert.Equal(t, tc.newer != "", hasReview)
				if tc.revoke {
					allowed.Store(false)
				}
				if tc.followUp != "" {
					require.True(t, queue.enqueue(incoming{messageID: 19, text: tc.followUp, artifactBody: tc.followUp, directText: true}))
					batch, err := conversationtest.TakeFollowUpTexts(ctx)
					require.NoError(t, err)
					require.Equal(t, []string{tc.followUp}, batch)
				}
				conversation.MarkValidatedFinal(ctx)
				if tc.followUp == "先别发" {
					return conversation.FilterFinalReply(ctx, "收到，先不发。"), nil
				}
				text := "Report ready.\n\n" + testAttachmentMarker("document", "media/outbound/report.txt", "")
				if tc.reviewed {
					text = "<!-- flashclaw:delivery-review " + control + "\n" + text
				}
				return conversation.FilterFinalReply(ctx, text), nil
			}}
			serveTurn(ctx, bot, key, conversation.New(model, store, key), queue, incoming{ticker: &tickerNotice{}}, zap.NewNop(), media, nil)
			var want int32
			if (tc.newer == "" || tc.reviewed) && !tc.referenceOnly && !tc.priorAttempt && !tc.revoke && tc.followUp != "先别发" {
				want = 1
			}
			assert.Equal(t, want, sent.Load())
		})
	}
}

func TestTelegramQueuedUploadClaimsOnlyAtDispatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const chatID = -3
		o := newTelegramOutbox(t.Context(), zap.NewNop())
		defer o.close()
		ctx := context.WithValue(t.Context(), outboxKey{}, o)
		release := make(chan struct{})
		blocker := testOutboxOperation(ctx, func(context.Context) (*models.Message, error) { <-release; return nil, nil })
		require.NoError(t, o.enqueue(chatID, blocker))
		synctest.Wait()
		var registered atomic.Bool
		var sends atomic.Int32
		guard := func() *attachmentSendGuard {
			return &attachmentSendGuard{claim: func(context.Context) error {
				if !registered.CompareAndSwap(false, true) {
					return sqlite.ErrTelegramArtifactAttemptExists
				}
				return nil
			}}
		}
		submit := func(ctx context.Context, g *attachmentSendGuard) (*models.Message, error) {
			ctx = context.WithValue(ctx, attachmentSendGuardKey{}, g)
			ctx, obs := observeTelegramRequest(ctx, nil)
			response, err := queueTelegramMessage(ctx, chatID, outboxSendDocument, time.Second, progressVersion{}, func(context.Context) (*models.Message, error) {
				sends.Add(1)
				return nil, errTelegramUnconfirmed
			})
			if !errors.Is(err, errTelegramUnconfirmed) {
				assert.Zero(t, obs.count())
			}
			return response, err
		}
		pending, cancel := context.WithCancel(ctx)
		defer cancel()
		exited := make(chan error, 1)
		go func() { _, err := submit(pending, guard()); exited <- err }()
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-exited, context.Canceled)
		assert.False(t, registered.Load(), "no request reached the upload worker")
		close(release)
		_, err := submit(ctx, guard())
		require.ErrorIs(t, err, errTelegramUnconfirmed)
		_, err = submit(ctx, guard())
		require.ErrorIs(t, err, sqlite.ErrTelegramArtifactAttemptExists)
		assert.EqualValues(t, 1, sends.Load(), "unknown receipt must not trigger a replay")
	})
}

func TestTelegramQueuedFinalReplyAndNoticesRecheckAccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		key := tickerTestKey
		o := newTelegramOutbox(t.Context(), zap.NewNop())
		defer o.close()
		ctx := context.WithValue(t.Context(), outboxKey{}, o)
		release := make(chan struct{})
		blocker := testOutboxOperation(ctx, func(context.Context) (*models.Message, error) { <-release; return nil, nil })
		require.NoError(t, o.enqueue(key.ChatID, blocker))
		synctest.Wait()
		var sent atomic.Int32
		allowed := new(atomic.Bool)
		allowed.Store(true)
		bot := attachmentTestBot(t, func(_ string, _ *http.Request) (*http.Response, error) {
			sent.Add(1)
			w := httptest.NewRecorder()
			telegramOK(w, models.Message{ID: 21, Chat: models.Chat{ID: key.ChatID}, IsTopicMessage: true, MessageThreadID: key.ThreadID})
			return w.Result(), nil
		})
		result := make(chan bool, 1)
		go func() {
			reply := finalReply{text: "Previous result", attachmentNotice: attachmentResumePaused, authorizeSend: func(context.Context) bool { return allowed.Load() }}
			result <- deliverTurn(ctx, bot, key, "answer", reply, nil, "fixture", zap.NewNop())
		}()
		synctest.Wait()
		allowed.Store(false)
		close(release)
		assert.False(t, <-result)
		assert.Zero(t, sent.Load(), "neither old text nor attachment notices reach the API")
	})
}
