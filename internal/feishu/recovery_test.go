package feishu

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/conversation/conversationtest"
	"flashclaw/internal/model/codex"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tools"
)

func TestFeishuTimerShutdownRequiresDurableClaim(t *testing.T) {
	for _, tc := range []struct {
		name  string
		claim bool
	}{
		{name: "prepared but unclaimed"},
		{name: "durably claimed", claim: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store, channels := storetest.Open(t, t.TempDir())
			scope := scopeFor(fixtureConfig, incoming{chat: "oc_private"})
			mapping := setTickerFixture(t, store, scope, tickerHandoffDue)
			fireHandoffFixture(t, store, mapping)
			durableScope := resolveFixtureScope(t, store, scope)
			before, err := store.TickerEvents(ctx, durableScope, 1, false)
			require.NoError(t, err)
			require.Len(t, before, 1)

			intake, stop := context.WithCancel(ctx)
			defer stop()
			work, _, observe, closeService := conversation.ServiceShutdown(intake)
			defer closeService()
			b := bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop(),
				model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
					encode := func() ([]byte, error) { return []byte("{}"), nil }
					_, err := conversationtest.PrepareTextModelRequest(ctx, func() int { return 1 << 20 }, func([]string) {}, encode, encode)
					if !assert.NoError(t, err) {
						return "", err
					}
					if tc.claim {
						_, release, err := conversation.DispatchModelRequest(ctx)
						if !assert.NoError(t, err) {
							return "", err
						}
						defer release()
					}
					stop()
					observe()
					if !tc.claim {
						_, release, err := conversation.DispatchModelRequest(ctx)
						assert.ErrorIs(t, err, conversation.ErrShutdown)
						if release != nil {
							release()
						}
					}
					return "", conversation.ErrShutdown
				})}
			q := newInbox(work, b.cfg, b.turn)
			q.intake, q.observeStop, q.restartBot, q.handleTimer = intake, observe, &b, b.timerTurn
			defer q.close()
			require.True(t, q.tryAdmitTimer(ctx, tickerWake{mapping: mapping}))
			q.workers.Wait()
			require.True(t, conversation.IsShutdown(work))

			after, err := store.TickerEvents(ctx, durableScope, 1, false)
			require.NoError(t, err)
			identity := feishuIdentity(scope)
			candidates, err := channels.RestartCandidates(ctx, identity, b.authorizeIdentity)
			require.NoError(t, err)
			if tc.claim {
				assert.Empty(t, after)
				assert.Equal(t, []sqlite.Identity{identity}, candidates)
			} else {
				assert.Equal(t, before, after)
				assert.Empty(t, candidates)
				assert.Empty(t, handoffFixtureTurns(t, store, mapping))
			}
		})
	}
}

func TestFeishuShellShutdownRequiresDurableClaim(t *testing.T) {
	for _, tc := range []struct {
		name  string
		claim bool
	}{
		{name: "shutdown before binding"},
		{name: "shutdown after claim", claim: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store, channels := storetest.Open(t, t.TempDir())
			mapping := seedShellRecoveryMapping(t, store, "oc_private", false)
			seedPendingFeishuShell(t, store, mapping, "completed")
			native := resolveFixtureScope(t, store, mapping.Scope)
			before, err := store.PendingJobExits(ctx, native, 0, 2)
			require.NoError(t, err)
			require.Len(t, before, 1)

			intake, stop := context.WithCancel(ctx)
			defer stop()
			work, _, observe, closeService := conversation.ServiceShutdown(intake)
			defer closeService()
			var calls int
			b := bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop(),
				model: modelFunc(func(context.Context, []conversation.Message) (string, error) {
					calls++
					stop()
					observe()
					return "", conversation.ErrShutdown
				})}
			q := newInbox(work, b.cfg, b.turn)
			q.intake, q.observeStop, q.restartBot = intake, observe, &b
			q.handleShell = func(ctx context.Context, wake feishuMapping) {
				if !tc.claim {
					stop()
					observe()
				}
				b.shellCompletionTurn(ctx, wake)
			}
			defer q.close()
			require.True(t, q.tryAdmitShellCompletion(ctx, mapping))
			q.workers.Wait()
			require.True(t, conversation.IsShutdown(work))

			after, err := store.PendingJobExits(ctx, native, 0, 2)
			require.NoError(t, err)
			identity := feishuIdentity(mapping.Scope)
			candidates, err := channels.RestartCandidates(ctx, identity, b.authorizeIdentity)
			require.NoError(t, err)
			if tc.claim {
				assert.Equal(t, 1, calls)
				assert.Empty(t, after)
				assert.Equal(t, []sqlite.Identity{identity}, candidates)
			} else {
				assert.Zero(t, calls)
				assert.Equal(t, before, after)
				assert.Empty(t, candidates)
				assert.Empty(t, handoffFixtureTurns(t, store, mapping))
			}
		})
	}
}

