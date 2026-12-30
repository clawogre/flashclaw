package codex

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/storetest"
)

func TestCodexFiltersOnlyAcceptedFinalAssistantReply(t *testing.T) {
	const raw = "Here is the report.\n\n" + `<!-- flashclaw:attach {"kind":"document","path":"media/outbound/report.txt"} -->`
	const filtered = "Here is the report."
	for _, tc := range []struct {
		name, role, phase string
		refusal           bool
		emptyOutputEvent  string
		accepted          bool
	}{
		{name: "legacy final", role: "assistant", accepted: true},
		{name: "final phase", role: "assistant", phase: "final_answer", accepted: true},
		{name: "commentary phase", role: "assistant", phase: "commentary"},
		{name: "tool output", role: "tool", phase: "final_answer"},
		{name: "refusal event", role: "assistant", phase: "final_answer", refusal: true},
		{name: "delta without final item", emptyOutputEvent: `{"type":"response.output_text.delta","delta":%q}`},
		{name: "message item done without final output", emptyOutputEvent: `{"type":"response.output_item.done","item":{"id":"msg","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":%q}]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := finalReplyTestModel(t, summaryTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				w := httptest.NewRecorder()
				w.Header().Set("Content-Type", "text/event-stream")
				if tc.refusal {
					summaryTestEvents(w, `{"type":"response.refusal.done","refusal":"Refused"}`)
				}
				if tc.emptyOutputEvent != "" {
					summaryTestEvents(w, fmt.Sprintf(tc.emptyOutputEvent, raw), `{"type":"response.completed","response":{"status":"completed","output":[]}}`)
				} else {
					item := followUpTestAnswer(raw)
					item["role"], item["phase"] = tc.role, tc.phase
					emitCompletion(w, item)
				}
				return w.Result(), nil
			}))
			calls := 0
			ctx := conversation.WithFinalReplyPartsFilter(t.Context(), func(prefix, text string) string {
				if text == "" {
					return prefix
				}
				calls++
				if prefix != "" || text != raw {
					t.Errorf("filter got %q, want final assistant text", text)
				}
				return filtered
			})
			want, wantCalls := raw, 0
			if tc.accepted {
				want, wantCalls = filtered, 1
			}
			got, err := summaryTestComplete(ctx, m)
			if tc.emptyOutputEvent != "" {
				require.ErrorIs(t, err, sseEmptyCompletion)
				require.Empty(t, got)
				require.Zero(t, calls)
				return
			}
			if err != nil || got != want || calls != wantCalls {
				t.Fatalf("completion = %q, %v, filter called %d times, want %q and %d", got, err, calls, want, wantCalls)
			}
		})
	}
}

func finalReplyTestModel(t *testing.T, transport http.RoundTripper) *Model {
	t.Helper()
	state := t.TempDir()
	require.NoError(t, os.Chmod(state, 0700))
	session, err := NewSession(state)
	require.NoError(t, err)
	creds := credentials{Access: mockAccess("fixture"), Refresh: "fixture", Account: "fixture", Expires: time.Now().Add(time.Hour)}
	require.NoError(t, writePrivate(filepath.Join(state, tokenFile), creds))
	session.client.endpoints = endpoints{responses: "https://model.invalid/responses"}
	session.client.http.Transport = transport
	m, err := NewModel(session, "test-model", "System prompt", "")
	require.NoError(t, err)
	return m
}

func TestCodexDeliveryReviewNeverUsesOrPersistsControlFromCommentary(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		commentControl, finalControl bool
		commentOnly, permit          bool
	}{
		{name: "exact final control", finalControl: true, permit: true},
		{name: "commentary cannot approve", commentControl: true},
		{name: "commentary duplicates final decision", commentControl: true, finalControl: true},
		{name: "no final assistant segment", commentControl: true, commentOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			key := conversation.Key{ChatID: 97}
			_, channels := storetest.Open(t, t.TempDir())
			history := storetest.Bind(t, channels, storetest.TelegramIdentity(key), key).History
			review := conversation.NewDeliveryReview([]conversation.LaterDeliveryInput{{
				TurnID: 2, Authored: conversation.AuthoredInput{MessageID: "17", Text: "What is the version?"},
			}})
			evidence := review.Evidence([]conversation.AuthoredInput{{MessageID: "16", Text: "Make a report."}})
			_, line, ok := strings.Cut(evidence, "\n<!-- flashclaw:delivery-review ")
			require.True(t, ok)
			line = "<!-- flashclaw:delivery-review " + line + "\n"
			m := finalReplyTestModel(t, summaryTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				w := httptest.NewRecorder()
				w.Header().Set("Content-Type", "text/event-stream")
				comment := "Report checked.\n\n"
				if tc.commentControl {
					comment = line + comment
				}
				item := followUpTestAnswer(comment)
				item["phase"] = "commentary"
				if tc.commentOnly {
					emitCompletion(w, item)
					return w.Result(), nil
				}
				final := "Report ready."
				if tc.finalControl {
					final = line + final
				}
				last := followUpTestAnswer(final)
				last["phase"] = "final_answer"
				emitCompletion(w, item, last)
				return w.Result(), nil
			}))
			calls, allowed := 0, false
			ctx = conversation.WithFinalReplyPartsFilter(ctx, func(prefix, final string) string {
				calls++
				prefix, final, allowed = review.FilterParts(prefix, final)
				return prefix + final
			})
			reply, err := conversation.New(m, history, key).ReplyWithInput(ctx, conversation.UserInput{Text: "Fixture"})
			require.NoError(t, err)
			require.Equal(t, 1, calls)
			require.Equal(t, tc.permit, allowed)
			want := "Report checked."
			if !tc.commentOnly {
				want += "\n\nReport ready."
			}
			require.Equal(t, want, reply, "visible delivery body must not contain internal control lines")
			state, err := history.LoadContext(ctx, key)
			require.NoError(t, err)
			turns, err := history.OldestTurns(ctx, key, 0, state.LastID, 1)
			require.NoError(t, err)
			require.Len(t, turns, 1)
			require.Equal(t, want, turns[0].Assistant, "stored response must match the clean delivery body")
		})
	}
}
