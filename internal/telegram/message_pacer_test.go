package telegram

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

func TestGroupPacerReservesFinalReplySlots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chat := withMessagePacer(t.Context(), true)
		begin := time.Now()
		for range groupProgressQuota {
			if err := paceTelegramMessage(chat, true); err != nil {
				t.Fatal(err)
			}
		}
		if elapsed := time.Since(begin); elapsed != (groupProgressQuota-1)*chatMessageSpacing {
			t.Fatalf("progress paced over %s", elapsed)
		}
		// Two independent workers inherit the same state from the chat.
		topic1, cancel := context.WithTimeout(chat, 5*time.Second)
		defer cancel()
		if err := paceTelegramMessage(topic1, true); !errors.Is(err, errTelegramPaced) {
			t.Fatalf("optional progress used reserved space: %v", err)
		}
		topic2, cancel2 := context.WithTimeout(chat, 10*time.Second)
		defer cancel2()
		for range groupMessageQuota - groupProgressQuota {
			if err := paceTelegramMessage(topic2, false); err != nil {
				t.Fatalf("final reply could not use reserve: %v", err)
			}
		}
		if err := paceTelegramMessage(topic2, false); !errors.Is(err, errTelegramPaced) {
			t.Fatalf("chat exceeded group quota: %v", err)
		}
		if err := paceTelegramMessage(chat, false); err != nil || time.Since(begin) != time.Minute {
			t.Fatalf("oldest slot did not expire after a minute: %v, elapsed %s", err, time.Since(begin))
		}
	})
}

func TestProgressThrottleDelaysFinalReplyInAnotherTopic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := withMessagePacer(t.Context(), true)
		b, calls := newReasoningSummaryTestBot(t, func(_ context.Context, method string) (int, string, error) {
			if method == "sendMessage" {
				return http.StatusTooManyRequests, "{\"ok\":false,\"error_code\":429,\"parameters\":{\"retry_after\":5}}", nil
			}
			return http.StatusOK, reasoningSummaryTestOK, nil
		})
		progress := startTurnProgress(ctx, b, reasoningSummaryTestTopic)
		activity, finish := progress.reportActivity, progress.finish
		activity("read_file", "…/workspace/.gitignore")
		first := nextReasoningSummaryCall(t, calls, "sendMessage")
		if text := first.Get("text"); text != "08:00 🔍 查看 …/workspace/.gitignore" {
			t.Fatalf("unexpected progress line: %q", text)
		}
		if got := finish(); got.send.attempts != 1 || got.send.outcome != "rate_limited" {
			t.Fatalf("unexpected progress outcome after 429: %+v", got)
		}
		if telegramStatusAllowed(ctx) {
			t.Fatal("reaction and typing should pause during cooldown")
		}
		noReasoningSummaryCall(t, calls)
		otherTopic := reasoningSummaryTestTopic
		otherTopic.ThreadID++
		finalCtx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		begin := time.Now()
		if _, err := sendFinalReply(finalCtx, b, otherTopic, "final", nil); err != nil {
			t.Fatal(err)
		}
		if time.Since(begin) != 5*time.Second || !telegramStatusAllowed(ctx) {
			t.Fatalf("shared Retry-After interval not honored: %s", time.Since(begin))
		}
		reply := nextReasoningSummaryCall(t, calls, "sendRichMessage")
		if got := testRichMarkdown(t, reply.Get("rich_message")); got != "final" {
			t.Fatalf("final reply = %q, want %q", got, "final")
		}
		noReasoningSummaryCall(t, calls)
	})
}
