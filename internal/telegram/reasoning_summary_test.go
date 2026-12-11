package telegram

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf16"

	"github.com/go-telegram/bot"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/turnprogress"
)

const reasoningSummaryTestOK = "{\"ok\":true,\"result\":{\"message_id\":815}}"

var reasoningSummaryTestTopic = conversation.Key{ChatID: -1001234567890, ThreadID: 42}

type reasoningSummaryTestTransport func(*http.Request) (*http.Response, error)

func (f reasoningSummaryTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type reasoningSummaryWireCall struct {
	method string
	form   url.Values
}

func newReasoningSummaryTestBot(t *testing.T, respond func(context.Context, string) (int, string, error)) (*bot.Bot, <-chan reasoningSummaryWireCall) {
	t.Helper()
	const testURL, testToken = "https://bot-api.invalid", "100:summary-wire-test"
	calls := make(chan reasoningSummaryWireCall, 32)
	client := &http.Client{Transport: reasoningSummaryTestTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		method, ok := strings.CutPrefix(r.URL.String(), testURL+"/bot"+testToken+"/")
		if !ok || r.Method != http.MethodPost || (method != "sendRichMessage" && method != "editMessageText") {
			t.Errorf("unexpected Bot API request: %s %s", r.Method, r.URL)
			return nil, errors.New("unexpected Bot API request")
		}
		if err := r.ParseMultipartForm(1 << 16); err != nil {
			t.Errorf("parse %s form: %v", method, err)
			return nil, err
		}
		defer r.MultipartForm.RemoveAll()
		select {
		case calls <- reasoningSummaryWireCall{method, r.MultipartForm.Value}:
		default:
			t.Error("too many Bot API calls")
			return nil, errors.New("too many Bot API calls")
		}
		status, body := http.StatusOK, reasoningSummaryTestOK
		var err error
		if respond != nil {
			status, body, err = respond(r.Context(), method)
		}
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	b, err := bot.New(testToken, bot.WithSkipGetMe(), bot.WithServerURL(testURL), bot.WithHTTPClient(time.Second, mediaAPIClient{client}))
	require.NoError(t, err)
	return b, calls
}

func nextReasoningSummaryCall(t *testing.T, calls <-chan reasoningSummaryWireCall, method string) url.Values {
	t.Helper()
	select {
	case call := <-calls:
		if call.method != method {
			t.Fatalf("method = %q, want %q", call.method, method)
		}
		return call.form
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", method)
		return nil
	}
}

func noReasoningSummaryCall(t *testing.T, calls <-chan reasoningSummaryWireCall) {
	t.Helper()
	synctest.Wait()
	select {
	case call := <-calls:
		t.Fatalf("unexpected %s with form %v", call.method, call.form)
	default:
	}
}

func progressTextWithoutTimestamps(t *testing.T, text string) string {
	t.Helper()
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		stamp, body, ok := strings.Cut(line, " ")
		if parsed, err := time.Parse("15:04:05", stamp); !ok || err != nil || parsed.Format("15:04:05") != stamp {
			t.Errorf("missing or invalid progress timestamp in %q", line)
		}
		lines[i] = body
	}
	return strings.Join(lines, "\n")
}

func TestReasoningSummarySingleSendAndCoalescedEdits(t *testing.T) {
	serverLocal := time.Local
	time.Local = time.FixedZone("test server", -7*60*60)
	defer func() { time.Local = serverLocal }()

	synctest.Test(t, func(t *testing.T) {
		b, calls := newReasoningSummaryTestBot(t, nil)
		progress := startTurnProgress(t.Context(), b, reasoningSummaryTestTopic)
		report, finish := progress.reportSummary, progress.finish
		defer finish()
		report("\r\n \t\n　")
		noReasoningSummaryCall(t, calls)

		const first = "🧠     先看 **输入** `source.go` 🙂  "
		const second = "🧠 🙂甲乙丙丁戊己庚辛壬癸一二三四五六七八九十"
		report("    先看 **输入** `source.go` 🙂  \r\n    保留第二行\n")
		sent := nextReasoningSummaryCall(t, calls, "sendRichMessage")
		require.Equal(t, "42", sent.Get("message_thread_id"))
		require.False(t, sent.Has("message_id"))
		checkText := func(form url.Values, want string) {
			t.Helper()
			require.Equal(t, want, testProgressMarkdown(t, form))
			require.Equal(t, strconv.FormatInt(reasoningSummaryTestTopic.ChatID, 10), form.Get("chat_id"))
			require.False(t, form.Has("reply_parameters"))
		}
		checkText(sent, "> `08:00:00` "+first+"  \n>     保留第二行  \n> ")

		// Start the edit window just before midnight in Beijing.
		time.Sleep(16*time.Hour - reasoningSummaryEditInterval/2)
		report("🙂甲乙丙丁戊己庚辛壬癸一二三四五六七八九十")
		time.Sleep(reasoningSummaryEditInterval / 2)
		report("检查边界")
		time.Sleep(reasoningSummaryEditInterval/2 - time.Millisecond)
		noReasoningSummaryCall(t, calls)
		edit := nextReasoningSummaryCall(t, calls, "editMessageText")
		checkEdit := func(form url.Values, want string) {
			t.Helper()
			checkText(form, want)
			if form.Get("message_id") != "815" || form.Has("reply_parameters") || form.Has("message_thread_id") {
				t.Errorf("edit routing = %v", form)
			}
		}
		want := "> `08:00:00` " + first + "  \n>     保留第二行  \n>   \n> `23:59:59` " + second + "  \n> `00:00:00` 🧠 检查边界"
		checkEdit(edit, want)

		report("末行\u2028继续显示")
		began := time.Now()
		finish()
		if time.Since(began) != 0 {
			t.Error("finish waited for the edit coalescing window")
		}
		checkEdit(nextReasoningSummaryCall(t, calls, "editMessageText"), want+"  \n> `00:00:00` 🧠 末行  \n> 继续显示")
		report("after finish")
		noReasoningSummaryCall(t, calls)
	})
}

func TestProgressSegmentTimestampsHeaderBeforePriorSegmentFinishes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, calls := newReasoningSummaryTestBot(t, nil)
		previous := make(chan struct{})
		finish := startProgressSegment(t.Context(), b, reasoningSummaryTestTopic, previous, "↪️ 已接入补充", true).finish
		noReasoningSummaryCall(t, calls)
		time.Sleep(time.Minute)
		close(previous)
		defer finish()
		if text := testProgressText(t, nextReasoningSummaryCall(t, calls, "sendRichMessage")); text != "08:00:00 ↪️ 已接入补充" {
			t.Errorf("follow-up progress header = %q", text)
		}
	})
}

