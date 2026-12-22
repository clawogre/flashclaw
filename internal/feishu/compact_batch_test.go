package feishu

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"go.uber.org/zap"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/chatcommands"
	"flashclaw/internal/storage/sqlite/storetest"
)

func TestLeadingCompactFreezesOriginalSuffix(t *testing.T) {
	l := &lane{waiting: []laneWork{{message: incoming{id: "a", text: "first", privateAuthorized: true}}, {message: incoming{id: "b", text: "second", privateAuthorized: true}}}}
	q := &inbox{pending: 3}
	work, batch := q.foldCompact(feishuScope{}, l, laneWork{message: incoming{id: "compact", command: chatcommands.Compact}})
	require.Equal(t, "a", work.message.id)
	require.NotNil(t, batch)
	l.waiting = append(l.waiting, laneWork{message: incoming{id: "late"}})
	require.Len(t, *batch, 1)
	assert.Equal(t, "b", (*batch)[0].id)
	assert.Equal(t, []string{"compact", "b"}, l.consumed)
	assert.Equal(t, 1, q.pending)
	assert.Equal(t, "late", l.pop().message.id)
}

func TestLeadingCompactKeepsFeishuImageBatch(t *testing.T) {
	for _, missingFirst := range []bool{false, true} {
		name := "picture between two messages"
		if missingFirst {
			name = "missing picture at the head"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			_, channels := storetest.Open(t, t.TempDir())
			in, ok := accept(fixtureConfig, fixtureImagePost(t, postAt, postCaption, postImg))
			require.True(t, ok)
			scope := scopeFor(fixtureConfig, in)
			bound := bindFeishuFixture(t, channels, scope)
			const archive = "This archived turn contains enough words to make the compact summary shorter."
			row, err := bound.History.BeginTurn(ctx, bound.Key, archive)
			require.NoError(t, err)
			require.NoError(t, bound.History.FinishTurn(ctx, bound.Key, row, "fixture answer"))
			var pixels bytes.Buffer
			require.NoError(t, png.Encode(&pixels, image.NewNRGBA(image.Rect(0, 0, 3, 3))))
			api := lark.NewClient(fixtureConfig.AppID, fixtureConfig.AppSecret, lark.WithOpenBaseUrl("https://feishu.example.invalid"), lark.WithLogger(quietSDK{}),
				lark.WithHttpClient(newImageBoundHTTPClient(imageTestTransport(func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/open-apis/auth/v3/tenant_access_token/internal":
						return imageLookupResponse(syntheticImageToken), nil
					case "/open-apis/im/v1/messages/om_compactImage/resources/img_v3_fixture":
						if missingFirst {
							return fixtureResponse(http.StatusNotFound, `{"code":230001}`), nil
						}
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"image/png"}}, Body: io.NopCloser(bytes.NewReader(pixels.Bytes()))}, nil
					default:
						return nil, errors.New("unexpected image request")
					}
				}))))
			started, release := make(chan struct{}), make(chan struct{})
			compressing, continueSummary := make(chan struct{}), make(chan struct{})
			releaseWorker := sync.OnceFunc(func() { close(release) })
			releaseSummary := sync.OnceFunc(func() { close(continueSummary) })
			var requests []string
			provider := followUpFixtureProvider(t, "openai", skillTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				data, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				requests = append(requests, string(data))
				if len(requests) == 1 {
					return followUpToolResponse("openai", "manage_ticker", `{"action":"list"}`, false), nil
				}
				return fixtureResponse(http.StatusOK, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"Seen"}}]}`), nil
			}))
			notices := make(chan string, 2)
			b := bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop(),
				images: &imageIngress{api: api, slots: make(chan struct{}, 1)},
				model: commandSummaryModel{modelFunc: provider.Complete, summary: func(ctx context.Context, body string) (string, error) {
					assert.Contains(t, body, archive)
					close(compressing)
					select {
					case <-continueSummary:
						return "compact summary fixture", nil
					case <-ctx.Done():
						return "", ctx.Err()
					}
				}},
				reply: func(_ context.Context, src incoming, body string) error {
					if src.replyUUIDSuffix == "\x00follow_up_image_failure" {
						assert.Equal(t, "om_compactImage", src.id)
						notices <- assertSingleMarkdownPost(t, body)
					}
					return nil
				},
			}
			q := newInbox(ctx, b.cfg, func(ctx context.Context, in incoming) {
				if in.id == "om_compactHold" {
					close(started)
					select {
					case <-release:
					case <-ctx.Done():
					}
					return
				}
				b.turn(ctx, in)
			})
			defer q.close()
			defer releaseWorker()
			defer releaseSummary()
			submit := b.receiver(q)
			text := func(id, body string) {
				t.Helper()
				require.NoError(t, submit(ctx, questionTextEvent(t, true, in.chat, id, "", body)))
			}
			text("om_compactHold", "hold the lane")
			receive(t, started)
			text("om_compactCommand", "/compact")
			if !missingFirst {
				text("om_compactA", "before-image A")
			}
			post := fixtureImagePost(t, postAt, postCaption, postImg)
			post.Event.Message.MessageId = new("om_compactImage")
			require.NoError(t, submit(ctx, post))
			text("om_compactB", "after-image B")
			releaseWorker()
			receive(t, compressing)
			text("om_compactC", "late-arrival C")
			releaseSummary()
			q.workers.Wait()
			require.Len(t, requests, 2)
			assert.Contains(t, requests[0], "compact summary fixture")
			assert.NotContains(t, requests[0], archive)
			picture := strings.Index(requests[0], "Read the center pixel")
			after := strings.Index(requests[0], "after-image B")
			assert.GreaterOrEqual(t, picture, 0)
			assert.Greater(t, after, picture)
			assert.NotContains(t, requests[0], "late-arrival C")
			assert.Contains(t, requests[1], "late-arrival C")
			if missingFirst {
				assert.Contains(t, requests[0], followUpMissingImage)
				assert.NotContains(t, requests[0], "data:image/png;base64,")
				require.Len(t, notices, 1)
				assert.Contains(t, receive(t, notices), "正文图片未收到")
			} else {
				before := strings.Index(requests[0], "before-image A")
				assert.GreaterOrEqual(t, before, 0)
				assert.Greater(t, picture, before)
				assert.Contains(t, requests[0], "data:image/png;base64,")
				assert.Empty(t, notices)
			}
		})
	}
}
