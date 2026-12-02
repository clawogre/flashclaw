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
	"git.wolfogre.com/clawogre/flashclaw/internal/model"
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
	if err := dispatch(ctx, logger, os.Args[1:], os.Stdin, os.Stdout); err != nil {
		logger.Error("FlashClaw stopped", zap.String("reason", err.Error()))
		stop()
		os.Exit(1)
	}
}

const usage = "usage: flashclaw [--workspace dir] [--data-dir dir] [login|ask] | flashclaw --version"

func dispatch(ctx context.Context, logger *zap.Logger, args []string, in io.Reader, out io.Writer) error {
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
	command := ""
	if flags.NArg() == 1 {
		command = flags.Arg(0)
		if command != "ask" && command != "login" {
			return errors.New(usage)
		}
	} else if flags.NArg() != 0 {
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
	if command == "login" {
		return login(ctx, cfg.Codex, out)
	}
	prompt, err := workspace.ReadDefaultPrompt(layout.WorkDir)
	if err != nil {
		return err
	}
	secrets := []string{strings.TrimSpace(cfg.Telegram.Token), strings.TrimSpace(cfg.Model.APIKey)}
	if cfg.SummaryModel != nil {
		secrets = append(secrets, strings.TrimSpace(cfg.SummaryModel.APIKey))
	}
	recorder, err := tracing.New(cfg.Tracing, layout.WorkDir, logger, nil, secrets...)
	if err != nil {
		return err
	}
	defer recorder.Close()
	ctx = recorder.Context(ctx)
	registry := tools.NewWithData(layout.WorkDir, layout.DataDir)
	prompt += layout.DataInstructions()
	if command == "ask" {
		if cfg.Memory.Enabled {
			prompt += "\n\n" + memory.ChatInstructions
			ctx = conversation.WithWorkspaceMemory(ctx, func(load context.Context) string {
				return memory.ReadContext(load, layout.WorkDir, layout.DataDir, logger)
			})
		}
		return ask(ctx, logger, cfg, prompt, registry, in, out)
	}
	logger.Info("Starting FlashClaw", zap.String("version", version), zap.String("commit", buildCommit()))
	return run(ctx, logger, cfg, prompt, registry, layout)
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
	path, err := codexStatePath(cfg)
	if err != nil {
		return nil, err
	}
	return codex.NewSession(path)
}

func codexStatePath(cfg config.Codex) (string, error) {
	path := strings.TrimSpace(cfg.StateDir)
	if path == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return "", errors.New("set codex.state_dir or provide a user config directory")
		}
		path = filepath.Join(dir, "flashclaw", "codex")
	}
	if !filepath.IsAbs(path) {
		return "", errors.New("codex.state_dir must be an absolute path")
	}
	return path, nil
}

func run(ctx context.Context, logger *zap.Logger, cfg config.Config, prompt string, registry *tools.Registry, layout workspace.Layout) error {
	token := strings.TrimSpace(cfg.Telegram.Token)
	if token == "" || strings.ContainsAny(token, "\r\n") {
		return errors.New("telegram.token must be a non-empty single line")
	}
	if cfg.Telegram.ChatID == 0 {
		return errors.New("telegram.chat_id must be a non-zero Telegram chat ID")
	}
	if cfg.Telegram.UserID <= 0 {
		return errors.New("telegram.user_id must be a positive Telegram user ID")
	}
	prompt = workspace.TelegramPromptWithData(prompt, layout.DataDir)
	if cfg.Memory.Enabled {
		prompt += "\n\n" + memory.ChatInstructions
	}
	provider, err := modelsFromConfig(cfg, prompt, registry, logger)
	if err != nil {
		return err
	}
	path, err := botHistoryPath(cfg.Storage, layout.DataDir)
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
		worker, closeWorker, err := startMemory(ctx, layout, path, history, provider, logger)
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
	statePath, _ := codexStatePath(cfg.Codex)
	protected := []string{statePath, strings.TrimSpace(cfg.Tracing.ArchiveDir)}
	historyPaths := []string{path}
	if resolved, err := filepath.EvalSymlinks(path); err == nil && resolved != path {
		historyPaths = append(historyPaths, resolved)
	}
	for _, dbPath := range historyPaths {
		protected = append(protected, dbPath, dbPath+"-wal", dbPath+"-shm", dbPath+"-journal")
	}
	return telegram.Run(ctx, token, chatIDs, cfg.Telegram.UserID, provider, history, logger, layout.WorkDir, layout.DataDir,
		protected...)
}

func modelFromConfig(cfg config.Model, oauth config.Codex, prompt string, registry *tools.Registry, logger *zap.Logger) (conversation.Model, error) {
	budget := model.ImageRequestBudget{MaxBytes: int(cfg.ImageRequestMaxBytes), Logger: logger}
	name := strings.TrimSpace(cfg.Name)
	switch strings.TrimSpace(cfg.Backend) {
	case "", "openai-compatible":
		if strings.TrimSpace(cfg.ReasoningEffort) != "" {
			return nil, errors.New("model.reasoning_effort requires the codex-oauth backend")
		}
		provider, err := model.NewOpenAI(strings.TrimSpace(cfg.BaseURL), name, strings.TrimSpace(cfg.APIKey), prompt, nil)
		if err != nil {
			return nil, err
		}
		return provider.WithTools(registry).WithImageRequestBudget(budget), nil
	case "codex-oauth":
		session, err := codexSession(oauth)
		if err != nil {
			return nil, err
		}
		provider, err := codex.NewModel(session, name, prompt, cfg.ReasoningEffort)
		if err != nil {
			return nil, err
		}
		return provider.WithTools(registry).WithImageRequestBudget(budget), nil
	default:
		return nil, errors.New("model.backend must be openai-compatible or codex-oauth")
	}
}

// ask exercises the normal conversation path without a Telegram bot. An
// explicit database path avoids accidentally writing to the default bot DB.
func ask(ctx context.Context, logger *zap.Logger, cfg config.Config, prompt string, registry *tools.Registry, in io.Reader, out io.Writer) (err error) {
	path := strings.TrimSpace(cfg.Storage.DBPath)
	if path == "" || !filepath.IsAbs(path) {
		return errors.New("flashclaw ask requires an absolute storage.db_path for local conversation history")
	}
	const maxInput = 64 << 10
	data, err := io.ReadAll(io.LimitReader(in, maxInput+1))
	if err != nil {
		return errors.New("read prompt from stdin")
	}
	if len(data) > maxInput {
		return errors.New("prompt exceeds stdin size limit")
	}
	provider, err := modelsFromConfig(cfg, prompt, registry, logger)
	if err != nil {
		return err
	}
	startup, cancel := context.WithTimeout(ctx, 15*time.Second)
	history, err := sqlite.Open(startup, path)
	cancel()
	if err != nil {
		return err
	}
	defer history.Close()
	ctx, turn := tracing.StartTurn(ctx, "cli.ask", "")
	defer func() { turn.End(err) }()
	reply, err := conversation.New(provider, history, conversation.Key{}).Reply(ctx, string(data))
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, reply)
	return err
}

func botHistoryPath(cfg config.Storage, dataDir string) (string, error) {
	if dataDir != "" && strings.TrimSpace(cfg.DBPath) == "" {
		return filepath.Join(dataDir, "database", "history.sqlite3"), nil
	}
	return historyPath(cfg)
}

func historyPath(cfg config.Storage) (string, error) {
	if configured := strings.TrimSpace(cfg.DBPath); configured != "" {
		return configured, nil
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
