package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/feishu"
	"flashclaw/internal/memory"
	"flashclaw/internal/model"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/timers"
	"flashclaw/internal/tools"
	"flashclaw/internal/tracing"
	"flashclaw/internal/workspace"
)

func TestRunPlatformsWaitsForPeerShutdown(t *testing.T) {
	for _, failed := range []string{"feishu", "telegram"} {
		t.Run(failed, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				failure := errors.New("synthetic transport stop")
				cleaning := make(chan struct{})
				allowReturn := make(chan struct{})
				run := func(name string) func(context.Context) error {
					return func(ctx context.Context) error {
						if name == failed {
							return failure
						}
						<-ctx.Done()
						close(cleaning)
						<-allowReturn
						return nil
					}
				}
				done := make(chan error, 1)
				go func() {
					done <- runPlatforms(t.Context(), run("feishu"), run("telegram"))
				}()
				<-cleaning
				synctest.Wait()
				select {
				case err := <-done:
					close(allowReturn)
					t.Error("shared runtime could close before peer cleanup completed")
					require.ErrorIs(t, err, failure)
					return
				default:
				}
				close(allowReturn)
				require.ErrorIs(t, <-done, failure)
			})
		})
	}
}

func TestFeishuStartupToolWiring(t *testing.T) {
	for _, tc := range []struct {
		name     string
		telegram config.Telegram
	}{
		{name: "Feishu only"},
		{name: "coexistence", telegram: config.Telegram{Token: "fixture", ChatID: 1, UserID: 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			layout := workspace.Layout{WorkDir: dir}
			historyPath := filepath.Join(dir, "database", sqlite.Filename)
			cfg := config.Config{OpenViking: fixtureViking,
				Feishu:   &config.Feishu{AppID: "cli_fixture", AppSecret: "fixture", UserOpenID: "ou_actor", BotOpenID: "ou_bot"},
				Telegram: tc.telegram,
				Storage:  config.Storage{DBPath: historyPath},
				Providers: map[string]config.Provider{
					"chat":    {Backend: "openai-compatible", BaseURL: "https://fixture.invalid/v1", APIKey: "fixture"},
					"compact": {Backend: "openai-compatible", BaseURL: "https://compact.invalid/v1", APIKey: "fixture"},
				},
				Model:        config.Model{Ref: "chat/fixture"},
				SummaryModel: &config.Model{Ref: "compact/summary", ReasoningEffort: "low"},
			}
			if tc.telegram.Token != "" {
				cfg.Feishu.GroupChatIDs = []string{"oc_group", "oc_required"}
				cfg.Feishu.GroupNoMentionChatIDs = []string{"oc_group"}
			}
			registry := tools.New(dir)
			recorder := new(tracing.Recorder)
			var feishuCalls, telegramCalls int
			var feishuModel conversation.Model
			var feishuRegistry *tools.Registry
			var feishuStorage *sqlite.Channels
			var telegramProvider turnModels
			var telegramStorage *sqlite.Channels
			var telegramPath string
			feishuReady, telegramReady := make(chan struct{}), make(chan struct{})
			var feishuCutoff, telegramCutoff time.Time
			observeScheduler := func(ctx context.Context, ready chan struct{}, peer <-chan struct{}, cutoff *time.Time) error {
				seen := make(chan time.Time, 1)
				stop, ok := timers.Register(ctx, timers.Source{
					Initial: []timers.Target{{ID: 1, Open: func(context.Context) (timers.Operations, error) {
						return timers.Operations{Recover: func(_ context.Context, at time.Time) ([]int, error) {
							seen <- at
							return nil, nil
						}}, nil
					}}},
					Discover: func(context.Context, time.Time, int64) ([]timers.Target, int64, error) {
						return nil, 0, nil
					},
				})
				if !ok {
					return errors.New("service scheduler missing from platform startup")
				}
				defer stop()
				select {
				case *cutoff = <-seen:
					close(ready)
				case <-ctx.Done():
					return ctx.Err()
				}
				if peer != nil {
					select {
					case <-peer:
					case <-ctx.Done():
						// A peer may exit immediately after announcing readiness.
						select {
						case <-peer:
						default:
							return ctx.Err()
						}
					}
				}
				return nil
			}
			startFeishu := func(ctx context.Context, received config.Feishu, storage *sqlite.Channels, chat conversation.Model, _ *zap.Logger, load func(context.Context) string, skills *tools.Registry, telemetry feishu.Telemetry) error {
				assert.Equal(t, cfg.Feishu.GroupNoMentionChatIDs, received.GroupNoMentionChatIDs)
				assert.Equal(t, version, telemetry.BuildVersion)
				assert.Same(t, recorder, telemetry.Recorder)
				feishuCalls++
				feishuModel, feishuRegistry, feishuStorage = chat, skills, storage
				assert.NotNil(t, load)
				var peer <-chan struct{}
				if tc.telegram.Token != "" {
					peer = telegramReady
				}
				return observeScheduler(ctx, feishuReady, peer, &feishuCutoff)
			}
			startTelegram := func(ctx context.Context, _ *zap.Logger, received config.Config, _ workspace.Layout, models turnModels, storage *sqlite.Channels, path string, _ func(context.Context) string) error {
				assert.Equal(t, tc.telegram, received.Telegram)
				telegramCalls++
				telegramProvider, telegramStorage, telegramPath = models, storage, path
				return observeScheduler(ctx, telegramReady, feishuReady, &telegramCutoff)
			}

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			require.NoDirExists(t, filepath.Dir(historyPath))
			require.NoError(t, runFeishuStartup(ctx, zap.NewNop(), cfg, "fixture prompt", registry, layout, recorder, startFeishu, startTelegram))
			assert.False(t, feishuCutoff.IsZero())
			require.Equal(t, 1, feishuCalls)
			require.Same(t, registry, feishuRegistry)
			require.NotNil(t, feishuStorage)
			require.NoDirExists(t, historyPath+".media")
			require.NoDirExists(t, historyPath+".feishu-images")
			require.FileExists(t, historyPath)
			require.NoDirExists(t, filepath.Join(dir, ".flashclaw-feishu"))
			// Exercise the model actually passed to the Feishu session, not the menu resolver.
			old := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = old })
			var calls []string
			http.DefaultTransport = dispatchTestTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				var req struct {
					Model           string
					ReasoningEffort string `json:"reasoning_effort"`
				}
				err := json.NewDecoder(r.Body).Decode(&req)
				if err != nil {
					return nil, err
				}
				calls = append(calls, r.URL.Hostname()+":"+req.Model+":"+req.ReasoningEffort)
				w := httptest.NewRecorder()
				_, err = io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"fixture answer"}}]}`)
				return w.Result(), err
			})
			_, err := feishuModel.Complete(ctx, []conversation.Message{{Role: "user", Content: "fixture"}})
			require.NoError(t, err)
			summarizer, ok := feishuModel.(conversation.Summarizer)
			require.True(t, ok)
			_, err = summarizer.Summarize(ctx, "compact this fixture")
			require.NoError(t, err)
			require.Equal(t, []string{"fixture.invalid:fixture:", "compact.invalid:summary:low"}, calls)
			bundle, ok := feishuModel.(turnModels)
			require.True(t, ok)
			require.True(t, openAIBaseTools(t, bundle.Model).IsNil(), "Feishu model must rely on turn-bound tools")
			assert.Equal(t, workspace.FeishuPrompt("fixture prompt")+"\n\n"+memory.ChatInstructions, reflect.ValueOf(bundle.Model).Elem().FieldByName("prompt").String())

			if tc.telegram.Token == "" {
				require.Zero(t, telegramCalls)
				return
			}
			require.Equal(t, 1, telegramCalls)
			assert.Equal(t, feishuCutoff, telegramCutoff)
			require.Same(t, feishuStorage, telegramStorage)
			require.Equal(t, historyPath, telegramPath)
			require.FileExists(t, historyPath)
			require.NotSame(t, telegramProvider.Model, bundle.Model)
			base := openAIBaseTools(t, telegramProvider.Model)
			require.False(t, base.IsNil())
			require.Equal(t, reflect.TypeOf(registry), base.Elem().Type())
			require.Equal(t, reflect.ValueOf(registry).Pointer(), base.Elem().Pointer())
		})
	}
}

// Inspect the constructed provider's stored tool set without dispatching inference.
func openAIBaseTools(t *testing.T, chat conversation.Model) reflect.Value {
	t.Helper()
	backend, ok := chat.(*model.OpenAI)
	require.True(t, ok, "expected a real OpenAI-compatible model, got %T", chat)
	base := reflect.ValueOf(backend).Elem().FieldByName("tools")
	require.Equal(t, reflect.Interface, base.Kind())
	return base
}
