package model

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
)

const (
	fixtureCopilotToken   = "fixture-copilot-secret"
	fixtureCopilotOrigin  = "https://api.individual.githubcopilot.com"
	fixtureCopilotCatalog = `{"data":[
		{"id":"gpt-fixture","model_picker_enabled":true,"supported_endpoints":["/responses"],"capabilities":{"supports":{"streaming":true,"tool_calls":true}}},
		{"id":"claude-fixture","model_picker_enabled":true,"supported_endpoints":["/v1/messages"],"capabilities":{"supports":{"streaming":true,"tool_calls":true},"limits":{"max_output_tokens":4096}}},
		{"id":"gpt-disabled","model_picker_enabled":true,"policy":{"state":"disabled"},"supported_endpoints":["/responses"],"capabilities":{"supports":{"tool_calls":true}}},
		{"id":"picker-unspecified"},
		{"id":"gpt-hidden","model_picker_enabled":false,"supported_endpoints":["/responses"],"capabilities":{"supports":{"tool_calls":true}}},
		{"id":"gpt-chat-only","model_picker_enabled":true,"supported_endpoints":["/chat/completions"],"capabilities":{"supports":{"tool_calls":true}}},
		{"id":"gemini-fixture","model_picker_enabled":true,"supported_endpoints":["/responses"],"capabilities":{"supports":{"tool_calls":true}}}
	]}`
	fixtureCopilotAccount = `{"chat_enabled":true,"endpoints":{"api":"` + fixtureCopilotOrigin + `"},"copilot_plan":"fixture-plan",
		"quota_reset_date_utc":"2027-01-01T00:00:00Z","quota_snapshots":{"premium_interactions":{"percent_remaining":0},"chat":{}}}`
)

type copilotTransport func(*http.Request) (*http.Response, error)

func (f copilotTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func copilotFixtureResponse(status int, media, body string) *http.Response {
	w := httptest.NewRecorder()
	w.Header().Set("Content-Type", media)
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
	return w.Result()
}

func TestCopilotDeviceLoginAndAccountState(t *testing.T) {
	state := filepath.Join(t.TempDir(), "copilot")
	for _, tc := range []struct {
		name, result         string
		showError, wantError error
	}{
		{name: "success", result: `{"access_token":"` + fixtureCopilotToken + `","token_type":"bearer"}`},
		{name: "cancelled", showError: ErrCopilotLoginCancelled, wantError: ErrCopilotLoginCancelled},
		{name: "expired", result: `{"error":"expired_token"}`, wantError: ErrCopilotDeviceExpired},
		{name: "denied", result: `{"error":"access_denied"}`, wantError: ErrCopilotLoginCancelled},
		{name: "not entitled", result: `{"access_token":"fixture-no-access","token_type":"bearer"}`, wantError: ErrCopilotAccessDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				session := NewCopilotSession(state)
				polls := 0
				transport := copilotTransport(func(r *http.Request) (*http.Response, error) {
					assert.Equal(t, "https", r.URL.Scheme)
					payload := ""
					switch r.URL.String() {
					case "https://github.com/login/device/code":
						assert.Empty(t, r.Header.Get("Authorization"))
						require.NoError(t, r.ParseForm())
						assert.Equal(t, "read:user", r.Form.Get("scope"))
						payload = `{"device_code":"fixture-private-code","user_code":"ABCD-EFGH","verification_uri":"https://github.com/login/device","expires_in":60,"interval":1}`
					case "https://github.com/login/oauth/access_token":
						require.NoError(t, r.ParseForm())
						assert.Equal(t, "fixture-private-code", r.Form.Get("device_code"))
						polls++
						payload = tc.result
						if polls == 1 {
							payload = `{"error":"authorization_pending"}`
						}
					case copilotAccountURL:
						if r.Header.Get("Authorization") == "Bearer fixture-no-access" {
							payload = `{"chat_enabled":false}`
						} else {
							assert.Equal(t, "Bearer "+fixtureCopilotToken, r.Header.Get("Authorization"))
							payload = fixtureCopilotAccount
						}
					case fixtureCopilotOrigin + "/models":
						assert.Equal(t, "Bearer "+fixtureCopilotToken, r.Header.Get("Authorization"))
						payload = fixtureCopilotCatalog
					default:
						return nil, errors.New("unexpected fixture request")
					}
					return copilotFixtureResponse(200, "application/json", payload), nil
				})
				session.client.Transport = transport
				if tc.name == "success" {
					_, err := session.DiscoverModels(t.Context())
					require.ErrorIs(t, err, ErrCopilotNotLoggedIn)
				}
				err := session.Login(t.Context(), func(address, code string) error {
					assert.Equal(t, copilotVerificationURL, address)
					assert.Equal(t, "ABCD-EFGH", code)
					return tc.showError
				})
				if tc.wantError != nil {
					require.ErrorIs(t, err, tc.wantError)
					assert.NotContains(t, err.Error(), fixtureCopilotToken)
				} else {
					require.NoError(t, err)
				}
				restarted := NewCopilotSession(state)
				restarted.client.Transport = transport
				entries, err := restarted.DiscoverModels(t.Context())
				require.NoError(t, err)
				assert.Equal(t, []CatalogEntry{{ID: "claude-fixture"}, {ID: "gemini-fixture"}, {ID: "gpt-chat-only"}, {ID: "gpt-disabled"}, {ID: "gpt-fixture"}, {ID: "picker-unspecified"}}, entries)
				account, err := restarted.Usage(t.Context())
				require.NoError(t, err)
				assert.Equal(t, "fixture-plan", account.Plan)
				require.Len(t, account.Groups, 1)
				require.Len(t, account.Groups[0].Windows, 2)
				premium, chat := account.Groups[0].Windows[0], account.Groups[0].Windows[1]
				require.NotNil(t, premium.RemainingPercent)
				assert.Zero(t, *premium.RemainingPercent)
				assert.False(t, premium.Reset.IsZero())
				assert.Nil(t, chat.RemainingPercent)
				assert.True(t, chat.Reset.IsZero())
				info, err := os.Stat(filepath.Join(state, "oauth.json"))
				require.NoError(t, err)
				assert.Equal(t, os.FileMode(0600), info.Mode().Perm())
			})
		})
	}
}

