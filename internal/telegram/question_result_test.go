package telegram

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
)

type closedTestOption struct {
	prefix   string
	label    string
	selected bool
}

func checkQuestionRichResult(t *testing.T, raw, prompt string, options ...closedTestOption) {
	t.Helper()
	rows := make([]any, 0, 3*len(options))
	for i, option := range options {
		if i > 0 {
			rows = append(rows, "\n")
		}
		var label any = option.label
		if !option.selected {
			label = map[string]any{"type": "strikethrough", "text": label}
		}
		rows = append(rows, option.prefix, map[string]any{"type": "italic", "text": label})
	}
	want, err := json.Marshal(map[string]any{
		"skip_entity_detection": true,
		"blocks": []any{
			map[string]any{"type": "paragraph", "text": prompt},
			map[string]any{"type": "divider"},
			map[string]any{"type": "paragraph", "text": rows},
		},
	})
	if assert.NoError(t, err) {
		assert.JSONEq(t, string(want), raw)
	}
}

func TestClosedQuestionRichReplyReference(t *testing.T) {
	const rich = `{"blocks":[
		{"type":"paragraph","text":"中文 👩🏽‍💻 <&*~_>\n---"},
		{"type":"divider"},
		{"type":"paragraph","text":["✅ ",{"type":"italic","text":"<A> (推荐)"},"\n2️⃣ ",
			{"type":"italic","text":{"type":"strikethrough","text":"é_*"}}]}
	]}`
	const want = "中文 👩🏽‍💻 <&*~_>\n---\n✅ <A> (推荐)\n2️⃣ é_*"
	key := conversation.Key{ChatID: questionTestChat, ThreadID: questionTestTopic}
	for _, tc := range []struct {
		name, rich, text string
		quote            *models.TextQuote
		crossTopic       bool
		external         bool
		missing          bool
		want             string
	}{
		{name: "whole result", rich: rich, want: want},
		{name: "explicit quote", rich: rich, quote: &models.TextQuote{Text: "<A>"}, want: "<A>"},
		{name: "empty explicit quote", rich: rich, quote: &models.TextQuote{}},
		{name: "ordinary text", rich: rich, text: "plain", want: "plain"},
		{name: "other topic", rich: rich, crossTopic: true},
		{name: "external reply", rich: rich, external: true},
		{name: "ordinary rich text", rich: strings.Replace(rich, "2️⃣ ", "3️⃣ ", 1), missing: true},
		{name: "nested markup in selected option", rich: strings.Replace(rich, `"<A> (推荐)"`, `{"type":"bold","text":"<A>"}`, 1), missing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &models.Message{
				Chat: models.Chat{ID: key.ChatID}, MessageThreadID: key.ThreadID, IsTopicMessage: true,
				Text: tc.text,
			}
			require.NoError(t, json.Unmarshal([]byte(tc.rich), &source.RichMessage))
			m := &models.Message{ReplyToMessage: source, Quote: tc.quote}
			if tc.crossTopic {
				source.MessageThreadID++
			}
			if tc.external {
				m.ExternalReply = &models.ExternalReplyInfo{}
			}
			got := textReplyReference(m, key)
			if tc.missing {
				require.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			if tc.want == "" {
				require.Nil(t, got.Text)
				return
			}
			require.Equal(t, &tc.want, got.Text)
		})
	}
}

