package codex

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
)

func TestCodexQuestionIsTerminal(t *testing.T) {
	const valid = `{"question":"Choose topics","options":[{"text":"Weather","recommended":true},{"text":"News"}],"mode":"multi"}`
	const display = "Choose topics\n\n1. Weather\n2. News"
	const endpoint = "https://model.invalid/responses"
	for _, tc := range []struct {
		name, firstArgs, toolError string
		wantErr                    error
		unavailable                bool
	}{
		{name: "mixed batch", firstArgs: valid},
		{name: "invalid argument JSON", firstArgs: `{oops`, wantErr: toolCallInvalid},
		{name: "non-object arguments", firstArgs: `[]`, wantErr: toolCallInvalid},
		{name: "invalid mode then correction", firstArgs: `{"question":"Choose topics","options":["Weather","News"],"mode":"maybe"}`, toolError: "mode must be single or multi"},
		{name: "unavailable", firstArgs: valid, wantErr: toolUnavailable, unavailable: true},
		{name: "invalid arguments take priority over unavailable", firstArgs: `[]`, wantErr: toolCallInvalid, unavailable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := filepath.Join(t.TempDir(), "state")
			session, err := NewSession(state)
			require.NoError(t, err)
			require.NoError(t, os.Mkdir(state, 0700))
			creds := credentials{Access: mockAccess("test-account"), Refresh: "test-refresh", Account: "test-account", Expires: time.Now().Add(time.Hour)}
			require.NoError(t, writePrivate(filepath.Join(state, tokenFile), creds))
			requests := 0
			session.client.endpoints = endpoints{auth: "https://model.invalid", responses: endpoint}
			session.client.http.Transport = summaryTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				if r.URL.String() != endpoint || r.Header.Get("Authorization") != "Bearer "+creds.Access {
					t.Fatal("unexpected model endpoint or OAuth token")
				}
				var req struct {
					Tools []tools.Definition
					Input []map[string]any
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Fatal(err)
				}
				var names []string
				for _, def := range req.Tools {
					names = append(names, def.Name)
				}
				want := []string{"read_file", "ask_question"}
				if tc.unavailable {
					want = want[:1]
				}
				if !slices.Equal(names, want) {
					t.Fatalf("advertised %v, want %v", names, want)
				}
				rec := httptest.NewRecorder()
				requests++
				switch requests {
				case 1:
					items := []map[string]any{followUpTestAnswer("duplicate prose"), functionCall("before", "read_file", `{}`), functionCall("question", "ask_question", tc.firstArgs)}
					if !tc.unavailable {
						items = append(items, functionCall("after", "read_file", `{"path":"example"}`))
					}
					emitCompletion(rec, items...)
				case 2:
					if tc.toolError == "" || len(req.Input) != 8 {
						t.Fatalf("unexpected tool continuation: %+v", req.Input)
					}
					if call := req.Input[3]; call["type"] != "function_call" || call["call_id"] != "question" || call["arguments"] != tc.firstArgs {
						t.Fatalf("continuation lost the original question call: %+v", call)
					}
					for i, want := range []struct{ id, output string }{
						{"before", tools.SkippedForTerminal}, {"question", tc.toolError}, {"after", tools.SkippedForTerminal},
					} {
						got := req.Input[5+i]
						output, _ := got["output"].(string)
						if got["type"] != "function_call_output" || got["call_id"] != want.id || !strings.Contains(output, want.output) {
							t.Errorf("unexpected tool result: %+v", got)
						}
					}
					emitCompletion(rec, functionCall("corrected", "ask_question", valid))
				default:
					t.Fatal("a staged question caused another model request")
				}
				return rec.Result(), nil
			})
			m, err := NewModel(session, "test-model", "Test prompt", "")
			require.NoError(t, err)
			stub := &countTool{}
			m.tools = stub
			ctx := t.Context()
			ctx = conversation.WithFinalReplyFilter(ctx, func(text string) string {
				t.Error("terminal question entered the final reply filter")
				return text
			})
			staged := 0
			if !tc.unavailable {
				ctx = tools.WithTelegramQuestion(ctx, func(q tools.TelegramQuestion) string {
					staged++
					if q.Text != "Choose topics" || q.Mode != tools.QuestionMulti || !slices.Equal(q.Options, []tools.QuestionOption{{Text: "Weather", Recommended: true}, {Text: "News"}}) {
						t.Errorf("staged %+v", q)
					}
					return display
				})
			}
			got, err := summaryTestComplete(ctx, m)
			if stub.invocations.Load() != 0 {
				t.Fatal("a sibling tool executed")
			}
			if tc.wantErr != nil {
				if got != "" || !errors.Is(err, tc.wantErr) || requests != 1 || staged != 0 {
					t.Fatalf("reply=%q err=%v requests=%d staged=%d, want only %v", got, err, requests, staged, tc.wantErr)
				}
				return
			}
			wantRequests := 1
			if tc.toolError != "" {
				wantRequests++
			}
			if got != display || err != nil || requests != wantRequests || staged != 1 {
				t.Fatalf("reply=%q err=%v requests=%d staged=%d", got, err, requests, staged)
			}
		})
	}
}
