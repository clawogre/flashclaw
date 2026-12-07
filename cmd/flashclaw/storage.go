package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"flashclaw/internal/config"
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

func initStorage(ctx context.Context, cfg config.Storage, layout workspace.Layout) error {
	path, err := serviceDatabasePath(cfg, layout)
	if err != nil {
		return err
	}
	startup, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return createStorage(startup, path)
}

func createStorage(ctx context.Context, path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("create workspace database directory: %w", err)
	}
	return sqlite.CreateFresh(ctx, path)
}

func openStorage(ctx context.Context, cfg config.Storage, layout workspace.Layout) (*sqlite.Store, *os.Root, string, error) {
	path, err := serviceDatabasePath(cfg, layout)
	if err != nil {
		return nil, nil, "", err
	}
	startup, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		if err := createStorage(startup, path); err != nil {
			return nil, nil, "", fmt.Errorf("initialize workspace database: %w (see docs/sqlite-cutover.md)", err)
		}
	}
	store, err := sqlite.OpenExisting(startup, path)
	if err != nil {
		return nil, nil, "", fmt.Errorf("open workspace database: %w (see docs/sqlite-cutover.md)", err)
	}
	mediaPath := path + ".media"
	if _, err := os.Lstat(mediaPath); errors.Is(err, os.ErrNotExist) {
		hasMedia, err := store.HasMedia(startup)
		if err != nil || hasMedia {
			_ = store.Close()
			if err != nil {
				return nil, nil, "", fmt.Errorf("check workspace media references: %w", err)
			}
			return nil, nil, "", errors.New("workspace database references media but its media directory is missing")
		}
	}
	root, err := openPrivateDirectory(mediaPath)
	if err != nil {
		_ = store.Close()
		return nil, nil, "", fmt.Errorf("open workspace media root: %w", err)
	}
	return store, root, path, nil
}

func openPrivateDirectory(path string) (*os.Root, error) {
	if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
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