func TestFeishuTimerShutdownEditsAcknowledgedProgress(t *testing.T) {
	store, channels := storetest.Open(t, t.TempDir())
	scope := scopeFor(fixtureConfig, incoming{chat: "oc_private"})
	mapping := setTickerFixture(t, store, scope, tickerHandoffDue)
	fireHandoffFixture(t, store, mapping)
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		intake, stop := context.WithCancel(ctx)
		defer stop()
		work, _, observe, closeService := conversation.ServiceShutdown(intake)
		defer closeService()

		const cardID = "om_timerprogress"
		var shown, shutdownEdit string
		refreshStarted := make(chan struct{})
		shutdownObserved := make(chan struct{})
		releaseRefresh := make(chan struct{}, 1)
		defer close(releaseRefresh)
		b := bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop(),
			cards: &progressCards{
				createTimer: func(_ context.Context, chat, key, text string) (string, error) {
					assert.Equal(t, scope.ChatID, chat)
					if intake.Err() != nil {
						t.Error("shutdown created a second card")
						return "om_shutdown", nil
					}
					assert.Contains(t, key, "timer-progress:")
					shown = text
					return cardID, nil
				},
				update: func(ctx context.Context, id, text string) error {
					assert.Equal(t, cardID, id)
					if intake.Err() != nil {
						shutdownEdit = text
						return nil
					}
					assert.Contains(t, text, "unconfirmed timer refresh")
					close(refreshStarted)
					// Model a canceled request whose transport is still unwinding.
					<-ctx.Done()
					<-releaseRefresh
					return ctx.Err()
				},
			},
			model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
				encode := func() ([]byte, error) { return []byte("{}"), nil }
				_, err := conversationtest.PrepareTextModelRequest(ctx, func() int { return 1 << 20 }, func([]string) {}, encode, encode)
				if err != nil {
					return "", err
				}
				_, release, err := conversation.DispatchModelRequest(ctx)
				if err != nil {
					return "", err
				}
				defer release()
				time.Sleep(progressInterval + time.Millisecond)
				synctest.Wait()
				if !assert.NotEmpty(t, shown) {
					return "", io.ErrUnexpectedEOF
				}
				conversation.ReportReasoningSummary(ctx, "unconfirmed timer refresh")
				select {
				case <-refreshStarted:
				case <-time.After(2 * progressInterval):
					t.Error("timer progress refresh did not start")
					return "", io.ErrUnexpectedEOF
				}
				stop()
				observe()
				close(shutdownObserved)
				return "", conversation.ErrShutdown
			})}
		q := newInbox(work, b.cfg, b.turn)
		q.intake, q.observeStop, q.restartBot, q.handleTimer = intake, observe, &b, b.timerTurn
		defer q.close()
		require.True(t, q.tryAdmitTimer(ctx, tickerWake{mapping: mapping}))
		receive(t, shutdownObserved)
		synctest.Wait()
		assert.Empty(t, shutdownEdit, "recovery must wait for the refresh to return")
		releaseRefresh <- struct{}{}
		q.workers.Wait()
		require.NotEmpty(t, shown)
		assert.Regexp(t, `^[0-9:]{8} `+conversation.ShutdownProgressLine+`$`, strings.TrimPrefix(shutdownEdit, shown+"\n"))
	})
}

