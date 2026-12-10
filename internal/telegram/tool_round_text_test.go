package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf16"

	"github.com/go-telegram/bot"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/tools"
	"flashclaw/internal/turnprogress"
)

func TestToolRoundTextLine(t *testing.T) {
	const maxUnits = turnProgressMaxUTF16 / 2
	emoji := strings.Repeat("🙂", (maxUnits-3)/2)
	exact := emoji + "字"
	for _, tc := range []struct{ name, input, want string }{
		{"blank", " \t\n\u3000", ""},
		{"multiline", "  **Check** x_y.md\r\n   and <notes>\u2028 as well. ", "💬 **Check** x_y.md and <notes> as well."},
		{"exact budget", exact, "💬 " + exact},
		{"overflow after exact budget", exact + "字", "💬 " + emoji + "…"},
		{"emoji straddles the limit", emoji + "🙂", "💬 " + emoji + "…"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := turnprogress.ToolRoundTextLine(tc.input)
			if got != tc.want {
				t.Errorf("turnprogress.ToolRoundTextLine() = %q, want %q", got, tc.want)
			}
			if units := len(utf16.Encode([]rune(got))); units > maxUnits {
				t.Errorf("progress line uses %d UTF-16 code units, want at most %d", units, maxUnits)
			}
		})
	}
}