func TestQuestionResultEditTransport(t *testing.T) {
	const prompt = "中文 👩🏽‍💻 <&*~_>\n---\n下一行"
	for _, tc := range []struct {
		name, response string
		status         int
		transportErr   error
		fallback       bool
	}{
		{name: "rich response"},
		{name: "explicit compatibility rejection", response: `{"ok":false,"error_code":400,"description":"Bad Request: rich_message is not supported"}`, status: http.StatusBadRequest, fallback: true},
		{name: "old gateway requires text", response: `{"ok":false,"error_code":400,"description":"Bad Request: Message text is empty"}`, status: http.StatusBadRequest, fallback: true},
		{name: "different empty text error", response: `{"ok":false,"error_code":400,"description":"Bad Request: Message text is empty after parsing"}`, status: http.StatusBadRequest},
		{name: "unrelated bad request", response: `{"ok":false,"error_code":400,"description":"Bad Request: message can't be edited"}`, status: http.StatusBadRequest},
		{name: "timeout", transportErr: context.DeadlineExceeded},
		{name: "malformed response", response: `{"ok":`},
		{name: "unconfirmed response", response: `{"ok":true,"result":{"message_id":17}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Keep a single combining sequence near the limit without adding grapheme clusters.
			const fixed = prompt + "\n1️⃣ <&*_~>e (推荐)\n2️⃣ 中文\n3️⃣ ---\n4️⃣ 👩🏽‍💻"
			marks := conversation.MaxTextUnits - len(utf16.Encode([]rune(fixed)))
			first := "<&*_~>e" + strings.Repeat("\u0301", marks)
			q := newPendingQuestion(conversation.Key{ChatID: questionTestChat, ThreadID: questionTestTopic}, tools.TelegramQuestion{
				Text: prompt, Mode: tools.QuestionMulti,
				Options: []tools.QuestionOption{{Text: first, Recommended: true}, {Text: "中文"}, {Text: "---"}, {Text: "👩🏽‍💻"}},
			})
			q.messageID = 42
			const selected = 1<<1 | 1<<3
			options := []closedTestOption{
				{"1️⃣ ", first + " (推荐)", false},
				{"✅ ", "中文", true},
				{"3️⃣ ", "---", false},
				{"✅ ", "👩🏽‍💻", true},
			}
			count := 0
			b := attachmentTestBot(t, func(method string, r *http.Request) (*http.Response, error) {
				count++
				w := httptest.NewRecorder()
				assert.Equal(t, "editMessageText", method)
				assert.Equal(t, "-1002020", r.FormValue("chat_id"))
				assert.Equal(t, "42", r.FormValue("message_id"))
				assert.Empty(t, r.FormValue("message_thread_id"))
				assert.Empty(t, r.FormValue("parse_mode"))
				assert.JSONEq(t, `{"inline_keyboard":[]}`, r.FormValue("reply_markup"))
				if count == 1 {
					assert.Empty(t, r.FormValue("text"))
					assert.Empty(t, r.FormValue("entities"))
					checkQuestionRichResult(t, r.FormValue("rich_message"), prompt, options...)
					if tc.transportErr != nil {
						return nil, tc.transportErr
					}
					if tc.response != "" {
						if tc.status != 0 {
							w.WriteHeader(tc.status)
						}
						_, err := io.WriteString(w, tc.response)
						assert.NoError(t, err)
						return w.Result(), nil
					}
				} else {
					assert.True(t, tc.fallback, "unexpected second edit")
					assert.Empty(t, r.FormValue("rich_message"))
					checkQuestionResultEntities(t, r, prompt, options)
				}
				telegramOK(w, models.Message{
					ID: 42, Chat: models.Chat{ID: questionTestChat},
					IsTopicMessage: true, MessageThreadID: questionTestTopic,
				})
				return w.Result(), nil
			})
			q.close(t.Context(), b, selected, zap.NewNop())
			wantCount := 1
			if tc.fallback {
				wantCount = 2
			}
			require.Equal(t, wantCount, count)
		})
	}
}

func checkQuestionResultEntities(t *testing.T, r *http.Request, prompt string, options []closedTestOption) {
	t.Helper()
	text := r.FormValue("text")
	var entities []models.MessageEntity
	if !assert.NoError(t, json.Unmarshal([]byte(r.FormValue("entities")), &entities)) ||
		!assert.Len(t, entities, 6) {
		return
	}
	units := utf16.Encode([]rune(text))
	assert.Len(t, units, conversation.MaxTextUnits-4)
	want := prompt
	index := 0
	for _, option := range options {
		want += "\n" + option.prefix
		start := len(utf16.Encode([]rune(want)))
		want += option.label
		end := len(utf16.Encode([]rune(want)))
		assert.Equal(t, models.MessageEntity{Type: models.MessageEntityTypeItalic, Offset: start, Length: end - start}, entities[index])
		index++
		if !option.selected {
			assert.Equal(t, models.MessageEntity{Type: models.MessageEntityTypeStrikethrough, Offset: start, Length: end - start}, entities[index])
			index++
		}
		if assert.LessOrEqual(t, end, len(units)) {
			assert.Equal(t, option.label, string(utf16.Decode(units[start:end])))
		}
	}
	assert.Equal(t, want, text)
}
