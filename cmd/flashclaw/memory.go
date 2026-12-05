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
	"flashclaw/internal/memory"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/texttokens"
	"flashclaw/internal/tracing"
	"flashclaw/internal/vision"
	"flashclaw/internal/workspace"
)

func workspaceMemory(ctx context.Context, cfg config.Config, layout workspace.Layout, path string, history *sqlite.Store,
	summary summaryModel, logger *zap.Logger, recorder *tracing.Recorder, sources *feishu.History) (func(context.Context) string, func(), bool) {
	withTelegram := sources == nil || telegramConfigured(cfg.Telegram)
	if !cfg.Memory.Enabled {
		if withTelegram {
			disable, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if err := history.DisableEpochs(disable); err != nil {
				logger.Error("Disable workspace memory epochs failed")
			}
		}
		return nil, func() {}, false
	}
	worker, stop, err := startMemory(ctx, layout, path, history, summary, logger, recorder, sources, withTelegram)
	if err != nil {
		logger.Error("Start workspace memory worker failed")
		return func(load context.Context) string {
			return memory.ReadContext(load, layout.WorkDir, layout.DataDir, logger)
		}, func() {}, false
	}
	return worker.Context, stop, true
}

func startMemory(ctx context.Context, layout workspace.Layout, path string, history *sqlite.Store, summary summaryModel,
	logger *zap.Logger, recorder *tracing.Recorder, sources *feishu.History, withTelegram bool) (_ *memory.Worker, _ func(), err error) {
	startup, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	stateRoot := layout.DataDir
	if stateRoot == "" {
		stateRoot = filepath.Join(layout.WorkDir, "data")
	}
	rollups, err := sqlite.Open(startup, filepath.Join(stateRoot, "memory-state", "rollups.sqlite3"))
	if err != nil {
		return nil, nil, fmt.Errorf("open workspace rollup state: %w", err)
	}
	defer func() {
		if err != nil {
			_ = rollups.Close()
		}
	}()

	var source memory.Source
	var advance func(context.Context, int64, int64) error
	options := []memory.Option{memory.WithTextCounter(texttokens.FromModel(summary))}
	if !withTelegram {
		options = append(options, memory.WithoutTelegramQueue())
	} else {
		if err := rollups.ImportMemoryRollups(startup, history); err != nil {
			return nil, nil, err
		}
	}
	reader, err := sqlite.OpenEpochReader(startup, path)
	if err != nil {
		return nil, nil, fmt.Errorf("open workspace memory reader: %w", err)
	}
	defer func() {
		if err != nil {
			_ = reader.Close()
		}
	}()
	if withTelegram {
		source, advance = reader, history.AdvanceEpochMemory
		imageRoot := layout.WorkDir
		if layout.DataDir != "" {
			imageRoot = layout.DataDir
		}
		images := vision.NewStore(imageRoot, history)
		options = append(options, memory.WithDailyImageSummarizer(func(ctx context.Context, input string, imageIDs []string) (string, error) {
			return summary.SummarizeDailyMemoryWithImages(conversation.WithImageStore(ctx, images), input, imageIDs)
		}))
	}
	if sources != nil {
		options = append(options, memory.WithAdditionalEpochs(sources.Pending(reader)))
	}
	worker, err := memory.Open(layout.WorkDir, layout.DataDir, source, advance, summary.SummarizeMemory, logger, options...)
	if err != nil {
		return nil, nil, fmt.Errorf("open workspace memory: %w", err)
	}
	defer func() {
		if err != nil {
			_ = worker.Close()
		}
	}()
	if err := worker.ActivateRollups(startup, rollups, time.Now()); err != nil {
		return nil, nil, fmt.Errorf("activate workspace memory rollups: %w", err)
	}
	if withTelegram {
		if err := history.EnableEpochs(startup, worker.Notify); err != nil {
			return nil, nil, err
		}
	}
	if sources != nil {
		history.EnableFeishuEpochs()
	}
	// Background model requests use the configured service recorder.
	workerCtx, stop := context.WithCancel(recorder.Context(context.Background()))
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.Run(workerCtx)
	}()
	return worker, func() {
		stop()
		<-done
		if worker.Close() != nil {
			logger.Error("Close workspace memory failed")
		}
		_ = reader.Close()
		_ = rollups.Close()
	}, nil
}
