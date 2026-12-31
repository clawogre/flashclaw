package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tools"
)

func TestCodexTurnRouting(t *testing.T) {
	const first = "first-opaque-turn-state"
	const nextOwner = "different-owner-turn-state"
	const replacement = "same-workspace-replacement-state"
	rounds := []struct {
		account, wantState, offerState string
	}{
		{"workspace", "", ""},
		{"workspace", "", first},
		{"workspace", first, "ignored-replacement"},
		{"workspace", first, ""},
		{"workspace", first, ""},
		{"other", "", nextOwner},
		{"other", nextOwner, ""},
		{"other", "", replacement},
		{"other", replacement, ""},
	}
	ctx, followUp := followUpTestSource(t.Context())
	rotatedAccess := mockAccess("workspace") + "-rotated"
	var mu sync.Mutex
	var requests, toolsRun int
	var sessionID string
	m := fixtureModel(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			assert.NoError(t, r.ParseForm())
			assert.Equal(t, "refresh_token", r.Form.Get("grant_type"))
			assert.Equal(t, "refresh", r.Form.Get("refresh_token"))
			assert.NoError(t, json.NewEncoder(w).Encode(oauthResponse{Access: rotatedAccess, Refresh: "rotated-refresh", ExpiresIn: "3600"}))
			return
		}
		mu.Lock()
		defer mu.Unlock()
		i := requests
		requests++
		if !assert.Less(t, i, len(rounds)) {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var req struct {
			CacheKey string `json:"prompt_cache_key"`
		}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		if i == 0 {
			sessionID = r.Header.Get("session-id")
			assert.True(t, generatedid.Valid(generatedid.Session, sessionID))
		}
		assert.Equal(t, sessionID, r.Header.Get("session-id"))
		assert.Equal(t, sessionID, req.CacheKey)
		round := rounds[i]
		assert.Equal(t, round.account, r.Header.Get("ChatGPT-Account-Id"))
		if round.wantState == "" {
			assert.Empty(t, r.Header.Values(turnStateHeader))
		} else {
			assert.Equal(t, []string{round.wantState}, r.Header.Values(turnStateHeader))
		}
		switch i {
		case 3:
			assert.Equal(t, "Bearer "+rotatedAccess, r.Header.Get("Authorization"))
		case 7:
			assert.Equal(t, "Bearer replacement-access", r.Header.Get("Authorization"))
		}
		if round.offerState != "" {
			w.Header().Add(turnStateHeader, "")
			w.Header().Add(turnStateHeader, round.offerState)
		}
		switch i {
		case 1:
			followUp <- "continue with new input"
			emitCompletion(w, functionCall("during_followup", "read_file", "{}"))
		case len(rounds) - 1:
			emitCompletion(w, followUpTestAnswer("finished"))
		default:
			emitCompletion(w, functionCall(fmt.Sprintf("round_%d", i), "read_file", "{}"))
		}
	})
	m.tools = followUpTestTool(func(context.Context, string, string) string {
		toolsRun++
		var cred credentials
		path := filepath.Join(m.session.state, tokenFile)
		switch toolsRun {
		case 3:
			if !assert.NoError(t, readPrivate(path, &cred)) {
				return `{"error":"read test credential"}`
			}
			cred.Expires = time.Now().Add(-time.Minute)
		case 5:
			cred = credentials{Account: "other", Access: "other-access", Refresh: "other-refresh", Expires: time.Now().Add(time.Hour)}
		case 7:
			cred = credentials{Account: "other", Access: "replacement-access", Refresh: "replacement-refresh", Expires: time.Now().Add(time.Hour)}
		default:
			return "{}"
		}
		if !assert.NoError(t, writePrivate(path, cred)) {
			return `{"error":"write test credential"}`
		}
		return "{}"
	})
	reply, err := summaryTestComplete(ctx, m)
	require.NoError(t, err)
	assert.Equal(t, "finished", reply)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, len(rounds), requests)
}

