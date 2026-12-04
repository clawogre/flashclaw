package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"git.wolfogre.com/clawogre/flashclaw/internal/config"
	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/memory"
	"git.wolfogre.com/clawogre/flashclaw/internal/model/codex"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite"
	"git.wolfogre.com/clawogre/flashclaw/internal/telegram"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
	"git.wolfogre.com/clawogre/flashclaw/internal/tracing"
	"git.wolfogre.com/clawogre/flashclaw/internal/workspace"
)

func newLogger(out io.Writer) *zap.Logger {
	encoder := zap.NewProductionEncoderConfig()
	encoder.EncodeTime = zapcore.RFC3339NanoTimeEncoder
	return zap.New(zapcore.NewCore(zapcore.NewJSONEncoder(encoder), zapcore.Lock(zapcore.AddSync(out)), zap.InfoLevel))
}

func main() {
	logger := newLogger(os.Stderr)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := dispatch(ctx, logger, os.Args[1:], os.Stdout); err != nil {
		logger.Error("FlashClaw stopped", zap.String("reason", err.Error()))
		stop()
		os.Exit(1)
	}
}

const usage = "usage: flashclaw [--workspace dir] [--data-dir dir] [login [provider-id]] | flashclaw --version"

func dispatch(ctx context.Context, logger *zap.Logger, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("flashclaw", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	dir := flags.String("workspace", ".", "workspace directory")
	data := flags.String("data-dir", "", "private runtime data directory")
	showVersion := flags.Bool("version", false, "print the build version and exit")
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		_, err := fmt.Fprintln(out, usage)
		return err
	} else if err != nil {
		return errors.New(usage)
	}
	if *showVersion {
		if flags.NArg() != 0 {
			return errors.New(usage)
		}
		_, err := fmt.Fprintf(out, "flashclaw %s (commit %s)\n", version, buildCommit())
		return err
	}
	if flags.NArg() > 2 || (flags.NArg() != 0 && flags.Arg(0) != "login") {
		return errors.New(usage)
	}
	if *dir == "" {
		return errors.New("--workspace requires a non-empty directory")
	}
	layout, err := workspace.ResolveLayout(*dir, *data)
	if err != nil {
		return err
	}
	cfg, err := config.Load(layout.ConfigPath(config.DefaultPath))
	if err != nil {
		return err
	}
	if layout.DataDir != "" && strings.TrimSpace(cfg.Codex.StateDir) == "" {
		cfg.Codex.StateDir = filepath.Join(layout.DataDir, "credentials", "codex")
	}
	if flags.NArg() == 2 {
		id := flags.Arg(1)
		session, err := copilotSession(id, cfg.Providers[id], layout)
		if err != nil {
			return err
		}
		if err := session.Login(ctx, func(address, code string) error {
			_, err := fmt.Fprintf(out, "Open %s and enter the one-time code %s. Do not share it.\n", address, code)
			return err
		}); err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, "GitHub Copilot login completed")
		return err
	}
	if flags.NArg() == 1 {
		return login(ctx, cfg.Codex, out)
	}
	prompt, err := workspace.ReadDefaultPrompt(layout.WorkDir)
	if err != nil {
		return err
	}
	var recorder *tracing.Recorder
	if cfg.Feishu == nil || telegramConfigured(cfg.Telegram) {
		recorder, err = tracing.NewWithData(cfg.Tracing, layout.WorkDir, layout.DataDir, version, logger, nil)
		if err != nil {
			return err
		}
		defer recorder.Close()
		ctx = recorder.Context(ctx)
	}
	registry := tools.NewWithData(layout.WorkDir, layout.DataDir)
	prompt += layout.DataInstructions()
	logger.Info("Starting FlashClaw", zap.String("version", version), zap.String("commit", buildCommit()))
	return run(ctx, logger, cfg, prompt, registry, layout, recorder)
}

