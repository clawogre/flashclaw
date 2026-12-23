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

	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/memory"
	"flashclaw/internal/model/codex"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/telegram"
	"flashclaw/internal/timers"
	"flashclaw/internal/tools"
	"flashclaw/internal/tracing"
	"flashclaw/internal/viking"
	"flashclaw/internal/workspace"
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
		if _, ok := errors.AsType[*servicelog.ActiveError](err); ok {
			os.Exit(73) // systemd must not retry a service that cannot log.
		}
		os.Exit(1)
	}
}

const usage = "usage: flashclaw [--workspace dir] [--data-dir dir] [login [provider-id]] | flashclaw --version"

const defaultDataDir = "/root/flashclaw/data/"

func dispatch(ctx context.Context, logger *zap.Logger, args []string, out io.Writer) error {
	return dispatchWithDefaultDataDir(ctx, logger, args, out, defaultDataDir)
}

func dispatchWithDefaultDataDir(ctx context.Context, logger *zap.Logger, args []string, out io.Writer, fallbackDataDir string) (result error) {
	flags := flag.NewFlagSet("flashclaw", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	dir := flags.String("workspace", ".", "workspace directory")
	data := flags.String("data-dir", fallbackDataDir, "private runtime data directory")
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
	if strings.TrimSpace(*data) == "" {
		return errors.New("--data-dir requires a non-empty directory")
	}
	layout, err := workspace.ResolveLayout(*dir, *data)
	if err != nil {
		return err
	}
	if flags.NArg() == 0 {
		logCtx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		daily, err := servicelog.Open(logCtx, filepath.Join(layout.DataDir, "log"), logger, cancel)
		if err != nil {
			return err
		}
		logger = daily.Logger()
		ctx = servicelog.WithLogger(logCtx, logger)
		defer func() {
			if result != nil && context.Cause(logCtx) == nil {
				logger.Error("FlashClaw service failed", zap.Error(result))
			}
			if err := daily.Close(); err != nil {
				result = err
			}
		}()
	}
	cfg, err := config.Load(layout.ConfigPath(config.DefaultPath))
	if err != nil {
		return err
	}
	if strings.TrimSpace(cfg.Codex.StateDir) == "" {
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
	recorder, err := tracing.NewWithData(cfg.Tracing, layout.WorkDir, layout.DataDir, version, logger, nil)
	if err != nil {
		return err
	}
	defer recorder.Close()
	if cfg.Feishu == nil || telegramConfigured(cfg.Telegram) {
		ctx = recorder.Context(ctx)
	}
	registry := tools.NewWithData(layout.WorkDir, layout.DataDir)
	commit := buildCommit()
	prompt += layout.DataInstructions() + installedSourceInstructions("/usr/share/flashclaw", commit)
	logger.Info("Starting FlashClaw", zap.String("version", version), zap.String("commit", commit))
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
	return runTelegram(ctx, logger, cfg, layout, recorder, provider, serveTelegram)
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
	prompt += "\n\n" + memory.ChatInstructions
	return modelsFromConfig(cfg, prompt, registry, logger, layout)
}

type telegramStartup func(context.Context, *zap.Logger, config.Config, workspace.Layout, turnModels, *sqlite.Channels, string, func(context.Context) string) error

func runTelegram(ctx context.Context, logger *zap.Logger, cfg config.Config, layout workspace.Layout, recorder *tracing.Recorder, provider turnModels, start telegramStartup) error {
	return withStorage(ctx, logger, cfg, layout, recorder, provider.memoryModel, provider.registry, 1,
		func(ctx context.Context, channels *sqlite.Channels, path string, load func(context.Context) string) error {
			return start(ctx, logger, cfg, layout, provider, channels, path, load)
		})
}

func withStorage(ctx context.Context, logger *zap.Logger, cfg config.Config, layout workspace.Layout, recorder *tracing.Recorder,
	extractor memoryModel, registry *tools.Registry, platforms int, serve func(context.Context, *sqlite.Channels, string, func(context.Context) string) error) error {
	store, root, path, err := openStorage(ctx, cfg.Storage, layout)
	if err != nil {
		return err
	}
	defer store.Close()
	if root != nil {
		defer root.Close()
	}
	imageBase := layout.DataDir
	if imageBase == "" {
		imageBase = layout.WorkDir
	}
	imageBase, err = filepath.Abs(imageBase)
	if err != nil {
		return fmt.Errorf("resolve workspace data root: %w", err)
	}
	imageRoot, err := os.OpenRoot(imageBase)
	if err != nil {
		return fmt.Errorf("open workspace image base: %w", err)
	}
	defer imageRoot.Close()
	channels := sqlite.NewChannels(store, sqlite.MediaRoots{Images: imageRoot, Attachments: root},
		sqlite.WithTickerCommandRunner(tools.TickerCommandRunner(layout.WorkDir)),
		sqlite.WithIncognitoPrompts(layout.WorkDir, func(channel string) string {
			base := layout.DataInstructions() + installedSourceInstructions("/usr/share/flashclaw", buildCommit())
			if channel == "feishu" {
				return workspace.FeishuPrompt(base)
			}
			return workspace.TelegramPrompt(base)
		}))
	remote, err := viking.New(cfg.OpenViking.BaseURL, cfg.OpenViking.APIKey)
	if err != nil {
		return err
	}
	defer remote.Close()
	if registry != nil {
		registry.WithMemoryReader(remote)
	}
	cache := viking.NewCache(ctx, remote, logger)
	defer cache.Close()
	channels.SetWorkspaceMemory(platforms)
	load := func(ctx context.Context) string { return memory.ReadContext(ctx, layout.WorkDir, cache, logger) }
	worker, stop, err := startMemory(ctx, layout, store, channels, extractor, logger, recorder, remote, cache)
	if err != nil {
		logger.Error("Start workspace memory worker failed", zap.Error(err))
		channels.SetWorkspaceMemory(0)
	} else {
		defer stop()
		load = worker.Context
	}
	ctx, stopTimers := timers.WithScheduler(ctx, time.Now(), logger)
	defer stopTimers()
	return serve(ctx, channels, path, load)
}

func serveTelegram(ctx context.Context, logger *zap.Logger, cfg config.Config, layout workspace.Layout, provider turnModels,
	storage *sqlite.Channels, path string, load func(context.Context) string) error {
	if load != nil {
		ctx = conversation.WithWorkspaceMemory(ctx, load)
	}
	chatIDs := append([]int64{cfg.Telegram.ChatID}, cfg.Telegram.GroupChatIDs...)
	return telegram.RunScoped(telegram.WithBuildVersion(ctx, version), strings.TrimSpace(cfg.Telegram.Token), chatIDs, cfg.Telegram.UserID, provider, storage, logger, layout.WorkDir, layout.DataDir)
}
