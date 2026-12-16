package telegram

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/model/codex"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/turnprogress"
)

const turnErrorHeading = "⚠️ FlashClaw 未完成本轮"

var turnIDPattern = regexp.MustCompile(`^trn_[A-Za-z0-9_-]{16}$`)

func loggedTurnErrorNotice(t *testing.T, logs *observer.ObservedLogs, detail, reason string) string {
	t.Helper()
	entries := logs.FilterMessage("turn failed").FilterField(zap.String("reason", reason)).All()
	require.Len(t, entries, 1, "turn failures with reason %q", reason)
	fields := entries[0].ContextMap()
	turnID, _ := fields["turn_id"].(string)
	require.Regexp(t, turnIDPattern, turnID, "opaque turn reference")
	diagnostic, _ := fields["error"].(string)
	timestamp, _ := fields["occurred_at"].(string)
	require.NotEmpty(t, diagnostic, "failure diagnostic")
	_, err := time.Parse(time.RFC3339, timestamp)
	require.NoError(t, err, "failure time")
	return "⚠️ FlashClaw 未完成本轮\n" + detail + "\n\n本地诊断：\n" + diagnostic +
		"\n\n发生时间：" + timestamp + "\n排障编号：" + turnID + " · " + reason + "\nFlashClaw："
}

type failingTickerListStore struct{ topicTickerStore }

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
				assert.Equal(t, "sendMessage", method, "unexpected method %q", method)
				assert.Equal(t, 1, logs.FilterMessage("turn failed").Len(), "expected original failure to be logged before sending")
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
			require.NoError(t, err)
			key := conversation.Key{ChatID: 40, ThreadID: 42}
			tickers := &topicTickers{store: failingTickerListStore{}, key: key, now: time.Now}
			serveTickerCommand(t.Context(), b, key, tickers, zap.New(core))
			want := loggedTurnErrorNotice(t, logs, "暂时无法读写对话记录。", "history_unavailable")
			require.Equal(t, []string{want}, notices, "Telegram error notices")
			failure := logs.FilterMessage("turn failed").All()[0].ContextMap()
			delivery := logs.FilterMessage(tc.deliveryLog).All()
			if assert.Len(t, delivery, 1, "delivery logs") {
				assert.Equal(t, failure["turn_id"], delivery[0].ContextMap()["turn_id"], "delivery log turn ID")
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
		assert.Equal(t, "sendMessage", method, "method = %q, want sendMessage", method)
		text := r.FormValue("text")
		for _, want := range []string{
			"与服务相同的系统用户和工作目录",
			"在 flashclaw 的启动命令末尾加上 login，保留原有的 --workspace 和 --data-dir 参数。",
			"未设置这两个参数时，可从服务的工作目录运行 flashclaw login。",
			"docs/rpm.md 的「Codex 重新登录」",
			"排障编号：" + turnID + " · " + reason,
		} {
			assert.Contains(t, text, want, "notice = %q, missing %q", text, want)
		}
		assert.Contains(t, text, privateDetail, "notice retained the wrapped application error")
		assertFullNoticePre(t, r.FormValue("entities"), text)
		telegramOK(w, models.Message{ID: 50})
	})
	b, err := bot.New(contextTestToken, opts...)
	require.NoError(t, err)
	logger := zap.New(core).With(zap.String("turn_id", turnID))
	failure := fmt.Errorf("%s: %w", privateDetail, codex.ErrLoginRequired)
	require.True(t, deliverTurn(t.Context(), b, conversation.Key{ChatID: 40}, "answer", finalReply{}, failure, turnID, logger), "error notice confirmed")
	require.Equal(t, 1, calls, "error notice requests")
	assert.Equal(t, 1, logs.FilterMessage("turn failed").FilterField(zap.String("reason", reason)).Len(), "login failure should retain the original log reason")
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
	for _, tc := range []struct {
		name                string
		chat                int64
		thread              int
		oversized, rejected bool
	}{
		{name: "private", chat: owner},
		{name: "group topic", chat: group, thread: 33},
		{name: "rejected with details", chat: group, thread: 44, rejected: true},
		{name: "oversized", chat: group, thread: 50, oversized: true},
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
			source := raw
			if tc.oversized {
				source += strings.Repeat("🧪", 2100)
			}
			failure := model.WithProviderDiagnostic(context.DeadlineExceeded, source, nil, len(source))
			diagnostic := failure.Error()
			calls := 0
			b, err := bot.New(contextTestToken, contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
				calls++
				thread := ""
				if tc.thread != 0 {
					thread = strconv.Itoa(tc.thread)
				}
				assert.Equal(t, strconv.FormatInt(tc.chat, 10), r.FormValue("chat_id"))
				assert.Equal(t, thread, r.FormValue("message_thread_id"))
				if method == "sendDocument" {
					assert.True(t, tc.oversized)
					assert.Equal(t, 1, calls, "upload must precede attachment status")
					assert.Equal(t, attachmentTestFile{"flashclaw-error.txt", source}, testMultipartFile(t, r, "document"))
					receipt := models.Message{ID: 49, Chat: models.Chat{ID: tc.chat}, IsTopicMessage: true, MessageThreadID: tc.thread}
					if !tc.rejected {
						receipt.Document = &models.Document{FileID: "diagnostic-fixture"}
					}
					telegramOK(w, receipt)
					return
				}
				assert.Equal(t, "sendMessage", method)
				entries := logs.FilterMessage("turn failed").All()
				if !assert.Len(t, entries, 1, "failure logged before sending") {
					http.Error(w, "fixture expected one failure log", http.StatusInternalServerError)
					return
				}
				fields := entries[0].ContextMap()
				assert.Equal(t, diagnostic, fields["error"], "failure log diagnostic")
				assert.Equal(t, turnID, fields["turn_id"], "failure log turn ID")
				assert.Equal(t, "deadline_exceeded", fields["reason"], "failure log reason")
				timestamp, _ := fields["occurred_at"].(string)
				if _, err := time.Parse(time.RFC3339, timestamp); err != nil {
					t.Errorf("timestamp has no RFC3339 timezone: %q", timestamp)
				}
				want := "⚠️ FlashClaw 未完成本轮\n处理超时。"
				if !tc.oversized {
					want += "\n\n原始错误：\n" + source
				}
				want += "\n\n发生时间：" + timestamp + "\n排障编号：" + turnID + " · deadline_exceeded\nFlashClaw：" + version
				if tc.oversized {
					if tc.rejected {
						want += "\n\n未能确认原始错误附件已送达。请先检查当前聊天是否收到 flashclaw-error.txt。"
					} else {
						want += "\n\n原始错误见附件：flashclaw-error.txt"
					}
				}
				text := r.FormValue("text")
				assert.Equal(t, want, text, "system error notice")
				assert.Nil(t, r.MultipartForm.Value["parse_mode"], "system error must not use parse_mode")
				assertFullNoticePre(t, r.FormValue("entities"), text)
				if tc.rejected && !tc.oversized {
					http.Error(w, "synthetic rejection", http.StatusForbidden)
					return
				}
				telegramOK(w, models.Message{ID: 50})
			})...)
			require.NoError(t, err)
			ctx := WithBuildVersion(t.Context(), version)
			logger := zap.New(core).With(zap.String("turn_id", turnID))
			delivered := deliverTurn(ctx, b, key, "answer", finalReply{}, failure, turnID, logger)
			wantCalls := 1
			if tc.oversized {
				wantCalls++
			}
			require.Equal(t, wantCalls, calls, "system error notice requests")
			require.Equal(t, !tc.rejected, delivered, "system error notice confirmed")
		})
	}
}