func TestFeishuShutdownUsesAcknowledgedOrdinaryProgress(t *testing.T) {
	for _, tc := range []struct {
		name         string
		rejectCreate bool
	}{
		{name: "edits acknowledged card after failed refresh"},
		{name: "creates a notice after failed card creation", rejectCreate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, channels := storetest.Open(t, t.TempDir())
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				intake, stop := context.WithCancel(ctx)
				defer stop()
				work, _, observe, closeService := conversation.ServiceShutdown(intake)
				defer closeService()

				const cardID = "om_progress"
				const unconfirmed = "unconfirmed refresh"
				var shown, shutdownEdit, shutdownCreate string
				var refreshAttempts int
				b := bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop(),
					cards: &progressCards{
						create: func(_ context.Context, _, source string, _ int, text string) (string, error) {
							assert.Equal(t, "om_source", source)
							assert.Contains(t, text, "first update")
							if tc.rejectCreate {
								return cardID, io.ErrUnexpectedEOF
							}
							shown = text
							return cardID, nil
						},
						update: func(_ context.Context, id, text string) error {
							assert.Equal(t, cardID, id)
							if tc.rejectCreate {
								t.Error("attempted to edit an unacknowledged card")
							}
							if intake.Err() == nil {
								refreshAttempts++
								assert.Contains(t, text, unconfirmed)
								return io.ErrUnexpectedEOF
							}
							shutdownEdit = text
							return nil
						},
						createTimer: func(_ context.Context, chat, _, text string) (string, error) {
							assert.Equal(t, "oc_private", chat)
							shutdownCreate = text
							return "om_shutdown", nil
						},
					},
					model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
						conversation.ReportReasoningSummary(ctx, "first update")
						time.Sleep(progressInterval + time.Millisecond)
						synctest.Wait()
						conversation.ReportReasoningSummary(ctx, unconfirmed)
						time.Sleep(progressInterval + time.Millisecond)
						synctest.Wait()
						stop()
						observe()
						return "", conversation.ErrShutdown
					})}
				q := newInbox(work, b.cfg, b.turn)
				q.intake, q.observeStop, q.restartBot = intake, observe, &b
				defer q.close()
				require.NoError(t, q.submit(ctx, incoming{id: "om_source", chat: "oc_private", text: "synthetic request", privateAuthorized: true}))
				q.workers.Wait()
				if tc.rejectCreate {
					assert.Zero(t, refreshAttempts)
					assert.Empty(t, shutdownEdit)
					assert.Regexp(t, `^[0-9:]{8} `+conversation.ShutdownProgressLine+`$`, shutdownCreate)
				} else {
					assert.Equal(t, 1, refreshAttempts)
					require.NotEmpty(t, shown)
					assert.Regexp(t, `^[0-9:]{8} `+conversation.ShutdownProgressLine+`$`, strings.TrimPrefix(shutdownEdit, shown+"\n"))
					assert.Empty(t, shutdownCreate)
				}
			})
		})
	}
}

