package main

import (
	"context"
	"path/filepath"

	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/config"
	"git.wolfogre.com/clawogre/flashclaw/internal/feishu"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
	"git.wolfogre.com/clawogre/flashclaw/internal/tracing"
	"git.wolfogre.com/clawogre/flashclaw/internal/workspace"
)

func telegramConfigured(cfg config.Telegram) bool {
	return cfg.Token != "" || cfg.ChatID != 0 || cfg.UserID != 0 || len(cfg.GroupChatIDs) != 0
}

func runWithFeishu(ctx context.Context, logger *zap.Logger, cfg config.Config, prompt string, registry *tools.Registry, layout workspace.Layout, recorder *tracing.Recorder) error {
	promptForFeishu := prompt + "\n\nYou are replying in Feishu. Reply in text. In this chat you have no workspace tools or messaging actions."
	state := filepath.Join(layout.DataDir, "feishu")
	if layout.DataDir == "" {
		state = filepath.Join(layout.WorkDir, ".flashclaw-feishu")
	}

	if !telegramConfigured(cfg.Telegram) {
		providers, err := modelsFromConfig(cfg, promptForFeishu, nil, logger, layout)
		if err != nil {
			return err
		}
		return feishu.Run(ctx, *cfg.Feishu, state, providers.Model, logger)
	}

	if err := validateTelegram(cfg.Telegram); err != nil {
		return err
	}
	providers, err := telegramModels(cfg, prompt, registry, logger, layout)
	if err != nil {
		return err
	}
	id, name, _ := config.SplitModelRef(cfg.Model.Ref)
	// Reuse the provider sessions and bind a separate platform prompt and grants.
	model, err := providers.providers[id].newModel(name, cfg.Model, promptForFeishu, nil, logger)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	exit := make(chan error, 1)
	go func() {
		exit <- feishu.Run(ctx, *cfg.Feishu, state, model, logger)
		cancel()
	}()
	telegramErr := runTelegram(ctx, logger, cfg, layout, recorder, providers)
	cancel()
	if feishuErr := <-exit; feishuErr != nil {
		return feishuErr
	}
	return telegramErr
}
