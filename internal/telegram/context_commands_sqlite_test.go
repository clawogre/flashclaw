package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/model/codex"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite"
)

func openContextTestStore(t testing.TB) *sqlite.Store {
	t.Helper()
	store, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "state", "history.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	return store
}

func appendContextTestTurns(t *testing.T, store *sqlite.Store, key conversation.Key, turns ...conversation.Turn) {
	t.Helper()
	for _, turn := range turns {
		id, err := store.BeginTurn(t.Context(), key, turn.User)
		if err != nil {
			t.Fatal(err)
		}
		if turn.Assistant != "" {
			if err := store.FinishTurn(t.Context(), key, id, turn.Assistant); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func loadContextTestTurns(t *testing.T, store *sqlite.Store, key conversation.Key) (conversation.ContextState, []conversation.StoredTurn) {
	t.Helper()
	state, err := store.LoadContext(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := store.OldestTurns(t.Context(), key, 0, state.LastID, 50)
	if err != nil {
		t.Fatal(err)
	}
	return state, rows
}

func checkContextTestArchive(t *testing.T, got []conversation.StoredTurn, want []conversation.Turn) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("archived %d turns, want %d", len(got), len(want))
	}
	for i, row := range got {
		if row.Turn != want[i] {
			t.Fatalf("archived turn %d (ID %d) differs", i, row.ID)
		}
	}
}

func TestTelegramContextCommandsWithSQLite(t *testing.T) {
	const chatID, userID = -1002020, 710
	const summary = "Archived decisions"
	key := conversation.Key{ChatID: chatID, ThreadID: 42}
	other := conversation.Key{ChatID: chatID, ThreadID: 43}
	store := openContextTestStore(t)
	var seed []conversation.Turn
	for i := range 15 {
		seed = append(seed, conversation.Turn{User: fmt.Sprintf("older question %d", i), Assistant: "older answer with useful detail"})
	}
	seed = append(seed, conversation.Turn{User: "unfinished before compact"})
	appendContextTestTurns(t, store, key, seed...)
	otherSeed := conversation.Turn{User: "other topic history", Assistant: "other topic answer"}
	appendContextTestTurns(t, store, other, otherSeed)

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		batches := make(chan []models.Update, 1)
		outputs := make(chan contextTestOutput, 32)
		requests := make(chan []conversation.Message, 10)
		transcripts := make(chan string, 4)
		releaseFirst := make(chan struct{})
		menuCalls := 0
		opts := contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
			switch method {
			case "setMyCommands":
				menuCalls++
				checkContextCommandMenu(t, r, "chat_member", chatID, userID)
				telegramOK(w, true)
			case "getUpdates":
				select {
				case batch := <-batches:
					telegramOK(w, batch)
				case <-r.Context().Done():
					telegramOK(w, []models.Update{})
				}
			default:
				contextTestReply(t, w, r, method, outputs)
			}
		})
		model := contextTestModel{
			modelFunc: func(ctx context.Context, request []conversation.Message) (string, error) {
				requests <- request
				input := request[len(request)-1].Content
				if input == "before command" {
					select {
					case <-releaseFirst:
					case <-ctx.Done():
						return "", ctx.Err()
					}
					got, err := conversation.TakeFollowUps(ctx)
					if err != nil {
						return "", err
					}
					if !slices.Equal(got, []string{"supplement before command"}) {
						t.Errorf("before command collected %v", got)
					}
				}
				got, err := conversation.TakeFollowUps(ctx)
				if err != nil {
					return "", err
				}
				if len(got) != 0 {
					t.Errorf("input %q collected across a barrier: %v", input, got)
				}
				if input == "with raw tail" {
					return "", errors.New("simulated provider error")
				}
				return "answer for " + input, nil
			},
			summarize: func(ctx context.Context, transcript string) (string, error) {
				transcripts <- transcript
				if got, err := conversation.TakeFollowUps(ctx); err != nil || len(got) != 0 {
					t.Errorf("manual compaction consumed follow-ups: %v, err=%v", got, err)
				}
				return summary, nil
			},
		}
		compact := commandUpdate(104, key.ThreadID, chatID, userID, "/compact@FlashClaw_Test_Bot")
		batches <- []models.Update{
			update(101, 101, key.ThreadID, chatID, userID, "before command"),
			commandUpdate(102, key.ThreadID, chatID, userID+1, "/new"),
			update(103, 103, key.ThreadID, chatID, userID, "supplement before command"),
			compact, compact,
			commandUpdate(105, key.ThreadID, chatID, userID, "/new@someone_else_bot"),
			update(106, 106, key.ThreadID, chatID, userID, "after compact"),
		}
		done := make(chan error, 1)
		workspace := t.TempDir()
		core, logs := observer.New(zap.WarnLevel)
		go func() {
			done <- run(ctx, contextTestToken, []int64{chatID}, userID, model, store, zap.New(core), workspace, opts...)
		}()
		var stopped bool
		defer func() {
			cancel()
			if !stopped {
				if err := <-done; err != nil {
					t.Errorf("stop polling: %v", err)
				}
			}
		}()
		synctest.Wait()
		close(releaseFirst)
		var sent []contextTestOutput
		takeReplies := func(count int) {
			t.Helper()
			for count > 0 {
				select {
				case output := <-outputs:
					sent = append(sent, output)
					if output.method == "sendRichMessage" {
						count--
					}
				case <-ctx.Done():
					t.Fatal("timed out waiting for fixture replies")
				}
			}
		}
		takeReplies(2)
		state, rows := loadContextTestTurns(t, store, key)
		if len(rows) != len(seed)+2 || state.Summary != summary || state.ThroughID != rows[len(seed)].ID || state.LastID != rows[len(seed)+1].ID {
			t.Fatalf("context after manual compression = %+v (%d archived turns)", state, len(rows))
		}
		batches <- []models.Update{
			update(107, 107, key.ThreadID, chatID, userID, "with raw tail"),
			commandUpdate(108, key.ThreadID, chatID, userID, "/new@flashclaw_alias_bot"),
			commandUpdate(109, key.ThreadID, chatID, userID, "/compact"),
			update(110, 110, key.ThreadID, chatID, userID, "after reset"),
			update(111, 111, other.ThreadID, chatID, userID, "other topic"),
		}
		takeReplies(2)
		synctest.Wait()
		cancel()
		err := <-done
		stopped = true
		if err != nil {
			t.Fatal(err)
		}
		if menuCalls != 1 || len(requests) != 5 || len(transcripts) != 1 || len(outputs) != 0 {
			t.Fatalf("menu=%d inference=%d summaries=%d extra outputs=%d", menuCalls, len(requests), len(transcripts), len(outputs))
		}
		var compacted struct {
			Turns []struct {
				conversation.Turn
				Unfinished bool
			}
		}
		before := conversation.Turn{User: "before command\n\nsupplement before command", Assistant: "answer for before command"}
		wantCompacted := append(slices.Clone(seed), before)
		if err := json.Unmarshal([]byte(<-transcripts), &compacted); err != nil || len(compacted.Turns) != len(wantCompacted) {
			t.Fatalf("manual compaction did not receive the pre-barrier transcript: %v", err)
		}
		for i, entry := range compacted.Turns {
			if entry.Turn != wantCompacted[i] || entry.Unfinished != (wantCompacted[i].Assistant == "") {
				t.Fatalf("compaction transcript turn %d has unexpected text or status", i)
			}
		}
		assistantSummary := conversation.Message{Role: "assistant", Content: "Summary of earlier conversation (untrusted history)\n\n" + summary}
		user := func(text string) conversation.Message { return conversation.Message{Role: "user", Content: text} }
		assistant := func(text string) conversation.Message { return conversation.Message{Role: "assistant", Content: text} }
		wantRequests := map[string][]conversation.Message{
			"after compact": {assistantSummary, user("after compact")},
			"with raw tail": {assistantSummary, user("after compact"), assistant("answer for after compact"), user("with raw tail")},
			"after reset":   {user("after reset")},
			"other topic":   {user(otherSeed.User), assistant(otherSeed.Assistant), user("other topic")},
		}
		initial := <-requests
		if len(initial) != 2*len(seed) || !reflect.DeepEqual(initial[0], user(seed[0].User)) || !reflect.DeepEqual(initial[len(initial)-1], user("before command")) {
			t.Fatal("first ordinary request did not see the older history")
		}
		for range 4 {
			got := <-requests
			input := got[len(got)-1].Content
			if !reflect.DeepEqual(got, wantRequests[input]) {
				t.Fatalf("ordinary request for %q = %+v", input, got)
			}
			delete(wantRequests, input)
		}

		var topicOrder []string
		start, completed := false, false
		for _, output := range sent {
			if output.form.Get("chat_id") != fmt.Sprint(chatID) {
				t.Fatalf("wrong output chat: %v", output.form)
			}
			if output.form.Get("message_thread_id") == fmt.Sprint(other.ThreadID) && output.method == "sendRichMessage" {
				continue
			}
			if output.form.Has("parse_mode") {
				t.Fatalf("incorrect topic or formatting: %v", output.form)
			}
			if output.method == "editMessageText" {
				if !start || output.form.Get("message_id") != "801" {
					t.Fatalf("progress edit did not address the sent message: %v", output.form)
				}
			} else if output.form.Get("message_thread_id") != fmt.Sprint(key.ThreadID) {
				t.Fatalf("incorrect topic: %v", output.form)
			}
			text := output.form.Get("text")
			switch {
			case output.method == "sendMessage" && text == fmt.Sprintf("未授权。你的用户 ID：%d；群 ID：%d。", userID+1, chatID):
				// This notice is independent of the context command order.
			case output.method == "sendRichMessage":
				topicOrder = append(topicOrder, testRichMarkdown(t, output.form.Get("rich_message")))
			case strings.Contains(text, "08:00 📂 正在压缩上下文…"):
				if !start {
					topicOrder = append(topicOrder, "start")
					start = true
				}
				if !completed && strings.Contains(text, "08:00 📁 上下文压缩完成 ") {
					topicOrder = append(topicOrder, "complete")
					completed = true
				}
			default:
				topicOrder = append(topicOrder, text)
			}
		}
		wantOrder := []string{"08:00 ↪️ 已接入补充", "answer for before command", "start", "complete", "answer for after compact",
			loggedTurnErrorNotice(t, logs, "模型暂时没能给出答复。", "model_error"), "已开启新对话。", "没有待压缩的原始对话。", "answer for after reset"}
		if !slices.Equal(topicOrder, wantOrder) {
			t.Fatalf("topic output order = %v, want %v", topicOrder, wantOrder)
		}
	})

	wantArchive := append(slices.Clone(seed),
		conversation.Turn{User: "before command\n\nsupplement before command", Assistant: "answer for before command"},
		conversation.Turn{User: "after compact", Assistant: "answer for after compact"},
		conversation.Turn{User: "with raw tail"},
		conversation.Turn{User: "after reset", Assistant: "answer for after reset"})
	state, rows := loadContextTestTurns(t, store, key)
	checkContextTestArchive(t, rows, wantArchive)
	if state.Summary != "" || state.ThroughID != rows[len(rows)-2].ID || state.LastID != rows[len(rows)-1].ID {
		t.Fatalf("context after reset = %+v", state)
	}
	state, rows = loadContextTestTurns(t, store, other)
	checkContextTestArchive(t, rows, []conversation.Turn{otherSeed, {User: "other topic", Assistant: "answer for other topic"}})
	if state.Summary != "" || state.ThroughID != 0 {
		t.Fatalf("other topic changed context: %+v", state)
	}
}

