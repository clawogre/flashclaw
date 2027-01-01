package feishu

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/conversation/conversationtest"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tools"
	"flashclaw/internal/vision"
)

func TestScopedReceiverPersistsFollowUpsAndReplays(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := storetest.OpenDatabase(ctx, filepath.Join(dir, sqlite.Filename))
	require.NoError(t, err)
	defer store.Close()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	b := bot{
		cfg: fixtureConfig, storage: sqlite.NewChannels(store, sqlite.MediaRoots{Images: root, Attachments: root}), logger: zap.NewNop(),
		reply: func(context.Context, incoming, string) error { return nil },
	}
	var q *inbox
	var requests [][]conversation.Message
	followUp := fixtureEvent(t)
	followUp.Event.Message.MessageId = new("om_followup")
	followUp.Event.Message.ParentId = new("om_first")
	followUp.Event.Message.Content = new(`{"text":"supplement"}`)
	b.model = modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
		requests = append(requests, messages)
		if len(requests) == 1 {
			if err := b.receiver(q)(ctx, followUp); err != nil {
				return "", err
			}
			batch, err := conversationtest.TakeFollowUpTexts(ctx)
			assert.Equal(t, []string{"supplement"}, batch)
			if err != nil {
				return "", err
			}
		}
		return "fixture reply", nil
	})
	q = newInbox(ctx, b.cfg, b.turn)
	defer q.close()
	denied := fixtureEvent(t)
	denied.Event.Sender.SenderId.OpenId = new("ou_other")
	require.NoError(t, b.receiver(q)(ctx, denied))
	in := incoming{chat: "oc_private", privateAuthorized: true}
	identity := feishuIdentity(scopeFor(b.cfg, in))
	_, err = store.Lookup(ctx, identity, b.authorizeIdentity)
	require.ErrorIs(t, err, sqlite.ErrNotFound)

	first := fixtureEvent(t)
	require.NoError(t, b.receiver(q)(ctx, first))
	q.workers.Wait()
	require.Len(t, requests, 1)
	require.Len(t, requests[0], 1)

	second := fixtureEvent(t)
	second.Event.Message.MessageId = new("om_second")
	second.Event.Message.Content = new(`{"text":"second turn"}`)
	require.NoError(t, b.receiver(q)(ctx, second))
	q.workers.Wait()
	require.Len(t, requests, 2)
	require.Len(t, requests[1], 3)
	assert.Equal(t, "hello\n\nsupplement", requests[1][0].Content)
	assert.Equal(t, "fixture reply", requests[1][1].Content)
	assert.Equal(t, "second turn", requests[1][2].Content)

	scope, err := store.Lookup(ctx, identity, b.authorizeIdentity)
	require.NoError(t, err)
	history, err := store.History(ctx, scope, 0, 1<<63-1, 10)
	require.NoError(t, err)
	require.Len(t, history, 2)
	require.Len(t, history[0].Steps, 2)
	assert.JSONEq(t, `{"native_reply_id":"om_first","authored":{"message_id":"om_followup","text":"supplement"}}`, string(history[0].Steps[1].Metadata))
}

func TestScopedFeishuImageIngressAndReplay(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := storetest.OpenDatabase(ctx, filepath.Join(dir, sqlite.Filename))
	require.NoError(t, err)
	defer store.Close()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()

	var pixels bytes.Buffer
	img := image.NewNRGBA(image.Rect(0, 0, 3, 3))
	img.SetNRGBA(1, 1, color.NRGBA{R: 127, A: 255})
	require.NoError(t, png.Encode(&pixels, img))
	cfg := fixtureConfig
	cfg.AppID = "cli_scopedimage"
	api := lark.NewClient(cfg.AppID, cfg.AppSecret, lark.WithOpenBaseUrl("https://feishu.example.invalid"),
		lark.WithLogger(quietSDK{}), lark.WithHttpClient(newImageBoundHTTPClient(imageTestTransport(func(r *http.Request) (*http.Response, error) {
			response := httptest.NewRecorder()
			switch r.URL.Path {
			case "/open-apis/auth/v3/tenant_access_token/internal":
				response.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(response, syntheticImageToken)
			case "/open-apis/im/v1/messages/om_first/resources/img_v3_scoped":
				response.Header().Set("Content-Type", "image/png")
				_, _ = response.Write(pixels.Bytes())
			default:
				t.Errorf("unexpected fixture request %s", r.URL.Path)
				response.WriteHeader(http.StatusNotFound)
			}
			return response.Result(), nil
		}))))
	var imageID string
	var calls int
	b := bot{
		cfg: cfg, storage: sqlite.NewChannels(store, sqlite.MediaRoots{Images: root, Attachments: root}), logger: zap.NewNop(),
		images: &imageIngress{api: api, slots: make(chan struct{}, 1)},
		reply:  func(context.Context, incoming, string) error { return nil },
		model: modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
			calls++
			images, err := conversation.TakeModelImages(ctx, messages)
			if err != nil {
				return "", err
			}
			if calls < 3 {
				assert.Len(t, images[0], 1)
				if assert.Len(t, messages[0].ImageIDs, 1) {
					imageID = messages[0].ImageIDs[0]
				}
			} else {
				assert.Empty(t, images)
				catalog := conversation.ImageStore(ctx)
				if assert.NotNil(t, catalog, "a first turn can receive scoped image follow-ups") {
					_, err := catalog.Get(ctx, imageID)
					assert.Error(t, err, "the new scope must not resolve the other chat's image")
				}
				if turnTools := tools.ForTurn(ctx, nil); turnTools != nil {
					for _, definition := range turnTools.Definitions() {
						assert.NotContains(t, []string{"get_image", "import_image"}, definition.Name)
					}
				}
			}
			return "fixture reply", nil
		}),
	}
	q := newInbox(ctx, cfg, b.turn)
	defer q.close()
	first := imageEvent(t, `{"image_key":"img_v3_scoped"}`)
	first.EventV2Base.Header.AppID = cfg.AppID
	require.NoError(t, b.receiver(q)(ctx, first))
	q.workers.Wait()
	require.NotEmpty(t, imageID)
	for _, chat := range []string{"oc_private", "oc_other"} {
		next := fixtureEvent(t)
		next.EventV2Base.Header.AppID = cfg.AppID
		next.Event.Message.MessageId = new("om_next")
		next.Event.Message.ChatId = new(chat)
		require.NoError(t, b.receiver(q)(ctx, next))
		q.workers.Wait()
	}
	require.Equal(t, 3, calls)
	scope := scopeFor(cfg, incoming{chat: "oc_private", privateAuthorized: true})
	_, parts, err := bindFeishuFixture(t, b.storage, scope).MediaBundle(ctx, "om_first", "")
	require.NoError(t, err)
	require.Len(t, parts, 1)
	require.NotNil(t, parts[0].ImageID)
	assert.Equal(t, imageID, *parts[0].ImageID)
	other := scopeFor(cfg, incoming{chat: "oc_other", privateAuthorized: true})
	_, err = bindFeishuFixture(t, b.storage, other).Images.Get(ctx, imageID)
	assert.ErrorIs(t, err, vision.ErrImageNotFound)
}