func login(ctx context.Context, cfg config.Codex, out io.Writer) error {
	session, err := codexSession(cfg)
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

func codexSession(cfg config.Codex) (*codex.Session, error) {
	path := strings.TrimSpace(cfg.StateDir)
	if path == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return nil, errors.New("set codex.state_dir or provide a user config directory")
		}
		path = filepath.Join(dir, "flashclaw", "codex")
	}
	if !filepath.IsAbs(path) {
		return nil, errors.New("codex.state_dir must be an absolute path")
	}
	return codex.NewSession(path)
}

func run(ctx context.Context, logger *zap.Logger, cfg config.Config, prompt string, registry *tools.Registry, layout workspace.Layout, recorder *tracing.Recorder) error {
	if cfg.Feishu != nil {
		return runWithFeishu(ctx, logger, cfg, prompt, registry, layout, recorder)
	}
	if err := validateTelegram(cfg.Telegram); err != nil {
		return err
	}
	provider, err := telegramModels(cfg, prompt, registry, logger, layout)
	if err != nil {
		return err
	}
	return runTelegram(ctx, logger, cfg, layout, recorder, provider)
}

func validateTelegram(cfg config.Telegram) error {
	token := strings.TrimSpace(cfg.Token)
	if token == "" || strings.ContainsAny(token, "\r\n") {
		return errors.New("telegram.token must be a non-empty single line")
	}
	if cfg.ChatID == 0 {
		return errors.New("telegram.chat_id must be a non-zero Telegram chat ID")
	}
	if cfg.UserID <= 0 {
		return errors.New("telegram.user_id must be a positive Telegram user ID")
	}
	return nil
}

func telegramModels(cfg config.Config, prompt string, registry *tools.Registry, logger *zap.Logger, layout workspace.Layout) (turnModels, error) {
	prompt = workspace.TelegramPrompt(prompt)
	if cfg.Memory.Enabled {
		prompt += "\n\n" + memory.ChatInstructions
	}
	return modelsFromConfig(cfg, prompt, registry, logger, layout)
}

func runTelegram(ctx context.Context, logger *zap.Logger, cfg config.Config, layout workspace.Layout, recorder *tracing.Recorder, provider turnModels) error {
	path, err := historyPath(cfg.Storage, layout.DataDir)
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
	if cfg.Memory.Enabled {
		worker, closeWorker, err := startMemory(ctx, layout, path, history, provider.summaryModel, logger, recorder)
		if err != nil {
			logger.Error("Start workspace memory worker failed")
			ctx = conversation.WithWorkspaceMemory(ctx, func(load context.Context) string {
				return memory.ReadContext(load, layout.WorkDir, layout.DataDir, logger)
			})
		} else {
			defer closeWorker()
			ctx = conversation.WithWorkspaceMemory(ctx, worker.Context)
		}
	} else {
		disable, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := history.DisableEpochs(disable); err != nil {
			logger.Error("Disable workspace memory epochs failed")
		}
	}
	chatIDs := append([]int64{cfg.Telegram.ChatID}, cfg.Telegram.GroupChatIDs...)
	ctx = telegram.WithRecoveryDirectory(ctx, path+".telegram-recovery", cfg.Telegram.UserID)
	return telegram.Run(telegram.WithBuildVersion(ctx, version), strings.TrimSpace(cfg.Telegram.Token), chatIDs, cfg.Telegram.UserID, provider, history, logger, layout.WorkDir, layout.DataDir)
}

func historyPath(cfg config.Storage, dataDir string) (string, error) {
	if configured := strings.TrimSpace(cfg.DBPath); configured != "" {
		return configured, nil
	}
	if dataDir != "" {
		return filepath.Join(dataDir, "database", "history.sqlite3"), nil
	}
	state := os.Getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(state) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", errors.New("set storage.db_path or provide a home directory")
		}
		state = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(state, "flashclaw", "history.sqlite3"), nil
}