func TestFeishuShutdownAndRestart(t *testing.T) {
	for _, tc := range []struct {
		name                                                       string
		sameVersion                                                bool
		group, complete, queued, rejectedEdit, revoked, failCreate bool
	}{
		{name: "private interrupted and edited"},
		{name: "private interrupted and restarted on same version", sameVersion: true},
		{name: "group interrupted and fallback", group: true, rejectedEdit: true},
		{name: "queued work retained after final", group: true, complete: true, queued: true},
		{name: "final without dropped work", complete: true},
		{name: "revoked group", group: true, revoked: true},
		{name: "no acknowledged shutdown or restart progress", failCreate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const oldVersion = "v26.12.43"
			newVersion := "v26.12.44"
			if tc.sameVersion {
				newVersion = oldVersion
			}
			const red = "🔴 服务正在退出（v26.12.43）…"
			green := "🟢 服务已经重启（" + newVersion + "）"
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ctx, readRecovery := restartFileLogFixture(t, ctx)
			_, channels := storetest.Open(t, t.TempDir())
			cfg := fixtureConfig
			initial := fixtureEvent(t)
			if tc.group {
				fixtureGroup(initial.Event.Message)
			}
			in, accepted := accept(cfg, initial)
			require.True(t, accepted)
			scope := scopeFor(cfg, in)
			identity := feishuIdentity(scope)
			type output struct{ method, kind, content string }
			outputs := make(chan output, 12)
			api := lark.NewClient(cfg.AppID, cfg.AppSecret, lark.WithOpenBaseUrl("https://feishu.example.invalid"),
				lark.WithLogger(quietSDK{}), lark.WithHttpClient(newImageBoundHTTPClient(imageTestTransport(func(r *http.Request) (*http.Response, error) {
					w := httptest.NewRecorder()
					w.Header().Set("Content-Type", "application/json")
					switch r.URL.Path {
					case "/open-apis/auth/v3/tenant_access_token/internal":
						_, _ = io.WriteString(w, syntheticImageToken)
					case "/open-apis/im/v1/messages":
						assert.Equal(t, "chat_id", r.URL.Query().Get("receive_id_type"))
						var body struct {
							Chat string `json:"receive_id"`
							Kind string `json:"msg_type"`
							Text string `json:"content"`
						}
						assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
						assert.Equal(t, scope.ChatID, body.Chat)
						outputs <- output{r.Method, body.Kind, body.Text}
						if tc.failCreate && body.Kind == "interactive" {
							_, _ = io.WriteString(w, `{"code":230001}`)
						} else {
							_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]string{
								"message_id": "om_receipt", "chat_id": scope.ChatID,
							}})
						}
					case "/open-apis/im/v1/messages/om_receipt":
						var body map[string]string
						assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
						outputs <- output{r.Method, "interactive", body["content"]}
						if tc.rejectedEdit {
							_, _ = io.WriteString(w, `{"code":230001}`)
						} else {
							_, _ = io.WriteString(w, `{"code":0}`)
						}
					default:
						t.Errorf("unexpected synthetic Feishu request %s", r.URL.Path)
						w.WriteHeader(http.StatusNotFound)
					}
					return w.Result(), nil
				}))))
			b := bot{cfg: cfg, logger: zap.NewNop(), storage: channels, cards: newProgressCards(api),
				telemetry: Telemetry{BuildVersion: oldVersion},
				reply:     func(ctx context.Context, in incoming, content string) error { return sendPost(ctx, api, in, content) },
				timerPost: func(ctx context.Context, chat, key, content string) error {
					return createPost(ctx, api, chat, key, content)
				},
			}
			started := make(chan struct{})
			finish := make(chan struct{})
			b.model = modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
				dispatched, release, err := conversation.DispatchModelRequest(conversation.InputTransport(ctx))
				if err != nil {
					return "", err
				}
				defer release()
				close(started)
				if tc.complete {
					select {
					case <-finish:
						assert.NoError(t, dispatched.Err())
						conversation.MarkValidatedFinal(ctx)
						return "complete answer", nil
					case <-dispatched.Done():
						return "", dispatched.Err()
					}
				}
				<-ctx.Done()
				return "", conversation.ErrShutdown
			})
			intake, stop := context.WithCancel(ctx)
			defer stop()
			work, _, observe, closeService := conversation.ServiceShutdown(intake)
			defer closeService()
			q, closeInbox := b.startInboxWithIntake(work, intake, observe)
			defer closeInbox()
			require.NoError(t, b.receiver(q)(ctx, initial))
			receive(t, started)
			if tc.queued {
				queued := fixtureEvent(t)
				fixtureGroup(queued.Event.Message)
				queued.Event.Message.MessageId = new("om_retained")
				queued.Event.Message.Content = new(`{"text":"@_user_1 retain this text"}`)
				require.NoError(t, b.receiver(q)(ctx, queued))
			}
			stop()
			observe()
			close(finish)
			q.workers.Wait()
			if tc.complete {
				post := receive(t, outputs)
				assert.Equal(t, "post", post.kind)
				assert.Contains(t, post.content, "complete answer")
			}
			if !tc.complete {
				progress := receive(t, outputs)
				assert.Equal(t, "interactive", progress.kind)
				assert.Contains(t, progress.content, red)
			}
			if tc.queued {
				rows, err := q.journal(scope).Load(ctx)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				assert.Equal(t, "om_retained", rows[0].NativeKey)
			}
			assert.Empty(t, outputs)
			candidates, err := channels.RestartCandidates(ctx, identity, b.authorizeIdentity)
			require.NoError(t, err)
			if tc.complete {
				require.Empty(t, candidates)
			} else {
				require.Equal(t, []sqlite.Identity{identity}, candidates)
			}

			if tc.revoked {
				b.cfg.GroupChatIDs = nil
			}
			b.telemetry.BuildVersion = newVersion
			calls := make(chan []conversation.Message, 2)
			var restarted *inbox
			followUp := fixtureEvent(t)
			if tc.group {
				fixtureGroup(followUp.Event.Message)
			}
			body := "fresh detail"
			if tc.group {
				body = "@_user_1 " + body
			}
			content, err := json.Marshal(map[string]string{"text": body})
			require.NoError(t, err)
			followUp.Event.Message.MessageId = new("om_fresh")
			followUp.Event.Message.Content = new(string(content))
			b.registry = tools.New(t.TempDir())
			if !tc.sameVersion {
				b.scopedJobs = new(sqlite.ChannelJobs)
				b.scopedShells = tools.NewScopedBackgroundShells(ctx, b.scopedJobs, nil, true, b.registry.Workspace(), b.logger, nil)
				defer b.scopedShells.Close()
			}
			require.NoError(t, os.WriteFile(filepath.Join(b.registry.Workspace(), "continuation.txt"), []byte("synthetic continuation"), 0600))
			b.model = modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
				assert.True(t, conversation.IsRestartTurn(ctx))
				bound := tools.ForTurn(ctx, nil)
				var names []string
				for _, def := range bound.Definitions() {
					names = append(names, def.Name)
				}
				for _, name := range []string{"read_file", "write_file", "query_command", "load_skill", "manage_ticker"} {
					assert.Contains(t, names, name)
				}
				if tc.sameVersion {
					assert.NotContains(t, names, "exec_command", "fixture has no scoped executor")
				} else {
					assert.Contains(t, names, "exec_command")
					const command = `{"description":"Verify restart fixture","command":"printf 'scoped Feishu restart'"}`
					output := bound.Execute(ctx, "exec_command", command).Output
					assert.Contains(t, output, `"stdout":"scoped Feishu restart"`)
				}
				assert.Contains(t, bound.Execute(ctx, "read_file", `{"path":"continuation.txt"}`).Output, "synthetic continuation")
				assert.Contains(t, bound.Execute(ctx, "manage_ticker", `{"action":"remove","name":"invalid timer name"}`).Output, "name must be")
				if err := b.receiver(restarted)(ctx, followUp); err != nil {
					return "", err
				}
				batch, err := conversationtest.TakeFollowUpTexts(ctx)
				assert.Equal(t, []string{"fresh detail"}, batch)
				if err != nil {
					return "", err
				}
				calls <- messages
				return conversation.FilterFinalReply(ctx, artifactFinalText("resumed answer", "document", "private-fixture.pdf")), nil
			})
			var closeRestarted func()
			restarted, closeRestarted = b.startInbox(ctx)
			defer closeRestarted()
			b.loadRestartWork(ctx, restarted)
			restarted.workers.Wait()
			rows := readRecovery()
			switch {
			case tc.complete:
				assert.Empty(t, rows)
			case tc.revoked:
				require.Len(t, rows, 2)
				assert.Equal(t, "save_marker:saved", rows[0].event())
			case tc.failCreate:
				assertRestartFileLog(t, rows, identity, !tc.complete, "unconfirmed")
			default:
				assertRestartFileLog(t, rows, identity, !tc.complete, "acknowledged")
			}
			if tc.revoked || tc.complete {
				assert.Empty(t, calls)
				assert.Empty(t, outputs)
				return
			}
			require.Len(t, calls, 1)
			messages := <-calls
			require.NotEmpty(t, messages)
			assert.Equal(t, "system", messages[len(messages)-1].Role)
			assert.Equal(t, "FlashClaw 发生重启，请继续未完成的任务。当前 FlashClaw 进程版本："+newVersion, messages[len(messages)-1].Content)
			for _, message := range messages {
				assert.NotContains(t, message.Content, "drop this text")
			}
			notice := receive(t, outputs)
			assert.Contains(t, notice.content, green)
			if !tc.complete && !tc.failCreate {
				assert.Contains(t, notice.content, red)
			}
			if tc.failCreate {
				assert.Equal(t, http.MethodPost, notice.method)
			} else {
				assert.Equal(t, http.MethodPatch, notice.method)
			}
			if tc.rejectedEdit {
				fallback := receive(t, outputs)
				assert.Equal(t, http.MethodPost, fallback.method)
				assert.Contains(t, fallback.content, green)
				assert.NotContains(t, fallback.content, red)
			}
			var deliveries []string
			// The real Shell and file read may be batched in the same card or
			// become separate updates. All workers above have finished; check
			// the required outputs independently of progress card batching.
			for range len(outputs) {
				out := receive(t, outputs)
				switch {
				case out.kind == "post" && strings.Contains(out.content, "resumed answer"):
					deliveries = append(deliveries, "final reply")
				case out.kind == "interactive" && strings.Contains(out.content, "查看 continuation.txt"):
					deliveries = append(deliveries, "resumed file activity")
				case out.kind == "interactive" && strings.Contains(out.content, "已接入补充"):
					deliveries = append(deliveries, "follow-up progress")
				case out.kind == "interactive" && !tc.sameVersion && strings.Contains(out.content, "Verify restart fixture"):
					// The separate Shell progress card is optional.
				default:
					t.Errorf("unexpected restart delivery: %+v", out)
				}
			}
			assert.ElementsMatch(t, []string{"final reply", "resumed file activity", "follow-up progress"}, deliveries)
			b.loadRestartWork(ctx, restarted)
			restarted.workers.Wait()
			assert.Empty(t, calls)
			assert.Empty(t, outputs)
		})
	}
}

