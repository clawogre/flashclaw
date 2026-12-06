package feishu

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/vision"
)

const (
	syntheticImageToken = `{"code":0,"tenant_access_token":"synthetic-token","expire":7200}`
	syntheticImagePost  = `{"code":0,"data":{"message_id":"om_answer"}}`
)

type imageTestTransport func(*http.Request) (*http.Response, error)

func (f imageTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func imageEvent(t *testing.T, raw string) *larkim.P2MessageReceiveV1 {
	t.Helper()
	e := fixtureEvent(t)
	e.Event.Message.MessageType = new("image")
	e.Event.Message.Content = &raw
	return e
}

func TestPrivateImageKeyAdmission(t *testing.T) {
	for _, input := range []string{
		"", "null", "[]", `{"image_key":1}`, `{"image_key":""}`, `{"image_key":"img/x"}`,
		`{"image_key":"img%2Fx"}`, `{"image_key":"img..x"}`, `{"image_key":"https://example.invalid/img"}`,
		`{"image_key":"img_a","image_key":"img_b"}`, `{"image_key":"img_a","url":"https://example.invalid"}`,
		`{"image_key":"` + strings.Repeat("a", 129) + `"}`, strings.Repeat(" ", 1025),
	} {
		in, ok := accept(fixtureConfig, imageEvent(t, input))
		require.True(t, ok)
		assert.True(t, in.image)
		assert.Empty(t, in.imageKey)
	}
	in, ok := accept(fixtureConfig, imageEvent(t, `{"image_key":"img_v3_Ab-C"}`))
	require.True(t, ok)
	assert.Equal(t, "img_v3_Ab-C", in.imageKey)
	assert.Empty(t, in.text)
}

func TestPrivateImageMainModelAndHistory(t *testing.T) {
	const resourcePath = "/open-apis/im/v1/messages/om_first/resources/img_v3_fixture"
	img := image.NewNRGBA(image.Rect(0, 0, 3, 3))
	img.SetNRGBA(1, 1, color.NRGBA{R: 89, G: 114, B: 217, A: 255})
	var encoded bytes.Buffer
	require.NoError(t, png.Encode(&encoded, img))

	path := filepath.Join(t.TempDir(), "history.sqlite3")
	cfg := fixtureConfig
	cfg.AppID = "cli_imageintegration"
	writer, err := sqlite.Open(t.Context(), path)
	require.NoError(t, err)
	writer.EnableFeishuEpochs()
	t.Cleanup(func() { _ = writer.Close() })
	reader, err := sqlite.OpenEpochReader(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reader.Close() })
	history := NewHistory(writer, cfg, zap.NewNop())
	event := imageEvent(t, `{"image_key":"img_v3_fixture"}`)
	event.EventV2Base.Header.AppID = cfg.AppID
	_, ok := accept(cfg, event)
	require.True(t, ok)

	var downloads int
	var posts []string
	api := lark.NewClient(cfg.AppID, cfg.AppSecret, lark.WithOpenBaseUrl("https://feishu.example.invalid"),
		lark.WithLogger(quietSDK{}), lark.WithHttpClient(newImageBoundHTTPClient(imageTestTransport(func(r *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			switch r.URL.Path {
			case "/open-apis/auth/v3/tenant_access_token/internal":
				w.Header().Set("Content-Type", "application/json")
				if _, err := io.WriteString(w, syntheticImageToken); err != nil {
					return nil, errors.New("write synthetic SDK token response")
				}
			case resourcePath:
				downloads++
				assert.Equal(t, http.MethodGet, r.Method)
				assert.True(t, r.URL.RawQuery == "type=image", "unexpected resource query")
				assert.True(t, r.Header.Get("Authorization") == "Bearer synthetic-token", "unexpected SDK authorization")
				_, deadline := r.Context().Deadline()
				assert.True(t, deadline)
				w.Header().Set("Content-Type", "image/png")
				if _, err := w.Write(encoded.Bytes()); err != nil {
					return nil, errors.New("write synthetic PNG response")
				}
			case "/open-apis/im/v1/messages":
				assert.Equal(t, http.MethodPost, r.Method)
				var body map[string]string
				if assert.True(t, json.NewDecoder(r.Body).Decode(&body) == nil, "invalid SDK post body") {
					assert.Equal(t, "post", body["msg_type"])
					posts = append(posts, body["receive_id"]+":"+body["content"])
				}
				w.Header().Set("Content-Type", "application/json")
				if _, err := io.WriteString(w, syntheticImagePost); err != nil {
					return nil, errors.New("write synthetic SDK post response")
				}
			default:
				t.Error("unexpected SDK request")
				w.WriteHeader(http.StatusNotFound)
			}
			return w.Result(), nil
		}))))
	var calls, pixelCalls int
	main, err := model.NewOpenAI("https://model.example.invalid/v1", "fixture-main", "fake-model-key", "Describe the center pixel.",
		&http.Client{Transport: imageTestTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			assert.True(t, r.URL.Path == "/v1/chat/completions", "unexpected provider endpoint")
			var req struct {
				Model    string
				Tools    []struct{ Function struct{ Name string } }
				Messages []struct {
					Role    string
					Content json.RawMessage
				}
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				return nil, errors.New("decode synthetic provider request")
			}
			assert.True(t, req.Model == "fixture-main", "unexpected provider model")
			switch calls {
			case 1, 2:
				if assert.Len(t, req.Tools, 4) {
					assert.Equal(t, "query_shell", req.Tools[0].Function.Name)
					assert.Equal(t, "do_nothing", req.Tools[1].Function.Name)
					assert.Equal(t, conversation.ImageRetrievalTool, req.Tools[2].Function.Name)
					assert.Equal(t, "wait_for", req.Tools[3].Function.Name)
				}
			case 3:
				if assert.Len(t, req.Tools, 3) {
					assert.Equal(t, "query_shell", req.Tools[0].Function.Name)
					assert.Equal(t, "do_nothing", req.Tools[1].Function.Name)
					assert.Equal(t, "wait_for", req.Tools[2].Function.Name)
				}
			case 4:
				// The direct Telegram session has no transport tool bindings.
				assert.Empty(t, req.Tools)
			}
			answer := "Text response"
			count := 0
			for _, message := range req.Messages {
				assert.NotContains(t, string(message.Content), "img_v3_fixture")
				var parts []struct {
					Type string
					URL  struct{ URL string } `json:"image_url"`
				}
				if json.Unmarshal(message.Content, &parts) != nil {
					continue
				}
				for _, part := range parts {
					if part.Type != "image_url" {
						continue
					}
					count++
					assert.Equal(t, "user", message.Role)
					assert.Contains(t, string(message.Content), "Image references scoped to this chat")
					assert.Contains(t, string(message.Content), "image://")
					data, ok := strings.CutPrefix(part.URL.URL, "data:image/png;base64,")
					if !ok {
						return nil, errors.New("expected PNG data URL")
					}
					raw, err := base64.StdEncoding.DecodeString(data)
					if err != nil {
						return nil, errors.New("decode synthetic provider image data")
					}
					pixels, err := png.Decode(bytes.NewReader(raw))
					if err != nil {
						return nil, errors.New("decode synthetic provider PNG")
					}
					rr, gg, bb, _ := pixels.At(1, 1).RGBA()
					answer = fmt.Sprintf("Center RGB is %d,%d,%d", rr>>8, gg>>8, bb>>8)
				}
			}
			if count > 0 {
				pixelCalls++
				assert.Equal(t, 1, count)
			}
			w := httptest.NewRecorder()
			w.Header().Set("Content-Type", "application/json")
			if _, err := fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q},"finish_reason":"stop"}]}`, answer); err != nil {
				return nil, errors.New("write synthetic provider response")
			}
			return w.Result(), nil
		})})
	require.NoError(t, err)
	newBot := func(history *History) bot {
		return bot{cfg: cfg, history: history, imageRoot: path + ".feishu-images", model: main, logger: zap.NewNop(),
			images: &imageIngress{api: api, slots: make(chan struct{}, 1)},
			reply: func(ctx context.Context, in incoming, content string) error {
				return sendPost(ctx, api, in, content)
			},
		}
	}
	b := newBot(history)
	q := newInbox(t.Context(), b.cfg, b.turn)
	defer q.close()
	receive := b.receiver(q)
	require.NoError(t, receive(t.Context(), event))
	require.NoError(t, receive(t.Context(), event))
	// Wait for work without cancelling the worker's turn.
	q.workers.Wait()
	assert.Equal(t, 1, downloads)
	require.Len(t, posts, 1)
	assert.Contains(t, posts[0], "Center RGB is 89,114,217")
	jobs := 0
	for job := range history.Pending(reader)(t.Context(), 1) {
		jobs++
		epoch, err := job.Source.Epoch(t.Context(), job.ID)
		require.NoError(t, err)
		turns, err := job.Source.EpochTurns(t.Context(), epoch, 0, 10)
		require.NoError(t, err)
		require.Len(t, turns, 1)
		assert.Empty(t, turns[0].ImageIDs)
		assert.Equal(t, "User sent an image.", turns[0].User)
		assert.Contains(t, turns[0].Assistant, "Center RGB is 89,114,217")
	}
	require.Equal(t, 1, jobs)

	// Restart the shared writer and replay the image in the next text turn.
	q.close()
	require.NoError(t, reader.Close())
	require.NoError(t, writer.Close())
	reopened, err := sqlite.Open(t.Context(), path)
	require.NoError(t, err)
	writer = reopened
	restarted := newBot(NewHistory(writer, cfg, zap.NewNop()))
	restartedInbox := newInbox(t.Context(), restarted.cfg, restarted.turn)
	defer restartedInbox.close()
	receive = restarted.receiver(restartedInbox)
	follow := fixtureEvent(t)
	follow.EventV2Base.Header.AppID = cfg.AppID
	follow.Event.Message.MessageId = new("om_follow")
	follow.Event.Message.Content = new(`{"text":"What was the center color?"}`)
	require.NoError(t, receive(t.Context(), follow))
	restartedInbox.workers.Wait()
	require.Len(t, posts, 2)
	assert.Contains(t, posts[1], "Center RGB is 89,114,217")

	follow.Event.Message.ChatId, follow.Event.Message.MessageId = new("oc_other"), new("om_other")
	require.NoError(t, receive(t.Context(), follow))
	restartedInbox.workers.Wait()
	require.Len(t, posts, 3)
	assert.Contains(t, posts[2], "oc_other:")
	assert.Contains(t, posts[2], "Text response")

	scope := scopeFor(cfg, incoming{chat: "oc_private"})
	key, err := writer.ResolveFeishuKey(t.Context(), scope)
	require.NoError(t, err)
	catalog, _, err := writer.FeishuImageCatalog(t.Context(), key, scope)
	require.NoError(t, err)
	rows, err := writer.OldestTurns(t.Context(), key, 0, math.MaxInt64, 10)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Len(t, rows[0].ImageIDs, 1)
	imageID := rows[0].ImageIDs[0]
	record, err := catalog.ImageRecord(t.Context(), imageID)
	require.NoError(t, err)
	_, err = writer.ImageRecord(t.Context(), imageID)
	require.ErrorIs(t, err, vision.ErrImageNotFound)
	require.NoError(t, writer.RegisterImage(t.Context(), record))

	otherScope := scopeFor(cfg, incoming{chat: "oc_other"})
	otherKey, err := writer.ResolveFeishuKey(t.Context(), otherScope)
	require.NoError(t, err)
	_, _, err = writer.FeishuImageCatalog(t.Context(), key, otherScope)
	require.Error(t, err)
	otherCatalog, _, err := writer.FeishuImageCatalog(t.Context(), otherKey, otherScope)
	require.NoError(t, err)
	_, err = otherCatalog.ImageRecord(t.Context(), imageID)
	require.ErrorIs(t, err, vision.ErrImageNotFound)
	require.ErrorIs(t, otherCatalog.RecordImageUse(t.Context(), imageID, time.Now()), vision.ErrImageNotFound)
	for _, other := range []sqlite.FeishuScope{
		{AppID: "cli_other", UserOpenID: scope.UserOpenID, ChatID: scope.ChatID, ChatKind: scope.ChatKind},
		{AppID: scope.AppID, UserOpenID: "ou_other", ChatID: scope.ChatID, ChatKind: scope.ChatKind},
	} {
		key, err := writer.ResolveFeishuKey(t.Context(), other)
		require.NoError(t, err)
		catalog, _, err := writer.FeishuImageCatalog(t.Context(), key, other)
		require.NoError(t, err)
		_, err = catalog.ImageRecord(t.Context(), imageID)
		require.ErrorIs(t, err, vision.ErrImageNotFound)
	}
	telegramSession := conversation.New(main, writer, conversation.Key{ChatID: 42})
	answer, err := telegramSession.Reply(t.Context(), "Telegram text")
	require.NoError(t, err)
	assert.Equal(t, "Text response", answer)
	assert.Equal(t, 4, calls)
	assert.Equal(t, 2, pixelCalls)
	assert.Equal(t, 1, downloads)
}

func TestScopedImagesDoNotReadLegacyDirectory(t *testing.T) {
	ctx := t.Context()
	history := testHistory(t, fixtureConfig)
	scope := scopeFor(fixtureConfig, incoming{chat: "oc_private"})
	key, err := history.writer.ResolveFeishuKey(ctx, scope)
	require.NoError(t, err)
	b := bot{history: history, imageRoot: filepath.Join(t.TempDir(), "images")}
	catalog, dirName, err := history.writer.FeishuImageCatalog(ctx, key, scope)
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("scope-%d", -key.ThreadID), dirName)

	oldDir := filepath.Join(b.imageRoot, strings.Repeat("a", 64))
	require.NoError(t, prepareImageDirectory(ctx, oldDir))
	old := vision.NewStore(oldDir, catalog)
	var encoded bytes.Buffer
	require.NoError(t, png.Encode(&encoded, image.NewNRGBA(image.Rect(0, 0, 4, 4))))
	id, err := old.Put(ctx, bytes.NewReader(encoded.Bytes()))
	require.NoError(t, err)

	current, currentDir, err := b.scopedImages(ctx, key, scope, true)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Equal(t, filepath.Join(b.imageRoot, dirName), currentDir)
	require.NoDirExists(t, currentDir)
	require.NoError(t, prepareImageDirectory(ctx, currentDir))
	require.Error(t, current.CheckStored(ctx, id))
	require.NoError(t, old.CheckStored(ctx, id))
	newID, err := current.Put(ctx, bytes.NewReader(encoded.Bytes()))
	require.NoError(t, err)
	require.Equal(t, id, newID)
	require.NoError(t, current.CheckStored(ctx, newID))
	require.NoError(t, old.CheckStored(ctx, id))
}

func TestPrivateTurnsWithUnsafeImageDirectory(t *testing.T) {
	for _, unsafe := range []string{"root symlink", "scope symlink", "scope permissions"} {
		t.Run(unsafe, func(t *testing.T) {
			ctx := t.Context()
			history := testHistory(t, fixtureConfig)
			dir := t.TempDir()
			root := filepath.Join(dir, "images")
			scope := scopeFor(fixtureConfig, incoming{chat: "oc_private"})
			key, err := history.writer.ResolveFeishuKey(ctx, scope)
			require.NoError(t, err)
			_, dirName, err := history.writer.FeishuImageCatalog(ctx, key, scope)
			require.NoError(t, err)
			other := filepath.Join(dir, "other")
			require.NoError(t, os.Mkdir(other, 0700))
			switch unsafe {
			case "root symlink":
				require.NoError(t, os.Symlink(other, root))
			case "scope symlink":
				require.NoError(t, os.Mkdir(root, 0700))
				require.NoError(t, os.Symlink(other, filepath.Join(root, dirName)))
			case "scope permissions":
				require.NoError(t, os.MkdirAll(filepath.Join(root, dirName), 0700))
				require.NoError(t, os.Chmod(filepath.Join(root, dirName), 0755))
			}

			var modelCalls, requests int
			var replies, notices []string
			api := lark.NewClient("cli_unsafeimagefixture", fixtureConfig.AppSecret,
				lark.WithOpenBaseUrl("https://feishu.example.invalid"),
				lark.WithHttpClient(newImageBoundHTTPClient(imageTestTransport(func(*http.Request) (*http.Response, error) {
					t.Error("unsafe image input attempted a download")
					return nil, errors.New("unexpected image download")
				}))))
			b := bot{cfg: fixtureConfig, history: history, imageRoot: root, logger: zap.NewNop(),
				images: &imageIngress{api: api, slots: make(chan struct{}, 1)},
				model: modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
					modelCalls++
					assert.Nil(t, conversation.ImageStore(ctx))
					assert.Nil(t, conversation.ImageToolStore(ctx))
					if _, _, err := conversation.TakeModelImages(ctx, messages); err != nil {
						assert.ErrorIs(t, err, vision.ErrImageStoreUnavailable)
						return "", err
					}
					requests++
					return "text reply", nil
				}),
				reply: func(ctx context.Context, in incoming, content string) error {
					assert.Equal(t, "oc_private", in.chat)
					if in.image {
						assert.Equal(t, "om_first", in.id)
						deadline, ok := ctx.Deadline()
						assert.True(t, ok)
						assert.LessOrEqual(t, time.Until(deadline), sdkRequestTimeout)
					} else {
						assert.Equal(t, "om_text", in.id)
					}
					replies = append(replies, content)
					return nil
				},
				notice: func(_ context.Context, in incoming, content string) error {
					assert.Equal(t, "oc_private", in.chat)
					assert.Equal(t, "om_replay", in.id)
					notices = append(notices, content)
					return nil
				},
			}
			b.turn(ctx, incoming{chat: "oc_private", id: "om_text", text: "plain text", privateAuthorized: true})
			require.Equal(t, []string{richText("text reply")}, replies)
			require.Equal(t, 1, requests)

			in, ok := accept(b.cfg, imageEvent(t, `{"image_key":"img_v3_fixture"}`))
			require.True(t, ok)
			b.turn(ctx, in)
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			b.turn(canceled, in)
			require.Equal(t, []string{richText("text reply"), encodeSingleNodePost("text", imageFailureNotice)}, replies)
			require.Equal(t, 1, modelCalls)
			turns, err := history.writer.OldestTurns(ctx, key, 0, math.MaxInt64, 10)
			require.NoError(t, err)
			require.Len(t, turns, 1)

			id, err := history.writer.BeginImageTurn(ctx, key, "", "", []string{strings.Repeat("a", 40) + ".png"})
			require.NoError(t, err)
			require.NoError(t, history.writer.FinishTurn(ctx, key, id, "saved image reply"))
			b.turn(ctx, incoming{chat: "oc_private", id: "om_replay", text: "what was in the image?", privateAuthorized: true})
			require.Equal(t, 2, modelCalls)
			require.Equal(t, 1, requests)
			require.Len(t, replies, 2)
			require.Len(t, notices, 1)
			assert.Contains(t, notices[0], "image_replay_unavailable")
			entries, err := os.ReadDir(other)
			require.NoError(t, err)
			assert.Empty(t, entries)
		})
	}
}

func TestPrivateImageFailureAndInadmissibleEvents(t *testing.T) {
	const buildVersion = "v0.0.0-image-fixture"
	for _, test := range []struct {
		name, raw                  string
		edit                       func(*larkim.P2MessageReceiveV1)
		status, downloads, notices int
		oversize                   bool
	}{
		{name: "malformed", raw: `{"image_key":"../../fixture"}`, notices: 1},
		{name: "bad bytes", status: http.StatusOK, downloads: 1, notices: 1},
		{name: "permission failure", status: http.StatusForbidden, downloads: 1, notices: 1},
		{name: "oversize", status: http.StatusOK, oversize: true, downloads: 1, notices: 1},
		{name: "group", edit: func(e *larkim.P2MessageReceiveV1) {
			fixtureGroup(e.Event.Message)
			e.Event.Message.Content = new(`{"image_key":"img_v3_fixture"}`)
		}},
		{name: "wrong actor", edit: func(e *larkim.P2MessageReceiveV1) { e.Event.Sender.SenderId.OpenId = new("ou_other") }},
		{name: "wrong app", edit: func(e *larkim.P2MessageReceiveV1) { e.EventV2Base.Header.AppID = "cli_other" }},
		{name: "thread", edit: func(e *larkim.P2MessageReceiveV1) { e.Event.Message.ThreadId = new("omt_fixture") }},
	} {
		t.Run(test.name, func(t *testing.T) {
			var downloads, notices, modelCalls int
			api := lark.NewClient("cli_failurefixture", fixtureConfig.AppSecret, lark.WithOpenBaseUrl("https://feishu.example.invalid"),
				lark.WithLogger(quietSDK{}), lark.WithHttpClient(newImageBoundHTTPClient(imageTestTransport(func(r *http.Request) (*http.Response, error) {
					w := httptest.NewRecorder()
					w.Header().Set("Content-Type", "application/json")
					if r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
						if _, err := io.WriteString(w, syntheticImageToken); err != nil {
							return nil, errors.New("write synthetic SDK token response")
						}
					} else {
						downloads++
						if test.status == 0 {
							t.Error("unexpected resource download")
							w.WriteHeader(http.StatusBadRequest)
							return w.Result(), nil
						}
						if test.oversize {
							w.Header().Set("Content-Length", fmt.Sprint(maxImageDownload+1))
						}
						w.WriteHeader(test.status)
						if _, err := io.WriteString(w, `{"code":999,"msg":"sensitive fixture diagnostic"}`); err != nil {
							return nil, errors.New("write synthetic SDK error response")
						}
					}
					return w.Result(), nil
				}))))
			logCore, logs := observer.New(zap.WarnLevel)
			b := bot{cfg: fixtureConfig, history: testHistory(t, fixtureConfig), imageRoot: filepath.Join(t.TempDir(), "images"), logger: zap.New(logCore),
				telemetry: Telemetry{BuildVersion: buildVersion},
				model: modelFunc(func(context.Context, []conversation.Message) (string, error) {
					modelCalls++
					return "", errors.New("unexpected model call")
				}),
				images: &imageIngress{api: api, slots: make(chan struct{}, 1)},
				reply: func(_ context.Context, in incoming, content string) error {
					notices++
					assert.True(t, in.chat == "oc_private", "notice routed outside its chat")
					assert.True(t, content == `{"zh_cn":{"content":[[{"tag":"text","text":"无法读取这张图片。请重新发送一张清晰的静态图片（JPEG、PNG、GIF 或 WebP，最大 16 MiB）。"}]]}}`, "unexpected literal image failure post")
					return nil
				},
			}
			raw := test.raw
			if raw == "" {
				raw = `{"image_key":"img_v3_fixture"}`
			}
			e := imageEvent(t, raw)
			if test.edit != nil {
				test.edit(e)
			}
			q := newInbox(t.Context(), b.cfg, b.turn)
			defer q.close()
			require.NoError(t, b.receiver(q)(t.Context(), e))
			q.workers.Wait()
			assert.Equal(t, test.downloads, downloads)
			assert.Equal(t, test.notices, notices)
			assert.Zero(t, modelCalls)
			entries := logs.All()
			require.Len(t, entries, test.notices)
			for _, entry := range entries {
				assert.Equal(t, "Feishu inbound image unavailable", entry.Message)
				assert.Len(t, entry.Context, 2)
				fields := entry.ContextMap()
				turnID, ok := fields["turn_id"].(string)
				require.True(t, ok, "turn_id must be a string")
				assert.NotEmpty(t, turnID)
				assert.Equal(t, map[string]any{"turn_id": turnID, "version": buildVersion}, fields)
				logText := fmt.Sprint(entry.Message, fields)
				for _, sensitive := range []string{
					raw, "../../fixture", "img_v3_fixture", "sensitive fixture diagnostic",
					"synthetic-token", fixtureConfig.AppSecret,
				} {
					assert.NotContains(t, logText, sensitive)
				}
			}
			if notices != 0 {
				key, err := b.history.writer.ResolveFeishuKey(t.Context(), scopeFor(b.cfg, incoming{chat: "oc_private"}))
				require.NoError(t, err)
				turns, err := b.history.writer.OldestTurns(t.Context(), key, 0, math.MaxInt64, 10)
				require.NoError(t, err)
				assert.Empty(t, turns)
			}
		})
	}
}

type countedImageBody struct {
	remaining, read int
	closed          bool
}

func (b *countedImageBody) Read(p []byte) (int, error) {
	if b.remaining == 0 {
		return 0, io.EOF
	}
	n := min(len(p), b.remaining)
	clear(p[:n])
	b.remaining -= n
	b.read += n
	return n, nil
}

func (b *countedImageBody) Close() error {
	b.closed = true
	return nil
}

func TestSDKImageBodyBoundAndRedirect(t *testing.T) {
	for _, test := range []struct {
		name                   string
		length                 int64
		status, size, wantRead int
		wantError              bool
	}{
		{name: "declared oversize", length: maxImageDownload + 1, size: maxImageDownload + 1, wantError: true},
		{name: "unknown length oversize", length: -1, size: maxImageDownload + 800, wantRead: maxImageDownload + 1, wantError: true},
		{name: "exact limit", length: -1, size: maxImageDownload, wantRead: maxImageDownload},
		{name: "redirect", status: http.StatusTemporaryRedirect, size: 30, length: 30, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := &countedImageBody{remaining: test.size}
			requests := 0
			client := newImageBoundHTTPClient(imageTestTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
					w := httptest.NewRecorder()
					w.Header().Set("Content-Type", "application/json")
					if _, err := io.WriteString(w, syntheticImageToken); err != nil {
						return nil, errors.New("write synthetic SDK token response")
					}
					return w.Result(), nil
				}
				requests++
				if !assert.True(t, r.URL.Host == "feishu.example.invalid", "image redirect followed") {
					return nil, errors.New("redirect followed")
				}
				status := test.status
				if status == 0 {
					status = http.StatusOK
				}
				return &http.Response{StatusCode: status, Header: http.Header{
					"Location": {"https://redirect.example.invalid/resource"},
				}, ContentLength: test.length, Body: body}, nil
			}))
			api := lark.NewClient("cli_boundsfixture", fixtureConfig.AppSecret, lark.WithOpenBaseUrl("https://feishu.example.invalid"),
				lark.WithLogger(quietSDK{}), lark.WithHttpClient(client))
			req := larkim.NewGetMessageResourceReqBuilder().MessageId("om_bound").FileKey("img_v3_bound").Type("image").Build()
			resp, err := api.Im.MessageResource.Get(t.Context(), req)
			if test.wantError {
				assert.Error(t, err)
				assert.Nil(t, resp)
			} else {
				require.NoError(t, err)
				require.NotNil(t, resp)
				assert.Len(t, resp.RawBody, maxImageDownload)
			}
			assert.Equal(t, 1, requests)
			assert.True(t, body.closed)
			assert.Equal(t, test.wantRead, body.read)
		})
	}
}

type deadlineImageBody struct {
	ctx    context.Context
	closed bool
}

func (b *deadlineImageBody) Read([]byte) (int, error) {
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (b *deadlineImageBody) Close() error {
	b.closed = true
	return nil
}

func TestSDKImageDownloadDeadlineReleasesSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		body := &deadlineImageBody{}
		requests := 0
		var downloadBudget time.Duration
		client := newImageBoundHTTPClient(imageTestTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(syntheticImageToken))}, nil
			}
			requests++
			if requests == 1 {
				deadline, ok := r.Context().Deadline()
				if !assert.True(t, ok, "image request has no deadline") {
					return nil, errors.New("missing image deadline")
				}
				downloadBudget = time.Until(deadline)
				body.ctx = r.Context()
				return &http.Response{StatusCode: http.StatusOK, Body: body, ContentLength: -1}, nil
			}
			return &http.Response{StatusCode: http.StatusForbidden, Body: io.NopCloser(strings.NewReader(`{"code":999}`))}, nil
		}))
		api := lark.NewClient("cli_deadlinefixture", fixtureConfig.AppSecret, lark.WithOpenBaseUrl("https://feishu.example.invalid"),
			lark.WithLogger(quietSDK{}), lark.WithHttpClient(client))
		ingress := imageIngress{api: api, slots: make(chan struct{}, 1)}
		in := incoming{id: "om_deadline", imageKey: "img_deadline"}
		// The outer turn budget is deliberately longer than the resource deadline.
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		start := time.Now()
		_, err := ingress.ingest(ctx, in, "", nil)
		require.ErrorIs(t, err, errImageUnavailable)
		assert.Equal(t, 15*time.Second, downloadBudget)
		assert.Equal(t, 15*time.Second, time.Since(start))
		assert.True(t, body.closed)
		assert.NoError(t, ctx.Err())
		assert.Len(t, ingress.slots, 0)

		_, err = ingress.ingest(ctx, incoming{id: "om_next", imageKey: "img_next"}, "", nil)
		assert.ErrorIs(t, err, errImageUnavailable)
		assert.Equal(t, 2, requests)
	})
}

func TestSDKOrdinaryPostStillFollowsRedirect(t *testing.T) {
	const postPath = "/open-apis/im/v1/messages"
	const redirectedPath = "/fixture-post"
	var requests []string
	client := newImageBoundHTTPClient(imageTestTransport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(syntheticImageToken))}, nil
		case postPath, redirectedPath:
			requests = append(requests, r.URL.Path)
			assert.Equal(t, http.MethodPost, r.Method)
			assert.True(t, r.Header.Get("Authorization") == "Bearer synthetic-token", "unexpected post authorization")
			var body map[string]string
			assert.True(t, json.NewDecoder(r.Body).Decode(&body) == nil && body["msg_type"] == "post", "post body missing after transport")
			if r.URL.Path == postPath {
				return &http.Response{StatusCode: http.StatusTemporaryRedirect,
					Header: http.Header{"Location": {redirectedPath}}, Body: http.NoBody}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(syntheticImagePost))}, nil
		default:
			return nil, errors.New("unexpected synthetic post request")
		}
	}))
	api := lark.NewClient("cli_redirectfixture", fixtureConfig.AppSecret, lark.WithOpenBaseUrl("https://feishu.example.invalid"),
		lark.WithLogger(quietSDK{}), lark.WithHttpClient(client))
	require.NoError(t, sendPost(t.Context(), api, incoming{chat: "oc_private", id: "om_post"}, richText("fixture")))
	assert.Equal(t, []string{postPath, redirectedPath}, requests)
}
