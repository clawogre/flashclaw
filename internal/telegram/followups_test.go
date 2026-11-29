package telegram

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"github.com/go-telegram/bot"
	"go.uber.org/zap"
)

func TestServeFollowUpsRotateProgressAndSaveOneReply(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	type display struct {
		method, text, topic string
		replyTo             int
	}
	displays := make(chan display, 8)
	afterCheckpoint := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		var result any = true
		switch method {
		case "setMessageReaction", "sendChatAction":
		case "sendMessage", "editMessageText", "sendRichMessage":
			if err := r.ParseMultipartForm(1 << 16); err != nil {
				t.Errorf("Invalid display request: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			defer r.MultipartForm.RemoveAll()
			d := display{method: method, text: r.FormValue("text"), topic: r.FormValue("message_thread_id")}
			if method == "sendMessage" {
				var params struct {
					MessageID int `json:"message_id"`
				}
				if err := json.Unmarshal([]byte(r.FormValue("reply_parameters")), &params); err != nil {
					t.Errorf("progress reply parameters: %v", err)
				}
				d.replyTo = params.MessageID
			}
			if method == "sendRichMessage" {
				d.text = testRichMarkdown(t, r.FormValue("rich_message"))
				if r.FormValue("reply_parameters") != "" {
					t.Error("formal reply unexpectedly quoted the user")
				}
			}
			displays <- d
			if d.replyTo == 19 {
				// Hold up the old progress response until the model has accepted the
				// supplement. The display transport must not gate model work.
				select {
				case <-afterCheckpoint:
				case <-r.Context().Done():
					t.Error("follow-up processing waited for the old progress request")
					return
				}
			}
			result = map[string]int{"message_id": 100 + d.replyTo}
		default:
			t.Errorf("unexpected API method %q", method)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result})
	}))
	defer srv.Close()
	b, err := bot.New("100:followups", bot.WithSkipGetMe(), bot.WithServerURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	provider := modelFunc(func(ctx context.Context, req []conversation.Message) (string, error) {
		if len(req) != 1 || req[0].Content != "original" {
			t.Errorf("unexpected turn: %v", req)
			return "unexpected", nil
		}
		conversation.ReportReasoningSummary(ctx, "before")
		select {
		case <-release:
		case <-ctx.Done():
			t.Errorf("generation was interrupted: %v", ctx.Err())
			return "", ctx.Err()
		}
		if more := conversation.TakeFollowUps(ctx); !slices.Equal(more, []string{"update one", "update two"}) {
			t.Errorf("follow-ups: %v", more)
		}
		conversation.ReportReasoningSummary(ctx, "after")
		close(afterCheckpoint)
		return "single final", nil
	})
	history := summaryTurnHistory{make(chan conversation.Turn, 2)}
	queue := make(chan incoming, topicQueue)
	queue <- incoming{messageID: 19, text: "original"}
	done := make(chan struct{})
	go func() {
		defer close(done)
		serve(ctx, b, conversation.Key{ChatID: -1001234567890, ThreadID: 42}, queue, provider, history, zap.NewNop())
	}()
	defer func() { cancel(); <-done }()
	next := func() display {
		t.Helper()
		select {
		case d := <-displays:
			return d
		case <-ctx.Done():
			t.Fatal("timed out waiting for Telegram display")
			return display{}
		}
	}
	if got, want := next(), (display{"sendMessage", "🧠 before", "42", 19}); got != want {
		t.Fatalf("first progress: %+v, want %+v", got, want)
	}
	queue <- incoming{messageID: 20, text: "update one"}
	queue <- incoming{messageID: 21, text: "update two"}
	close(release)
	got := next()
	if got.method != "sendMessage" || got.topic != "42" || got.replyTo != 21 || !strings.HasPrefix(got.text, "↪️ 已接入补充") {
		t.Fatalf("separate progress anchored to newest update: %+v", got)
	}
	if !strings.HasSuffix(got.text, "🧠 after") {
		if got := next(); got.method != "editMessageText" || got.text != "↪️ 已接入补充\n🧠 after" {
			t.Fatalf("continued progress: %+v", got)
		}
	}
	if got, want := next(), (display{"sendRichMessage", "single final", "42", 0}); got != want {
		t.Fatalf("final: %+v, want %+v", got, want)
	}
	select {
	case got := <-history.saved:
		if want := (conversation.Turn{User: "original\n\nupdate one\n\nupdate two", Assistant: "single final"}); got != want {
			t.Fatalf("saved: %+v, want %+v", got, want)
		}
	case <-ctx.Done():
		t.Fatal("turn not saved")
	}
	cancel()
	<-done
	if len(queue) != 0 || len(displays) != 0 || len(history.saved) != 0 {
		t.Fatal("follow-ups left a separate turn or extra reply")
	}
}

func TestDrainFollowUpsLeavesOverflowForNextTurn(t *testing.T) {
	queue := make(chan incoming, 3)
	queue <- incoming{messageID: 19, text: "one"}
	queue <- incoming{messageID: 20, text: "two"}
	queue <- incoming{messageID: 21, text: "later"}
	if got, latest := drainFollowUps(queue, 2); !slices.Equal(got, []string{"one", "two"}) || latest != 20 {
		t.Fatalf("batch=%v latest=%d", got, latest)
	}
	if got, latest := drainFollowUps(queue, 0); len(got) != 0 || latest != 0 {
		t.Fatalf("cap exhausted: batch=%v latest=%d", got, latest)
	}
	if got := <-queue; got != (incoming{messageID: 21, text: "later"}) {
		t.Fatalf("next turn message: %+v", got)
	}
}