func TestTelegramBufferedProgressKeepsBeijingSeconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, calls := newReasoningSummaryTestBot(t, nil)
		previous := make(chan struct{})
		progress := startProgressSegment(t.Context(), b, reasoningSummaryTestTopic, previous, "", false)

		time.Sleep(13*time.Hour + 43*time.Minute + 7*time.Second)
		progress.reportSummary("first step")
		time.Sleep(5 * time.Second)
		progress.reportSummary("second step")
		time.Sleep(8 * time.Second)
		noReasoningSummaryCall(t, calls)

		close(previous)
		progress.finish()
		text := testProgressText(t, nextReasoningSummaryCall(t, calls, "sendRichMessage"))
		if len(calls) != 0 {
			text = testProgressText(t, nextReasoningSummaryCall(t, calls, "editMessageText"))
		}
		require.Equal(t, "21:43:07 🧠 first step\n21:43:12 🧠 second step", text)
		noReasoningSummaryCall(t, calls)
	})
}

func TestReasoningSummaryEmptyAndLineCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, calls := newReasoningSummaryTestBot(t, nil)
		general := conversation.Key{ChatID: reasoningSummaryTestTopic.ChatID}
		progress := startTurnProgress(t.Context(), b, general)
		report, finish := progress.reportSummary, progress.finish
		report("\n\r\n \t　")
		finish()
		noReasoningSummaryCall(t, calls)

		progress = startTurnProgress(t.Context(), b, general)
		report, finish = progress.reportSummary, progress.finish
		defer finish()
		report("1")
		if sent := nextReasoningSummaryCall(t, calls, "sendRichMessage"); sent.Has("message_thread_id") {
			t.Errorf("General should omit message_thread_id: %v", sent)
		}
		for i := 2; i <= 1000; i++ {
			report(strconv.Itoa(i))
		}
		finish()
		got := strings.Split(testProgressText(t, nextReasoningSummaryCall(t, calls, "editMessageText")), "\n")
		if len(got) != reasoningSummaryMaxLines {
			t.Fatalf("got %d lines, want %d", len(got), reasoningSummaryMaxLines)
		}
		for i, line := range got {
			if line != "08:00:00 🧠 "+strconv.Itoa(i+1) {
				t.Errorf("line %d = %q", i+1, line)
			}
		}
		noReasoningSummaryCall(t, calls)
	})
}