// assertFullNoticePre is safe to call from a mock HTTP handler.
func assertFullNoticePre(t *testing.T, raw, text string) {
	t.Helper()
	var entities []models.MessageEntity
	if !assert.NoError(t, json.Unmarshal([]byte(raw), &entities), "decode notice entities") ||
		!assert.Len(t, entities, 1, "notice entities") {
		return
	}
	assert.Equal(t, models.MessageEntityTypePre, entities[0].Type, "notice entity type")
	assert.Zero(t, entities[0].Offset, "notice entity offset")
	assert.Equal(t, len(utf16.Encode([]rune(text))), entities[0].Length, "entity must cover the full notice in UTF-16 units")
}

func TestSQLiteTurnFailureIncludesCause(t *testing.T) {
	key := conversation.Key{ChatID: 40}
	dir := t.TempDir()
	database, err := sqlite.Open(t.Context(), filepath.Join(dir, sqlite.Filename))
	require.NoError(t, err)
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	store := bindTestTopic(t, sqlite.NewChannels(database, sqlite.MediaRoots{Images: root, Attachments: root}), 42, key).History
	require.NoError(t, database.Close())
	session := conversation.New(nil, store, key)
	_, err = session.Reply(t.Context(), "synthetic turn")
	require.ErrorIs(t, err, conversation.ErrHistory)
	require.ErrorContains(t, err, "sql: database is closed")
	core, logs := observer.New(zap.InfoLevel)
	diagnostic, _ := logTurnError(zap.New(core), "turn failed", err, "history_unavailable", time.Now())
	require.Equal(t, err.Error(), diagnostic, "diagnostic retained the outer storage error")
	entries := logs.All()
	require.NotEmpty(t, entries, "storage failure logs")
	assert.Equal(t, diagnostic, entries[0].ContextMap()["error"], "logged storage error")
}