func TestCopilotDuplicateCatalogIDs(t *testing.T) {
	m := copilotCatalogModel{ID: "gpt-fixture", Endpoints: []string{copilotResponsesPath}}
	m.Capabilities.Supports.Tools = true
	hidden, disabled := m, m
	hidden.Picker = new(false)
	disabled.Policy.State = "disabled"
	for _, tc := range []struct {
		name              string
		rows              []copilotCatalogModel
		visible, callable bool
	}{
		{"identical", []copilotCatalogModel{m, m}, true, true},
		{"hidden first", []copilotCatalogModel{hidden, m}, false, false},
		{"hidden last", []copilotCatalogModel{m, hidden}, false, false},
		{"conflicting capability", []copilotCatalogModel{m, disabled}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := copilotAccountAPI{token: fixtureCopilotToken, models: tc.rows}
			_, visible := api.visibleModels()[m.ID]
			assert.Equal(t, tc.visible, visible)
			route := api.inferenceRoute(m.ID)
			assert.Equal(t, tc.callable, route != nil)
			if route != nil {
				assert.Equal(t, copilotResponsesPath, route.endpoint)
			}
		})
	}
}

func TestCopilotInferenceProtocols(t *testing.T) {
	type fixture struct {
		id, path, firstStream, finalStream, toolResult string
	}
	responses := fixture{
		id: "gpt-fixture", path: copilotResponsesPath,
		firstStream: `{"type":"response.output_text.delta","delta":"working"}
{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"earlier","summary":[{"type":"summary_text","text":"first summary"},{"type":"summary_text","text":"next part"}]}}
{"type":"response.reasoning_summary_text.done","item_id":"earlier","summary_index":1,"text":"next part"}
{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":24000,"input_tokens_details":{"cached_tokens":9000},"output_tokens":10},"output":[{"type":"reasoning","encrypted_content":"opaque-fixture","thinking":"unverified proxy text","summary":[{"type":"summary_text","text":"fixture summary\nsecond line"},{"type":"other","text":"unverified summary type"}],"status":"completed"},{"type":"function_call","status":"completed","call_id":"call_1","name":"lookup","arguments":"{}"}]}}`,
		finalStream: `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":24000,"input_tokens_details":{"cached_tokens":9000},"output_tokens":10},"output":[{"type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"fixture answer"}]}]}}`,
		toolResult:  "function_call_output",
	}
	claude := fixture{
		id: "claude-fixture", path: copilotMessagesPath,
		firstStream: `{"type":"message_start","message":{"role":"assistant","usage":{"input_tokens":12000,"cache_read_input_tokens":9000,"cache_creation_input_tokens":3000,"output_tokens":1}}}
{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}}}
{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{"}}
{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"}"}}
{"type":"content_block_stop","index":0}
{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":10}}
{"type":"message_stop"}`,
		finalStream: `{"type":"message_start","message":{"role":"assistant","usage":{"input_tokens":12000,"cache_read_input_tokens":9000,"cache_creation_input_tokens":3000,"output_tokens":1}}}
{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}
{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"fixture preview\nnext line"}}
{"type":"content_block_stop","index":0}
{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}
{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"fixture "}}
{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"answer"}}
{"type":"content_block_stop","index":1}
{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":10}}
{"type":"message_stop"}`,
		toolResult: "tool_result",
	}
	for _, fx := range []fixture{responses, claude} {
		t.Run(fx.id, func(t *testing.T) {
			session := NewCopilotSession(filepath.Join(t.TempDir(), "state"))
			require.NoError(t, session.saveToken(t.Context(), fixtureCopilotToken))
			rounds := 0
			available := true
			session.client.Transport = copilotTransport(func(r *http.Request) (*http.Response, error) {
				assert.Equal(t, "Bearer "+fixtureCopilotToken, r.Header.Get("Authorization"))
				switch r.URL.String() {
				case copilotAccountURL:
					return copilotFixtureResponse(200, "application/json", fixtureCopilotAccount), nil
				case fixtureCopilotOrigin + "/models":
					if !available {
						return copilotFixtureResponse(200, "application/json", `{"data":[]}`), nil
					}
					return copilotFixtureResponse(200, "application/json", fixtureCopilotCatalog), nil
				case fixtureCopilotOrigin + fx.path:
					assert.Equal(t, http.MethodPost, r.Method)
					defer r.Body.Close()
					raw, err := io.ReadAll(r.Body)
					require.NoError(t, err)
					body := string(raw)
					assert.Contains(t, body, fx.id)
					assert.Contains(t, body, "earlier provider reply")
					assert.Contains(t, body, "earlier tool result")
					assert.NotContains(t, body, fixtureCopilotToken)
					assert.Contains(t, body, `"stream":true`)
					if fx.path == copilotMessagesPath {
						assert.Contains(t, body, `"max_tokens":4096`)
						assert.Contains(t, body, `"input_schema"`)
					} else {
						assert.Contains(t, body, `"store":false`)
						assert.NotContains(t, body, "previous_response_id")
					}
					rounds++
					stream := fx.firstStream
					if rounds == 1 {
						assert.Equal(t, "user", r.Header.Get("X-Initiator"))
					} else {
						assert.Equal(t, "agent", r.Header.Get("X-Initiator"))
						assert.Contains(t, body, fx.toolResult)
						if fx.path == copilotResponsesPath {
							assert.Contains(t, body, "opaque-fixture")
						}
						assert.Contains(t, body, "result for {}")
						stream = fx.finalStream
					}
					return copilotFixtureResponse(200, "text/event-stream", "data: "+strings.ReplaceAll(stream, "\n", "\n\ndata: ")+"\n\n"), nil
				default:
					return nil, errors.New("unexpected fixture request")
				}
			})
			model := session.NewModel(fx.id, "fixture instructions")
			stub := &openAIToolStub{}
			model.tools = stub
			earlierResult := "earlier tool result"
			var summaries []string
			ctx := conversation.WithReasoningSummarySink(t.Context(), func(text string) {
				summaries = append(summaries, text)
			})
			core, logs := observer.New(zap.InfoLevel)
			ctx = servicelog.WithLogger(ctx, zap.New(core))
			reply, err := model.Complete(ctx, []conversation.Message{
				{Role: "user", Content: "earlier question"},
				{Role: "assistant", ToolRound: &conversation.ToolRound{Calls: []conversation.RecordedToolCall{
					{ID: "prior_call", Name: "lookup", Arguments: "{}", Result: &earlierResult},
				}}},
				{Role: "assistant", Content: "earlier provider reply"},
				{Role: "user", Content: "continue"},
			})
			require.NoError(t, err)
			assert.Equal(t, "fixture answer", reply)
			assert.Equal(t, []string{"{}"}, stub.calls)
			if fx.path == copilotResponsesPath {
				assert.Equal(t, []string{"first summary\nnext part\nfixture summary\nsecond line"}, summaries)
			} else {
				assert.Equal(t, []string{"fixture preview"}, summaries)
			}
			available = false
			_, err = model.Complete(t.Context(), []conversation.Message{{Role: "user", Content: "retry selected model"}})
			require.ErrorIs(t, err, conversation.ErrTopicModelUnavailable)
			assert.Equal(t, 2, rounds)
			usage := logs.FilterMessage("model token usage").All()
			require.Len(t, usage, 2)
			for _, entry := range usage {
				assert.Equal(t, zap.WarnLevel, entry.Level)
				fields := entry.ContextMap()
				assert.Equal(t, int64(9000), fields["cache_hit_tokens"])
				assert.Equal(t, int64(15000), fields["cache_miss_tokens"])
				assert.Equal(t, int64(24010), fields["total_tokens"])
				assert.Equal(t, 37.5, fields["cache_hit_rate_pct"])
			}
			assert.NotEqual(t, usage[0].ContextMap()["request_id"], usage[1].ContextMap()["request_id"])
		})
	}
}