func TestFeishuRestartIgnoresIdleAndUnfinishedHistory(t *testing.T) {
	ctx := t.Context()
	_, channels := storetest.Open(t, t.TempDir())
	b := bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop(),
		model: modelFunc(func(context.Context, []conversation.Message) (string, error) {
			t.Error("idle or unfinished-only history dispatched a recovery turn")
			return "unexpected recovery", nil
		}),
	}
	for _, chat := range []string{"oc_idle", "oc_unfinished"} {
		scope := scopeFor(b.cfg, incoming{chat: chat, privateAuthorized: true})
		bound := bindFeishuFixture(t, channels, scope)
		if chat == "oc_unfinished" {
			row, err := bound.History.BeginTurn(ctx, bound.Key, "historical work")
			require.NoError(t, err)
			require.NoError(t, bound.History.FinalizeUnfinishedEpochTurn(ctx, bound.Key, row))
		}
	}
	q, closeInbox := b.startInbox(ctx)
	defer closeInbox()
	b.loadRestartWork(ctx, q)
	q.workers.Wait()
	candidates, err := channels.RestartCandidates(ctx, feishuIdentity(scopeFor(b.cfg, incoming{})), b.authorizeIdentity)
	require.NoError(t, err)
	assert.Empty(t, candidates)
}