func TestShellCompletionFailureShowsExitProgress(t *testing.T) {
	const keyValue = "opaque-shell-fixture"
	core, logs := observer.New(zap.InfoLevel)
	const id = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	outputs := make(chan contextTestOutput, 4)
	b, err := bot.New(contextTestToken, contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
		contextTestReply(t, w, r, method, outputs)
	})...)
	require.NoError(t, err)
	key := conversation.Key{ChatID: 40}
	store := openTestTopic(t, key)
	session := conversation.New(modelFunc(func(context.Context, []conversation.Message) (string, error) {
		return "", errors.New("shell model failed: " + keyValue)
	}), store.History, key)
	notice := &shellCompletionNotice{scope: conversation.ShellJobScope{Key: key}, event: conversation.ShellCompletion{ID: id, State: conversation.ShellExited, ExitCode: 7}}
	var jobs sqlite.ChannelJobs
	jobs.Bind(store)
	created, err := jobs.CreateShellJob(t.Context(), notice.scope, id, "")
	require.NoError(t, err)
	require.True(t, created)
	exitCode := 7
	require.NoError(t, jobs.SaveShellJob(t.Context(), notice.scope, conversation.ShellJob{ID: id, State: conversation.ShellExited, ExitCode: &exitCode}))
	notice.turnID, _, err = store.History.ClaimShellExits(t.Context(), notice.scope, 0, 1)
	require.NoError(t, err)
	require.Positive(t, notice.turnID)
	serveShellCompletion(t.Context(), b, session, newTopicInbox(), notice, nil, zap.New(core), nil)
	require.Len(t, outputs, 1)
	out := <-outputs
	assert.Equal(t, "sendRichMessage", out.method)
	assert.Equal(t, "40", out.form.Get("chat_id"))
	assert.Equal(t, "🏁 任务结束：「未命名任务」", progressTextWithoutTimestamps(t, testProgressText(t, out.form)))
	entries := logs.FilterMessage("Shell completion turn failed").All()
	if len(entries) != 1 {
		t.Fatalf("want one shell failure log, got %d", len(entries))
	}
	fields := entries[0].ContextMap()
	turnID, _ := fields["turn_id"].(string)
	if fields["error"] != "shell model failed: "+keyValue || fields["reason"] != "model_error" || !turnIDPattern.MatchString(turnID) {
		t.Fatalf("wrong shell failure fields: %v", fields)
	}
}

func TestTurnErrorDetailsSharedPrecedence(t *testing.T) {
	t.Run("Telegram attachment failure precedes shared history failure", func(t *testing.T) {
		reason, _ := turnErrorDetails(errors.Join(conversation.ErrHistory, errReceiveMedia))
		assert.Equal(t, "telegram_attachment_unavailable", reason)
	})
	t.Run("shared history failure precedes Telegram login instructions", func(t *testing.T) {
		reason, _ := turnErrorDetails(errors.Join(codex.ErrLoginRequired, conversation.ErrHistory))
		assert.Equal(t, "history_unavailable", reason)
	})
}

