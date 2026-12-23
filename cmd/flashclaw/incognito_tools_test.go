package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/model/codex"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tools"
)

// The storage mode is controlled independently of prompt selection so this
// test only exercises how the session and providers apply the override.
type incognitoToolsHistory struct {
	*sqlite.TextHistory
	incognito bool
}

func (h *incognitoToolsHistory) SessionPrompt(context.Context, conversation.Key) (string, bool, error) {
	return "", h.incognito, nil
}

func TestIncognitoModelRequestsOmitAllTools(t *testing.T) {
	for _, backend := range []string{"chat-completions", "responses"} {
		t.Run(backend, func(t *testing.T) {
			root := t.TempDir()
			skillDir := filepath.Join(root, "skills", "fixture")
			require.NoError(t, os.MkdirAll(skillDir, 0700))
			const skillDescription = "private fixture skill description"
			require.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: fixture\ndescription: "+skillDescription+"\n---\n# Fixture\n"), 0600))
			registry := tools.New(root)
			store, _ := storetest.Open(t, root)
			key := conversation.Key{ChatID: 42}
			identity := storetest.TelegramIdentity(key)
			authorize := func(_ context.Context, candidate sqlite.Identity) error {
				if candidate != identity {
					return sqlite.ErrNotFound
				}
				return nil
			}
			ctx := tools.WithDoNothing(t.Context(), func(string) { t.Error("unexpected execution of native tool") })
			ctx = tools.WithTelegramTurn(ctx)
			requests := make(chan map[string]json.RawMessage, 3)
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var wire map[string]json.RawMessage
				if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&wire)) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				select {
				case requests <- wire:
				default:
					t.Error("unexpected model request")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if backend == "responses" {
					w.Header().Set("Content-Type", "text/event-stream")
					const completed = `data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}]}}`
					_, err := io.WriteString(w, completed+"\n\n")
					assert.NoError(t, err)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, err := io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}]}`)
				assert.NoError(t, err)
			})
			const defaultPrompt = "normal prompt"
			var provider conversation.Model
			if backend == "responses" {
				server := httptest.NewServer(handler)
				defer server.Close()
				proxy, err := codex.NewLocalProxy(server.URL + "/v1")
				require.NoError(t, err)
				m, err := proxy.NewModel("fixture-model", defaultPrompt, "")
				require.NoError(t, err)
				provider = m.WithTools(registry)
			} else {
				server := httptest.NewTLSServer(handler)
				defer server.Close()
				m, err := model.NewOpenAI(server.URL+"/v1", "fixture-model", "fixture-key", defaultPrompt, server.Client())
				require.NoError(t, err)
				provider = m.WithTools(registry)
			}
			textHistory, err := store.BindTextHistory(ctx, identity, nil, key, authorize, false)
			require.NoError(t, err)
			history := &incognitoToolsHistory{TextHistory: textHistory}
			session := conversation.New(provider, history, key)
			checkRequest := func(incognito bool) {
				t.Helper()
				reply, err := session.Reply(ctx, "hello")
				require.NoError(t, err)
				require.Equal(t, "ok", reply)
				var wire map[string]json.RawMessage
				select {
				case wire = <-requests:
				default:
					t.Fatal("model request was not captured")
				}
				var prompt string
				if backend == "responses" {
					require.NoError(t, json.Unmarshal(wire["instructions"], &prompt))
				} else {
					var messages []struct{ Role, Content string }
					require.NoError(t, json.Unmarshal(wire["messages"], &messages))
					require.NotEmpty(t, messages)
					require.Equal(t, "system", messages[0].Role)
					prompt = messages[0].Content
				}
				if incognito {
					assert.Empty(t, prompt, "an empty incognito prompt still overrides normal mode")
					assert.NotContains(t, wire, "tools")
					assert.NotContains(t, wire, "tool_choice")
					return
				}
				assert.Contains(t, prompt, defaultPrompt)
				assert.Contains(t, prompt, skillDescription)
				assert.Contains(t, string(wire["tools"]), `"name":"load_skill"`)
				assert.Contains(t, string(wire["tools"]), `"name":"do_nothing"`)
			}
			checkRequest(false)
			require.NoError(t, session.Reset(ctx))
			history.incognito = true
			checkRequest(true)
			require.NoError(t, session.Reset(ctx))
			history.incognito = false
			checkRequest(false)
		})
	}
}
