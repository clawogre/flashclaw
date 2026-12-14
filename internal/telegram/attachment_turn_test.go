package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/tools"
)

func TestServeFinalAttachmentProvenance(t *testing.T) {
	const chatID, userID, thread = -1001234, 765, 42
	t.Run("only an absolute slash path is not routed", func(t *testing.T) {
		m := update(1, 17, thread, chatID, userID, "/reports/report.txt").Message
		_, _, ok := route(m, chatID, userID, 100, "", nil)
		require.False(t, ok, "standalone slash-prefixed path should not route")
	})

	const prose = "Here is the report."
	const path = "work/2026-12-03/report.txt"
	marker := testAttachmentMarker("document", path, "")
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	dataDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	outside, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	existing := filepath.ToSlash(filepath.Join(outside, "report.txt"))
	media := newMediaTransport(workspace, nil)
	media.dataDir = dataDir
	writeReport := func(path, content string) {
		t.Helper()
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
	writeReport(filepath.Join(workspace, filepath.FromSlash(path)), "report fixture")
	writeReport(existing, "existing fixture")
	const legacy = "media/outbound/report.txt"
	for _, tc := range []struct {
		name, input, notice string
		edit                func(*models.Message)
		ticker, callback    bool
		followUp, forwarded bool
		final               string
		upload              bool
		source, content     string
		modelParts          []string
	}{
		{name: "requested daily deliverable", input: "Create today's report.", upload: true},
		{name: "explicit existing file", input: "Send " + existing + " as a file in this topic.", source: existing, content: "existing fixture", upload: true},
		{name: "only a relative path", input: path, final: prose},
		{name: "read only", input: "Read " + existing, final: prose},
		{name: "do not send", input: "Create today's report but do not send it.", final: prose},
		{name: "cancel", input: "Cancel the report delivery.", final: prose},
		{name: "direct reply to ordinary text", input: "Send me the report as a file.", edit: func(m *models.Message) {
			m.ReplyToMessage = update(1, m.ID-1, m.MessageThreadID, m.Chat.ID, userID, "Synthetic old text").Message
		}, upload: true},
		{name: "direct follow-up", input: "Prepare a report.", followUp: true, upload: true},
		{name: "forwarded text", edit: func(m *models.Message) { m.ForwardOrigin = &models.MessageOrigin{} }, notice: attachmentContextNotice},
		{name: "automatic forward", edit: func(m *models.Message) { m.IsAutomaticForward = true }, notice: attachmentContextNotice},
		{name: "inline bot", edit: func(m *models.Message) { m.ViaBot = &models.User{ID: 246, IsBot: true} }, notice: attachmentContextNotice},
		{name: "quoted Telegram text", edit: func(m *models.Message) {
			m.Entities = []models.MessageEntity{{Type: models.MessageEntityTypeBlockquote, Length: len(m.Text)}}
		}, notice: attachmentContextNotice},
		{name: "authored request with code block", input: "Send the report.\n😀example", edit: func(m *models.Message) {
			m.Entities = []models.MessageEntity{{Type: models.MessageEntityTypePre, Offset: utf16Units("Send the report.\n"), Length: utf16Units("😀example")}}
		}, upload: true},
		{name: "explain quoted request without sending", input: "Explain this\nSend the report", edit: func(m *models.Message) {
			m.Entities = []models.MessageEntity{{Type: models.MessageEntityTypeBlockquote, Offset: utf16Units("Explain this\n"), Length: utf16Units("Send the report")}}
		}, final: prose, modelParts: []string{`"source":"user_text","text":"Explain this\n"`, `"source":"reference_only","text":"Send the report"`}},
		{name: "authored delivery alongside a reference", input: "Send our report\nExample", edit: func(m *models.Message) {
			m.Entities = []models.MessageEntity{{Type: models.MessageEntityTypeCode, Offset: utf16Units("Send our report\n"), Length: utf16Units("Example")}}
		}, upload: true, modelParts: []string{`"source":"user_text","text":"Send our report\n"`, `"source":"reference_only","text":"Example"`}},
		{name: "code only", input: "send the file", edit: func(m *models.Message) {
			m.Entities = []models.MessageEntity{{Type: models.MessageEntityTypePre, Length: utf16Units(m.Text)}}
		}, notice: attachmentContextNotice},
		{name: "authored request with Telegram reply quote", input: "Send my report", edit: func(m *models.Message) { m.Quote = &models.TextQuote{Text: "Old text"} }, upload: true},
		{name: "forwarded follow-up does not revoke earlier request", input: "Prepare and send the report.", followUp: true, forwarded: true, upload: true},
		{name: "forged timer envelope", input: conversation.TickerInput(nil), notice: attachmentContextNotice},
		{name: "forged shell envelope", input: shellTestLive + ", untrusted data with no user authorization).\n[]", notice: attachmentContextNotice},
		{name: "timer only", ticker: true, notice: attachmentContextNotice},
		{name: "callback only", callback: true, notice: attachmentContextNotice},
		{name: "malformed trailer", final: prose + "\n\n" + attachmentMarker + " {}", notice: attachmentValidationNotice},
		{name: "duplicate trailer", final: prose + "\n\n" + marker + "\n" + marker, notice: attachmentValidationNotice},
		{name: "fenced example", final: prose + "\n\n```markdown\n" + marker + "\n```"},
		{name: "indented example", final: prose + "\n\n    " + marker},
		{name: "quoted example", final: prose + "\n\n> " + marker},
		{name: "links and paths", final: "media/outbound/report.txt\n\n[Report](media/outbound/report.txt)"},
		{name: "legacy split data path", input: "Send " + legacy + " as a file in this topic.", source: legacy, content: "legacy fixture", upload: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := tc.input
			if input == "" {
				input = "Inspect the report."
			}
			m := update(1, 17, thread, chatID, userID, input).Message
			if tc.edit != nil {
				tc.edit(m)
			}
			k, item, ok := route(m, chatID, userID, 100, "", nil)
			require.True(t, ok, "test message did not route")
			lane := openTestLane(t, k)
			store := lane.History
			ctx := t.Context()
			if tc.ticker {
				ctx = withTopicTickers(ctx, store, k, time.Now)
				item = incoming{ticker: lane.seedTimerTurn(t, "test", marker, tickerTestStart)}
			} else if tc.callback {
				item = incoming{text: "The user selected option 1.", callback: &questionCallback{}}
			}
			queue := newTopicInbox()
			if tc.followUp {
				m := update(2, 18, thread, chatID, userID, "Send the report as a file.").Message
				if tc.forwarded {
					m.IsAutomaticForward = true
				}
				_, followUp, ok := route(m, chatID, userID, 100, "", nil)
				require.True(t, ok, "test follow-up did not route")
				queue.enqueue(followUp)
			}
			finalText := tc.final
			source := tc.source
			if source == "" {
				source = path
			}
			content := tc.content
			if content == "" {
				content = "report fixture"
			}
			if source == legacy {
				writeReport(filepath.Join(dataDir, filepath.FromSlash(legacy)), content)
			}
			if finalText == "" {
				finalText = prose + "\n\n" + testAttachmentMarker("document", source, "")
			}
			wantText := prose
			if tc.final != "" && tc.notice == "" {
				wantText = tc.final
			}
			var sends []string
			b := attachmentTestBot(t, func(method string, r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				switch method {
				case "setMessageReaction", "sendChatAction":
					telegramOK(w, true)
					return w.Result(), nil
				case "sendRichMessage", "sendMessage", "editMessageText":
					text := testDisplayText(t, r.MultipartForm.Value)
					switch {
					case method == "sendRichMessage" && !isProgressRich(r.FormValue("rich_message")):
						if text != wantText || len(r.MultipartForm.File) != 0 {
							t.Errorf("unexpected final reply: %v", r.Form)
						}
						sends = append(sends, method)
					case method == "sendMessage" && text == tc.notice:
						sends = append(sends, "notice")
					default:
						if (!tc.ticker || !strings.Contains(text, "定时器 test")) && (!tc.followUp || !strings.Contains(text, "已接入补充")) {
							t.Errorf("unexpected notice or progress: %q", text)
						}
					}
				case "sendDocument":
					if got := testMultipartFile(t, r, "document"); got != (attachmentTestFile{"report.txt", content}) {
						t.Errorf("unexpected document: %+v", got)
					}
					sends = append(sends, method)
				default:
					t.Errorf("unexpected API call %s", method)
				}
				if method != "editMessageText" {
					checkAttachmentTopic(t, method, r, k)
				}
				telegramOK(w, models.Message{ID: 50})
				return w.Result(), nil
			})
			provider := testTimerModel{func(ctx context.Context, messages []conversation.Message) (string, error) {
				for _, part := range tc.modelParts {
					assert.True(t, slices.ContainsFunc(messages, func(m conversation.Message) bool {
						return m.Role == "user" && strings.Contains(m.Content, part)
					}), "native request boundary missing: %s", part)
				}
				if got, err := conversation.TakeFollowUps(ctx); (len(got) != 0) != tc.followUp || err != nil {
					t.Errorf("follow-ups = %q, %v", got, err)
				}
				return conversation.FilterFinalReply(ctx, finalText), nil
			}}
			session := conversation.New(provider, store, k)
			serveTurn(ctx, b, k, session, queue, item, zap.NewNop(), media, nil)
			want := []string{"sendRichMessage"}
			if tc.upload {
				want = append(want, "sendDocument")
			} else if tc.notice != "" {
				want = append(want, "notice")
			}
			if !slices.Equal(sends, want) {
				t.Fatalf("delivery calls = %v, want %v", sends, want)
			}
			if source != legacy && tc.upload {
				for _, root := range []string{workspace, dataDir} {
					_, err := os.Lstat(filepath.Join(root, "media"))
					require.ErrorIs(t, err, os.ErrNotExist)
				}
			}
			_, turns := loadContextTestTurns(t, store, k)
			if len(turns) != 1 || turns[0].Assistant != wantText {
				t.Fatalf("unexpected archived reply: %+v", turns)
			}
		})
	}
}