func TestTelegramTimerFailurePreservesDeliveryContract(t *testing.T) {
	for _, failure := range []error{
		fmt.Errorf("synthetic provider diagnostic: %w", codex.ErrQuota),
		fmt.Errorf("synthetic canceled request: %w", context.Canceled),
		conversation.ErrShutdown,
	} {
		t.Run(failure.Error(), func(t *testing.T) {
			core, logs := observer.New(zap.InfoLevel)
			outputs := make(chan contextTestOutput, 4)
			b, err := bot.New(contextTestToken, contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
				contextTestReply(t, w, r, method, outputs)
			})...)
			require.NoError(t, err)
			key := tickerTestKey
			lane := openTestLane(t, key)
			store := lane.History
			ctx := withTopicTickers(WithBuildVersion(t.Context(), "fixture-version"), store, key, time.Now)
			session := conversation.New(testTimerModel{func(context.Context, []conversation.Message) (string, error) {
				return "", failure
			}}, store, key)
			item := incoming{ticker: lane.seedTimerTurn(t, "reminder", "synthetic reminder", tickerTestStart)}
			serveTurn(ctx, b, key, session, newTopicInbox(), item, zap.New(core), nil, nil)
			require.NotEmpty(t, outputs)
			first := <-outputs
			checkTickerProgress(t, first, "sendRichMessage", "⏱️ 定时器 reminder 触发", "")
			entries := logs.FilterMessage("turn failed").All()
			if errors.Is(failure, conversation.ErrShutdown) {
				assert.Empty(t, entries)
				assert.Empty(t, outputs)
				return
			}
			require.Len(t, entries, 1)
			fields := entries[0].ContextMap()
			turnID, _ := fields["turn_id"].(string)
			assert.Regexp(t, turnIDPattern, turnID)
			assert.Equal(t, failure.Error(), fields["error"])
			assert.Equal(t, "*conversation.tickerModelFailure", fields["error_type"])
			reason := "model_error"
			if errors.Is(failure, codex.ErrQuota) {
				reason = "codex_quota"
			}
			assert.Equal(t, reason, fields["reason"])
			require.Len(t, outputs, 1)
			out := <-outputs
			text := out.form.Get("text")
			assert.Equal(t, "sendMessage", out.method)
			assert.Contains(t, text, "本地诊断：\n"+failure.Error())
			assert.Contains(t, text, "排障编号："+turnID+" · "+reason)
			assert.Contains(t, text, "FlashClaw：fixture-version")
			assertFullNoticePre(t, out.form.Get("entities"), text)
			assert.Empty(t, outputs)
		})
	}
}

func TestTelegramProviderOriginalThroughOrdinaryAndTimerTurns(t *testing.T) {
	for _, timer := range []bool{false, true} {
		for _, tc := range []struct {
			name                       string
			long, interrupted, fortyMB bool
		}{
			{name: "inline"},
			{name: "complete beyond old provider limit", long: true},
			{name: "40 MB fits Telegram document limit", long: true, fortyMB: true},
			{name: "interrupted beyond old provider limit", long: true, interrupted: true},
		} {
			t.Run(fmt.Sprintf("timer=%t/%s", timer, tc.name), func(t *testing.T) {
				prefix := "  上游 🧪 <tag> & Authorization: Bearer fixture\r\ndata:image/png;base64,AA+/BB==\n"
				if tc.long {
					prefix += strings.Repeat("🧪", 290_000)
				}
				original := prefix + "  \t\n "
				var expected [sha256.Size]byte
				if tc.fortyMB {
					const first, last = "  上游错误 🧪\r\n", "\n第二行 \t "
					original = first + strings.Repeat("x", 40_000_000-len(first)-len(last)) + last
					expected = sha256.Sum256([]byte(original))
				}
				provider, err := model.NewOpenAI("https://model.invalid", "fixture", "fixture-only", "Fixture", &http.Client{Transport: reasoningSummaryTestTransport(func(r *http.Request) (*http.Response, error) {
					assert.Equal(t, "/chat/completions", r.URL.Path)
					length := int64(len(original))
					if tc.interrupted {
						length++
					}
					if tc.fortyMB && timer {
						length = -1 // the same fixture without Content-Length
					}
					return &http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(strings.NewReader(original)), ContentLength: length}, nil
				})})
				require.NoError(t, err)
				key := tickerTestKey
				if !timer {
					key.ThreadID = 0 // private-chat route
				}
				core, logs := observer.New(zap.InfoLevel)
				var delivery []string
				b, err := bot.New(contextTestToken, contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
					text := r.FormValue("text")
					isNotice := method == "sendMessage" && strings.HasPrefix(text, turnErrorHeading)
					receipt := models.Message{ID: 101, Chat: models.Chat{ID: key.ChatID}, IsTopicMessage: key.ThreadID != 0, MessageThreadID: key.ThreadID}
					if isNotice || method == "sendDocument" {
						delivery = append(delivery, method)
						assert.Equal(t, strconv.FormatInt(key.ChatID, 10), r.FormValue("chat_id"))
						thread := ""
						if key.ThreadID != 0 {
							thread = strconv.Itoa(key.ThreadID)
						}
						assert.Equal(t, thread, r.FormValue("message_thread_id"))
					}
					switch {
					case method == "sendDocument":
						if tc.fortyMB {
							file, header, err := r.FormFile("document")
							if !assert.NoError(t, err) {
								return
							}
							defer file.Close()
							assert.Equal(t, "flashclaw-error.txt", header.Filename)
							digest := sha256.New()
							n, err := io.Copy(digest, file)
							assert.NoError(t, err)
							assert.Equal(t, int64(40_000_000), n)
							assert.Equal(t, expected[:], digest.Sum(nil))
						} else {
							assert.Equal(t, attachmentTestFile{"flashclaw-error.txt", original}, testMultipartFile(t, r, "document"))
						}
						receipt.Document = &models.Document{FileID: "fixture-file"}
					case isNotice:
						assertFullNoticePre(t, r.FormValue("entities"), text)
						assert.NotContains(t, text, "model HTTP status 502")
						switch {
						case tc.interrupted:
							assert.Contains(t, text, "未能取得完整原始错误（读取中断）")
							assert.NotContains(t, text, "上游 🧪 <tag>")
						case tc.long:
							assert.Contains(t, text, "原始错误见附件：flashclaw-error.txt")
							assert.NotContains(t, text, "上游 🧪 <tag>")
							assert.NotContains(t, text, "上游错误 🧪")
						default:
							assert.Contains(t, text, "原始错误：\n"+original+"\n\n发生时间：")
						}
					}
					telegramOK(w, receipt)
				})...)
				require.NoError(t, err)
				lane := openTestLane(t, key)
				ctx := withTopicTickers(t.Context(), lane.History, key, time.Now)
				item := incoming{messageID: 1, directText: true, text: "Fixture request"}
				if timer {
					item = incoming{ticker: lane.seedTimerTurn(t, "reminder", "fixture timer", tickerTestStart)}
				}
				serveTurn(ctx, b, key, conversation.New(provider, lane.History, key), newTopicInbox(), item, zap.New(core), nil, nil)
				if tc.long && !tc.interrupted {
					require.Equal(t, []string{"sendDocument", "sendMessage"}, delivery)
				} else {
					require.Equal(t, []string{"sendMessage"}, delivery)
				}
				entries := logs.FilterMessage("turn failed").All()
				require.Len(t, entries, 1)
				diagnostic, _ := entries[0].ContextMap()["error"].(string)
				require.Contains(t, diagnostic, "model HTTP status 502")
				if tc.long {
					require.Contains(t, diagnostic, "provider diagnostic omitted (size limit)")
				} else {
					require.Contains(t, diagnostic, "[inline image omitted]")
				}
				require.NotContains(t, diagnostic, "data:image/png;base64,AA+/BB==")
			})
		}
	}
}

