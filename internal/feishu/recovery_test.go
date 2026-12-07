package feishu

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tools"
)

func TestFeishuShutdownAndRestart(t *testing.T) {
	for _, tc := range []struct {
		name                                                       string
		group, complete, queued, rejectedEdit, revoked, failCreate bool
	}{
		{name: "private interrupted and edited"},
		{name: "group interrupted and fallback", group: true, rejectedEdit: true},
		{name: "queued work dropped after final", group: true, complete: true, queued: true},
		{name: "final without dropped work", complete: true},
		{name: "revoked group", group: true, revoked: true},
		{name: "no acknowledged shutdown or restart progress", failCreate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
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
				reply: func(ctx context.Context, in incoming, content string) error { return sendPost(ctx, api, in, content) },
				timerPost: func(ctx context.Context, chat, key, content string) error {
					return createPost(ctx, api, chat, key, content)
				},
			}
			started := make(chan struct{})
			finish := make(chan struct{})
			b.model = modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
				dispatched, release, err := conversation.DispatchModelRequest(ctx)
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
				queued.Event.Message.MessageId = new("om_discard")
				queued.Event.Message.Content = new(`{"text":"@_user_1 drop this text"}`)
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
			if !tc.complete || tc.queued {
				progress := receive(t, outputs)
				assert.Equal(t, "interactive", progress.kind)
				if tc.queued {
					assert.Contains(t, progress.content, "已丢弃消息")
				} else {
					assert.Contains(t, progress.content, "服务正在退出")
				}
			}
			assert.Empty(t, outputs)
			candidates, err := channels.RestartCandidates(ctx, identity, b.authorizeIdentity)
			require.NoError(t, err)
			if tc.complete && !tc.queued {
				require.Empty(t, candidates)
			} else {
				require.Equal(t, []sqlite.Identity{identity}, candidates)
			}

			if tc.revoked {
				b.cfg.GroupChatIDs = nil
			}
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
			b.model = modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
				assert.True(t, conversation.IsRestartTurn(ctx))
				for _, def := range tools.ForTurn(ctx, nil).Definitions() {
					assert.Contains(t, []string{"wait_for", "do_nothing"}, def.Name)
				}
				if err := b.receiver(restarted)(ctx, followUp); err != nil {
					return "", err
				}
				batch, err := conversation.TakeFollowUps(ctx)
				assert.Equal(t, []string{"fresh detail"}, batch)
				if err != nil {
					return "", err
				}
				calls <- messages
				return "resumed answer", nil
			})
			var closeRestarted func()
			restarted, closeRestarted = b.startInbox(ctx)
			defer closeRestarted()
			b.loadRestartWork(ctx, restarted)
			restarted.workers.Wait()
			if tc.revoked || tc.complete && !tc.queued {
				assert.Empty(t, calls)
				assert.Empty(t, outputs)
				return
			}
			require.Len(t, calls, 1)
			messages := <-calls
			require.NotEmpty(t, messages)
			assert.Equal(t, "system", messages[len(messages)-1].Role)
			assert.Equal(t, conversation.RestartEvent, messages[len(messages)-1].Content)
			for _, message := range messages {
				assert.NotContains(t, message.Content, "drop this text")
			}
			notice := receive(t, outputs)
			assert.Contains(t, notice.content, "服务已经重启")
			if tc.failCreate {
				assert.Equal(t, http.MethodPost, notice.method)
			} else {
				assert.Equal(t, http.MethodPatch, notice.method)
			}
			if tc.rejectedEdit {
				fallback := receive(t, outputs)
				assert.Equal(t, http.MethodPost, fallback.method)
				assert.Contains(t, fallback.content, "服务已经重启")
			}
			first, second := receive(t, outputs), receive(t, outputs)
			if first.kind == "interactive" {
				first, second = second, first
			}
			assert.Equal(t, "post", first.kind)
			assert.Contains(t, first.content, "resumed answer")
			assert.Equal(t, "interactive", second.kind)
			assert.Contains(t, second.content, "已接入补充")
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
