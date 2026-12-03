package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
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
	"git.wolfogre.com/clawogre/flashclaw/internal/redact"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite"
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
	diagnostic, _ := fields["error"].(string)
	timestamp, _ := fields["occurred_at"].(string)
	if _, err := time.Parse(time.RFC3339, timestamp); diagnostic == "" || err != nil {
		t.Fatalf("missing diagnostic or time in %v", fields)
	}
	return "⚠️ FlashClaw 未完成本轮\n" + detail + "\n\n原始错误：\n" + diagnostic +
		"\n\n发生时间：" + timestamp + "\n排障编号：" + turnID + " · " + reason + "\nFlashClaw："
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
			if failure["error"] != "conversation history unavailable: list timers: private storage diagnostic" {
				t.Errorf("missing outer storage error: %v", failure)
			}
		})
	}
}

func TestCodexLoginErrorNotice(t *testing.T) {
	const turnID = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	const reason = "codex_login_required"
	const privateDetail = "sk-fixture-oauth-diagnostic"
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

func TestSystemErrorDeliveryDiagnostics(t *testing.T) {
	const owner, group = int64(42), int64(-10042)
	const version = "v1.32.0-fixture"
	const configured = "opaque-fixture-key.with-punctuation"
	const raw = "upstream 🧪 send failed " + configured + " Authorization: Bearer syntheticBearer"
	const clean = "upstream 🧪 send failed [REDACTED] Authorization: [REDACTED]"
	for _, tc := range []struct {
		name                string
		chat                int64
		thread              int
		oversized, rejected bool
	}{
		{name: "private", chat: owner},
		{name: "group topic", chat: group, thread: 33},
		{name: "rejected with details", chat: group, thread: 44, rejected: true},
		{name: "oversized and rejected", chat: group, thread: 51, oversized: true, rejected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zap.InfoLevel)
			const turnID = "SYNTHETIC-TURN"
			message := update(1, 1, tc.thread, tc.chat, owner, "synthetic turn").Message
			if tc.chat == owner {
				message.Chat.Type = models.ChatTypePrivate
			}
			key, _, authorized := route(message, tc.chat, owner, 100, "", nil)
			if !authorized || key != (conversation.Key{ChatID: tc.chat, ThreadID: tc.thread}) {
				t.Fatalf("unexpected route: %+v, authorized=%v", key, authorized)
			}
			diagnostic := clean
			source := raw
			if tc.oversized {
				source += strings.Repeat("🧪", 2100)
				diagnostic += strings.Repeat("🧪", 2100)
			}
			failure := fmt.Errorf("%s: %w", source, context.DeadlineExceeded)
			diagnostic += ": " + context.DeadlineExceeded.Error()
			calls := 0
			b, err := bot.New(contextTestToken, contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
				calls++
				thread := ""
				if tc.thread != 0 {
					thread = strconv.Itoa(tc.thread)
				}
				if method != "sendMessage" || r.FormValue("chat_id") != strconv.FormatInt(tc.chat, 10) || r.FormValue("message_thread_id") != thread {
					t.Errorf("unexpected routing for %s: %v", method, r.MultipartForm.Value)
				}
				entries := logs.FilterMessage("turn failed").All()
				if len(entries) != 1 {
					t.Fatalf("want one failure logged before send, got %d", len(entries))
				}
				fields := entries[0].ContextMap()
				if fields["error"] != diagnostic || fields["turn_id"] != turnID || fields["reason"] != "deadline_exceeded" {
					t.Errorf("wrong failure log fields: %v", fields)
				}
				timestamp, _ := fields["occurred_at"].(string)
				if _, err := time.Parse(time.RFC3339, timestamp); err != nil {
					t.Errorf("timestamp has no RFC3339 timezone: %q", timestamp)
				}
				want := "⚠️ FlashClaw 未完成本轮\n处理超时。"
				if !tc.oversized {
					want += "\n\n原始错误：\n" + diagnostic
				}
				want += "\n\n发生时间：" + timestamp + "\n排障编号：" + turnID + " · deadline_exceeded\nFlashClaw：" + version
				text := r.FormValue("text")
				if text != want || r.MultipartForm.Value["parse_mode"] != nil {
					t.Errorf("unexpected system error notice: %q", text)
				}
				var entities []models.MessageEntity
				if err := json.Unmarshal([]byte(r.FormValue("entities")), &entities); err != nil || len(entities) != 1 ||
					entities[0].Type != models.MessageEntityTypePre || entities[0].Offset != 0 ||
					entities[0].Length != len(utf16.Encode([]rune(text))) {
					t.Errorf("want one complete native pre entity, got %v (%v)", entities, err)
				}
				if tc.rejected {
					http.Error(w, "synthetic rejection", http.StatusForbidden)
					return
				}
				telegramOK(w, models.Message{ID: 50})
			})...)
			if err != nil {
				t.Fatal(err)
			}
			ctx := WithBuildVersion(redact.WithSecrets(t.Context(), configured), version)
			logger := zap.New(core).With(zap.String("turn_id", turnID))
			if delivered := deliverTurn(ctx, b, key, "answer", finalReply{}, failure, turnID, logger); calls != 1 || delivered == tc.rejected {
				t.Fatalf("delivery=%v requests=%d", delivered, calls)
			}
		})
	}
}

func TestSQLiteTurnFailureIncludesCause(t *testing.T) {
	store, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "db", "history.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	key := conversation.Key{ChatID: 40}
	session := conversation.New(nil, store, key)
	_, err = session.Reply(t.Context(), "synthetic turn")
	if !errors.Is(err, conversation.ErrHistory) || !strings.Contains(err.Error(), "sql: database is closed") {
		t.Fatalf("SQLite cause missing from session error: %v", err)
	}
	core, logs := observer.New(zap.InfoLevel)
	diagnostic, _ := logTurnError(t.Context(), zap.New(core), "turn failed", err, "history_unavailable", time.Now())
	if diagnostic != err.Error() || logs.All()[0].ContextMap()["error"] != diagnostic {
		t.Fatal("outer storage error was not retained")
	}
}

func TestShellCompletionFailureLogsWithoutNotification(t *testing.T) {
	const keyValue = "opaque-shell-fixture"
	core, logs := observer.New(zap.InfoLevel)
	b, err := bot.New(contextTestToken, contextTestOptions(t, func(_ http.ResponseWriter, _ *http.Request, method string) {
		t.Errorf("unexpected shell completion notification via %s", method)
	})...)
	if err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "db", "history.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	key := conversation.Key{ChatID: 40}
	session := conversation.New(modelFunc(func(context.Context, []conversation.Message) (string, error) {
		return "", errors.New("shell model failed: " + keyValue)
	}), store, key)
	notice := &shellCompletionNotice{scope: conversation.ShellJobScope{Key: key}, event: conversation.ShellCompletion{ID: "synthetic-job"}}
	serveShellCompletion(redact.WithSecrets(t.Context(), keyValue), b, session, nil, notice, zap.New(core))
	entries := logs.FilterMessage("Shell completion turn failed").All()
	if len(entries) != 1 {
		t.Fatalf("want one shell failure log, got %d", len(entries))
	}
	fields := entries[0].ContextMap()
	turnID, _ := fields["turn_id"].(string)
	if fields["error"] != "shell model failed: [REDACTED]" || fields["reason"] != "model_error" || !turnIDPattern.MatchString(turnID) {
		t.Fatalf("wrong shell failure fields: %v", fields)
	}
}