func TestReasoningSummaryStopsAfterAPIFailure(t *testing.T) {
	for _, status := range []int{0, http.StatusForbidden, http.StatusTooManyRequests} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b, calls := newReasoningSummaryTestBot(t, func(_ context.Context, method string) (int, string, error) {
					if status == 0 {
						return 0, "", io.ErrUnexpectedEOF // Telegram may have already accepted the send.
					}
					if method == "sendRichMessage" {
						return http.StatusOK, reasoningSummaryTestOK, nil
					}
					return status, fmt.Sprintf("{\"ok\":false,\"error_code\":%d,\"parameters\":{\"retry_after\":60}}", status), nil
				})
				progress := startTurnProgress(t.Context(), b, reasoningSummaryTestTopic)
				report, finish := progress.reportSummary, progress.finish
				defer finish()
				report("first")
				nextReasoningSummaryCall(t, calls, "sendRichMessage")
				if status != 0 {
					report("second")
					nextReasoningSummaryCall(t, calls, "editMessageText")
				}
				report("third")
				time.Sleep(2 * reasoningSummaryEditInterval)
				finish()
				noReasoningSummaryCall(t, calls)
			})
		})
	}
}

func TestReasoningSummaryServiceCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cancelled := make(chan error, 1)
		b, calls := newReasoningSummaryTestBot(t, func(ctx context.Context, method string) (int, string, error) {
			if method == "sendRichMessage" {
				return http.StatusOK, reasoningSummaryTestOK, nil
			}
			<-ctx.Done()
			cancelled <- ctx.Err()
			return 0, "", ctx.Err()
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		progress := startTurnProgress(ctx, b, reasoningSummaryTestTopic)
		report, finish := progress.reportSummary, progress.finish
		report("first")
		nextReasoningSummaryCall(t, calls, "sendRichMessage")
		report("second")
		nextReasoningSummaryCall(t, calls, "editMessageText")
		cancel()
		finish()
		if err := <-cancelled; err != context.Canceled {
			t.Errorf("edit context error = %v, want context canceled", err)
		}
		report("after cancellation")
		noReasoningSummaryCall(t, calls)
	})
}

func TestReasoningSummaryFinishHasOneShortBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cancelled := make(chan error, 1)
		b, calls := newReasoningSummaryTestBot(t, func(ctx context.Context, method string) (int, string, error) {
			if method == "sendRichMessage" {
				time.Sleep(reasoningSummaryRequestTimeout - 25*time.Millisecond)
				return http.StatusOK, reasoningSummaryTestOK, nil
			}
			<-ctx.Done()
			cancelled <- ctx.Err()
			return 0, "", ctx.Err()
		})
		progress := startTurnProgress(t.Context(), b, reasoningSummaryTestTopic)
		report, finish := progress.reportSummary, progress.finish
		report("first")
		nextReasoningSummaryCall(t, calls, "sendRichMessage")
		report("second")
		began := time.Now()
		finish()
		if elapsed := time.Since(began); elapsed != reasoningSummaryFinishTimeout {
			t.Errorf("finish duration = %s, want %s", elapsed, reasoningSummaryFinishTimeout)
		}
		nextReasoningSummaryCall(t, calls, "editMessageText")
		if err := <-cancelled; err != context.Canceled {
			t.Errorf("edit context error = %v, want context canceled", err)
		}
		noReasoningSummaryCall(t, calls)
	})
}

