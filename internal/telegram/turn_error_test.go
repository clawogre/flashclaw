package telegram

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

var turnIDPattern = regexp.MustCompile(`^[A-Z2-7]{26,}$`)

func loggedTurnErrorNotice(t *testing.T, logs *observer.ObservedLogs, detail, reason string) string {
	t.Helper()
	entries := logs.FilterMessage("turn failed").FilterField(zap.String("reason", reason)).All()
	if len(entries) != 1 {
		t.Fatalf("found %d turn failures with reason %q, want one", len(entries), reason)
	}
	fields := entries[0].ContextMap()
	turnID, _ := fields["turn_id"].(string)
	if !turnIDPattern.MatchString(turnID) {
		t.Fatalf("turn_id = %q, want an opaque turn reference", turnID)
	}
	return "⚠️ FlashClaw 未完成本轮\n" + detail + "\n排障编号：" + turnID + " · " + reason
}

type failingTickerListStore struct{ conversation.TickerStore }

func (failingTickerListStore) ListTickers(context.Context, conversation.Key, time.Time) ([]conversation.Ticker, error) {
	return nil, errors.New("private storage diagnostic")
}

func TestTickerHistoryErrorReference(t *testing.T) {
	for _, tc := range []struct {
		name, deliveryLog string
		failSend          bool
		missingID         bool
	}{
		{name: "sent", deliveryLog: "Telegram reply acknowledged"},
		{name: "missing message ID", deliveryLog: "Telegram reply unconfirmed", missingID: true},
		{name: "send failed", deliveryLog: "Telegram reply failed", failSend: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zap.InfoLevel)
			var notices []string
			opts := contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
				if method != "sendMessage" {
					t.Errorf("unexpected method %q", method)
				}
				if logs.FilterMessage("turn failed").Len() != 1 {
					t.Error("expected original failure to be logged before sending")
				}
				notices = append(notices, r.FormValue("text"))
				if tc.failSend {
					http.Error(w, "fixture send failure", http.StatusForbidden)
					return
				}
				if tc.missingID {
					telegramOK(w, models.Message{})
					return
				}
				telegramOK(w, models.Message{ID: 50})
			})
			b, err := bot.New(contextTestToken, opts...)
			if err != nil {
				t.Fatal(err)
			}
			key := conversation.Key{ChatID: 40, ThreadID: 42}
			tickers := &topicTickers{store: failingTickerListStore{}, key: key, now: time.Now}
			serveTickerCommand(t.Context(), b, key, "list", tickers, zap.New(core))
			want := loggedTurnErrorNotice(t, logs, "暂时无法读写对话记录。", "history_unavailable")
			if len(notices) != 1 || notices[0] != want {
				t.Fatalf("notices = %q, want exactly %q", notices, want)
			}
			failure := logs.FilterMessage("turn failed").All()[0].ContextMap()
			delivery := logs.FilterMessage(tc.deliveryLog).All()
			if len(delivery) != 1 || delivery[0].ContextMap()["turn_id"] != failure["turn_id"] {
				t.Errorf("delivery logs = %v, want one with matching turn ID", delivery)
			}
			if tc.missingID && logs.FilterMessage("Telegram reply acknowledged").Len() != 0 {
				t.Error("missing ID should not acknowledge the error notice")
			}
			if strings.Contains(notices[0], "private storage diagnostic") {
				t.Error("notice exposed the storage diagnostic")
			}
		})
	}
}