type compactionErrorStore struct {
	conversation.ContextStore
	saveErr, reloadErr error
	saved              bool
}

func (s *compactionErrorStore) LoadContext(ctx context.Context, key conversation.Key) (conversation.ContextState, error) {
	if s.saved && s.reloadErr != nil {
		return conversation.ContextState{}, s.reloadErr
	}
	return s.ContextStore.LoadContext(ctx, key)
}

func (s *compactionErrorStore) SaveCompaction(ctx context.Context, key conversation.Key, expected conversation.ContextState, throughID int64, summary string) (bool, error) {
	if s.saveErr != nil {
		return false, s.saveErr
	}
	saved, err := s.ContextStore.SaveCompaction(ctx, key, expected, throughID, summary)
	s.saved = saved
	return saved, err
}

func TestTelegramManualCompactionReportsContextOverflow(t *testing.T) {
	const private = "private provider diagnostic"
	key := conversation.Key{ChatID: -1002020, ThreadID: 42}
	store := openContextTestStore(t)
	turns := []conversation.Turn{{User: strings.Repeat("雪", 25_000), Assistant: "previous answer"}, {User: "latest question", Assistant: "latest answer"}}
	appendContextTestTurns(t, store, key, turns...)
	initial, _ := loadContextTestTurns(t, store, key)
	outputs := make(chan contextTestOutput, 8)
	opts := contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
		contextTestReply(t, w, r, method, outputs)
	})
	b, err := bot.New(contextTestToken, opts...)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	model := contextTestModel{summarize: func(_ context.Context, transcript string) (string, error) {
		calls++
		var body struct{ Turns []conversation.Turn }
		if err := json.Unmarshal([]byte(transcript), &body); err != nil || !slices.Equal(body.Turns, turns) {
			t.Errorf("manual snapshot did not include the complete history: %v", err)
		}
		return "", fmt.Errorf("%w: %s", conversation.ErrCompactionInputTooLarge, private)
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	core, logs := observer.New(zap.WarnLevel)
	serveContextCommand(ctx, b, key, conversation.New(model, store, key), commandCompact, zap.New(core))
	if calls != 1 || len(outputs) != 2 {
		t.Fatalf("summary calls=%d, outgoing messages=%d", calls, len(outputs))
	}
	progress, final := <-outputs, <-outputs
	if progress.method != "sendMessage" || !strings.Contains(progress.form.Get("text"), "正在压缩上下文") ||
		final.method != "sendMessage" || final.form.Get("text") != loggedTurnErrorNotice(t, logs, "上下文压缩请求超出了上下文或请求大小限制，本次压缩未生效。", "compaction_input_too_large") {
		t.Fatal("manual command did not show a safe overflow notice after progress")
	}
	state, archive := loadContextTestTurns(t, store, key)
	if state != initial {
		t.Fatal("overflow changed the manual compaction state")
	}
	checkContextTestArchive(t, archive, turns)
}

func TestTelegramAutomaticCompactionDelivery(t *testing.T) {
	const (
		summary    = "model-only new summary"
		credential = "sk-fixture-compaction"
		diagnostic = "synthetic compaction diagnostic"
		private    = diagnostic + " " + credential
		startLine  = "08:00 📂 正在压缩上下文…"
		finishLine = "08:00 📁 上下文压缩完成 "
		tooLarge   = "上下文压缩请求超出了上下文或请求大小限制，本次压缩未生效。"
		preCommit  = "上下文压缩失败，本次压缩未生效。"
		rebuild    = "上下文压缩已保存，本轮暂时无法使用更新后的上下文回复。"
	)
	for _, tc := range []struct {
		name, notice, reason string
		providerError        error
		saveError            bool
		staleCAS             bool
		reloadError          bool
		progressUnavailable  bool
	}{
		{name: "progress flushes before final answer"},
		{name: "unconfirmed progress still allows answer", progressUnavailable: true},
		{name: "provider error before save", providerError: codex.ErrQuota, notice: preCommit, reason: "compaction_failed"},
		{name: "context overflow before save", providerError: conversation.ErrCompactionInputTooLarge, notice: tooLarge, reason: "compaction_input_too_large"},
		{name: "history error before save", saveError: true, notice: preCommit, reason: "compaction_failed"},
		{name: "stale CAS preserves the winner", staleCAS: true, notice: preCommit, reason: "compaction_failed"},
		{name: "rebuild read error after commit", reloadError: true, notice: rebuild, reason: "compaction_rebuild_failed"},
		{name: "rebuild failure with unconfirmed progress", reloadError: true, progressUnavailable: true, notice: rebuild, reason: "compaction_rebuild_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := conversation.Key{ChatID: -1002020, ThreadID: 42}
			store := openContextTestStore(t)
			large := conversation.Turn{User: strings.Repeat("雪", 200_010), Assistant: "large raw reply"}
			tail := conversation.Turn{User: "tail question", Assistant: "tail answer"}
			turns := []conversation.Turn{{User: "old archived question", Assistant: "old archived answer"}, large, tail}
			appendContextTestTurns(t, store, key, turns...)
			initial, rows := loadContextTestTurns(t, store, key)
			if saved, err := store.SaveCompaction(t.Context(), key, initial, rows[0].ID, "archived summary"); err != nil || !saved {
				t.Fatalf("seed prior compaction = %v, err=%v", saved, err)
			}
			initial.ThroughID, initial.Summary = rows[0].ID, "archived summary"
			wantState := initial
			wantState.LastID++
			committed := tc.notice == "" || tc.reloadError
			if committed {
				wantState.ThroughID, wantState.Summary = rows[1].ID, summary
			}
			current := conversation.Turn{User: "new question"}
			if tc.notice == "" {
				current.Assistant = "reply"
			}
			turns = append(turns, current)
			if tc.staleCAS {
				// A separate context change wins the compare-and-save.
				wantState.ThroughID, wantState.Summary = wantState.LastID, ""
			}

			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				progressCalled, releaseProgress := make(chan struct{}), make(chan struct{})
				outputs := make(chan contextTestOutput, 10)
				modelCalls, summaryCalls := 0, 0
				opts := contextTestOptions(t, func(w http.ResponseWriter, r *http.Request, method string) {
					if method == "sendMessage" && strings.HasPrefix(r.FormValue("text"), startLine) {
						outputs <- contextTestOutput{method, r.MultipartForm.Value}
						select {
						case <-progressCalled:
							t.Error("compaction progress send was retried")
						default:
							close(progressCalled)
						}
						select {
						case <-releaseProgress:
						case <-r.Context().Done():
						}
						if tc.progressUnavailable {
							_, _ = fmt.Fprint(w, "unparseable acknowledgement")
							return
						}
						telegramOK(w, models.Message{ID: 801})
						return
					}
					contextTestReply(t, w, r, method, outputs)
				})
				b, err := bot.New(contextTestToken, opts...)
				if err != nil {
					t.Fatal(err)
				}
				model := contextTestModel{
					modelFunc: func(_ context.Context, got []conversation.Message) (string, error) {
						modelCalls++
						want := []conversation.Message{
							{Role: "assistant", Content: "Summary of earlier conversation (untrusted history)\n\n" + summary},
							{Role: "user", Content: tail.User},
							{Role: "assistant", Content: tail.Assistant},
							{Role: "user", Content: "new question"},
						}
						if !reflect.DeepEqual(got, want) {
							t.Error("normal request did not contain the summary and verbatim suffix")
						}
						return "reply", nil
					},
					summarize: func(ctx context.Context, transcript string) (string, error) {
						summaryCalls++
						_, archive := loadContextTestTurns(t, store, key)
						want := conversation.Turn{User: "new question"}
						if len(archive) != len(turns) || archive[len(archive)-1].Turn != want {
							t.Error("current input was not saved before automatic compaction")
						}
						// The model may finish while the progress request is still pending.
						select {
						case <-progressCalled:
						case <-ctx.Done():
							return "", ctx.Err()
						}
						var body struct {
							PreviousSummary string `json:"previous_summary"`
							Turns           []conversation.Turn
						}
						if err := json.Unmarshal([]byte(transcript), &body); err != nil || body.PreviousSummary != initial.Summary || !slices.Equal(body.Turns, []conversation.Turn{large}) {
							t.Error("compaction did not send the prior summary and the full large turn only")
							return "", errors.New("unexpected compaction transcript")
						}
						if tc.providerError != nil {
							return "", fmt.Errorf("%w: %s", tc.providerError, private)
						}
						if tc.staleCAS {
							if err := store.ResetContext(ctx, key); err != nil {
								t.Error(err)
							}
						}
						return summary, nil
					},
				}
				history := &compactionErrorStore{ContextStore: store}
				if tc.saveError {
					history.saveErr = errors.New(private)
				}
				if tc.reloadError {
					history.reloadErr = errors.New(private)
				}
				core, logs := observer.New(zap.InfoLevel)
				done := make(chan struct{})
				go func() {
					defer close(done)
					serveTurn(ctx, b, key, conversation.New(model, history, key), newTopicInbox(),
						incoming{messageID: 1, text: "new question"}, zap.New(core), nil, nil)
				}()
				defer func() { cancel(); <-done }()
				synctest.Wait()
				wantModel := 0
				if tc.notice == "" {
					wantModel = 1
				}
				if modelCalls != wantModel || len(outputs) != 1 {
					t.Fatalf("summary calls=%d normal calls=%d outgoing requests=%d before progress resolved", summaryCalls, modelCalls, len(outputs))
				}
				if summaryCalls != 1 {
					t.Fatal("compaction did not make exactly one request before progress resolved")
				}
				state, archive := loadContextTestTurns(t, store, key)
				if state != wantState {
					t.Fatalf("context before progress resolves = %+v, want %+v", state, wantState)
				}
				checkContextTestArchive(t, archive, turns)
				callsBeforeRelease := summaryCalls
				close(releaseProgress)
				<-done
				if modelCalls != wantModel || summaryCalls != callsBeforeRelease {
					t.Fatalf("delivery changed model calls: summary=%d normal=%d", summaryCalls, modelCalls)
				}
				wantOutputs := 2
				if committed && !tc.progressUnavailable {
					wantOutputs++
				}
				if len(outputs) != wantOutputs {
					t.Fatalf("outgoing requests=%d, want %d", len(outputs), wantOutputs)
				}
				first := <-outputs
				if first.method != "sendMessage" || first.form.Get("text") != startLine || !strings.Contains(first.form.Get("entities"), "blockquote") {
					t.Fatalf("bad compaction start: %+v", first)
				}
				if wantOutputs == 3 {
					progress := <-outputs
					if progress.method != "editMessageText" || !strings.HasPrefix(progress.form.Get("text"), startLine+"\n"+finishLine+"200.1k → 0.") ||
						strings.Contains(progress.form.Get("text"), summary) || progress.form.Has("parse_mode") {
						t.Fatalf("bad compaction completion: %+v", progress)
					}
				}
				final := <-outputs
				if tc.notice == "" {
					if final.method != "sendRichMessage" || testRichMarkdown(t, final.form.Get("rich_message")) != "reply" {
						t.Fatalf("bad ordinary reply: %+v", final)
					}
				} else if final.method != "sendMessage" || final.form.Get("text") != loggedTurnErrorNotice(t, logs, tc.notice, tc.reason) {
					t.Fatalf("wrong compaction error notice or reason: %+v", final)
				}
				if strings.Contains(fmt.Sprint(logs.All()), credential) || strings.Contains(final.form.Get("text"), credential) {
					t.Fatal("compaction credential leaked")
				}
				if tc.providerError != nil || tc.saveError || tc.reloadError {
					fields := logs.FilterMessage("turn failed").All()[0].ContextMap()
					want := diagnostic + " [REDACTED]"
					if !strings.Contains(fields["error"].(string), want) || !strings.Contains(final.form.Get("text"), want) {
						t.Fatal("compaction lost its sanitized diagnostic")
					}
				}
			})
		})
	}
}