func TestReasoningSummaryAcceptsSlowTelegramConfirmation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, calls := newReasoningSummaryTestBot(t, func(context.Context, string) (int, string, error) {
			time.Sleep(850 * time.Millisecond)
			return http.StatusOK, reasoningSummaryTestOK, nil
		})
		progress := startTurnProgress(t.Context(), b, reasoningSummaryTestTopic)
		report, finish := progress.reportSummary, progress.finish
		report("**Calculating replay lag**")
		if text := testProgressText(t, nextReasoningSummaryCall(t, calls, "sendRichMessage")); text != "08:00:00 🧠 **Calculating replay lag**" {
			t.Errorf("unexpected progress text %q", text)
		}
		if result := finish(); result.send.outcome != "sent" || result.send.elapsed != 850*time.Millisecond || result.finish != "completed" {
			t.Errorf("unexpected delivery result %+v", result)
		}
		noReasoningSummaryCall(t, calls)
	})
}

func TestTurnProgressRetainsToolSlotsAfterSummaryCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, calls := newReasoningSummaryTestBot(t, nil)
		progress := startTurnProgress(t.Context(), b, reasoningSummaryTestTopic)
		summary, activity, finish := progress.reportSummary, progress.reportActivity, progress.finish
		summary("first")
		nextReasoningSummaryCall(t, calls, "sendRichMessage")
		for range reasoningSummaryMaxLines + 4 {
			summary("**Summary**")
		}
		const toolEvents = 14
		for range toolEvents {
			activity("load_skill", "fixture")
		}
		result := finish()
		edit := nextReasoningSummaryCall(t, calls, "editMessageText")
		lines := strings.Split(testProgressText(t, edit), "\n")
		if result.segments != reasoningSummaryMaxLines+5 || result.activities != toolEvents || len(lines) != reasoningSummaryMaxLines+toolEvents || lines[len(lines)-1] != "08:00:00 📖 加载技能 fixture" {
			t.Fatalf("unexpected capped progress: %+v, %v", result, lines)
		}
		noReasoningSummaryCall(t, calls)
	})
}

func TestTurnProgressCanEditSameMessageMoreThanEightTimes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, calls := newReasoningSummaryTestBot(t, nil)
		progress := startTurnProgress(t.Context(), b, reasoningSummaryTestTopic)
		activity, finish := progress.reportActivity, progress.finish
		defer finish()
		activity("exec_shell", "step 0")
		sent := nextReasoningSummaryCall(t, calls, "sendRichMessage")
		want := testProgressText(t, sent)
		for i := 1; i <= 10; i++ {
			detail := fmt.Sprintf("step %d", i)
			activity("exec_shell", detail)
			want += "\n" + time.Now().In(turnprogress.BeijingLocation).Format("15:04:05") + " 🛠️ " + detail
			edit := nextReasoningSummaryCall(t, calls, "editMessageText")
			if edit.Get("message_id") != "815" || testProgressText(t, edit) != want {
				t.Fatalf("edit %d changed target or dropped text: %v", i, edit)
			}
		}
		finish()
		noReasoningSummaryCall(t, calls)
	})
}

