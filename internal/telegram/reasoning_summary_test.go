package telegram

import (
	"context"
	"encoding/json"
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

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"github.com/go-telegram/bot"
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
		if !ok || r.Method != http.MethodPost || (method != "sendMessage" && method != "editMessageText" && method != "sendRichMessage") {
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
	b, err := bot.New(testToken, bot.WithSkipGetMe(), bot.WithServerURL(testURL), bot.WithHTTPClient(time.Second, client))
	if err != nil {
		t.Fatal(err)
	}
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

func TestReasoningSummarySingleSendAndCoalescedEdits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, calls := newReasoningSummaryTestBot(t, nil)
		report, _, finish := startTurnProgress(t.Context(), b, reasoningSummaryTestTopic, 19)
		defer finish()
		report("\r\n \t\n　")
		noReasoningSummaryCall(t, calls)

		const first = "先看 输入 🙂…"
		const second = "🙂甲乙丙丁戊己庚辛壬癸一二三四五六七八九…"
		report(" \n \t\r\n　先看 *输入* 🙂  \r\n  忽略第二行 ")
		sent := nextReasoningSummaryCall(t, calls, "sendMessage")
		if sent.Get("message_thread_id") != "42" || sent.Has("message_id") {
			t.Errorf("send routing = %v", sent)
		}
		var params map[string]int
		if err := json.Unmarshal([]byte(sent.Get("reply_parameters")), &params); err != nil || params["message_id"] != 19 {
			t.Errorf("reply_parameters = %q, want message_id 19", sent.Get("reply_parameters"))
		}
		checkText := func(form url.Values, want string) {
			t.Helper()
			if form.Get("text") != want || form.Has("parse_mode") {
				t.Errorf("expected verbatim quote text %q, got %v", want, form)
			}
			var entities []struct {
				Type   string `json:"type"`
				Offset int    `json:"offset"`
				Length int    `json:"length"`
			}
			if err := json.Unmarshal([]byte(form.Get("entities")), &entities); err != nil || len(entities) != 1 ||
				entities[0].Type != "blockquote" || entities[0].Offset != 0 || entities[0].Length != len(utf16.Encode([]rune(want))) {
				t.Errorf("entities = %q, want one blockquote covering %q in UTF-16", form.Get("entities"), want)
			}
			if form.Get("chat_id") != strconv.FormatInt(reasoningSummaryTestTopic.ChatID, 10) {
				t.Errorf("wrong chat_id in %v", form)
			}
		}
		checkText(sent, "🧠 "+first)

		report("🙂甲乙丙丁戊己庚辛壬癸一二三四五六七八九十")
		report(" 检查边界 \n\n \t")
		time.Sleep(reasoningSummaryEditInterval - time.Millisecond)
		noReasoningSummaryCall(t, calls)
		edit := nextReasoningSummaryCall(t, calls, "editMessageText")
		checkEdit := func(form url.Values, want string) {
			t.Helper()
			checkText(form, want)
			if form.Get("message_id") != "815" || form.Has("reply_parameters") || form.Has("message_thread_id") {
				t.Errorf("edit routing = %v", form)
			}
		}
		want := "🧠 " + first + "\n🧠 " + second + "\n🧠 检查边界"
		checkEdit(edit, want)

		report("末行\u2028不显示")
		began := time.Now()
		finish()
		if time.Since(began) != 0 {
			t.Error("finish waited for the edit coalescing window")
		}
		checkEdit(nextReasoningSummaryCall(t, calls, "editMessageText"), want+"\n🧠 末行…")
		report("after finish")
		noReasoningSummaryCall(t, calls)
	})
}

func TestReasoningSummaryEmptyAndLineCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, calls := newReasoningSummaryTestBot(t, nil)
		general := conversation.Key{ChatID: reasoningSummaryTestTopic.ChatID}
		report, _, finish := startTurnProgress(t.Context(), b, general, 19)
		report("\n\r\n \t　")
		finish()
		noReasoningSummaryCall(t, calls)

		report, _, finish = startTurnProgress(t.Context(), b, general, 19)
		defer finish()
		report("1")
		if sent := nextReasoningSummaryCall(t, calls, "sendMessage"); sent.Has("message_thread_id") {
			t.Errorf("General should omit message_thread_id: %v", sent)
		}
		for i := 2; i <= 1000; i++ {
			report(strconv.Itoa(i))
		}
		finish()
		got := strings.Split(nextReasoningSummaryCall(t, calls, "editMessageText").Get("text"), "\n")
		if len(got) != reasoningSummaryMaxLines {
			t.Fatalf("got %d lines, want %d", len(got), reasoningSummaryMaxLines)
		}
		for i, line := range got {
			if line != "🧠 "+strconv.Itoa(i+1) {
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
					if method == "sendMessage" {
						return http.StatusOK, reasoningSummaryTestOK, nil
					}
					return status, fmt.Sprintf("{\"ok\":false,\"error_code\":%d,\"parameters\":{\"retry_after\":1}}", status), nil
				})
				report, _, finish := startTurnProgress(t.Context(), b, reasoningSummaryTestTopic, 19)
				defer finish()
				report("first")
				nextReasoningSummaryCall(t, calls, "sendMessage")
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
			if method == "sendMessage" {
				return http.StatusOK, reasoningSummaryTestOK, nil
			}
			<-ctx.Done()
			cancelled <- ctx.Err()
			return 0, "", ctx.Err()
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		report, _, finish := startTurnProgress(ctx, b, reasoningSummaryTestTopic, 19)
		report("first")
		nextReasoningSummaryCall(t, calls, "sendMessage")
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
			if method == "sendMessage" {
				time.Sleep(reasoningSummaryRequestTimeout - 25*time.Millisecond)
				return http.StatusOK, reasoningSummaryTestOK, nil
			}
			<-ctx.Done()
			cancelled <- ctx.Err()
			return 0, "", ctx.Err()
		})
		report, _, finish := startTurnProgress(t.Context(), b, reasoningSummaryTestTopic, 19)
		report("first")
		nextReasoningSummaryCall(t, calls, "sendMessage")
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
		report, _, finish := startTurnProgress(t.Context(), b, reasoningSummaryTestTopic, 19)
		report("**Calculating replay lag**")
		if text := nextReasoningSummaryCall(t, calls, "sendMessage").Get("text"); text != "🧠 Calculating replay l…" {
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
		summary, activity, finish := startTurnProgress(t.Context(), b, reasoningSummaryTestTopic, 19)
		summary("first")
		nextReasoningSummaryCall(t, calls, "sendMessage")
		for range reasoningSummaryMaxLines + 4 {
			summary("**Summary**")
		}
		for range turnProgressMaxLines - reasoningSummaryMaxLines {
			activity("list_skills", "")
		}
		result := finish()
		edit := nextReasoningSummaryCall(t, calls, "editMessageText")
		lines := strings.Split(edit.Get("text"), "\n")
		if result.segments != reasoningSummaryMaxLines+5 || result.activities != turnProgressMaxLines-reasoningSummaryMaxLines || len(lines) != turnProgressMaxLines || lines[len(lines)-1] != "📚 查询技能列表" {
			t.Fatalf("unexpected capped progress: %+v, %v", result, lines)
		}
		noReasoningSummaryCall(t, calls)
	})
}