func TestCopilotUsageIndependentOfLogLevel(t *testing.T) {
	const stream = `data: {"type":"response.in_progress","response":{"usage":{"input_tokens":24000,"input_tokens_details":{"cached_tokens":0}}}}

data: {"type":"response.output_text.delta","delta":"fixture","response":{"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":99}}}}

data: {"type":"response.completed","usage":{"total_tokens":99999},"response":{"status":"completed","usage":{"output_tokens":1},"output":[{"type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"fixture"}]}]}}

`
	for _, level := range []zapcore.Level{zap.InfoLevel, zap.DebugLevel} {
		t.Run(level.String(), func(t *testing.T) {
			core, logs := observer.New(level)
			ctx := servicelog.WithLogger(t.Context(), zap.New(core))
			attempt := servicelog.StartInference(ctx, "github-copilot", "model.complete", "fixture", 0, 0)
			c := copilotInference{endpoint: copilotResponsesPath, token: fixtureCopilotToken}
			_, err := c.readStream(strings.NewReader(stream), nil, false, attempt, nil)
			attempt.Finish("", "", err)
			require.NoError(t, err)
			entries := logs.FilterMessage("model token usage").All()
			require.Len(t, entries, 1)
			assert.Equal(t, zap.WarnLevel, entries[0].Level)
			fields := entries[0].ContextMap()
			assert.Equal(t, int64(24001), fields["total_tokens"])
			assert.Equal(t, int64(24000), fields["cache_miss_tokens"])
			assert.Equal(t, 0.0, fields["cache_hit_rate_pct"])
			assert.Equal(t, map[string]int64{"input_tokens": 24000, "input_tokens_details.cached_tokens": 0, "output_tokens": 1}, fields["provider_token_counts"])
		})
	}
}