func TestTurnProgressTrimsOldestLinesWithoutSendingAnotherMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, calls := newReasoningSummaryTestBot(t, nil)
		progress := startTurnProgress(t.Context(), b, reasoningSummaryTestTopic)
		activity, finish := progress.reportActivity, progress.finish
		defer finish()
		// 26 lines of 156 UTF-16 units plus 25 newlines = 4081.
		detail := strings.Repeat("🙂", 71) + "x"
		line := "08:01:00 🛠️ " + detail
		activity("exec_shell", detail)
		nextReasoningSummaryCall(t, calls, "sendRichMessage")
		time.Sleep(time.Minute)
		for range 25 {
			activity("exec_shell", detail)
		}
		boundaryDetail := "x"
		boundaryLine := "08:01:00 🛠️ " + boundaryDetail
		activity("exec_shell", boundaryDetail) // Exactly 4096 including separator.
		full := nextReasoningSummaryCall(t, calls, "editMessageText")
		want := "08:00:00 🛠️ " + detail + "\n" + strings.Repeat(line+"\n", 25) + boundaryLine
		if got := testProgressText(t, full); got != want || len(utf16.Encode([]rune(got))) != 4096 || full.Get("message_id") != "815" {
			t.Fatalf("first message should fit exactly: target=%q units=%d", full.Get("message_id"), len(utf16.Encode([]rune(got))))
		}
		noReasoningSummaryCall(t, calls)
		time.Sleep(time.Minute)
		activity("exec_shell", "next step")
		finish()
		edit := nextReasoningSummaryCall(t, calls, "editMessageText")
		want = strings.Repeat(line+"\n", 25) + boundaryLine + "\n08:02:01 🛠️ next step"
		if edit.Get("message_id") != "815" || testProgressText(t, edit) != want || edit.Has("reply_parameters") {
			t.Fatalf("overflow should trim the oldest line and edit in place: %v", edit)
		}

		noReasoningSummaryCall(t, calls)
	})
}

func TestSilentCompletionSurvivesFullProgressQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, calls := newReasoningSummaryTestBot(t, nil)
		previous := make(chan struct{})
		progress := startProgressSegment(t.Context(), b, reasoningSummaryTestTopic, previous, "", true)
		for i := range turnProgressQueueLines {
			progress.reportToolRoundText(fmt.Sprintf("step %d", i))
		}
		stamp := time.Now().In(turnprogress.BeijingLocation).Format("15:04:05")
		progress.reportSilentCompletion("**Done**\r\n<ready>")
		noReasoningSummaryCall(t, calls)

		// Publish in a different minute to check that the line keeps its report time.
		time.Sleep(time.Minute)
		close(previous)
		progress.finish()
		want := fmt.Sprintf("💬 step %d\n%s 💤 **Done** <ready>", turnProgressQueueLines-1, stamp)
		var completions int
		for len(calls) > 0 {
			text := testProgressText(t, (<-calls).form)
			completions += strings.Count(text, "💤")
			if strings.Contains(text, "💤") && !strings.HasSuffix(text, want) {
				t.Errorf("completion is outside the final position or has incorrect text")
			}
		}
		if completions != 1 {
			t.Fatalf("published %d completion lines, want 1", completions)
		}
	})
}

func TestLastTickerNoticeStaysWithItsTriggerInBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, calls := newReasoningSummaryTestBot(t, nil)
		key := reasoningSummaryTestTopic
		ctx := withTopicTickers(t.Context(), nil, key, time.Now)
		tickers := tickersIn(ctx)
		progress := startTurnProgress(ctx, b, key)
		defer progress.finish()
		progress.reportActivity("manage_ticker", "list")
		nextReasoningSummaryCall(t, calls, "sendRichMessage")

		first := &tickerNotice{event: conversation.TickerEvent{Name: "first", Last: true}}
		second := &tickerNotice{event: conversation.TickerEvent{Name: "second", Last: true}}
		tickers.start(first)
		tickers.start(second)
		progress.finish()
		edited := nextReasoningSummaryCall(t, calls, "editMessageText")
		require.Equal(t, "🗓️ 查询定时器\n⏱️ 定时器 first 触发\n⏹️ 终止定时器 first\n⏱️ 定时器 second 触发\n⏹️ 终止定时器 second",
			progressTextWithoutTimestamps(t, testProgressText(t, edited)))

		// A later visible reply makes the old progress unavailable for reuse.
		// The resumed event keeps its existing processing line.
		tickers.display.noteMessage(816)
		first.event.Announced = true
		resumed := startTurnProgress(ctx, b, key)
		defer resumed.finish()
		tickers.start(first)
		resumed.finish()
		sent := nextReasoningSummaryCall(t, calls, "sendRichMessage")
		require.Equal(t, "⏱️ 定时器 first 正在处理", progressTextWithoutTimestamps(t, testProgressText(t, sent)))
		noReasoningSummaryCall(t, calls)
	})
}

