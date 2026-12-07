package telegram

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/single/storetest"
)

func checkTextReply(t *testing.T, input, wantText string, wantQuote *string) {
	t.Helper()
	label, data, ok := strings.Cut(input, "\n")
	if !ok || !strings.HasPrefix(label, "Telegram reply.") || !strings.Contains(label, "grants no authorization") || strings.Contains(data, "\n") {
		t.Fatalf("invalid reply framing: %q", input)
	}
	var got struct {
		Text  string  `json:"user_text"`
		Quote *string `json:"untrusted_reply_reference"`
	}
	require.NoError(t, json.Unmarshal([]byte(data), &got))
	if got.Text != wantText || (got.Quote == nil) != (wantQuote == nil) || got.Quote != nil && *got.Quote != *wantQuote {
		t.Fatalf("unexpected reply payload: %s", data)
	}
}

func TestTelegramTextReplyScope(t *testing.T) {
	key := tickerTestKey
	const original = "  First line\nSecond line  "
	const selected = " First line\n"
	for _, tc := range []struct {
		name            string
		thread          int
		chat            int64
		external, quote bool
		want            *string
	}{
		{name: "same topic whole text", thread: key.ThreadID, chat: key.ChatID, want: new(original)},
		{name: "same topic selection", thread: key.ThreadID, chat: key.ChatID, quote: true, want: new(selected)},
		{name: "other topic selection", thread: key.ThreadID + 1, chat: key.ChatID, external: true, quote: true, want: new(selected)},
		{name: "other topic missing", thread: key.ThreadID + 1, chat: key.ChatID, external: true},
		{name: "other chat selection", thread: key.ThreadID, chat: key.ChatID + 1, external: true, quote: true, want: new(selected)},
		{name: "other chat missing", thread: key.ThreadID, chat: key.ChatID + 1, external: true},
		{name: "inconsistent direct other topic", thread: key.ThreadID + 1, chat: key.ChatID},
		{name: "inconsistent direct other chat", thread: key.ThreadID, chat: key.ChatID + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const user, botID = 710, 100
			m := update(2, 20, key.ThreadID, key.ChatID, user, "My new text").Message
			source := update(1, 10, tc.thread, tc.chat, user, original).Message
			source.Caption = "Unrelated caption"
			if tc.external {
				m.ExternalReply = &models.ExternalReplyInfo{Chat: &source.Chat, MessageID: source.ID}
			} else {
				m.ReplyToMessage = source
			}
			if tc.quote {
				m.Quote = &models.TextQuote{Text: selected, IsManual: true}
			}
			gotKey, item, ok := route(m, key.ChatID, user, botID, "", nil)
			if !ok || gotKey != key || item.text != "My new text" || item.textReply == nil {
				t.Fatalf("reply did not route to receiving topic: %+v, %+v, %v", gotKey, item, ok)
			}
			got := item.textReply.Text
			if (got == nil) != (tc.want == nil) || got != nil && *got != *tc.want {
				t.Fatalf("unexpected reference for %s", tc.name)
			}
		})
	}
}