func TestCopilotRejectsRedirectAndUntrustedAccountEndpoint(t *testing.T) {
	for _, status := range []int{200, 302, 401, 403, 500} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			session := NewCopilotSession(filepath.Join(t.TempDir(), "state"))
			require.NoError(t, session.saveToken(t.Context(), fixtureCopilotToken))
			requests := 0
			session.client.Transport = copilotTransport(func(r *http.Request) (*http.Response, error) {
				requests++
				assert.Equal(t, copilotAccountURL, r.URL.String())
				resp := copilotFixtureResponse(status, "application/json", `{"endpoints":{"api":"https://untrusted.invalid"},"error":"`+fixtureCopilotToken+`"}`)
				resp.Header.Set("Location", "https://untrusted.invalid/"+fixtureCopilotToken)
				return resp, nil
			})
			_, err := session.DiscoverModels(t.Context())
			require.ErrorIs(t, err, ErrCopilotCatalog)
			assert.NotContains(t, err.Error(), fixtureCopilotToken)
			assert.NotContains(t, err.Error(), "untrusted.invalid")
			assert.Equal(t, 1, requests)
			switch status {
			case 401:
				assert.ErrorIs(t, err, ErrCopilotLoginExpired)
			case 403:
				assert.ErrorIs(t, err, ErrCopilotAccessDenied)
			}
		})
	}
}

func TestCopilotKeepsLongPublicSummaryPart(t *testing.T) {
	// A single verified public summary_text part beyond the old 16 KiB cap must
	// survive in full; the 16 MiB stream limit is the real safety bound, and the
	// display layer does the bounded splitting.
	body := "HEAD标记" + strings.Repeat("甲", 18*1024) + "TAIL标记"
	require.Greater(t, len(body), 16<<10)
	event := `{"type":"response.completed","response":{"status":"completed","output":[{"type":"reasoning","status":"completed","summary":[{"type":"summary_text","text":` +
		strconv.Quote(body) +
		`}]},{"type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"final answer"}]}]}}`
	wire := copilotSSE(event)
	backend := &copilotInference{endpoint: copilotResponsesPath, token: fixtureCopilotToken}
	choice, err := backend.readStream(strings.NewReader(wire), nil, false, nil, nil)
	require.NoError(t, err)
	require.NotEmpty(t, choice.publicSummary)
	assert.Equal(t, body, choice.publicSummary, "long public summary must not be dropped or clipped")
	assert.True(t, strings.HasPrefix(choice.publicSummary, "HEAD标记"))
	assert.True(t, strings.HasSuffix(choice.publicSummary, "TAIL标记"))
	assert.Equal(t, 18*1024, strings.Count(choice.publicSummary, "甲"))

	// Credential filtering still gates an otherwise valid long part.
	leak := `{"type":"response.completed","response":{"status":"completed","output":[{"type":"reasoning","status":"completed","summary":[{"type":"summary_text","text":` +
		strconv.Quote(strings.Repeat("x", 17*1024)+fixtureCopilotToken) +
		`}]},{"type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"final answer"}]}]}}`
	blocked, err := backend.readStream(strings.NewReader(copilotSSE(leak)), nil, false, nil, nil)
	require.NoError(t, err)
	assert.NotContains(t, blocked.publicSummary, fixtureCopilotToken)
}
