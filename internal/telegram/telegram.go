package telegram

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/tasks"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
	"git.wolfogre.com/clawogre/flashclaw/internal/tracing"
)

const (
	maxTopics    = 32
	topicQueue   = 8
	maxFollowUps = 8
	dedupeWindow = 256
	sendTimeout  = 12 * time.Second
)

type incoming struct {
	messageID    int
	text         string
	attachment   *attachment
	command      commandName
	commandUsage string
	taskID       int64
	launch       *taskLaunch
}

type taskLaunch struct {
	manager *tasks.Manager
	tasks.Launch
}

// Run uses one polling handler to enqueue updates in order. Workers reply in
// order within a topic; a slow topic doesn't block other topic workers.
func Run(ctx context.Context, token string, chatID, userID int64, model conversation.Model, history conversation.ContextStore, taskStore tasks.Store, logger *zap.Logger, workspace string) error {
	return run(ctx, token, chatID, userID, model, history, taskStore, logger, workspace)
}

func run(ctx context.Context, token string, chatID, userID int64, model conversation.Model, history conversation.ContextStore, taskStore tasks.Store, logger *zap.Logger, workspace string, opts ...bot.Option) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	ctx = withMessagePacer(ctx, chatID < 0)
	// Telegram embeds the bot token in request URLs. Never follow redirects.
	httpClient := &http.Client{
		Timeout:       55 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	media := newMediaTransport(workspace, httpClient)
	var workers sync.WaitGroup
	var manager *tasks.Manager
	owner := tasks.Owner{ChatID: chatID, UserID: userID}
	taskQueue := make(chan taskCommandInput, taskCommandQueue)
	topics := make(map[conversation.Key]chan incoming)
	recent := make(map[int64]struct{})
	var ids [dedupeWindow]int64
	nextID := 0
	remember := func(id int64) {
		delete(recent, ids[nextID])
		ids[nextID] = id
		recent[id] = struct{}{}
		nextID = (nextID + 1) % dedupeWindow
	}
	enqueue := func(b *bot.Bot, u *models.Update, command commandName) {
		k, item, ok := route(u.Message, chatID, userID, command)
		if !ok || ctx.Err() != nil {
			return
		}
		if _, seen := recent[u.ID]; seen {
			return
		}
		if isTaskCommand(item.command) {
			scope := tasks.Scope{Owner: owner, ThreadID: k.ThreadID}
			if item.command != commandTaskStart || item.commandUsage != "" {
				select {
				case taskQueue <- taskCommandInput{scope: scope, name: item.command, id: item.taskID, usage: item.commandUsage}:
					remember(u.ID)
				default:
					logger.Warn("task command queue full; command skipped")
				}
				return
			}
			item.launch = &taskLaunch{manager: manager, Launch: tasks.Launch{Scope: scope, MessageID: item.messageID}}
		}
		queue := topics[k]
		if queue == nil {
			if len(topics) >= maxTopics {
				logger.Warn("topic limit reached; message skipped")
				return
			}
			queue = make(chan incoming, topicQueue)
			topics[k] = queue
			workers.Go(func() { serve(ctx, b, k, queue, model, history, logger, media) })
		}
		select {
		case queue <- item:
			remember(u.ID)
		default:
			logger.Warn("topic queue full; message skipped")
		}
	}
	opts = append([]bot.Option{bot.WithHTTPClient(50*time.Second, telegramAPIClient{httpClient})}, opts...)
	opts = append(opts, bot.WithWorkers(1), bot.WithNotAsyncHandlers(),
		bot.WithAllowedUpdates(bot.AllowedUpdates{"message"}),
		bot.WithDefaultHandler(func(_ context.Context, b *bot.Bot, u *models.Update) { enqueue(b, u, "") }),
		bot.WithErrorsHandler(func(err error) {
			// The upstream error can contain request URLs (including the bot token)
			// or raw update bodies. Never log it verbatim.
			if ctx.Err() == nil {
				noteTelegramThrottle(ctx, err)
				logger.Warn("Telegram polling failed", zap.String("error_type", fmt.Sprintf("%T", err)))
			}
		}))
	b, err := bot.New(token, opts...)
	if err != nil {
		return errors.New("Telegram getMe failed; check the test bot token and connectivity")
	}
	commands := contextCommands
	if taskStore != nil {
		manager, err = tasks.New(ctx, owner, taskStore, workspace, logger)
		if err != nil {
			return err
		}
		commands = slices.Concat(contextCommands, taskCommands)
		workers.Go(manager.Work)
		workers.Go(func() {
			manager.Dispatch(func(ctx context.Context, task tasks.Task) error {
				text := fmt.Sprintf("已登记后台任务 #%d。用 /task %d 查看状态。", task.ID, task.ID)
				return sendTaskReply(ctx, b, task.Scope, text)
			}, func(ctx context.Context, task tasks.Task) error {
				return sendTaskReply(ctx, b, task.Scope, taskDetails(task))
			})
		})
		workers.Go(func() { serveTaskCommands(ctx, b, manager, taskQueue, logger) })
	}
	registerCommands(b, commands, enqueue)
	setCommandMenu(ctx, b, chatID, userID, commands, logger)
	logger.Info("FlashClaw polling started")
	b.Start(ctx)
	stop()
	workers.Wait()
	return nil
}