func TestFeishuTimerPostKeepsTimeAfterSlowProgress(t *testing.T) {
	for _, tc := range []struct {
		name       string
		quotaError bool
	}{
		{name: "final reply"},
		{name: "model quota notice", quotaError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, channels := storetest.Open(t, t.TempDir())
			scope := scopeFor(fixtureConfig, incoming{chat: "oc_private"})
			mapping := setTickerFixture(t, store, scope, tickerHandoffDue)
			fireHandoffFixture(t, store, mapping)

			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				progressStarted := make(chan struct{})
				var progressEnded, postedAt time.Time
				var posts int
				start := time.Now()
				b := bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop(),
					cards: &progressCards{
						createTimer: func(ctx context.Context, _, _, text string) (string, error) {
							assert.Contains(t, text, "⏱️ 定时器 reminder 触发")
							close(progressStarted)
							select {
							case <-ctx.Done():
								time.Sleep(250 * time.Millisecond) // let the canceled transport unwind
								progressEnded = time.Now()
								return "", ctx.Err()
							case <-time.After(2500 * time.Millisecond):
								progressEnded = time.Now()
								return "om_progress", nil
							}
						},
					},
					model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
						encode := func() ([]byte, error) { return []byte("{}"), nil }
						_, err := conversationtest.PrepareTextModelRequest(ctx, func() int { return 1 << 20 }, func([]string) {}, encode, encode)
						if err != nil {
							return "", err
						}
						_, release, err := conversation.DispatchModelRequest(ctx)
						if err != nil {
							return "", err
						}
						defer release()
						select {
						case <-progressStarted:
							if tc.quotaError {
								return "", codex.ErrQuota
							}
							conversation.MarkValidatedFinal(ctx)
							return "synthetic timer answer", nil
						case <-ctx.Done():
							return "", ctx.Err()
						}
					}),
					timerPost: func(ctx context.Context, _, key, content string) error {
						assert.NoError(t, ctx.Err())
						posts++
						if tc.quotaError {
							assert.True(t, strings.HasSuffix(key, "\x00turn_error"))
							assert.Contains(t, content, "codex_quota")
						} else {
							assert.NotContains(t, key, "\x00turn_error")
							assert.Contains(t, content, "synthetic timer answer")
						}
						postedAt = time.Now()
						return nil
					},
				}
				b.timerTurn(ctx, tickerWake{mapping: mapping})
				assert.Equal(t, 1, posts)
				assert.Equal(t, 2*time.Second, postedAt.Sub(start), "finish gives half the remaining two seconds to the post")
				assert.Equal(t, 2250*time.Millisecond, progressEnded.Sub(start), "timerTurn must join the canceled write before handing the lane back")
			})
		})
	}
}