func TestScopedFeishuWorkerClaimsTimerAndShellInputs(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := storetest.OpenDatabase(ctx, filepath.Join(dir, sqlite.Filename))
	require.NoError(t, err)
	defer store.Close()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()

	var timerPost, shellPost bool
	jobID := generatedid.New(generatedid.Job)
	b := bot{
		cfg: fixtureConfig, storage: sqlite.NewChannels(store, sqlite.MediaRoots{Images: root, Attachments: root}), logger: zap.NewNop(),
		reply: func(context.Context, incoming, string) error { return nil },
		timerPost: func(_ context.Context, chat, _, _ string) error {
			assert.Equal(t, "oc_private", chat)
			timerPost = true
			return nil
		},
		shellPost: func(_ context.Context, chat, _, _ string) error {
			assert.Equal(t, "oc_private", chat)
			shellPost = true
			return nil
		},
		model: modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
			if len(messages) != 0 && messages[len(messages)-1].Content == "query fixture" {
				execution := tools.ForTurn(ctx, nil).Execute(ctx, "query_command", fmt.Sprintf(`{"id":%q}`, jobID))
				assert.Contains(t, execution.Output, `"state":"exited"`)
			}
			if conversation.HasTickerFirstRequestGate(ctx) {
				var inputs []string
				encode := func() ([]byte, error) { return []byte(strings.Join(inputs, "\n")), nil }
				_, err := conversationtest.PrepareTextModelRequest(ctx, func() int { return 1 << 20 },
					func(batch []string) { inputs = append(inputs, batch...) }, encode, encode)
				if err != nil {
					return "", err
				}
				assert.Contains(t, strings.Join(inputs, "\n"), "fixture timer")
				_, release, err := conversation.DispatchModelRequest(ctx)
				if err != nil {
					return "", err
				}
				defer release()
			}
			return "fixture reply", nil
		}),
	}
	q := newInbox(ctx, b.cfg, b.turn)
	q.handleTimer, q.handleShell = b.timerTurn, b.shellCompletionTurn
	defer q.close()
	require.NoError(t, b.receiver(q)(ctx, fixtureEvent(t)))
	q.workers.Wait()

	now := time.Now()
	identity := feishuIdentity(scopeFor(b.cfg, incoming{chat: "oc_private", privateAuthorized: true}))
	scope, err := store.Lookup(ctx, identity, b.authorizeIdentity)
	require.NoError(t, err)
	require.NoError(t, store.SetTicker(ctx, scope, conversation.Ticker{Name: "fixture", Description: "fixture timer", IntervalMinutes: 3, NextAt: now}))
	job := conversation.ShellJob{ID: jobID, State: conversation.ShellExited, ExitCode: new(0)}
	require.NoError(t, store.StartJob(ctx, scope, 0, job.ID, "fixture shell"))
	require.NoError(t, store.FinishJob(ctx, scope, 0, job))

	source := b.scopedTickerSource(q.tryAdmitTimer, q.tryAdmitShellCompletion)
	targets, _, err := source.Discover(ctx, now, 0)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	target := targets[0]
	ops, err := target.Open(ctx)
	require.NoError(t, err)
	fired, err := ops.Fire(ctx, now, 1)
	require.NoError(t, err)
	require.Equal(t, 1, fired)
	lanes, err := ops.Pending(ctx)
	require.NoError(t, err)
	require.Len(t, lanes, 2)
	for _, lane := range lanes {
		target.Wake(ctx, lane)
		q.workers.Wait()
	}
	assert.True(t, timerPost)
	assert.True(t, shellPost)
	query := fixtureEvent(t)
	query.Event.Message.MessageId = new("om_query")
	query.Event.Message.Content = new(`{"text":"query fixture"}`)
	require.NoError(t, b.receiver(q)(ctx, query))
	q.workers.Wait()
	lanes, err = ops.Pending(ctx)
	require.NoError(t, err)
	assert.Empty(t, lanes)
	history, err := store.History(ctx, scope, 0, 1<<63-1, 10)
	require.NoError(t, err)
	require.Len(t, history, 4)
	require.Len(t, history[1].Steps, 1)
	require.Len(t, history[2].Steps, 1)
	assert.Equal(t, "ticker", history[1].Steps[0].Source)
	assert.Equal(t, "shell_completion", history[2].Steps[0].Source)
}
