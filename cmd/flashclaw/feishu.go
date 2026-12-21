package main

import (
	"context"

	"go.uber.org/zap"

	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/feishu"
	"flashclaw/internal/memory"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/tools"
	"flashclaw/internal/tracing"
	"flashclaw/internal/workspace"
)

func telegramConfigured(cfg config.Telegram) bool {
	return cfg.Token != "" || cfg.ChatID != 0 || cfg.UserID != 0 || len(cfg.GroupChatIDs) != 0
}

func runWithFeishu(ctx context.Context, logger *zap.Logger, cfg config.Config, prompt string, registry *tools.Registry, layout workspace.Layout, recorder *tracing.Recorder) error {
	return runFeishuStartup(ctx, logger, cfg, prompt, registry, layout, recorder, feishu.RunScoped, serveTelegram)
}

func runFeishuStartup(ctx context.Context, logger *zap.Logger, cfg config.Config, prompt string, registry *tools.Registry, layout workspace.Layout, recorder *tracing.Recorder,
	startFeishu func(context.Context, config.Feishu, *sqlite.Channels, conversation.Model, *zap.Logger, func(context.Context) string, *tools.Registry, feishu.Telemetry) error,
	startTelegram telegramStartup,
) error {
	promptForFeishu := workspace.FeishuPrompt(prompt) + "\n\n" + memory.ChatInstructions
	if err := cfg.Feishu.Validate(); err != nil {
		return err
	}
	var providers turnModels
	var err error
	withTelegram := telegramConfigured(cfg.Telegram)
	if withTelegram {
		if err := validateTelegram(cfg.Telegram); err != nil {
			return err
		}
		providers, err = telegramModels(cfg, prompt, registry, logger, layout)
	} else {
		providers, err = modelsFromConfig(cfg, promptForFeishu, nil, logger, layout)
	}
	if err != nil {
		return err
	}
	model := providers.Model
	if withTelegram {
		id, name, _ := config.SplitModelRef(cfg.Model.Ref)
		// Reuse provider sessions with a separate prompt and grants.
		model, err = providers.providers[id].newModel(name, cfg.Model, promptForFeishu, nil, logger, providers.chatTokenBudget)
		if err != nil {
			return err
		}
	}
	feishuModels := providers
	feishuModels.Model, feishuModels.prompt, feishuModels.registry = model, promptForFeishu, nil
	platforms := 1
	if withTelegram {
		platforms++
	}
	return withStorage(ctx, logger, cfg, layout, recorder, providers.memoryModel, registry, platforms,
		func(ctx context.Context, storage *sqlite.Channels, path string, load func(context.Context) string) error {
			runFeishu := func(runCtx context.Context) error {
				return startFeishu(runCtx, *cfg.Feishu, storage, feishuModels, logger, load, registry, feishu.Telemetry{Recorder: recorder, BuildVersion: version, ModelMenus: feishuModels})
			}
			if !withTelegram {
				return runFeishu(ctx)
			}
			return runPlatforms(ctx, runFeishu, func(runCtx context.Context) error {
				return startTelegram(runCtx, logger, cfg, layout, providers, storage, path, load)
			})
		})
}

// runPlatforms joins both transports before the caller closes shared storage.
func runPlatforms(ctx context.Context, runFeishu, runTelegram func(context.Context) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	ctx, closeService := conversation.ShareServiceShutdown(ctx)
	defer closeService()
	exit := make(chan error, 1)
	go func() {
		err := runFeishu(ctx)
		cancel(conversation.ErrTransportStopped)
		exit <- err
	}()
	telegramErr := runTelegram(ctx)
	cancel(conversation.ErrTransportStopped)
	if feishuErr := <-exit; feishuErr != nil {
		return feishuErr
	}
	return telegramErr
}
