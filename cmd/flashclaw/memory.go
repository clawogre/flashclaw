package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/memory"
	"flashclaw/internal/storage/sqlite/single"
	"flashclaw/internal/texttokens"
	"flashclaw/internal/tracing"
	"flashclaw/internal/workspace"
)

func startMemory(ctx context.Context, layout workspace.Layout, store *single.Store, root *os.Root, channels *single.Channels, summary summaryModel,
	logger *zap.Logger, recorder *tracing.Recorder) (_ *memory.Worker, _ func(), err error) {
	startup, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	zone, err := workspaceCalendar(startup, store)
	if err != nil {
		return nil, nil, err
	}
	worker, err := memory.Open(layout.WorkDir, layout.DataDir, nil, nil, summary.SummarizeMemory, logger,
		memory.WithoutTelegramQueue(), memory.WithTextCounter(texttokens.FromModel(summary)))
	if err != nil {
		return nil, nil, fmt.Errorf("open workspace memory: %w", err)
	}
	defer func() {
		if err != nil {
			_ = worker.Close()
		}
	}()
	summarize := func(scope single.ScopedIdentity) memory.ScopedImageSummary {
		return func(ctx context.Context, input string, ids []string) (string, error) {
			media, images, err := store.OpenMedia(root, scope.Scope)
			if err != nil {
				return "", err
			}
			defer media.Close()
			return summary.SummarizeDailyMemoryWithImages(conversation.WithImageStore(ctx, images), input, ids)
		}
	}
	if err := worker.ActivateWorkspaceMemory(startup, store, zone, time.Now(), channels.WorkspaceScopes, summarize); err != nil {
		return nil, nil, fmt.Errorf("activate workspace memory: %w", err)
	}
	workerCtx, stop := context.WithCancel(recorder.Context(ctx))
	done := make(chan struct{})
	go func() {
		defer close(done)
		if channels.WaitForConnections(workerCtx) == nil {
			worker.Run(workerCtx)
		}
	}()
	return worker, func() {
		stop()
		<-done
		if worker.Close() != nil {
			logger.Error("Close workspace memory failed")
		}
	}, nil
}

func workspaceCalendar(ctx context.Context, store *single.Store) (string, error) {
	settings, err := store.RollupSettings(ctx)
	if !errors.Is(err, sql.ErrNoRows) {
		return settings.Zone, err
	}
	zone := time.Local.String()
	if zone == "Local" {
		zone = strings.TrimPrefix(os.Getenv("TZ"), ":")
		if zone == "" {
			if path, err := filepath.EvalSymlinks("/etc/localtime"); err == nil {
				_, zone, _ = strings.Cut(path, "/zoneinfo/")
			}
		}
	}
	if zone == "" || zone == "Local" {
		return "", errors.New("workspace memory needs a named local time zone; set TZ to an IANA zone")
	}
	return zone, nil
}