func TestCodexCapturesTurnStateAtSSEDispatch(t *testing.T) {
	const stream = "data: " + summaryTestFinal + "\n\n"
	for _, tc := range []struct {
		name, contentType, body string
		status                  int
		want                    string
	}{
		{"declared SSE", "text/event-stream", "data: invalid JSON\n\n", http.StatusOK, "offered"},
		{"missing type with data", "", stream, http.StatusOK, "offered"},
		{"missing type with event", "", "event: message\n" + stream, http.StatusOK, "offered"},
		{"missing type with comment", "", ": keepalive\n\n" + stream, http.StatusOK, "offered"},
		{"missing type with JSON", "", `{"error":{"message":"fixture"}}`, http.StatusOK, ""},
		{"missing type with HTML", "", "<!doctype html><p>fixture</p>", http.StatusOK, ""},
		{"empty body without type", "", "", http.StatusOK, ""},
		{"plain SSE data", "text/plain", stream, http.StatusOK, ""},
		{"plain SSE comment", "text/plain", ": keepalive\n\n" + stream, http.StatusOK, ""},
		{"non-200 response", "text/event-stream", "data: invalid JSON\n\n", http.StatusBadRequest, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			routing := turnRouting{}
			header := http.Header{http.CanonicalHeaderKey(turnStateHeader): {"offered"}}
			if tc.contentType != "" {
				header.Set("Content-Type", tc.contentType)
			}
			resp := &http.Response{StatusCode: tc.status, Header: header, Body: io.NopCloser(strings.NewReader(tc.body))}
			_, err := readResponse(resp, responseOptions{routing: &routing})
			if tc.contentType == "" && tc.want != "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			assert.Equal(t, tc.want, routing.state)
			if tc.status == http.StatusOK && tc.want == "" {
				assert.ErrorIs(t, err, sseExpectedStream)
			}
		})
	}
}

type unavailableSessionStore struct{ conversation.ContextStore }

func (unavailableSessionStore) SessionID(context.Context, conversation.Key) (string, error) {
	return "", errors.New("synthetic session storage failure")
}

type fixedSessionStore struct {
	conversation.ContextStore
	id string
}

const fixedSessionID = "ses_ABCDEFGHIJKLMNOP"

func (s fixedSessionStore) SessionID(context.Context, conversation.Key) (string, error) {
	return s.id, nil
}

type recoveringSessionStore struct {
	*sqlite.TextHistory
	recovered atomic.Bool
	initialID string
}

func (s *recoveringSessionStore) SessionID(ctx context.Context, key conversation.Key) (string, error) {
	if !s.recovered.Load() {
		if s.initialID != "" {
			return s.initialID, nil
		}
		return "", errors.New("synthetic session storage failure")
	}
	return s.TextHistory.SessionID(ctx, key)
}

func TestCodexSessionFallbackDisablesShellForTurn(t *testing.T) {
	for _, tc := range []struct {
		name, initialID string
		bound           bool
	}{
		{name: "bound shell after lookup error", bound: true},
		{name: "base shell after lookup error"},
		{name: "bound shell after invalid ID", initialID: "ses_invalid", bound: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			workspace := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(workspace, "note"), []byte("synthetic note"), 0600))
			key := conversation.Key{ChatID: -1}
			_, channels := storetest.Open(t, t.TempDir())
			bound := storetest.Bind(t, channels, storetest.TelegramIdentity(key), key)
			store := &recoveringSessionStore{TextHistory: bound.History, initialID: tc.initialID}
			persisted, err := bound.History.SessionID(ctx, key)
			require.NoError(t, err)
			if tc.bound {
				var jobs sqlite.ChannelJobs
				jobs.Bind(bound)
				shells := tools.NewScopedBackgroundShells(ctx, &jobs, []int64{key.ChatID}, false, workspace, zap.NewNop(), nil)
				t.Cleanup(shells.Close)
				scope, ok := shells.Scope(ctx, key)
				require.True(t, ok)
				ctx = shells.WithTools(ctx, scope, nil)
			}

			ids := make(chan string, 2)
			var requests atomic.Int32
			m := fixtureModel(t, func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					CacheKey string `json:"prompt_cache_key"`
					Tools    []tools.Definition
					Input    []followUpTestItem
				}
				if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&body)) {
					return
				}
				id := r.Header.Get("session-id")
				assert.True(t, generatedid.Valid(generatedid.Session, id))
				assert.Equal(t, id, body.CacheKey)
				assert.NotEqual(t, persisted, id)
				for _, def := range body.Tools {
					assert.NotEqual(t, tools.ExecCommandName, def.Name)
				}
				switch requests.Add(1) {
				case 1:
					ids <- id
					store.recovered.Store(true)
					emitCompletion(w,
						functionCall("shell", tools.ExecCommandName, `{"command":"printf ran > ran","description":"test marker"}`),
						functionCall("read", "read_file", `{"path":"note"}`))
				case 2:
					ids <- id
					outputs := make(map[string]string)
					for _, item := range body.Input {
						if item.Type == "function_call_output" {
							outputs[item.CallID] = item.Output
						}
					}
					assert.Contains(t, outputs["shell"], "persistent session ID could not be resolved")
					assert.Contains(t, outputs["read"], "synthetic note")
					emitCompletion(w, followUpTestAnswer("finished"))
				default:
					t.Error("unexpected Codex request")
					w.WriteHeader(http.StatusBadRequest)
				}
			})
			m.tools = tools.New(workspace)
			reply, err := conversation.New(m, store, key).Reply(ctx, "synthetic message")
			require.NoError(t, err)
			assert.Equal(t, "finished", reply)
			require.Len(t, ids, 2)
			assert.Equal(t, <-ids, <-ids)
			_, err = os.Stat(filepath.Join(workspace, "ran"))
			assert.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

