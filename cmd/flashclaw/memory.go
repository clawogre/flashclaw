package main

import (
	"context"
	"fmt"
	"time"

	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/memory"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite"
)

func startMemory(ctx context.Context, workspace, path string, history *sqlite.Store, summary summaryModel, logger *zap.Logger) (*memory.Worker, func(), error) {
	startup, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	reader, err := sqlite.OpenEpochReader(startup, path)
	if err != nil {
		return nil, nil, fmt.Errorf("open workspace memory reader: %w", err)
	}
	worker, err := memory.Open(workspace, reader, history.AdvanceEpochMemory, summary.SummarizeMemory, logger)
	if err != nil {
		_ = reader.Close()
		return nil, nil, fmt.Errorf("open workspace memory queue: %w", err)
	}
	if err := history.EnableEpochs(startup, worker.Notify); err != nil {
		_ = worker.Close()
		_ = reader.Close()
		return nil, nil, err
	}
	// Keep the service lifetime but do not export these background payloads.
	workerCtx, stop := context.WithCancel(context.Background())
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
