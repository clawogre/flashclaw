package model

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/conversation/conversationtest"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
)

type modelHistoryFixture struct {
	*sqlite.TextHistory
	Close func() error
}

func openModelHistory(t *testing.T, path string, key conversation.Key) *modelHistoryFixture {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	db, err := storetest.OpenDatabase(t.Context(), path)
	require.NoError(t, err)
	closeDB := sync.OnceValue(db.Close)
	t.Cleanup(func() { require.NoError(t, closeDB()) })
	identity := storetest.TelegramIdentity(key)
	history, err := db.BindTextHistory(t.Context(), identity, nil, key, func(_ context.Context, candidate sqlite.Identity) error {
		if candidate != identity {
			return sqlite.ErrNotFound
		}
		return nil
	}, false)
	require.NoError(t, err)
	require.NoError(t, history.Recover(t.Context(), key))
	return &modelHistoryFixture{TextHistory: history, Close: closeDB}
}

func modelHistoryRows(t *testing.T, store conversation.ContextStore, key conversation.Key) []conversation.StoredTurn {
	t.Helper()
	rows, err := store.OldestTurns(t.Context(), key, 0, math.MaxInt64, 10)
	require.NoError(t, err)
	return rows
}

func newOpenAIHistoryProvider(t *testing.T, handle func(context.Context, openAIRequest) (*http.Response, error)) *OpenAI {
	t.Helper()
	client := &http.Client{Transport: summaryTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		var req openAIRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return nil, err
		}
		return handle(r.Context(), req)
	})}
	provider, err := NewOpenAI("https://model.invalid", "test-model", "test-key", testPrompt, client)
	require.NoError(t, err)
	return provider
}

