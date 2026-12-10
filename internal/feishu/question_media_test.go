package feishu

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/tools"
)

func TestFeishuQuestionClosesOnAcceptedMedia(t *testing.T) {
	for _, tc := range []struct{ kind, body, key string }{
		{"image", `{"image_key":"img_v3_question"}`, "img_v3_question"},
		{"file", `{"file_key":"file_v3_question","file_name":"report.pdf"}`, "file_v3_question"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			var pngData bytes.Buffer
			require.NoError(t, png.Encode(&pngData, image.NewNRGBA(image.Rect(0, 0, 2, 2))))
			_, channels, _ := openTestStore(t, t.TempDir())
			event := fixtureEvent(t)
			event.Event.Message.MessageType, event.Event.Message.Content = new(tc.kind), new(tc.body)
			in, ok := accept(fixtureConfig, event)
			require.True(t, ok)
			require.Empty(t, in.text)
			client := newImageBoundHTTPClient(imageTestTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
					return tickerFixtureResponse(syntheticImageToken), nil
				}
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/open-apis/im/v1/messages/"+in.id+"/resources/"+tc.key, r.URL.Path)
				assert.Equal(t, tc.kind, r.URL.Query().Get("type"))
				var body io.Reader = strings.NewReader("synthetic attachment")
				contentType := "application/octet-stream"
				if tc.kind == "image" {
					body, contentType = bytes.NewReader(pngData.Bytes()), "image/png"
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body),
					Header: http.Header{"Content-Type": {contentType}}}, nil
			}))
			files := newFileIngress(fixtureConfig, "https://feishu.example.invalid", client)
			logger := zap.NewNop()
			var edits []testQuestionCard
			qs := newQuestions(fixtureConfig, func(context.Context, incoming, int, string, string) (string, error) {
				return "om_question", nil
			}, func(_ context.Context, id, content string) error {
				edits = append(edits, testQuestionCard{id: id, content: content})
				return nil
			}, logger)
			spec := tools.TelegramQuestion{Text: "Choose", Mode: tools.QuestionMulti,
				Options: []tools.QuestionOption{{Text: "Alpha"}, {Text: "Beta"}}}
			require.NoError(t, qs.ask(t.Context(), in, 1, spec))
			pending := qs.active[in.chat]
			pending.selected = 1
			activeCard := testQuestionCard{chat: in.chat, id: pending.message, content: questionContent(pending, 0, 1, false)}
			oldClick := actionEvent(activeCard, questionChoices(t, activeCard.content)["submit"])
			var replies []string
			b := bot{cfg: fixtureConfig, logger: logger, storage: channels, questions: qs, files: files,
				images: &imageIngress{api: files.api, slots: make(chan struct{}, 1)},
				reply: func(_ context.Context, _ incoming, content string) error {
					replies = append(replies, content)
					return nil
				},
				model: modelFunc(func(_ context.Context, messages []conversation.Message) (string, error) {
					if assert.NotEmpty(t, messages) {
						last := messages[len(messages)-1]
						assert.Equal(t, "user", last.Role)
						if tc.kind == "image" {
							assert.Len(t, last.ImageIDs, 1)
						} else {
							assert.Contains(t, last.Content, "report.pdf")
						}
					}
					assert.Len(t, edits, 1, "close the active card before invoking the model")
					return "media handled", nil
				}),
			}
			q := newInbox(t.Context(), b.cfg, b.turn)
			defer q.close()
			q.questions = qs
			require.NoError(t, b.receiver(q)(t.Context(), event))
			q.workers.Wait()
			require.Equal(t, []string{richText("media handled")}, replies)
			require.Len(t, edits, 1)
			assert.Equal(t, activeCard.id, edits[0].id)
			assertQuestionResult(t, edits[0].content, "1️⃣ ~~Alpha~~\n2️⃣ ~~Beta~~")
			assert.False(t, qs.accept(t.Context(), q, oldClick), "the old selection must not submit")
		})
	}
}