func route(m *models.Message, chatID, userID int64, command commandName) (conversation.Key, incoming, bool) {
	if m == nil || m.Chat.ID != chatID || m.From == nil || m.From.ID != userID || m.From.IsBot || m.SenderChat != nil || m.ID <= 0 {
		return conversation.Key{}, incoming{}, false
	}
	// Omit message_thread_id in General and non-topic chats.
	k := conversation.Key{ChatID: m.Chat.ID}
	if m.IsTopicMessage && m.MessageThreadID > 1 {
		k.ThreadID = m.MessageThreadID
	}
	if isTaskCommand(command) {
		item, ok := parseTaskCommand(m, command)
		return k, item, ok
	}
	text := strings.TrimSpace(m.Text)
	a := messageAttachment(m)
	item := incoming{messageID: m.ID, text: text, attachment: a}
	if command != "" && a == nil && standaloneCommand(m) {
		item.command, item.text = command, ""
	} else if strings.HasPrefix(trimCommandPrefix(text), "/") || (a == nil && text == "") {
		return conversation.Key{}, incoming{}, false
	}
	return k, item, true
}

func serve(ctx context.Context, b *bot.Bot, k conversation.Key, queue <-chan incoming, model conversation.Model, history conversation.ContextStore, logger *zap.Logger, media *mediaTransport) {
	session := conversation.New(model, history, k)
	// Hold the first attachment or command seen by the follow-up checkpoint
	// so it runs before any text queued behind it.
	pending := make(chan incoming, 1)
	for ctx.Err() == nil {
		next := queue
		if len(pending) != 0 {
			next = pending
		}
		select {
		case <-ctx.Done():
			return
		case item := <-next:
			if item.command != "" && item.command != commandTaskStart {
				serveContextCommand(ctx, b, k, session, item.command, logger)
			} else {
				serveTurn(ctx, b, k, session, queue, pending, item, logger, media)
			}
		}
	}
}