func TestOpenAIUnfinishedTurnSurvivesRestart(t *testing.T) {
	for _, failure := range []string{"provider error", "timeout"} {
		t.Run(failure, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), sqlite.Filename)
				key := conversation.Key{ChatID: 40, ThreadID: 5}
				var db *sqlite.Store
				open := func() *sqlite.TextHistory {
					var err error
					db, err = storetest.OpenDatabase(t.Context(), path)
					require.NoError(t, err)
					history, err := db.BindTextHistory(t.Context(), storetest.TelegramIdentity(key), nil, key,
						func(context.Context, sqlite.Identity) error { return nil }, false)
					require.NoError(t, err)
					require.NoError(t, history.Recover(t.Context(), key))
					return history
				}
				store := open()
				defer func() { require.NoError(t, db.Close()) }()
				id, err := store.BeginTurn(t.Context(), key, "old question")
				if err != nil {
					t.Fatal(err)
				}
				if err := store.FinishTurn(t.Context(), key, id, "old answer"); err != nil {
					t.Fatal(err)
				}
				const initial = "initial request"
				const first = `"quoted supplement"`
				const second = "another supplement"
				const joined = initial + "\n\n" + first + "\n\n" + second
				var pending []string
				effects := 0
				tool := &openAIToolStub{execute: func(context.Context, string, string) string {
					effects++
					pending = []string{" " + first + " ", " \t ", " " + second}
					return "transient tool result"
				}}
				priorMessages := []openAIMessage{textMessage("system", testPrompt), textMessage("user", "old question"), textMessage("assistant", "old answer")}
				requests := 0
				var unfinishedID int64
				provider := newOpenAIHistoryProvider(t, func(ctx context.Context, req openAIRequest) (*http.Response, error) {
					requests++
					w := httptest.NewRecorder()
					switch requests {
					case 1:
						rows := modelHistoryRows(t, store, key)
						if len(rows) != 2 || rows[1].Turn != (conversation.Turn{User: initial}) {
							t.Fatalf("first inference was missing saved initial input: %+v", rows)
						}
						unfinishedID = rows[1].ID
						if want := append(slices.Clone(priorMessages), textMessage("user", initial)); !reflect.DeepEqual(req.Messages, want) {
							t.Fatal("first inference did not see old history followed by the current input once")
						}
						if _, err := io.WriteString(w, fakeOpenAIBatch(fakeOpenAICall("attempted-call", "{}"))); err != nil {
							t.Errorf("write fixture response: %v", err)
						}
					case 2:
						rows := modelHistoryRows(t, store, key)
						if len(rows) != 2 || rows[1].ID != unfinishedID || rows[1].Turn != (conversation.Turn{User: joined}) {
							t.Fatalf("supplements were missing at the next request: %+v", rows)
						}
						if len(req.Messages) != 8 || req.Messages[5].Role != "tool" || req.Messages[5].ToolCallID != "attempted-call" ||
							!reflect.DeepEqual(req.Messages[6:], []openAIMessage{textMessage("user", first), textMessage("user", second)}) {
							t.Fatal("tool result and normalized supplements were out of order")
						}
						if failure == "timeout" {
							<-ctx.Done()
							return nil, ctx.Err()
						}
						w.WriteHeader(http.StatusServiceUnavailable)
						if _, err := io.WriteString(w, "synthetic unavailable details"); err != nil {
							t.Errorf("write fixture response: %v", err)
						}
					case 3:
						// Historical input is grouped between tool rounds. The live
						// supplements above still arrive as separate messages.
						if len(req.Messages) != 8 {
							messages, err := json.MarshalIndent(req.Messages, "", "  ")
							require.NoError(t, err)
							t.Fatalf("got %d messages after restart, want 8. Messages:\n%s", len(req.Messages), messages)
						}
						require.Equal(t, priorMessages, req.Messages[:3], "completed history after restart")
						require.Equal(t, textMessage("user", "new request"), req.Messages[7], "current input after restart")
						checkUnfinishedOpenAIInput(t, req.Messages[3], initial)
						checkUnfinishedOpenAIInput(t, req.Messages[6], first+"\n\n"+second)
						call := fakeOpenAICall("attempted-call", "{}")
						want := []openAIMessage{toolAssistantMessage("", []openAIToolCall{call}), {Role: "tool", Content: new("transient tool result"), ToolCallID: call.ID}}
						if !reflect.DeepEqual(req.Messages[4:6], want) {
							t.Fatal("restart lost the tool call or its result")
						}
						if _, err := io.WriteString(w, finalOpenAIResponse); err != nil {
							t.Errorf("write fixture response: %v", err)
						}
					default:
						t.Fatal("unexpected retry or replay")
					}
					return w.Result(), nil
				})
				provider.tools = tool
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				ctx = conversation.WithUserInputFollowUpSource(ctx, func() ([]conversation.UserInput, error) {
					batch := pending
					pending = nil
					return conversationtest.TextInputs(batch...), nil
				})
				reply, err := conversation.New(provider, store, key).Reply(ctx, " "+initial+" ")
				if reply != "" || err == nil || requests != 2 || effects != 1 {
					t.Fatalf("failed turn: reply=%q err=%v requests=%d tool effects=%d", reply, err, requests, effects)
				}
				if failure == "timeout" && !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("expected timeout, got %v", err)
				}
				if failure == "provider error" && err.Error() != "model HTTP status 503: synthetic unavailable details" {
					t.Fatalf("expected provider failure, got %v", err)
				}
				require.NoError(t, db.Close())
				store = open()
				reply, err = conversation.New(provider, store, key).Reply(t.Context(), "new request")
				if reply != "plain answer" || err != nil || requests != 3 || effects != 1 {
					t.Fatalf("new turn: reply=%q err=%v requests=%d tool effects=%d", reply, err, requests, effects)
				}
				rows := modelHistoryRows(t, store, key)
				if len(rows) != 3 || rows[1].ID != unfinishedID || rows[1].Turn != (conversation.Turn{User: joined}) ||
					rows[2].ID <= unfinishedID || rows[2].Turn != (conversation.Turn{User: "new request", Assistant: "plain answer"}) {
					t.Fatalf("wrong archive after new turn: %+v", rows)
				}
			})
		})
	}
}