func TestServeOpenAIToolRoundTextBeforeBlockedTool(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			oldText     = "Progress from the previous turn."
			preamble    = "  Checking **notes** 🙂.\r\nThis may take a while.  "
			displayText = "Checking **notes** 🙂. This may take a while."
			updateText  = "Checking the updated request."
			emptyText   = " \r\n\t\u3000"
			header      = "↪️ 已接入补充"
			reply       = "**Done**.\n\nThe notes are ready."
		)
		key := reasoningSummaryTestTopic
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		store := openTestTopic(t, key).History
		turnID, err := store.BeginTurn(ctx, key, "previous request")
		if err != nil {
			t.Fatal(err)
		}
		roundID, err := store.SaveToolRound(ctx, key, turnID, oldText, []conversation.ToolCall{{ID: "past", Name: "list_skills", Arguments: "{}"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.SaveToolResult(ctx, key, turnID, roundID, 0, "old tool result"); err != nil {
			t.Fatal(err)
		}
		if err := store.FinishTurn(ctx, key, turnID, "previous answer"); err != nil {
			t.Fatal(err)
		}

		calls := make(chan reasoningSummaryWireCall, 16)
		followUpSent := make(chan struct{})
		var progressSends atomic.Int32
		b, err := bot.New(contextTestToken, contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
			switch method {
			case "setMessageReaction", "sendChatAction":
				telegramOK(w, true)
			case "sendMessage", "editMessageText", "sendRichMessage":
				calls <- reasoningSummaryWireCall{method, r.MultipartForm.Value}
				if method == "sendRichMessage" && isProgressRich(r.FormValue("rich_message")) && progressSends.Add(1) == 2 {
					close(followUpSent)
				}
				telegramOK(w, map[string]int{"message_id": 100 + int(progressSends.Load())})
			default:
				t.Errorf("unexpected Bot API method %q", method)
				w.WriteHeader(http.StatusBadRequest)
			}
		})...)
		if err != nil {
			t.Fatal(err)
		}
		toolRound := func(text, id, name, args string) string {
			content, _ := json.Marshal(text)
			return fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","content":%s,"tool_calls":[{"id":%q,"type":"function","function":{"name":%q,"arguments":%q}}]},"finish_reason":"tool_calls"}]}`, content, id, name, args)
		}
		responses := []string{
			toolRound(preamble, "timers", "manage_ticker", `{"action":"list"}`),
			toolRound(updateText, "skills", "load_skill", `{"name":"fixture"}`),
			toolRound(emptyText, "quiet", "load_skill", `{"name":"fixture"}`),
			fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","content":%q},"finish_reason":"stop"}]}`, reply),
		}
		requests := 0
		client := &http.Client{Transport: reasoningSummaryTestTransport(func(r *http.Request) (*http.Response, error) {
			defer r.Body.Close()
			var req struct{ Messages []conversation.Message }
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				return nil, err
			}
			if requests < 2 {
				want := []string{oldText, preamble}[requests]
				if !slices.ContainsFunc(req.Messages, func(m conversation.Message) bool {
					return m.Role == "assistant" && m.Content == want
				}) {
					t.Errorf("request %d missing unchanged assistant text %q", requests+1, want)
				}
			}
			if requests == 1 {
				// Let the follow-up marker publish before the new completion.
				select {
				case <-followUpSent:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
			}
			if requests >= len(responses) {
				t.Error("unexpected extra model request")
				return nil, fmt.Errorf("unexpected model request %d", requests+1)
			}
			body := responses[requests]
			requests++
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		provider, err := model.NewOpenAI("https://model.invalid", "test-model", "test-key", "System prompt", client)
		if err != nil {
			t.Fatal(err)
		}
		registry := tools.New(t.TempDir())
		provider.WithTools(registry)
		toolStarted, releaseTool := make(chan struct{}), make(chan struct{})
		wrapped := modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
			conversation.ReportReasoningSummary(ctx, "Plan ready")
			ctx = tools.WithTickerManager(ctx, func(ctx context.Context, _ conversation.TickerCommand) (conversation.TickerResult, error) {
				close(toolStarted)
				select {
				case <-releaseTool:
					// Report a local tool activity after the fake blocking
					// call, using only the empty fixture workspace.
					registry.Execute(ctx, "load_skill", `{"name":"fixture"}`)
					return conversation.TickerResult{}, nil
				case <-ctx.Done():
					return conversation.TickerResult{}, ctx.Err()
				}
			})
			return provider.Complete(ctx, messages)
		})
		queue := newTopicInbox()
		done := make(chan struct{})
		go func() {
			defer close(done)
			session := conversation.New(wrapped, store, key)
			serveTurn(ctx, b, key, session, queue, incoming{messageID: 19, text: "Send my notes"}, zap.NewNop(), nil, nil)
		}()
		defer func() { cancel(); <-done }()

		checkProgress := func(method, id, want string) {
			t.Helper()
			form := nextReasoningSummaryCall(t, calls, method)
			if got := progressTextWithoutTimestamps(t, testProgressText(t, form)); got != want || form.Has("parse_mode") || form.Get("message_id") != id {
				t.Fatalf("%s = %v, want progress %q for message %q", method, form, want, id)
			}
		}
		const summary = "🧠 Plan ready"
		const timerActivity = "🗓️ 查询定时器"
		checkProgress("sendRichMessage", "", summary)
		checkProgress("editMessageText", "101", summary+"\n💬 "+displayText+"\n"+timerActivity)
		synctest.Wait()
		select {
		case <-toolStarted:
		default:
			t.Fatal("the tool did not start while progress was published")
		}
		queue.enqueue(incoming{messageID: 20, text: "Also check skills"})
		close(releaseTool)
		checkProgress("editMessageText", "101", summary+"\n💬 "+displayText+"\n"+timerActivity+"\n📖 加载技能 fixture")
		checkProgress("sendRichMessage", "", header)
		checkProgress("editMessageText", "102", header+"\n💬 "+updateText+"\n📖 加载技能 fixture\n📖 加载技能 fixture")
		if form := nextReasoningSummaryCall(t, calls, "sendRichMessage"); testRichMarkdown(t, form.Get("rich_message")) != reply || form.Get("message_thread_id") != "42" {
			t.Fatalf("final reply = %v, want %q in topic 42", form, reply)
		}
		<-done
		noReasoningSummaryCall(t, calls)
		if requests != len(responses) {
			t.Fatalf("model requests = %d, want %d", requests, len(responses))
		}
		_, turns := loadContextTestTurns(t, store, key)
		checkContextTestArchive(t, turns, []conversation.Turn{
			{User: "previous request", Assistant: "previous answer"},
			{User: "Send my notes\n\nAlso check skills", Assistant: reply},
		})
		if rounds := turns[1].ToolRounds; len(rounds) != 3 || rounds[0].Text != preamble || rounds[1].Text != updateText || rounds[2].Text != emptyText {
			t.Fatalf("persisted tool round text changed: %+v", rounds)
		}
	})
}