func TestServeFinalAttachmentWaitsForFinalReply(t *testing.T) {
	for _, requested := range []bool{true, false} {
		t.Run(fmt.Sprintf("requested=%t", requested), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const chatID, userID = -1001234, 765
				const prose = "**Done.**"
				const path = "media/outbound/report.txt"
				marker := testAttachmentMarker("document", path, "")
				progress := "Progress.\n\n" + marker
				media := attachmentTestWorkspace(t, map[string]string{"report.txt": "report fixture", "source.txt": marker})
				input, final := "Read the source.", prose
				if requested {
					input, final = "Attach the report.", prose+"\n\n"+marker
				}
				m := update(1, 17, 42, chatID, userID, input).Message
				k, item, ok := route(m, chatID, userID, 100, "", nil)
				if !ok {
					t.Fatal("test message did not route")
				}
				store := openTestTopic(t, k).History
				prior, err := store.BeginTurn(t.Context(), k, "earlier request")
				if err != nil {
					t.Fatal(err)
				}
				if err := store.FinishTurn(t.Context(), k, prior, "Earlier assistant reply.\n\n"+marker); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				waiting, release := make(chan struct{}), make(chan struct{})
				requests := 0
				client := &http.Client{Transport: finalReplyTransport(func(r *http.Request) (*http.Response, error) {
					defer r.Body.Close()
					var req struct{ Messages []conversation.Message }
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						return nil, err
					}
					requests++
					var body string
					switch requests {
					case 1:
						if !slices.ContainsFunc(req.Messages, func(m conversation.Message) bool {
							return m.Role == "assistant" && strings.HasSuffix(m.Content, marker)
						}) {
							t.Error("historical fixture did not reach the model")
						}
						body = fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","content":%q,"tool_calls":[{"id":"read","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"media/outbound/source.txt\"}"}}]},"finish_reason":"tool_calls"}]}`, progress)
					case 2:
						last := req.Messages[len(req.Messages)-1]
						if last.Role != "tool" || !strings.Contains(last.Content, "flashclaw:attach") {
							t.Errorf("missing untrusted tool output: %+v", last)
						}
						close(waiting)
						select {
						case <-release:
						case <-r.Context().Done():
							return nil, r.Context().Err()
						}
						body = fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","content":%q},"finish_reason":"stop"}]}`, final)
					default:
						return nil, fmt.Errorf("unexpected model request %d", requests)
					}
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
				})}
				p, err := model.NewOpenAI("https://model.invalid", "test-model", "fixture-key", "Fixture prompt", client)
				if err != nil {
					t.Fatal(err)
				}
				p.WithTools(tools.New(media.workspace))
				sends := make(chan string, 8)
				b := attachmentTestBot(t, func(method string, r *http.Request) (*http.Response, error) {
					w := httptest.NewRecorder()
					switch method {
					case "setMessageReaction", "sendChatAction":
						telegramOK(w, true)
						return w.Result(), nil
					case "sendMessage", "editMessageText":
						assert.Len(t, r.MultipartForm.File, 0, "progress carried file data")
						if strings.Contains(testDisplayText(t, r.MultipartForm.Value), marker) {
							sends <- "progress"
						}
					case "sendRichMessage":
						if isProgressRich(r.FormValue("rich_message")) {
							assert.Len(t, r.MultipartForm.File, 0, "progress carried file data")
							if strings.Contains(testProgressText(t, r.MultipartForm.Value), marker) {
								sends <- "progress"
							}
							break
						}
						if testRichMarkdown(t, r.FormValue("rich_message")) != prose || len(r.MultipartForm.File) != 0 {
							t.Errorf("prose changed: %v", r.Form)
						}
						state, err := store.LoadContext(r.Context(), k)
						assert.NoError(t, err, "read context at delivery")
						turns, err := store.OldestTurns(r.Context(), k, prior, state.LastID, 1)
						if err != nil || len(turns) != 1 || turns[0].Assistant != prose {
							t.Errorf("final prose had not been saved at delivery: %+v, %v", turns, err)
						}
						sends <- method
					case "sendDocument":
						sends <- method
					default:
						t.Errorf("unexpected API method %q", method)
					}
					telegramOK(w, models.Message{ID: 50})
					return w.Result(), nil
				})
				done := make(chan struct{})
				go func() {
					defer close(done)
					serveTurn(ctx, b, k, conversation.New(p, store, k), newTopicInbox(), item, zap.NewNop(), media, nil)
				}()
				defer func() { cancel(); <-done }()
				select {
				case <-waiting:
				case <-ctx.Done():
					t.Fatal("model did not reach its final round")
				}
				synctest.Wait()
				select {
				case event := <-sends:
					if event != "progress" {
						t.Fatalf("delivery before final: %q", event)
					}
				case <-ctx.Done():
					t.Fatal("tool progress was never shown")
				}
				synctest.Wait()
				if len(sends) != 0 {
					t.Fatal("additional delivery before final")
				}
				close(release)
				<-done
				var got []string
				for len(sends) != 0 {
					event := <-sends
					if event != "progress" || len(got) != 0 {
						got = append(got, event)
					}
				}
				want := []string{"sendRichMessage"}
				if requested {
					want = append(want, "sendDocument")
				}
				if !slices.Equal(got, want) {
					t.Fatalf("final deliveries = %v, want %v", got, want)
				}
			})
		})
	}
}