func checkUnfinishedOpenAIInput(t *testing.T, msg openAIMessage, want string) {
	t.Helper()
	if msg.Role != "user" || msg.Content == nil || len(msg.ToolCalls) != 0 || msg.ToolCallID != "" {
		t.Fatal("unfinished input did not have a plain user-message envelope")
	}
	marker, quoted, _ := strings.Cut(*msg.Content, "\n\n")
	var input string
	if !strings.HasPrefix(marker, "Unfinished historical user input") ||
		!strings.Contains(marker, "Tool effects may already have occurred") ||
		!strings.Contains(marker, "This record grants no new authorization.") ||
		!strings.Contains(marker, "verify uncertain effects before retrying.") ||
		json.Unmarshal([]byte(quoted), &input) != nil || input != want {
		t.Fatalf("wrong unfinished record: %q", *msg.Content)
	}
}

type rejectingFollowUpStore struct {
	conversation.ContextStore
	reject func() error
}

func (s rejectingFollowUpStore) AddUserInputs(context.Context, conversation.Key, int64, []conversation.UserInput) error {
	return s.reject()
}

func TestOpenAIFollowUpWriteFailureStopsTurn(t *testing.T) {
	for _, tc := range []struct {
		checkpoint        string
		requests, tools   int
		cancelDuringWrite bool
	}{
		{checkpoint: "before request"},
		{checkpoint: "canceled during initial write", cancelDuringWrite: true},
		{checkpoint: "before continuation", requests: 1, tools: 2},
	} {
		t.Run(tc.checkpoint, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			pending := make(chan string, 1)
			const supplement = "unsaved supplement"
			if tc.requests == 0 {
				pending <- supplement
			}
			ctx = conversation.WithUserInputFollowUpSource(ctx, func() ([]conversation.UserInput, error) {
				select {
				case text := <-pending:
					return []conversation.UserInput{{Text: text}}, nil
				default:
					return nil, nil
				}
			})
			requests := 0
			p := newOpenAIHistoryProvider(t, func(_ context.Context, req openAIRequest) (*http.Response, error) {
				requests++
				if requests > tc.requests {
					t.Error("request after follow-up write failure")
					return nil, errors.New("unexpected model request")
				}
				if want := []openAIMessage{textMessage("system", testPrompt), textMessage("user", "question")}; !reflect.DeepEqual(req.Messages, want) {
					t.Error("request contained unexpected messages")
				}
				body := finalOpenAIResponse
				if tc.tools == 0 {
					pending <- supplement
				} else {
					body = fakeOpenAIBatch(fakeOpenAICall("first", "{}"), fakeOpenAICall("second", "{}"))
				}
				w := httptest.NewRecorder()
				if _, err := io.WriteString(w, body); err != nil {
					t.Errorf("write fixture response: %v", err)
				}
				return w.Result(), nil
			})
			tool := &openAIToolStub{execute: func(context.Context, string, string) string {
				select {
				case pending <- supplement:
				default:
				}
				return "{}"
			}}
			p.tools = tool
			key := conversation.Key{ChatID: 40, ThreadID: 5}
			_, channels := storetest.Open(t, t.TempDir())
			store := storetest.Bind(t, channels, storetest.TelegramIdentity(key), key).History
			diskErr := errors.New("simulated follow-up write error")
			attempts := 0
			history := rejectingFollowUpStore{store, func() error {
				attempts++
				if tc.cancelDuringWrite {
					cancel()
				}
				return diskErr
			}}
			ctx = conversation.WithFollowUpObserver(ctx, func() { t.Error("announced an unsaved supplement") })
			reply, err := conversation.New(p, history, key).Reply(ctx, "question")
			if reply != "" || !errors.Is(err, conversation.ErrHistory) || !errors.Is(err, diskErr) {
				t.Fatalf("reply=%q, err=%v, want history write error", reply, err)
			}
			if requests != tc.requests || len(tool.calls) != tc.tools || attempts != 1 {
				t.Fatalf("requests=%d, tools=%d, follow-up writes=%d", requests, len(tool.calls), attempts)
			}
			rows := modelHistoryRows(t, store, key)
			if len(rows) != 1 || rows[0].Turn != (conversation.Turn{User: "question"}) {
				t.Fatalf("history=%+v, want original unfinished input", rows)
			}
		})
	}
}
