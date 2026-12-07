package main

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/feishu"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/timers"
	"flashclaw/internal/tools"
	"flashclaw/internal/tracing"
	"flashclaw/internal/workspace"
)

func telegramConfigured(cfg config.Telegram) bool {
	return cfg.Token != "" || cfg.ChatID != 0 || cfg.UserID != 0 || len(cfg.GroupChatIDs) != 0
}

func runWithFeishu(ctx context.Context, logger *zap.Logger, cfg config.Config, prompt string, registry *tools.Registry, layout workspace.Layout, recorder *tracing.Recorder) error {
	return runFeishuStartup(ctx, logger, cfg, prompt, registry, layout, recorder, feishu.Run, serveTelegram)
}

func runFeishuStartup(ctx context.Context, logger *zap.Logger, cfg config.Config, prompt string, registry *tools.Registry, layout workspace.Layout, recorder *tracing.Recorder,
	startFeishu func(context.Context, config.Feishu, string, conversation.Model, *zap.Logger, *feishu.History, func(context.Context) string, *tools.Registry, feishu.Telemetry) error,
	startTelegram func(context.Context, *zap.Logger, config.Config, workspace.Layout, turnModels, *sqlite.Store, string, func(context.Context) string) error,
) error {
	promptForFeishu := workspace.FeishuPrompt(prompt)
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
		model, err = providers.providers[id].newModel(name, cfg.Model, promptForFeishu, nil, logger)
		if err != nil {
			return err
		}
	}
	feishuModels := providers
	feishuModels.Model, feishuModels.prompt, feishuModels.registry = model, promptForFeishu, nil
	history, path, err := openMainHistory(ctx, cfg, layout)
	if err != nil {
		return err
	}
	defer history.Close()
	absolute, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("resolve Feishu image directory: %w", err)
	}
	shared := feishu.NewHistory(history, *cfg.Feishu, logger)
	load, stop, _ := workspaceMemory(ctx, cfg, layout, path, history, providers.summaryModel, logger, recorder, shared)
	defer stop()

	ctx, stopTimers := timers.WithScheduler(ctx, time.Now(), logger)
	defer stopTimers()
	runFeishu := func(runCtx context.Context) error {
		return startFeishu(runCtx, *cfg.Feishu, absolute+".feishu-images", model, logger, shared, load, registry, feishu.Telemetry{Recorder: recorder, BuildVersion: version, ModelMenus: feishuModels})
	}
	if !withTelegram {
		return runFeishu(ctx)
	}
	return runPlatforms(ctx, runFeishu, func(runCtx context.Context) error {
		return startTelegram(runCtx, logger, cfg, layout, providers, history, path, load)
	})
}

// runPlatforms joins both transports before the caller closes shared storage.
func runPlatforms(ctx context.Context, runFeishu, runTelegram func(context.Context) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	exit := make(chan error, 1)
	go func() {
		err := runFeishu(ctx)
		cancel()
		exit <- err
	}()
	telegramErr := runTelegram(ctx)
	cancel()
	if feishuErr := <-exit; feishuErr != nil {
		return feishuErr
	}
	return telegramErr
}