func serveTurn(ctx context.Context, b *bot.Bot, k conversation.Key, session *conversation.Session, queue <-chan incoming, pending chan<- incoming, item incoming, logger *zap.Logger, media *mediaTransport) {
	traceName := "telegram.turn"
	if launch := item.launch; launch != nil {
		if _, err := launch.manager.FindLaunch(ctx, launch.Launch); !errors.Is(err, tasks.ErrNotFound) {
			if err != nil && ctx.Err() == nil {
				logger.Warn("Background task launch lookup failed", zap.String("error_type", fmt.Sprintf("%T", err)))
				sendCtx, cancel := context.WithTimeout(ctx, tasks.SendTimeout)
				_ = sendTaskReply(sendCtx, b, launch.Scope, "后台任务记录暂时不可用。请稍后用 /tasks 查询。")
				cancel()
			}
			return
		}
		traceName = "telegram.task_start"
	}
	allowTyping := markReceived(ctx, b, k, item.messageID)
	if ctx.Err() != nil {
		return
	}
	turnID := rand.Text()
	turnLogger := logger.With(zap.String("turn_id", turnID))
	ctx, turn := tracing.StartTurn(ctx, traceName, turnID)
	var err error
	defer func() { turn.End(err) }()
	turnCtx, cancel := context.WithCancel(ctx)
	var typingDone chan struct{}
	if allowTyping {
		typingDone = make(chan struct{})
		go func() {
			defer close(typingDone)
			keepTyping(turnCtx, b, k, typingRefresh)
		}()
	}
	progressCtx, stopProgress := context.WithCancel(ctx)
	reportSummary, reportActivity, reportCompaction, finishProgress := startTurnProgress(progressCtx, b, k)
	modelCtx := tools.WithActivitySink(conversation.WithReasoningSummarySink(turnCtx, func(text string) {
		reportSummary(text)
	}), func(name, detail string) {
		reportActivity(name, detail)
	})
	modelCtx = conversation.WithCompactionObserver(modelCtx, reportCompaction)
	var retired sync.WaitGroup
	if item.launch == nil {
		accepted := 0
		modelCtx = conversation.WithFollowUpSource(modelCtx, func() ([]string, error) {
			batch := drainFollowUps(queue, maxFollowUps-accepted, pending)
			accepted += len(batch)
			return batch, nil
		})
		modelCtx = conversation.WithFollowUpObserver(modelCtx, func() {
			// Finalize the old segment asynchronously. The next segment can
			// collect progress immediately and publishes after the prior segment.
			old, done := finishProgress, make(chan struct{})
			retired.Go(func() {
				defer close(done)
				old().log(turnLogger)
			})
			reportSummary, reportActivity, _, finishProgress = startProgressSegment(progressCtx, b, k, done, "↪️ 已接入补充")
		})
	}
	var reply string
	if item.attachment != nil {
		item.text, err = media.receive(turnCtx, b, item.attachment)
	}
	if err == nil {
		reply, err = session.ReplyWithModelContext(modelCtx, item.text, func(ctx context.Context) context.Context {
			ctx = media.withSender(ctx, b, k)
			if launch := item.launch; launch != nil {
				ctx = tasks.WithStarter(ctx, func(ctx context.Context, spec tasks.Spec) (int64, error) {
					return launch.manager.Register(ctx, launch.Launch, spec)
				})
			}
			return ctx
		})
	}
	cancel()
	if typingDone != nil {
		<-typingDone
	}
	finishProgress().log(turnLogger)
	stopProgress()
	retired.Wait()
	deliverTurn(ctx, b, k, "answer", reply, err, turnLogger)
}

func deliverTurn(ctx context.Context, b *bot.Bot, k conversation.Key, deliveryKind, reply string, err error, turnLogger *zap.Logger) {
	if ctx.Err() != nil {
		return
	}
	sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
	sendStarted := time.Now()
	if err != nil {
		deliveryKind = "system_error"
		reason, detail := turnErrorDetails(err)
		turnLogger.Warn("turn failed", turnErrorFields(err, reason)...)
		err = sendTurnError(sendCtx, b, k, detail)
	} else if deliveryKind == "answer" {
		err = sendFinalReply(sendCtx, b, k, reply, turnLogger)
	} else {
		err = sendPlainReply(sendCtx, b, k, reply)
	}
	cancel()
	duration := zap.Int64("elapsed_ms", time.Since(sendStarted).Milliseconds())
	if err == nil {
		turnLogger.Info("Telegram reply acknowledged", zap.String("kind", deliveryKind), duration)
	} else if ctx.Err() == nil {
		turnLogger.Warn("Telegram reply failed", zap.String("kind", deliveryKind), duration,
			zap.String("outcome", telegramRequestOutcome(err, false, "")), zap.String("error_type", fmt.Sprintf("%T", err)))
	}
}

// Drain only the messages already available at this checkpoint. Messages
// arriving after the final checkpoint or exceeding the cap start a later turn.
func drainFollowUps(queue <-chan incoming, remaining int, pending chan<- incoming) (texts []string) {
	// Preserve the first attachment or command and leave all later items queued.
	if len(pending) != 0 {
		return nil
	}
	for range remaining {
		select {
		case item := <-queue:
			if item.attachment != nil || item.command != "" {
				pending <- item
				return texts
			}
			texts = append(texts, item.text)
		default:
			return texts
		}
	}
	return texts
}
