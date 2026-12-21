package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/workspace"
)

func TestCopilotTopicAndSummaryRouting(t *testing.T) {
	const (
		baseRef    = "base/plain"
		copilotRef = "work/gpt-fixture"
	)
	for _, tc := range []struct {
		name, global string
		override     *config.Model
		want         []string
	}{
		{"topic only", baseRef, nil, []string{"base", "copilot", "base", "base", "base"}},
		{"global default", copilotRef, nil, []string{"copilot", "copilot", "copilot"}},
		{"explicit summary", copilotRef, &config.Model{Ref: baseRef}, []string{"copilot", "base", "base"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			for id, token := range map[string]string{"work": "fixture-work-token", "personal": "fixture-personal-token"} {
				dir := filepath.Join(state, "credentials", "github-copilot", fmt.Sprintf("%x", sha256.Sum256([]byte(id))))
				require.NoError(t, os.MkdirAll(dir, 0700))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "oauth.json"), []byte(fmt.Sprintf(`{"access_token":%q}`, token)), 0600))
			}
			var inference, usageAuth []string
			old := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = old })
			http.DefaultTransport = dispatchTestTransport(func(r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				switch r.URL.String() {
				case "https://api.github.com/copilot_internal/user":
					usageAuth = append(usageAuth, r.Header.Get("Authorization"))
					_, _ = io.WriteString(w, `{"endpoints":{"api":"https://api.individual.githubcopilot.com"},"copilot_plan":"fixture-plan"}`)
				case "https://api.individual.githubcopilot.com/models":
					assert.Equal(t, "Bearer fixture-work-token", r.Header.Get("Authorization"))
					_, _ = io.WriteString(w, `{"data":[{"id":"gpt-fixture","model_picker_enabled":true,"supported_endpoints":["/responses"],"capabilities":{"supports":{"tool_calls":true}}}]}`)
				case "https://api.individual.githubcopilot.com/responses":
					assert.Equal(t, "Bearer fixture-work-token", r.Header.Get("Authorization"))
					if tc.global == baseRef {
						payload, err := io.ReadAll(r.Body)
						require.NoError(t, err)
						assert.Contains(t, string(payload), `"reasoning":{"effort":"Custom-Level"}`)
						assert.Contains(t, string(payload), "prior topic A")
						assert.Contains(t, string(payload), "fixture answer")
						assert.Contains(t, string(payload), "continue topic A")
					}
					inference = append(inference, "copilot")
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"fixture answer"}]}]}}`+"\n\n")
				case "https://base.invalid/v1/chat/completions":
					assert.Equal(t, "Bearer fixture-base-key", r.Header.Get("Authorization"))
					inference = append(inference, "base")
					_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"fixture answer"}}]}`)
				default:
					return nil, errors.New("unexpected fixture request")
				}
				if r.Body != nil {
					_ = r.Body.Close()
				}
				return w.Result(), nil
			})
			cfg := config.Config{
				Providers: map[string]config.Provider{
					"work": {Backend: "github-copilot"}, "personal": {Backend: "github-copilot"},
					"base": {Backend: "openai-compatible", BaseURL: "https://base.invalid/v1", APIKey: "fixture-base-key"},
				},
				Model:        config.Model{Ref: tc.global},
				SummaryModel: tc.override,
			}
			registry, err := modelsFromConfig(cfg, "", nil, nil, workspace.Layout{DataDir: state})
			require.NoError(t, err)
			usage, err := registry.ProviderUsage(t.Context(), "personal")
			require.NoError(t, err)
			assert.Equal(t, "fixture-plan", usage.Plan)
			assert.Equal(t, []string{"Bearer fixture-personal-token"}, usageAuth)
			_, err = registry.ResolveTopicModel(copilotRef, "default")
			require.NoError(t, err)
			assert.Len(t, usageAuth, 1, "saving a choice must not query the account again")
			assert.Empty(t, inference)
			if tc.global == baseRef {
				ctx := t.Context()
				_, channels := storetest.Open(t, t.TempDir())
				a := conversation.Key{ChatID: -10042, ThreadID: 2}
				b := conversation.Key{ChatID: -10042, ThreadID: 3}
				history := storetest.Bind(t, channels, storetest.TelegramIdentity(a), a).History
				other := storetest.Bind(t, channels, storetest.TelegramIdentity(b), b).History
				topic := conversation.New(registry, history, a)
				_, err = topic.Reply(ctx, "prior topic A")
				require.NoError(t, err)
				require.NoError(t, history.SetTopicModel(ctx, a, copilotRef, "Custom-Level"))
				_, err = topic.Reply(ctx, "continue topic A")
				require.NoError(t, err)
				_, err = conversation.New(registry, other, b).Reply(ctx, "topic B")
				require.NoError(t, err)
				bRef, _, err := other.TopicModel(ctx, b)
				require.NoError(t, err)
				assert.Empty(t, bRef)
			} else {
				topic, err := registry.ResolveTopicModel(copilotRef, "default")
				require.NoError(t, err)
				_, err = topic.Complete(t.Context(), []conversation.Message{{Role: "user", Content: "topic context"}})
				require.NoError(t, err)
			}
			_, err = registry.Summarize(t.Context(), "manual or automatic compaction input")
			require.NoError(t, err)
			_, err = registry.SummarizeDailyMemoryWithImages(t.Context(), "daily extraction input", nil)
			require.NoError(t, err)
			assert.Equal(t, tc.global, registry.DefaultModelRef())
			assert.Equal(t, tc.want, inference)
		})
	}
}