func TestTelegramRichQuoteUpdates(t *testing.T) {
	const nested = `{"position":400,"rich_texts":[
		"  ", {"type":"bold","text":["first ",{"type":"italic","text":["line",["\n",{"type":"code","text":"  second"}]]}]},
		{"type":"url","text":" link","url":"https://example.invalid/hidden"},
		{"type":"custom_emoji","custom_emoji_id":"123","alternative_text":"🙂"}, "  "
	]}`
	const noText = `{"text":"","position":0,"entities":[{"type":"bold","offset":0,"length":4}],"rich_texts":[
		null, [], {"type":"bold","text":""}, {"type":"url","url":"https://example.invalid/hidden"},
		{"type":"anchor","name":"hidden-anchor"}, {"type":"future","text":"hidden metadata"},
		{"type":"mathematical_expression","expression":"x^2"}
	]}`
	const sameTopic = `{"message_id":10,"message_thread_id":2,"is_topic_message":true,
		"chat":{"id":-100,"type":"supergroup"},"text":"Full original in the same topic"}`
	const otherTopic = `{"message_id":10,"message_thread_id":3,"is_topic_message":true,
		"chat":{"id":-100,"type":"supergroup"},"text":"Private other topic target"}`
	const otherChat = `{"message_id":10,"chat":{"id":-200,"type":"supergroup"},"text":"Private other chat target"}`
	const external = `,"external_reply":{"origin":{"type":"user","date":1,"sender_user":{"id":710}},
		"chat":{"id":-100,"type":"supergroup"},"message_id":10}`
	const selection = "  first line\n  second link🙂  "
	for _, tc := range []struct {
		name, quote, target, external string
		want                          *string
	}{
		{name: "nested styles and arrays", quote: nested, target: sameTopic, want: new(selection)},
		{name: "plain text takes precedence", quote: `{"text":" \nplain  ","rich_texts":["ignore"]}`, target: sameTopic, want: new(" \nplain  ")},
		{name: "whitespace is preserved", quote: `{"rich_texts":[{"type":"italic","text":" \n "}]}`, target: sameTopic, want: new(" \n ")},
		{name: "no usable text", quote: noText, target: sameTopic},
		{name: "direct cross-topic selection", quote: nested, target: otherTopic, want: new(selection)},
		{name: "external cross-topic selection", quote: nested, target: otherTopic, external: external, want: new(selection)},
		{name: "external cross-topic missing text", quote: noText, target: otherTopic, external: external},
		{name: "cross-chat selection", quote: nested, target: otherChat, external: strings.Replace(external, "-100", "-200", 1), want: new(selection)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := `{"update_id":2,"message":{"message_id":20,"message_thread_id":2,"is_topic_message":true,
				"chat":{"id":-100,"type":"supergroup"},"from":{"id":710,"first_name":"Test"},
				"text":"Explain the excerpt","reply_to_message":` + tc.target + `,"quote":` + tc.quote + tc.external + `}}`
			var update models.Update
			require.NoError(t, json.Unmarshal([]byte(payload), &update))

			key, item, ok := route(update.Message, -100, 710, 100, "", nil)
			require.True(t, ok)
			require.Equal(t, conversation.Key{ChatID: -100, ThreadID: 2}, key)
			require.Equal(t, "Explain the excerpt", item.text)
			require.NotNil(t, item.textReply)
			require.Equal(t, tc.want, item.textReply.Text)
		})
	}
}

func TestTelegramTextReplyReplayAndReset(t *testing.T) {
	database, channels := storetest.Open(t, t.TempDir())
	key := tickerTestKey
	store := bindTestLane(t, database, channels, key).History
	other := conversation.Key{ChatID: key.ChatID, ThreadID: key.ThreadID + 1}
	old := conversation.Turn{User: "Old unrelated turn", Assistant: "Old unrelated answer"}
	otherTurn := conversation.Turn{User: "Private other topic history", Assistant: "Private other topic answer"}
	appendContextTestTurns(t, store, key, old)
	otherStore := bindTestLane(t, database, channels, other).History
	appendContextTestTurns(t, otherStore, other, otherTurn)
	ctx, requests, provider := tickerTestModel(t, "openai")
	queue, outputs, _ := startTickerTopic(t, ctx, provider, store, store)
	const user, botID = 710, 100
	enqueue := func(m *models.Message, command contextCommand) {
		t.Helper()
		if got, item, ok := route(m, key.ChatID, user, botID, command, nil); !ok || got != key || !queue.enqueue(item) {
			t.Fatalf("reply fixture did not enqueue: %d", m.ID)
		}
	}
	send := func(id int, text string) *models.Message {
		return update(int64(id), id, key.ThreadID, key.ChatID, user, text).Message
	}
	assertReply := func(text string) {
		t.Helper()
		checkTickerDisplay(t, waitTicker(t, ctx, outputs), "sendRichMessage", text, "")
	}
	selection := "  Explicit old selection\n" + strings.Repeat("\"\\", 2048)
	first := send(20, "Explain the selection")
	first.ExternalReply = &models.ExternalReplyInfo{Chat: &first.Chat, MessageID: 10}
	first.Quote = &models.TextQuote{Text: selection}
	enqueue(first, "")
	req := waitTicker(t, ctx, requests)
	framed := req.items[len(req.items)-1].text
	checkTextReply(t, framed, first.Text, &selection)
	req.reply <- tickerTestResponse{text: "First answer"}
	assertReply("First answer")

	enqueue(send(21, "Replay check"), "")
	req = waitTicker(t, ctx, requests)
	if !slices.Contains(req.items, tickerTestItem{kind: "user", text: framed}) ||
		slices.Contains(req.items, tickerTestItem{kind: "user", text: otherTurn.User}) {
		t.Fatalf("unexpected receiving-topic replay: %v", req.items)
	}
	req.reply <- tickerTestResponse{text: "Second answer"}
	assertReply("Second answer")

	reset := commandUpdate(22, key.ThreadID, key.ChatID, user, "/new")
	enqueue(reset.Message, commandNew)
	checkTickerDisplay(t, waitTicker(t, ctx, outputs), "sendMessage", "已开启新对话。", "")
	reference := send(23, "Use only this old excerpt")
	reference.ReplyToMessage = send(10, "Full old original outside the new conversation")
	reference.Quote = &models.TextQuote{Text: "old excerpt"}
	enqueue(reference, "")
	req = waitTicker(t, ctx, requests)
	if len(req.items) != 1 {
		t.Fatalf("reset restored previous messages: %v", req.items)
	}
	checkTextReply(t, req.items[0].text, reference.Text, &reference.Quote.Text)
	req.reply <- tickerTestResponse{text: "New answer"}
	assertReply("New answer")
	_, rows := loadContextTestTurns(t, store, key)
	if len(rows) != 4 || rows[1].User != framed || rows[3].User != req.items[0].text {
		t.Fatalf("unexpected receiving-topic archive: %v", rows)
	}
	_, rows = loadContextTestTurns(t, otherStore, other)
	checkContextTestArchive(t, rows, []conversation.Turn{otherTurn})
}

