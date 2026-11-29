package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"git.wolfogre.com/clawogre/flashclaw/internal/model"
	"git.wolfogre.com/clawogre/flashclaw/internal/model/codex"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite"
	"git.wolfogre.com/clawogre/flashclaw/internal/telegram"
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := dispatch(ctx, logger, os.Args[1:], os.Stdout); err != nil {
		logger.Error("FlashClaw stopped", "reason", err.Error())
		stop()
		os.Exit(1)
	}
}

func dispatch(ctx context.Context, logger *slog.Logger, args []string, out io.Writer) error {
	if len(args) == 0 {
		return run(ctx, logger)
	}
	if len(args) != 1 || args[0] != "login" {
		return errors.New("usage: flashclaw [login]")
	}
	session, err := codexSession()
	if err != nil {
		return err
	}
	err = session.Login(ctx, func(v codex.Verification) error {
		_, err := fmt.Fprintf(out, "Open %s and enter the one-time code %s. Do not share it.\n", v.URL, v.Code)
		return err
	})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, "Codex login completed")
	return err
}

func codexSession() (*codex.Session, error) {
	path := strings.TrimSpace(os.Getenv("FLASHCLAW_CODEX_STATE_DIR"))
	if path == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return nil, errors.New("set FLASHCLAW_CODEX_STATE_DIR or provide a user config directory")
		}
		path = filepath.Join(dir, "flashclaw", "codex")
	}
	return codex.NewSession(path)
}

func run(ctx context.Context, logger *slog.Logger) error {
	token := strings.TrimSpace(os.Getenv("FLASHCLAW_TELEGRAM_TOKEN"))
	if token == "" {
		return errors.New("FLASHCLAW_TELEGRAM_TOKEN is required")
	}
	chatID, err := strconv.ParseInt(strings.TrimSpace(os.Getenv("FLASHCLAW_CHAT_ID")), 10, 64)
	if err != nil || chatID == 0 {
		return errors.New("FLASHCLAW_CHAT_ID must be a non-zero Telegram chat ID")
	}
	userID, err := strconv.ParseInt(strings.TrimSpace(os.Getenv("FLASHCLAW_USER_ID")), 10, 64)
	if err != nil || userID <= 0 {
		return errors.New("FLASHCLAW_USER_ID must be a positive Telegram user ID")
	}
	provider, err := model.NewOpenAI(
		strings.TrimSpace(os.Getenv("FLASHCLAW_MODEL_BASE_URL")),
		strings.TrimSpace(os.Getenv("FLASHCLAW_MODEL")),
		strings.TrimSpace(os.Getenv("FLASHCLAW_MODEL_API_KEY")), nil,
	)
	if err != nil {
		return err
	}
	path, err := historyPath()
	if err != nil {
		return err
	}
	startupCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	history, err := sqlite.Open(startupCtx, path)
	cancel()
	if err != nil {
		return err
	}
	defer history.Close()
	return telegram.Run(ctx, token, chatID, userID, provider, history, logger)
}

func historyPath() (string, error) {
	if configured := strings.TrimSpace(os.Getenv("FLASHCLAW_DB_PATH")); configured != "" {
		return configured, nil
	}
	state := os.Getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(state) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", errors.New("set FLASHCLAW_DB_PATH or provide a home directory")
		}
		state = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(state, "flashclaw", "history.sqlite3"), nil
}