func TestReasoningSummaryCountsAttemptsSeparatelyFromSubmissions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		b, calls := newReasoningSummaryTestBot(t, func(context.Context, string) (int, string, error) {
			attempts++
			if attempts == 1 {
				return http.StatusTooManyRequests, `{"ok":false,"error_code":429}`, nil
			}
			return http.StatusOK, reasoningSummaryTestOK, nil
		})
		o := newTelegramOutbox(t.Context(), zap.NewNop())
		defer o.close()
		progress := startTurnProgress(context.WithValue(t.Context(), outboxKey{}, o), b, reasoningSummaryTestTopic)
		progress.reportSummary("fixture")
		first := nextReasoningSummaryCall(t, calls, "sendRichMessage")
		result := progress.finish()
		second := nextReasoningSummaryCall(t, calls, "sendRichMessage")
		require.Equal(t, first, second)
		require.Equal(t, 1, result.send.submissions)
		require.Equal(t, 2, result.send.attempts)
		require.Equal(t, "sent", result.send.outcome)
		noReasoningSummaryCall(t, calls)
	})
}

func TestShellProgressShortNames(t *testing.T) {
	for _, tc := range []struct{ description, short, completion string }{
		{"定位已有开发记录并", "定位已有开发记录并", "定位已有开发记录并"},
		{"abcdefghij0123456789", "abcdefghij0123456789", "abcdefghij…"},
		{"abcdefghij中间内容0123456789", "abcdefghij…0123456789", "abcdefghij…"},
		{"甲乙丙丁戊己庚辛壬癸中一二三四五六七八九十", "甲乙丙丁戊己庚辛壬癸…一二三四五六七八九十", "甲乙丙丁戊己庚辛壬癸…"},
	} {
		t.Run(tc.description, func(t *testing.T) {
			require.Equal(t, "🛠️ "+tc.description, turnprogress.ToolActivityLine("exec_shell", tc.description))
			short := conversation.ShellJobProgressName(tc.description)
			require.Equal(t, "🚀 启动任务：「"+tc.short+"」", turnprogress.ToolActivityLine("shell_handoff", short))
			require.Equal(t, "🔎 查询任务：「"+tc.short+"」", turnprogress.ToolActivityLine("query_shell", short))
			reportShellCompletion(func(line progressLine) {
				require.Equal(t, "🏁 任务结束：「"+tc.completion+"」", line.text)
			}, conversation.ShellCompletion{ID: "synthetic-job-id", State: conversation.ShellExited, Name: tc.description})
		})
	}
}

func TestReasoningSummaryDrainPublishesOverflowAsSeparateMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, calls := newReasoningSummaryTestBot(t, nil)
		// Block the worker on a prior segment so both split entries are buffered
		// and only reach publishing through the finishing drain path.
		previous := make(chan struct{})
		progress := startProgressSegment(t.Context(), b, reasoningSummaryTestTopic, previous, "", false)

		summary := "HEAD标记" + strings.Repeat("甲", 5000) + "TAIL标记"
		require.Len(t, turnprogress.SummaryEntries(summary), 2)
		progress.reportSummary(summary)
		noReasoningSummaryCall(t, calls)

		close(previous)
		progress.finish()

		// The drain must honor the segment boundary: two distinct messages, each
		// retaining its own marker instead of one trimmed message.
		first := testProgressText(t, nextReasoningSummaryCall(t, calls, "sendRichMessage"))
		second := testProgressText(t, nextReasoningSummaryCall(t, calls, "sendRichMessage"))
		require.Contains(t, first, "HEAD标记")
		require.NotContains(t, first, "TAIL标记")
		require.Contains(t, second, "TAIL标记")
		require.NotContains(t, second, "HEAD标记")
		noReasoningSummaryCall(t, calls)
	})
}

