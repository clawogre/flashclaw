package telegram

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/turnprogress"
)

type contextCommand string

const (
	commandCompact   contextCommand = "compact"
	commandNew       contextCommand = "new"
	commandTicker    contextCommand = "tickers"
	commandModel     contextCommand = "models"
	commandProviders contextCommand = "providers"

	commandMenuTimeout = 2 * time.Second
)

var contextCommands = []models.BotCommand{
	{Command: string(commandCompact), Description: "压缩当前对话上下文"},
	{Command: string(commandNew), Description: "在此话题开启新对话"},
	{Command: string(commandTicker), Description: "列出此话题的定时器"},
	{Command: string(commandModel), Description: "选择此话题的对话模型"},
	{Command: string(commandProviders), Description: "查看供应商套餐和用量"},
}

func registerContextCommands(b *bot.Bot, enqueue func(*bot.Bot, *models.Update, contextCommand)) {
	b.RegisterHandler(bot.HandlerTypeMessageText, "model", bot.MatchTypeCommandStartOnly,
		func(_ context.Context, b *bot.Bot, u *models.Update) { enqueue(b, u, commandModel) })
	for _, command := range contextCommands {
		b.RegisterHandler(bot.HandlerTypeMessageText, command.Command, bot.MatchTypeCommandStartOnly,
			func(_ context.Context, b *bot.Bot, u *models.Update) {
				enqueue(b, u, contextCommand(command.Command))
			})
	}
}

// The SDK has already checked the command name and addressed username. Require
// the entity to cover the entire ASCII command, with no formatting or forward.
func standaloneCommand(m *models.Message) bool {
	if m.ForwardOrigin != nil || len(m.Entities) != 1 || !strings.HasPrefix(m.Text, "/") {
		return false
	}
	entity := m.Entities[0]
	return entity.Type == models.MessageEntityTypeBotCommand && entity.Offset == 0 && entity.Length == len(m.Text)
}

func setContextCommandMenu(ctx context.Context, b *bot.Bot, chatID, userID int64, logger *zap.Logger) {
	var scope models.BotCommandScope = &models.BotCommandScopeChat{ChatID: chatID}
	// Group and supergroup chat IDs are negative.
	if chatID < 0 {
		scope = &models.BotCommandScopeChatMember{ChatID: chatID, UserID: userID}
	}
	setupCtx, cancel := context.WithTimeout(ctx, commandMenuTimeout)
	defer cancel()
	commands := slices.Concat(contextCommands, []models.BotCommand{
		{Command: commandDebug, Description: "查看此话题的排障快照"},
	})
	ok, err := b.SetMyCommands(setupCtx, &bot.SetMyCommandsParams{Commands: commands, Scope: scope})
	if ctx.Err() == nil && (err != nil || !ok) {
		logger.Warn("Telegram command menu setup failed", zap.String("outcome", telegramRequestOutcome(err, ok, "registered")))
	}
}

// serveContextCommand reports whether the current conversation was reset.
func serveContextCommand(ctx context.Context, b *bot.Bot, k conversation.Key, session *conversation.Session, command contextCommand, logger *zap.Logger) bool {
	turnID := generatedid.New(generatedid.Turn)
	queue := debugInbox(ctx)
	var messageID int
	if queue != nil {
		queue.mu.Lock()
		messageID = queue.debug.lastMessage.id
		queue.mu.Unlock()
	}
	ctx = queue.beginDebugTurn(ctx, messageID, turnID)
	defer queue.finishDebugTurn()
	turnLogger := logger.With(zap.String("turn_id", turnID))
	ctx, turn := startTelegramTurn(ctx, b, k, "telegram."+string(command), turnID)
	queue.debugTrace(ctx)
	var notice string
	var err error
	defer func() { turn.End(err) }()
	switch command {
	case commandNew:
		queue.debugPhase(debugStore)
		if shells := backgroundShellsIn(ctx); shells != nil {
			err = shells.ResetTopic(ctx, k, session.Reset)
		} else {
			err = session.Reset(ctx)
		}
		if err == nil {
			queue.clearDebugTool()
		}
		notice = "已开启新对话。"
	case commandCompact:
		progress := startTurnProgress(ctx, b, k)
		var result conversation.CompactionResult
		result, err = session.Compact(conversation.WithCompactionObserver(ctx, progress.reportCompaction))
		delivery := progress.finish()
		delivery.log(turnLogger)
		if err == nil {
			switch result.Outcome {
			case conversation.CompactionNoRawTurns:
				notice = "没有待压缩的原始对话。"
			case conversation.CompactionNoSavings:
				notice = "压缩未能缩短上下文，已保留原样。"
			case conversation.CompactionApplied:
				// Preserve the plain receipt when the outbox rejected progress
				// before any attempt to publish the completion.
				if delivery.finish != "completed" || delivery.compactionCompletionAttempted ||
					(delivery.send.outcome != "queue_full" && delivery.edit.outcome != "queue_full") {
					return false
				}
				notice = turnprogress.CompactionLine(conversation.CompactionProgress{Phase: conversation.CompactionCompleted, Result: result})
			}
		}
	default:
		return false
	}
	queue.debugPhase(debugSend)
	deliverTurn(ctx, b, k, "context_command", finalReply{text: notice}, err, turnID, turnLogger)
	return command == commandNew && err == nil
}