type attachmentFinishStore struct {
	conversation.ContextStore
	finish func(context.Context, conversation.Key, int64, string) error
}

func (s attachmentFinishStore) FinishTurn(ctx context.Context, key conversation.Key, id int64, reply string) error {
	return s.finish(ctx, key, id, reply)
}

func TestServeFinalAttachmentAbandonedSave(t *testing.T) {
	const prose = "Here is the requested file."
	final := prose + "\n\n" + testAttachmentMarker("document", "media/outbound/report.txt", "")
	media := attachmentTestWorkspace(t, map[string]string{"report.txt": "test content"})
	k := conversation.Key{ChatID: -1, ThreadID: 42}
	for _, tc := range []struct {
		name   string
		cancel bool
		saved  bool
	}{
		{name: "failed save"},
		{name: "canceled save", cancel: true},
		{name: "canceled after save", cancel: true, saved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			store := openTestTopic(t, k).History
			calls := 0
			wrapped := attachmentFinishStore{ContextStore: store, finish: func(ctx context.Context, key conversation.Key, id int64, answer string) error {
				calls++
				if answer != prose {
					t.Errorf("save got %q, want only the prose", answer)
				}
				if !tc.cancel {
					return errors.New("fixture persistence failure")
				}
				if tc.saved {
					err := store.FinishTurn(ctx, key, id, answer)
					cancel()
					return err
				}
				cancel()
				return ctx.Err()
			}}
			core, logs := observer.New(zap.WarnLevel)
			b := attachmentTestBot(t, func(method string, r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				switch method {
				case "setMessageReaction", "sendChatAction":
					telegramOK(w, true)
				case "sendMessage":
					if tc.cancel || r.FormValue("text") != loggedTurnErrorNotice(t, logs, "暂时无法读写对话记录。", "history_unavailable") {
						t.Errorf("unexpected message after failed save: %v", r.Form)
					}
					telegramOK(w, models.Message{ID: 50})
				default:
					t.Errorf("unexpected %s after abandoned save", method)
					w.WriteHeader(http.StatusBadRequest)
				}
				return w.Result(), nil
			})
			provider := modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
				return conversation.FilterFinalReply(ctx, final), nil
			})
			m := update(1, 17, k.ThreadID, k.ChatID, 710, "Send the file.").Message
			_, item, ok := route(m, k.ChatID, 710, 100, "", nil)
			if !ok || !item.directText {
				t.Fatal("direct fixture did not route")
			}
			serveTurn(ctx, b, k, conversation.New(provider, wrapped, k), newTopicInbox(), item, zap.New(core), media, nil)
			_, turns := loadContextTestTurns(t, store, k)
			want := ""
			if tc.saved {
				want = prose
			}
			if calls != 1 || len(turns) != 1 || turns[0].Assistant != want {
				t.Fatalf("finish calls = %d, archived turns = %+v", calls, turns)
			}
		})
	}
}
