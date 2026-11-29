package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"git.wolfogre.com/clawogre/flashclaw/internal/model"
	"git.wolfogre.com/clawogre/flashclaw/internal/telegram"
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, logger); err != nil {
		logger.Error("FlashClaw stopped", "reason", err.Error())
		stop()
		os.Exit(1)
	}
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
	return telegram.Run(ctx, token, chatID, userID, provider, logger)
}
