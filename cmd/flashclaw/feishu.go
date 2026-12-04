package main

import (
	"context"
	"path/filepath"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/feishu"
	"flashclaw/internal/storage/sqlite"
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
	startFeishu func(context.Context, config.Feishu, string, conversation.Model, *zap.Logger, feishu.Memory, *tools.Registry) error,
	startTelegram func(context.Context, *zap.Logger, config.Config, workspace.Layout, turnModels, *sqlite.Store, string, func(context.Context) string) error,
) error {
	promptForFeishu := prompt + `

You are replying in Feishu. Reply in text. When you need a choice, use ask_question and continue after the user answers. Use only the tools offered in this turn.
For the inline smile preview, you may use :feishu-SMILE: on its own or as a separate token bounded by ASCII spaces or the start or end of a single plain-text line. Keep the rest of that line to letters, numbers, ASCII spaces and simple Unicode emoji. Use at most three leading spaces and no tabs. Avoid punctuation, Markdown, code, links, addresses, escapes and other markers in that reply. Prefer ordinary Unicode emoji when using Markdown.
`
	state := filepath.Join(layout.DataDir, "feishu")
	if layout.DataDir == "" {
		state = filepath.Join(layout.WorkDir, ".flashclaw-feishu")
	}

	if err := cfg.Feishu.Validate(); err != nil {
		return err
	}
	var history *sqlite.Store
	var path string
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
		history, path, err = openTelegramHistory(ctx, cfg, layout)
		if err != nil {
			return err
		}
		defer history.Close()
	}

	var sources *feishu.MemorySources
	if cfg.Memory.Enabled {
		startup, cancel := context.WithTimeout(ctx, 5*time.Second)
		sources, err = feishu.OpenMemorySources(startup, state, *cfg.Feishu, logger)
		cancel()
		if err != nil {
			logger.Error("Start Feishu memory sources failed")
		} else {
			defer sources.Close()
		}
	}
	load, stop, collecting := workspaceMemory(ctx, cfg, layout, path, history, providers.summaryModel, logger, recorder, sources)
	defer stop()
	shared := feishu.Memory{Load: load}
	if collecting {
		shared.Sources = sources
	}

	runFeishu := func(runCtx context.Context) error {
		return startFeishu(runCtx, *cfg.Feishu, state, model, logger, shared, registry)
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
