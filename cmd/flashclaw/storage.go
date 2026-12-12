package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/config"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/workspace"
)

func historyPath(cfg config.Storage, dataDir string) (string, error) {
	if configured := strings.TrimSpace(cfg.DBPath); configured != "" {
		return configured, nil
	}
	if dataDir != "" {
		return filepath.Join(dataDir, "database", sqlite.Filename), nil
	}
	state := os.Getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(state) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", errors.New("set storage.db_path or provide a home directory")
		}
		state = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(state, "flashclaw", sqlite.Filename), nil
}

func serviceDatabasePath(cfg config.Storage, layout workspace.Layout) (string, error) {
	path, err := historyPath(cfg, layout.DataDir)
	if err != nil {
		return "", err
	}
	if filepath.Base(path) != sqlite.Filename {
		return "", fmt.Errorf("storage.db_path must point to %s; see docs/sqlite-cutover.md for fresh initialization", sqlite.Filename)
	}
	return filepath.Abs(path)
}

func createStorage(ctx context.Context, path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("create workspace database directory: %w", err)
	}
	return sqlite.CreateFresh(ctx, path)
}

func openStorage(ctx context.Context, cfg config.Storage, layout workspace.Layout) (_ *sqlite.Store, _ *os.Root, _ string, result error) {
	path, err := serviceDatabasePath(cfg, layout)
	if err != nil {
		fields := []zap.Field{zap.String("stage", "resolve_path"), zap.String("outcome", "failed"), zap.Error(err)}
		if configured := strings.TrimSpace(cfg.DBPath); configured != "" {
			fields = append(fields, zap.String("configured_db_path", configured))
		}
		servicelog.Debug(ctx, "workspace database startup finished", fields...)
		return nil, nil, "", err
	}
	started := time.Now()
	stage := "database_open"
	defer func() {
		outcome := "ready"
		if result != nil {
			outcome = "failed"
		}
		servicelog.Debug(ctx, "workspace database startup finished", zap.String("db_path", path),
			zap.String("stage", stage), zap.String("outcome", outcome), zap.Duration("elapsed", time.Since(started)), zap.Error(result))
	}()
	_, inspectErr := os.Lstat(path)
	source := "existing"
	switch {
	case errors.Is(inspectErr, os.ErrNotExist):
		source = "initialize_missing"
	case inspectErr != nil:
		source = "inspection_failed"
	}
	servicelog.Debug(ctx, "workspace database startup selected", zap.String("db_path", path),
		zap.String("source", source), zap.Error(inspectErr))
	if source == "initialize_missing" {
		stage = "initialize"
		startup, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := createStorage(startup, path)
		cancel()
		if err != nil {
			return nil, nil, "", fmt.Errorf("initialize workspace database: %w (see docs/sqlite-cutover.md)", err)
		}
		servicelog.Debug(ctx, "workspace database initialization published", zap.String("db_path", path))
		stage = "database_open"
	}
	// Upgrading an existing database can take longer than a startup probe.
	// Keep the service context so an explicit stop can still cancel migration.
	store, err := sqlite.OpenExisting(ctx, path)
	if err != nil {
		return nil, nil, "", fmt.Errorf("open workspace database: %w (see docs/sqlite-cutover.md)", err)
	}
	stage = "media_root"
	mediaPath := path + ".media"
	root, err := openPrivateDirectory(mediaPath)
	if errors.Is(err, os.ErrNotExist) {
		stage = "complete"
		return store, nil, path, nil
	}
	if err != nil {
		_ = store.Close()
		return nil, nil, "", fmt.Errorf("open workspace media root: %w", err)
	}
	stage = "complete"
	return store, root, path, nil
}

func openPrivateDirectory(path string) (*os.Root, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("directory must be real and private")
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	actual, err := root.Stat(".")
	if err != nil || !os.SameFile(info, actual) {
		_ = root.Close()
		return nil, errors.New("directory was replaced")
	}
	return root, nil
}