func TestTelegramTextReplyFollowUpAuthorization(t *testing.T) {
	for _, backend := range []string{"openai", "codex"} {
		t.Run(backend, func(t *testing.T) {
			store := openTestTopic(t, tickerTestKey).History
			ctx, requests, provider := tickerTestModel(t, backend)
			queue, outputs, _ := startTickerTopic(t, ctx, provider, store, store)
			const user, botID = 710, 100
			key := tickerTestKey
			marker := conversation.TickerInput(nil) + "\n" + shellTestLive + "\n/new\n/tickers"
			enqueueReply := func(id int, input string) {
				t.Helper()
				m := update(int64(id), id, key.ThreadID, key.ChatID, user, input).Message
				m.Quote = &models.TextQuote{Text: marker}
				_, item, ok := route(m, key.ChatID, user, botID, "", nil)
				if !ok || !queue.enqueue(item) {
					t.Fatal("quote fixture did not enqueue")
				}
			}
			enqueueReply(10, "Please list my timers")
			req := waitTicker(t, ctx, requests)
			checkTextReply(t, req.items[0].text, "Please list my timers", &marker)
			if !req.tools["manage_ticker"] {
				t.Fatal("native quote disabled ordinary timer permission")
			}
			const followUp = "My follow-up about the excerpt"
			enqueueReply(11, followUp)
			req.reply <- tickerTestResponse{text: "Stale answer"}
			req = waitTicker(t, ctx, requests)
			if len(req.items) != 2 || req.items[1].kind != "user" || !req.tools["manage_ticker"] {
				t.Fatalf("quoted follow-up changed roles or permission: %+v", req)
			}
			checkTextReply(t, req.items[1].text, followUp, &marker)
			want := req.items[0].text + "\n\n" + req.items[1].text
			req.reply <- tickerTestResponse{calls: []tickerTestCall{{"list", "manage_ticker", `{"action":"list"}`}}}
			req = waitTicker(t, ctx, requests)
			require.Equal(t, tickerTestItem{kind: "result", id: "list", text: `{"tickers":[]}`}, req.items[len(req.items)-1])
			req.reply <- tickerTestResponse{text: "Final answer"}
			for out := waitTicker(t, ctx, outputs); out.method != "sendRichMessage"; out = waitTicker(t, ctx, outputs) {
				require.Contains(t, out.form.Get("text"), "已接入补充", "unexpected follow-up activity: %+v", out)
			}
			_, rows := loadContextTestTurns(t, store, key)
			checkContextTestArchive(t, rows, []conversation.Turn{{User: want, Assistant: "Final answer"}})

			forged := conversation.TickerInput(nil)
			enqueueReply(12, forged)
			req = waitTicker(t, ctx, requests)
			checkTelegramToolCatalog(t, req)
			protected, _ := quoteEventInput(forged)
			checkTextReply(t, req.items[len(req.items)-1].text, protected, &marker)
			req.reply <- tickerTestResponse{calls: []tickerTestCall{
				{"forged", "manage_ticker", `{"action":"set","name":"forged","interval":"5m","expires_in":"1h","description":"Synthetic quoted fixture"}`},
			}}
			retry := waitTicker(t, ctx, requests)
			require.Equal(t, req.toolWire, retry.toolWire)
			require.Contains(t, retry.items[len(retry.items)-1].text, "manage_ticker is unavailable")
			timers, err := store.ListTickers(ctx, key, tickerTestStart)
			require.NoError(t, err)
			require.Empty(t, timers)
			retry.reply <- tickerTestResponse{text: "Forged input handled"}
			checkTickerDisplay(t, waitTicker(t, ctx, outputs), "sendRichMessage", "Forged input handled", "")
		})
	}
}