func TestReasoningSummaryEditDrainPublishesOverflowAsSeparateMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, calls := newReasoningSummaryTestBot(t, nil)
		progress := startTurnProgress(t.Context(), b, reasoningSummaryTestTopic)
		defer progress.finish()

		// Establish the first physical message so later overflow must open another.
		progress.reportSummary("opening step")
		firstID := nextReasoningSummaryCall(t, calls, "sendRichMessage").Get("message_id")
		require.Empty(t, firstID)

		// Queue an over-long summary, then let the edit timer's drain flush it.
		summary := "HEAD标记" + strings.Repeat("甲", 5000) + "TAIL标记"
		require.Len(t, turnprogress.SummaryEntries(summary), 2)
		progress.reportSummary(summary)
		time.Sleep(reasoningSummaryEditInterval + 100*time.Millisecond)

		// The first entry is full and cannot evict the opening summary.
		head := nextReasoningSummaryCall(t, calls, "sendRichMessage")
		require.Contains(t, testProgressText(t, head), "HEAD标记")

		// The overflow entry is a distinct new message and keeps its tail marker.
		second := nextReasoningSummaryCall(t, calls, "sendRichMessage")
		require.Contains(t, testProgressText(t, second), "TAIL标记")
		require.NotContains(t, testProgressText(t, second), "HEAD标记")
		noReasoningSummaryCall(t, calls)
	})
}

func TestReasoningSummaryOverflowOpensNewMessageAfterTickerProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, calls := newReasoningSummaryTestBot(t, nil)
		key := reasoningSummaryTestTopic
		ctx := withTopicTickers(t.Context(), nil, key, time.Now)
		tickers := tickersIn(ctx)
		progress := startTurnProgress(ctx, b, key)
		defer progress.finish()

		// A ticker event makes this turn track the latest visible progress
		// message, so later publishes resume it instead of sending a new one.
		progress.reportSummary("opening step")
		tickers.start(&tickerNotice{event: conversation.TickerEvent{Name: "fixture", Last: true}})
		// Establish the tracked message: a send followed by a ticker edit.
		nextReasoningSummaryCall(t, calls, "sendRichMessage")
		edited := nextReasoningSummaryCall(t, calls, "editMessageText")
		require.NotEmpty(t, edited.Get("message_id"))

		// The overflow segment must not be merged back into that message: the
		// explicit segment change forces a new message even while tracking.
		summary := "HEAD标记" + strings.Repeat("甲", 5000) + "TAIL标记"
		require.Len(t, turnprogress.SummaryEntries(summary), 2)
		// Expanding the second segment publishes the first one immediately.
		progress.reportSummary(summary)

		// The full head cannot evict the opening summary. Both segments are
		// new messages even when the worker tracks the latest ticker display.
		second := nextReasoningSummaryCall(t, calls, "sendRichMessage")
		require.Contains(t, testProgressText(t, second), "HEAD标记")
		require.NotContains(t, testProgressText(t, second), "TAIL标记")
		overflow := nextReasoningSummaryCall(t, calls, "sendRichMessage")
		require.Contains(t, testProgressText(t, overflow), "TAIL标记")
		require.NotContains(t, testProgressText(t, overflow), "HEAD标记")
		noReasoningSummaryCall(t, calls)
	})
}

func TestReasoningSummaryQueuePressureDropsWholeSummaryOrNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, calls := newReasoningSummaryTestBot(t, nil)
		// Block the worker so the queue only drains after everything is queued.
		previous := make(chan struct{})
		progress := startProgressSegment(t.Context(), b, reasoningSummaryTestTopic, previous, "", false)

		// Leave exactly one queue slot free: a summary split into two segments
		// queued piece by piece would keep only its head and look complete.
		for i := range turnProgressQueueLines - 1 {
			progress.reportToolRoundText(fmt.Sprintf("step %d", i))
		}
		summary := "HEAD标记" + strings.Repeat("甲", 5000) + "TAIL标记"
		require.Len(t, turnprogress.SummaryEntries(summary), 2)
		progress.reportSummary(summary)

		close(previous)
		progress.finish()

		// Every delivered line is retained in order. The summary is either fully
		// delivered with both markers or dropped as a whole; it never shows up
		// as a head-only fragment.
		var delivered []string
		for len(calls) > 0 {
			delivered = append(delivered, progressTextWithoutTimestamps(t, testProgressText(t, (<-calls).form)))
		}
		joined := strings.Join(delivered, "\n")
		head, tail := strings.Contains(joined, "HEAD标记"), strings.Contains(joined, "TAIL标记")
		require.Equal(t, head, tail, "summary must be delivered whole or not at all")
	})
}