func TestTurnErrorLogsDiagnosticUploadAndNoticeSeparately(t *testing.T) {
	for _, fail := range []string{"sendDocument", "sendMessage"} {
		t.Run(fail, func(t *testing.T) {
			key := conversation.Key{ChatID: -1001234, ThreadID: 42}
			const original = "exact diagnostic fixture  \n\t"
			var calls []string
			b := attachmentTestBot(t, func(method string, r *http.Request) (*http.Response, error) {
				calls = append(calls, method)
				checkAttachmentTopic(t, method, r, key)
				w := httptest.NewRecorder()
				if method == "sendDocument" {
					file := testMultipartFile(t, r, "document")
					assert.Equal(t, turnprogress.TurnErrorFilename, file.name)
					assert.Equal(t, original, file.content)
				} else if method == "sendMessage" {
					if fail == "sendDocument" {
						assert.Contains(t, r.FormValue("text"), "未能确认原始错误附件已送达")
					} else {
						assert.Contains(t, r.FormValue("text"), "原始错误见附件")
					}
				}
				if method == fail {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"ok":false,"error_code":400,"description":"diagnostic part rejected"}`)
					return w.Result(), nil
				}
				telegramOK(w, models.Message{ID: 105, Chat: models.Chat{ID: key.ChatID}, MessageThreadID: key.ThreadID, IsTopicMessage: true,
					Document: &models.Document{FileID: "diagnostic-file"}})
				return w.Result(), nil
			})
			core, logs := observer.New(zap.InfoLevel)
			notice := turnprogress.TurnErrorNotice{Text: "diagnostic text", Attachment: original}
			err := sendTurnErrorDiagnostic(t.Context(), b, key, notice, "diagnostic-fixture", zap.New(core))
			require.ErrorIs(t, err, bot.ErrorBadRequest)
			assert.Equal(t, []string{"sendDocument", "sendMessage"}, calls)
			for part, method := range map[string]string{"attachment": "sendDocument", "notice": "sendMessage"} {
				entries := logs.FilterMessage("Telegram turn error " + part).All()
				require.Len(t, entries, 1)
				fields := entries[0].ContextMap()
				assert.Equal(t, "diagnostic-fixture", fields["turn_id"])
				if method == fail {
					assert.Equal(t, "rejected", fields["outcome"])
					assert.EqualValues(t, 400, fields["http_status"])
				} else {
					assert.Equal(t, "acknowledged", fields["outcome"])
					assert.EqualValues(t, 105, fields["message_id"])
				}
			}
		})
	}
}
