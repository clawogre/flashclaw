package main

import (
	"context"
	"fmt"
	"time"

	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/memory"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite"
	"git.wolfogre.com/clawogre/flashclaw/internal/texttokens"
	"git.wolfogre.com/clawogre/flashclaw/internal/tracing"
	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
	"git.wolfogre.com/clawogre/flashclaw/internal/workspace"
)

func startMemory(ctx context.Context, layout workspace.Layout, path string, history *sqlite.Store, summary summaryModel, logger *zap.Logger, recorder *tracing.Recorder) (*memory.Worker, func(), error) {
	startup, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	reader, err := sqlite.OpenEpochReader(startup, path)
	if err != nil {
		return nil, nil, fmt.Errorf("open workspace memory reader: %w", err)
	}
	imageRoot := layout.DataDir
	if imageRoot == "" {
		imageRoot = layout.WorkDir
	}
	images := vision.NewStore(imageRoot, history)
	summarizeDaily := func(ctx context.Context, input string, imageIDs []string) (string, error) {
		return summary.SummarizeDailyMemoryWithImages(conversation.WithImageStore(ctx, images), input, imageIDs)
	}
	worker, err := memory.Open(layout.WorkDir, layout.DataDir, reader, history.AdvanceEpochMemory, summary.SummarizeMemory, logger,
		memory.WithDailyImageSummarizer(summarizeDaily), memory.WithTextCounter(texttokens.FromModel(summary)))
	if err != nil {
		_ = reader.Close()
		return nil, nil, fmt.Errorf("open workspace memory queue: %w", err)
	}
	if err := worker.ActivateRollups(startup, history, time.Now()); err != nil {
		_ = worker.Close()
		_ = reader.Close()
		return nil, nil, fmt.Errorf("activate workspace memory rollups: %w", err)
	}
	if err := history.EnableEpochs(startup, worker.Notify); err != nil {
		_ = worker.Close()
		_ = reader.Close()
		return nil, nil, err
	}
	// Give the worker its own lifetime and share only the service trace recorder.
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
			logger.Error("Close workspace memory queue failed")
		}
		_ = reader.Close()
	}, nil
}