func TestFullProgressSummaryStaysVisibleWhenMoreProgressArrives(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		alreadyPublished, silent bool
	}{
		{name: "batched tool and next summary"},
		{name: "batched silent completion", silent: true},
		{name: "published tool and next summary", alreadyPublished: true},
		{name: "published silent completion", alreadyPublished: true, silent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				id := 810
				b, calls := newReasoningSummaryTestBot(t, func(_ context.Context, method string) (int, string, error) {
					if method == "sendRichMessage" {
						id++
					}
					return http.StatusOK, fmt.Sprintf(`{"ok":true,"result":{"message_id":%d}}`, id), nil
				})
				prior := make(chan struct{})
				progress := startProgressSegment(t.Context(), b, reasoningSummaryTestTopic, prior, "", false)
				first, last := "HEAD_MARKER", "TAIL_MARKER"
				budget := turnprogress.MaxUTF16 - turnprogress.TimestampWidth - turnprogress.UTF16Units("🧠 ")
				progress.reportSummary(first + strings.Repeat("a", budget-len(first)-len(last)) + last)
				if tc.alreadyPublished {
					close(prior)
					synctest.Wait()
					require.Len(t, calls, 1)
				}
				if tc.silent {
					progress.reportSilentCompletion("done")
				} else {
					progress.reportActivity("read_file", "fixture.go")
					progress.reportSummary("next summary")
				}
				if !tc.alreadyPublished {
					close(prior)
				}
				progress.finish()

				// Model the final chat state: edits replace the acknowledged ID.
				nextID := 811
				var order []int
				visible := make(map[int]string)
				for len(calls) != 0 {
					call := <-calls
					target := nextID
					if call.method == "sendRichMessage" {
						order = append(order, target)
						nextID++
					} else {
						var err error
						target, err = strconv.Atoi(call.form.Get("message_id"))
						require.NoError(t, err)
						require.Contains(t, visible, target)
					}
					visible[target] = testProgressMarkdown(t, call.form)
				}
				require.Len(t, order, 2)
				require.Contains(t, visible[order[0]], first)
				require.True(t, strings.HasSuffix(visible[order[0]], last))
				if tc.silent {
					require.Contains(t, visible[order[1]], "💤 done")
				} else {
					later := visible[order[1]]
					require.Contains(t, later, "🔍 查看 fixture.go")
					require.Greater(t, strings.Index(later, "🧠 next summary"), strings.Index(later, "🔍 查看"))
				}
			})
		})
	}
}

func TestProgressSummaryHardSplitKeepsBoundarySpacesOnWire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, calls := newReasoningSummaryTestBot(t, nil)
		progress := startTurnProgress(t.Context(), b, reasoningSummaryTestTopic)
		capacity := turnprogress.MaxUTF16 - turnprogress.TimestampWidth - turnprogress.UTF16Units("🧠 ")
		progress.reportSummary(strings.Repeat("a", capacity-2) + "    continued")
		progress.finish()
		first := testProgressMarkdown(t, nextReasoningSummaryCall(t, calls, "sendRichMessage"))
		second := testProgressMarkdown(t, nextReasoningSummaryCall(t, calls, "sendRichMessage"))
		require.True(t, strings.HasSuffix(first, "aa  "))
		require.True(t, strings.HasSuffix(second, "🧠   continued"))
		noReasoningSummaryCall(t, calls)
	})
}