func TestCodexRecoversUnadvertisedCallWithNoTools(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		t.Run(fmt.Sprintf("unavailable session=%t", fallback), func(t *testing.T) {
			posts := 0
			m := syntheticCodex(t, false, func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Tools []tools.Definition
					Input []struct {
						Type, Output string
						CallID       string `json:"call_id"`
					}
				}
				require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				require.Empty(t, body.Tools)
				posts++
				if posts == 1 {
					emitCompletion(w, functionCall("lookup", "read_file", `{}`))
					return
				}
				outputs := make(map[string]string)
				for _, item := range body.Input {
					if item.Type == "function_call_output" {
						outputs[item.CallID] = item.Output
					}
				}
				require.Len(t, outputs, 1)
				require.Contains(t, outputs["lookup"], "tool is not available in this turn")
				emitCompletion(w, followUpTestAnswer("finished"))
			})
			key := conversation.Key{ChatID: 42}
			_, channels := storetest.Open(t, t.TempDir())
			var store conversation.ContextStore = storetest.Bind(t, channels, storetest.TelegramIdentity(key), key).History
			if fallback {
				store = unavailableSessionStore{store}
			}
			got, err := conversation.New(m, store, key).Reply(t.Context(), "fixture")
			require.NoError(t, err)
			require.Equal(t, "finished", got)
			require.Equal(t, 2, posts)
		})
	}
}

func TestCodexSessionIDAcrossConversations(t *testing.T) {
	type request struct {
		sessionID, cacheKey string
		turnState           []string
	}
	requests := make(chan request, 8)
	m := fixtureModel(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			CacheKey string `json:"prompt_cache_key"`
		}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		requests <- request{r.Header.Get("session-id"), body.CacheKey, r.Header.Values(turnStateHeader)}
		w.Header().Set(turnStateHeader, "must-stay-within-this-complete")
		emitCompletion(w, followUpTestAnswer("finished"))
	})
	_, channels := storetest.Open(t, t.TempDir())
	bind := func(key conversation.Key) conversation.ContextStore {
		return storetest.Bind(t, channels, storetest.TelegramIdentity(key), key).History
	}
	firstKey := conversation.Key{ChatID: -1, ThreadID: 10}
	secondKey := conversation.Key{ChatID: -2, ThreadID: 10}
	firstStore := storetest.Bind(t, channels, storetest.TelegramIdentity(firstKey), firstKey).History
	first := conversation.New(m, firstStore, firstKey)
	second := conversation.New(m, bind(secondKey), secondKey)
	readRequest := func() request {
		t.Helper()
		require.Positive(t, len(requests))
		return <-requests
	}
	turn := func(s *conversation.Session) string {
		t.Helper()
		_, err := s.Reply(t.Context(), "synthetic message")
		require.NoError(t, err)
		got := readRequest()
		assert.Empty(t, got.turnState)
		require.True(t, generatedid.Valid(generatedid.Session, got.sessionID))
		assert.Equal(t, got.sessionID, got.cacheKey)
		return got.sessionID
	}
	id, err := firstStore.SessionID(t.Context(), firstKey)
	require.NoError(t, err)
	assert.Equal(t, id, turn(first))
	assert.NotEqual(t, id, turn(second))
	assert.Equal(t, id, turn(first))
	require.NoError(t, first.Reset(t.Context()))
	assert.NotEqual(t, id, turn(first))

	_, err = m.SummarizeDailyMemory(t.Context(), "synthetic transcript", nil)
	require.NoError(t, err)
	assert.Equal(t, request{}, readRequest())

	fallbackKey := conversation.Key{ChatID: -3}
	fallback := conversation.New(m, unavailableSessionStore{bind(fallbackKey)}, fallbackKey)
	assert.NotEqual(t, turn(fallback), turn(fallback))

	bareTurn := func() string {
		t.Helper()
		_, err := summaryTestComplete(t.Context(), m)
		require.NoError(t, err)
		got := readRequest()
		assert.Empty(t, got.turnState)
		assert.NotEmpty(t, got.sessionID)
		assert.Equal(t, got.sessionID, got.cacheKey)
		return got.sessionID
	}
	assert.NotEqual(t, bareTurn(), bareTurn())
	fixedKey := conversation.Key{ChatID: -4}
	fixed := conversation.New(m, fixedSessionStore{bind(fixedKey), fixedSessionID}, fixedKey)
	assert.Equal(t, fixedSessionID, turn(fixed))
	malformed := conversation.New(m, fixedSessionStore{bind(fixedKey), "ses_invalid"}, fixedKey)
	assert.NotEqual(t, turn(malformed), turn(malformed))
}
