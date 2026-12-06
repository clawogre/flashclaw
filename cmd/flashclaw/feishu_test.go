package main

import (
	"context"
	"database/sql"
	"errors"
	"os"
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
			historyPath := filepath.Join(dir, "telegram", "history.sqlite3")
			cfg := config.Config{
				Feishu:   &config.Feishu{AppID: "cli_fixture", AppSecret: "fixture", UserOpenID: "ou_actor", BotOpenID: "ou_bot"},
				Telegram: tc.telegram,
				Storage:  config.Storage{DBPath: historyPath},
				Providers: map[string]config.Provider{
					"chat": {Backend: "openai-compatible", BaseURL: "https://fixture.invalid/v1", APIKey: "fixture"},
				},
				Model: config.Model{Ref: "chat/fixture"},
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
			var feishuHistory *feishu.History
			var imageRoot string
			var telegramProvider turnModels
			var telegramHistory *sqlite.Store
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
			startFeishu := func(ctx context.Context, received config.Feishu, root string, chat conversation.Model, _ *zap.Logger, history *feishu.History, load func(context.Context) string, skills *tools.Registry, telemetry feishu.Telemetry) error {
				assert.Equal(t, cfg.Feishu.GroupNoMentionChatIDs, received.GroupNoMentionChatIDs)
				assert.Equal(t, version, telemetry.BuildVersion)
				assert.Same(t, recorder, telemetry.Recorder)
				feishuCalls++
				feishuModel, feishuRegistry, feishuHistory, imageRoot = chat, skills, history, root
				assert.Nil(t, load)
				reader, err := sqlite.OpenEpochReader(context.WithoutCancel(ctx), historyPath)
				if !assert.NoError(t, err) {
					return err
				}
				if err := reader.Close(); err != nil {
					return err
				}
				var peer <-chan struct{}
				if tc.telegram.Token != "" {
					peer = telegramReady
				}
				return observeScheduler(ctx, feishuReady, peer, &feishuCutoff)
			}
			startTelegram := func(ctx context.Context, _ *zap.Logger, received config.Config, _ workspace.Layout, models turnModels, history *sqlite.Store, path string, _ func(context.Context) string) error {
				assert.Equal(t, tc.telegram, received.Telegram)
				telegramCalls++
				telegramProvider, telegramHistory, telegramPath = models, history, path
				return observeScheduler(ctx, telegramReady, feishuReady, &telegramCutoff)
			}

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			require.NoError(t, runFeishuStartup(ctx, zap.NewNop(), cfg, "fixture prompt", registry, layout, recorder, startFeishu, startTelegram))
			assert.False(t, feishuCutoff.IsZero())
			require.Equal(t, 1, feishuCalls)
			require.Same(t, registry, feishuRegistry)
			require.NotNil(t, feishuHistory)
			require.Equal(t, historyPath+".feishu-images", imageRoot)
			require.FileExists(t, historyPath)
			require.NoDirExists(t, filepath.Join(dir, ".flashclaw-feishu"))
			require.True(t, openAIBaseTools(t, feishuModel).IsNil(), "Feishu model must rely on turn-bound tools")
			assert.Equal(t, workspace.FeishuPrompt("fixture prompt"), reflect.ValueOf(feishuModel).Elem().FieldByName("prompt").String())

			if tc.telegram.Token == "" {
				require.Zero(t, telegramCalls)
				return
			}
			require.Equal(t, 1, telegramCalls)
			assert.Equal(t, feishuCutoff, telegramCutoff)
			require.NotNil(t, telegramHistory)
			require.Equal(t, historyPath, telegramPath)
			require.FileExists(t, historyPath)
			require.NotSame(t, telegramProvider.Model, feishuModel)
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

func TestFeishuOnlyWorkspaceWorkerBoundaries(t *testing.T) {
	for _, mode := range []string{"enabled", "disabled", "startup failure"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			layout := workspace.Layout{WorkDir: dir, DataDir: filepath.Join(dir, "data")}
			require.NoError(t, os.Mkdir(layout.DataDir, 0700))
			cfg := config.Config{Feishu: &config.Feishu{AppID: "cli_fixture", UserOpenID: "ou_actor"}}
			cfg.Memory.Enabled = mode != "disabled"
			if mode == "startup failure" {
				require.NoError(t, os.WriteFile(filepath.Join(layout.DataDir, "memory-state"), nil, 0600))
			}
			writer, path, err := openMainHistory(ctx, cfg, layout)
			require.NoError(t, err)
			require.Equal(t, filepath.Join(layout.DataDir, "database", "history.sqlite3"), path)
			topic := conversation.Key{ChatID: -100123, ThreadID: 42}
			var telegramEpoch int64
			require.NoError(t, writer.EnableEpochs(ctx, func(id int64) { telegramEpoch = id }))
			stable, err := writer.BeginTurn(ctx, topic, "stable Telegram input")
			require.NoError(t, err)
			require.NoError(t, writer.FinishTurn(ctx, topic, stable, "Telegram reply"))
			require.NoError(t, writer.AdvanceEpochMemory(ctx, telegramEpoch, stable))
			_, err = writer.BeginTurn(ctx, topic, "interrupted Telegram input")
			require.NoError(t, err)
			before, err := writer.Epoch(ctx, telegramEpoch)
			require.NoError(t, err)
			require.NoError(t, writer.Close())

			writer, path, err = openMainHistory(ctx, cfg, layout)
			require.NoError(t, err)
			defer writer.Close()
			modelCfg := config.Config{
				Providers: map[string]config.Provider{
					"summary": {Backend: "openai-compatible", BaseURL: "https://fixture.invalid/v1", APIKey: "fixture"},
				},
				Model: config.Model{Ref: "summary/fixture"},
			}
			logger := zap.NewNop()
			provider, err := modelsFromConfig(modelCfg, "fixture prompt", nil, logger, layout)
			require.NoError(t, err)
			history := feishu.NewHistory(writer, *cfg.Feishu, logger)
			load, stop, collecting := workspaceMemory(ctx, cfg, layout, path, writer, provider.summaryModel, logger, nil, history)
			defer stop()
			require.Equal(t, mode == "enabled", collecting)
			require.Equal(t, mode != "disabled", load != nil)
			tgEpoch, err := writer.Epoch(ctx, telegramEpoch)
			require.NoError(t, err)
			require.Equal(t, before, tgEpoch, "Feishu-only startup must leave Telegram's interrupted work alone")

			scope := sqlite.FeishuScope{AppID: cfg.Feishu.AppID, UserOpenID: cfg.Feishu.UserOpenID, ChatID: "oc_fixture", ChatKind: "p2p"}
			key, err := writer.ResolveFeishuKey(ctx, scope)
			require.NoError(t, err)
			id, err := writer.BeginTurn(ctx, key, "Feishu fixture")
			require.NoError(t, err)
			require.NoError(t, writer.FinishTurn(ctx, key, id, "Feishu reply"))
			source, err := writer.BindFeishuEpochs(ctx, key, scope, func(context.Context, sqlite.FeishuScope) bool { return true })
			require.NoError(t, err)
			_, err = source.NextPendingEpoch(ctx, 0)
			if collecting {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, sql.ErrNoRows)
			}
			require.NoDirExists(t, filepath.Join(layout.DataDir, "queue"))
			require.NoDirExists(t, filepath.Join(layout.DataDir, "feishu"))
		})
	}
}
