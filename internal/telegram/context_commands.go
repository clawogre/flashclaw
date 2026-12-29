package telegram

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"flashclaw/internal/chatcommands"
	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/storage/sqlite"
)

type contextCommand = chatcommands.Name

const (
	commandCompact   = chatcommands.Compact
	commandNew       = chatcommands.New
	commandTicker    = chatcommands.Tickers
	commandModel     = chatcommands.Models
	commandProviders = chatcommands.Providers

	commandMenuTimeout = 2 * time.Second
)

var contextCommands = []models.BotCommand{
	{Command: string(commandCompact), Description: "压缩当前对话上下文"},
	{Command: string(commandNew), Description: "在此话题开启新对话（加「无痕」进入无痕模式）"},
	{Command: string(commandTicker), Description: "列出此话题的定时器"},
	{Command: string(commandModel), Description: "选择此话题的对话模型"},
	{Command: string(commandProviders), Description: "查看供应商套餐和用量"},
}

// telegramCommand normalizes mentions of this bot without touching the text
// that may later enter the conversation. The second result says to ignore a
// known command explicitly addressed to another bot (or a quoted /debug).
func telegramCommand(m *models.Message, me *models.BotFullInfo) (contextCommand, bool) {
	command, _, ignored := telegramCommandArgs(m, me)
	return command, ignored
}

func telegramCommandArgs(m *models.Message, me *models.BotFullInfo) (contextCommand, string, bool) {
	isSelf := func(username string) bool {
		return username != "" && me != nil && (strings.EqualFold(username, me.Username) ||
			slices.ContainsFunc(me.ActiveUsernames, func(alias string) bool { return strings.EqualFold(username, alias) }))
	}
	text := strings.TrimSpace(m.Text)
	token, rest := chatcommands.SplitToken(text)
	for strings.HasPrefix(token, "@") && isSelf(token[1:]) {
		text = rest
		token, rest = chatcommands.SplitToken(text)
	}
	name, addressed, hasAddress := strings.Cut(token, "@")
	if hasAddress {
		// A suffix is a Telegram username, not an arbitrary path component.
		if addressed == "" || strings.ContainsFunc(addressed, func(r rune) bool {
			switch {
			case 'a' <= r && r <= 'z', 'A' <= r && r <= 'Z', '0' <= r && r <= '9', r == '_':
				return false
			default:
				return true
			}
		}) {
			return "", "", false
		}
		text = name + " " + rest
	}
	command, args := chatcommands.Parse(text)
	if command == "" {
		return "", "", false
	}
	if hasAddress && !isSelf(addressed) {
		return "", "", true
	}
	if m.ForwardOrigin != nil || m.IsAutomaticForward || m.ViaBot != nil || m.SenderBusinessBot != nil || m.IsFromOffline {
		return "", "", command == commandDebug
	}
	// Exclude linked or artifact-wrapped command tokens; arguments are plain text.
	start := utf16Units(m.Text[:strings.Index(m.Text, token)])
	end := start + utf16Units(token)
	if slices.ContainsFunc(m.Entities, func(e models.MessageEntity) bool {
		return (e.Type == models.MessageEntityTypeTextLink || isArtifactReference(e)) &&
			e.Offset < end && e.Offset+e.Length > start
	}) {
		return "", "", command == commandDebug
	}
	return command, args, false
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

type contextReset struct {
	incognito *sqlite.TextHistory
	receipt   int64
	source    modelMenuSource
	store     conversation.TopicModelStore
}

// serveContextCommand reports whether the current conversation was reset.
func serveContextCommand(ctx context.Context, b *bot.Bot, k conversation.Key, session *conversation.Session, command contextCommand, logger *zap.Logger, resets ...contextReset) bool {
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
		var choice contextReset
		if len(resets) != 0 {
			choice = resets[0]
		}
		reset := session.Reset
		if choice.incognito != nil {
			reset = func(ctx context.Context) error { return choice.incognito.ResetIncognito(ctx, k, choice.receipt) }
		}
		if shells := backgroundShellsIn(ctx); shells != nil {
			err = shells.ResetTopic(ctx, k, reset)
		} else {
			err = reset(ctx)
		}
		if err != nil {
			break
		}
		queue.clearDebugTool()
		info := chatcommands.ResetModelInfo(ctx, choice.source, choice.store, k)
		notice = "本会话已重置。" + info
		if choice.incognito != nil {
			menu, menuErr := choice.incognito.IncognitoMenu(ctx, k)
			if menuErr == nil {
				menuErr = sendIncognitoMenu(ctx, b, k, menu, info)
			}
			if menuErr != nil {
				err = menuErr
				deliverTurn(ctx, b, k, "context_command", finalReply{text: "无痕会话已创建，但选择卡发送失败。请重发 /new 无痕。"}, nil, turnID, turnLogger)
			}
			return true
		}
	case commandCompact:
		progress := startTurnProgress(ctx, b, k)
		var result conversation.CompactionResult
		result, err = session.Compact(conversation.WithCompactionObserver(ctx, progress.reportCompaction))
		delivery := progress.finish()
		delivery.log(turnLogger)
		if err == nil {
			if result.Outcome == conversation.CompactionApplied &&
				(delivery.finish != "completed" || delivery.compactionCompletionAttempted ||
					(delivery.send.outcome != "queue_full" && delivery.edit.outcome != "queue_full")) {
				return false
			}
			notice = chatcommands.CompactionReceipt(result)
		}
	default:
		return false
	}
	queue.debugPhase(debugSend)
	deliverTurn(ctx, b, k, "context_command", finalReply{text: notice}, err, turnID, turnLogger)
	return command == commandNew && err == nil
}
