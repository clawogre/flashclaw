package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/model"
	"git.wolfogre.com/clawogre/flashclaw/internal/model/codex"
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

func TestCodexLoginErrorNotice(t *testing.T) {
	const turnID = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	const reason = "codex_login_required"
	const privateDetail = "private OAuth diagnostic"
	core, logs := observer.New(zap.InfoLevel)
	calls := 0
	opts := contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
		calls++
		if method != "sendMessage" {
			t.Errorf("method = %q, want sendMessage", method)
		}
		text := r.FormValue("text")
		for _, want := range []string{
			"与服务相同的系统用户和工作目录",
			"在 flashclaw 的启动命令末尾加上 login，保留原有的 --workspace 和 --data-dir 参数。",
			"未设置这两个参数时，可从服务的工作目录运行 flashclaw login。",
			"docs/rpm.md 的「Codex 重新登录」",
			"排障编号：" + turnID + " · " + reason,
		} {
			if !strings.Contains(text, want) {
				t.Errorf("notice = %q, missing %q", text, want)
			}
		}
		if strings.Contains(text, privateDetail) {
			t.Error("notice exposed the OAuth diagnostic")
		}
		var entities []models.MessageEntity
		if err := json.Unmarshal([]byte(r.FormValue("entities")), &entities); err != nil ||
			len(entities) != 1 || entities[0].Type != models.MessageEntityTypePre ||
			entities[0].Offset != 0 || entities[0].Length != len(utf16.Encode([]rune(text))) {
			t.Errorf("want one code block covering the full notice; got %v (decode error: %v)", entities, err)
		}
		telegramOK(w, models.Message{ID: 50})
	})
	b, err := bot.New(contextTestToken, opts...)
	if err != nil {
		t.Fatal(err)
	}
	logger := zap.New(core).With(zap.String("turn_id", turnID))
	failure := fmt.Errorf("%s: %w", privateDetail, codex.ErrLoginRequired)
	if !deliverTurn(t.Context(), b, conversation.Key{ChatID: 40}, "answer", finalReply{}, failure, turnID, logger) || calls != 1 {
		t.Fatalf("want one confirmed error notice, got %d requests", calls)
	}
	if logs.FilterMessage("turn failed").FilterField(zap.String("reason", reason)).Len() != 1 {
		t.Error("login failure should retain the original log reason")
	}
}

func TestImageInputRefusalPointsToConfiguredEndpoint(t *testing.T) {
	for _, tc := range []struct {
		summary bool
		reason  string
		detail  string
	}{
		{false, "model_image_input_unsupported", "支持图片输入的主模型"},
		{true, "summary_image_input_unsupported", "支持图片输入的摘要模型"},
	} {
		cause := &model.ImageInputUnsupportedError{Summary: tc.summary}
		var err error = &visualPhotoModelError{cause: cause}
		if tc.summary {
			err = errors.Join(conversation.ErrCompaction, cause)
		}
		reason, detail := turnErrorDetails(err)
		if reason != tc.reason || !strings.Contains(detail, tc.detail) {
			t.Fatalf("wrong image refusal notice: %s %s", reason, detail)
		}
	}
}
