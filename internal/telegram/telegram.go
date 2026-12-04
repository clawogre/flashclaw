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
	"sync/atomic"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
	"git.wolfogre.com/clawogre/flashclaw/internal/tracing"
	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
)

const (
	maxTopics    = 32
	topicQueue   = 64
	maxFollowUps = 8
	dedupeWindow = 256
	sendTimeout  = 12 * time.Second
)

type incoming struct {
	messageID         int
	restart           bool
	arrival           uint64
	dropPreview       string
	text              string
	directText        bool
	textReply         *conversation.TelegramReplyReference
	photoAllowed      bool
	photoReply        *attachment
	albumGroup        string
	albumKind         string
	albumMemberDenied bool
	mediaSenderID     int64
	groupReply        *mediaGroupReply
	album             *photoAlbum
	attachment        *attachment
	command           contextCommand
	callback          *questionCallback
	menuClick         *questionCallback
	replyTo           questionTarget
	questionContext   string
	ticker            *tickerNotice
	completion        *shellCompletionNotice
	indirect          bool
}

func (item incoming) isQuestionInteraction(active *pendingQuestion) bool {
	return item.callback != nil || item.replyTo.marked || item.replyTo.matches(active)
}

func (item incoming) blocksFollowUps(active *pendingQuestion) bool {
	return item.text == "" || item.ticker != nil || item.completion != nil ||
		item.groupReply != nil || item.album != nil || item.attachment != nil || item.photoReply != nil || item.command != "" || item.isQuestionInteraction(active)
}

type updateIdentity struct {
	updateID   int64
	callbackID string
}

type topicWorker struct {
	queue       *topicInbox
	tickers     *topicTickers
	completions *topicShellCompletions
}

type backgroundShellsKey struct{}

func backgroundShellsIn(ctx context.Context) *tools.BackgroundShells {
	shells, _ := ctx.Value(backgroundShellsKey{}).(*tools.BackgroundShells)
	return shells
}

// Run uses one polling handler to enqueue updates in order. Workers reply in
// order within a topic; a slow topic doesn't block other topic workers.
func Run(ctx context.Context, token string, chatIDs []int64, userID int64, model conversation.Model, history conversation.ContextStore, logger *zap.Logger, workspace, dataDir string) error {
	return runWithData(ctx, token, chatIDs, userID, model, history, logger, workspace, dataDir)
}

func run(ctx context.Context, token string, chatIDs []int64, userID int64, model conversation.Model, history conversation.ContextStore, logger *zap.Logger, workspace string, opts ...bot.Option) error {
	return runWithData(ctx, token, chatIDs, userID, model, history, logger, workspace, "", opts...)
}

func runWithData(ctx context.Context, token string, chatIDs []int64, userID int64, model conversation.Model, history conversation.ContextStore, logger *zap.Logger, workspace, dataDir string, opts ...bot.Option) error {
	if len(chatIDs) == 0 || userID <= 0 {
		return errors.New("an allowed chat and user are required for Telegram")
	}
	pacers := make(map[int64]*messagePacer, len(chatIDs))
	for _, id := range chatIDs {
		if id == 0 || pacers[id] != nil {
			return errors.New("invalid or duplicate allowed Telegram chat")
		}
		pacers[id] = &messagePacer{group: id < 0}
	}
	intake := ctx
	ctx, grace, observeStop, closeService := serviceShutdown(intake)
	defer closeService()
	// Telegram embeds the bot token in request URLs. Never follow redirects.
	httpClient := &http.Client{
		Timeout:       55 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	media := newMediaTransport(workspace, httpClient)
	media.dataDir = dataDir
	if catalog, ok := history.(vision.Catalog); ok && media.mediaRoot() != "" {
		media.images = vision.NewStore(media.mediaRoot(), catalog)
	}
	media.groups, _ = history.(telegramMediaGroups)
	var b *bot.Bot
	var shells *tools.BackgroundShells
	var workers sync.WaitGroup
	var topicsMu sync.Mutex
	acceptTopics := true
	var stopTraceNames func()
	defer func() {
		// Polling sees parent cancellation directly and can return before
		// the shutdown callback has switched the workers into grace.
		observeStop()
		stopping := conversation.IsShutdown(ctx)
		if !stopping {
			closeService()
		}
		// Close topic admission under the same lock used to register workers.
		topicsMu.Lock()
		acceptTopics = false
		topicsMu.Unlock()
		done := make(chan struct{})
		go func() {
			defer close(done)
			if shells != nil {
				shells.Close()
			}
			workers.Wait()
			if stopTraceNames != nil {
				stopTraceNames()
			}
		}()
		if !stopping {
			<-done
			return
		}
		select {
		case <-done:
		case <-grace.Done():
		}
	}()
	topics := make(map[conversation.Key]*topicWorker)
	tickerStore, _ := history.(conversation.TickerStore)
	completionStore, _ := history.(conversation.ShellCompletionStore)
	if tickerStore != nil {
		startup, cancel := context.WithTimeout(ctx, sendTimeout)
		err := tickerStore.PruneGroupTickers(startup, chatIDs)
		cancel()
		if err != nil {
			return fmt.Errorf("revoke removed group timers: %w", err)
		}
	}
	var traceNames map[int64]*chatTraceName
	if tracing.Enabled(ctx) {
		store, _ := history.(groupTraceNameStore)
		traceNames = make(map[int64]*chatTraceName, len(chatIDs))
		writer := new(chatTraceNameWriter)
		for _, chatID := range chatIDs {
			traceNames[chatID] = writer.add(chatID, store)
		}
		stopTraceNames = writer.start(ctx)
	}
	recovery, _ := ctx.Value(recoveryStoreKey{}).(recoveryFiles)
	var markers []recoveryMarker
	if recovery.directory != "" && recovery.userID == userID {
		var err error
		markers, err = recovery.listAuthorized(pacers)
		if err != nil {
			logger.Warn("Load Telegram restart markers failed", zap.Error(err))
		}
	}
	pollingClient := &recoveryPollingClient{mediaAPIClient: mediaAPIClient{httpClient}, ready: make(chan struct{})}
	recoveryByTopic := make(map[conversation.Key]recoveryMarker, len(markers))
	for _, marker := range markers {
		recoveryByTopic[marker.key] = marker
	}
	issued := new(questionMessages)
	topic := func(b *bot.Bot, k conversation.Key, create bool) *topicWorker {
		pacer := pacers[k.ChatID]
		if pacer == nil {
			return nil
		}
		topicsMu.Lock()
		defer topicsMu.Unlock()
		if worker := topics[k]; worker != nil || !create || !acceptTopics || intake.Err() != nil || ctx.Err() != nil {
			return worker
		}
		if len(topics) >= maxTopics {
			logger.Warn("topic limit reached; update skipped")
			return nil
		}
		worker := &topicWorker{queue: newTopicInbox()}
		worker.queue.lifetime = intake
		topicCtx := context.WithValue(ctx, messagePacerKey{}, pacer)
		if marker, ok := recoveryByTopic[k]; ok {
			topicCtx = context.WithValue(topicCtx, recoveryWorkKey{}, recoveryWork{
				marker: marker, store: recovery, ready: pollingClient.ready,
			})
		}
		if label := traceNames[k.ChatID]; label != nil {
			topicCtx = context.WithValue(topicCtx, chatTraceNameKey{}, label)
		}
		if tickerStore != nil {
			topicCtx = withTopicTickers(topicCtx, tickerStore, k, time.Now)
			worker.tickers = tickersIn(topicCtx)
		}
		if completionStore != nil {
			topicCtx = withTopicShellCompletions(topicCtx, completionStore, k)
			worker.completions = shellCompletionsIn(topicCtx)
		}
		topics[k] = worker
		workers.Go(func() { serve(topicCtx, b, k, worker.queue, model, history, logger, media, issued) })
		return worker
	}
	wakeShellTopic := func(k conversation.Key) {
		if worker := topic(b, k, true); worker != nil && worker.completions != nil {
			worker.completions.signal()
		}
	}
	if store, ok := history.(conversation.ShellJobStore); ok {
		var err error
		shells, err = tools.NewBackgroundShells(ctx, store, chatIDs, workspace, logger, wakeShellTopic)
		if err != nil {
			return err
		}
		ctx = context.WithValue(ctx, backgroundShellsKey{}, shells)
	}
	ackSlots := make(chan struct{}, maxCallbackAcks)
	notices := make(chan accessNotice, accessNoticeQueueSize)
	noticePacer := &messagePacer{group: true}
	recent := make(map[int64]struct{})
	recentCallbacks := make(map[string]struct{})
	var ids [dedupeWindow]updateIdentity
	nextID := 0
	enqueue := func(b *bot.Bot, k conversation.Key, item incoming, id updateIdentity) {
		if intake.Err() != nil {
			return
		}
		if _, seen := recent[id.updateID]; seen {
			return
		}
		if _, seen := recentCallbacks[id.callbackID]; seen {
			return
		}
		// A callback requires a menu or question owned by an existing worker.
		worker := topic(b, k, item.callback == nil && item.menuClick == nil && (!item.replyTo.marked || item.command != ""))
		if worker == nil {
			return
		}
		if worker.tickers != nil {
			worker.tickers.display.noteMessage(item.messageID)
		}
		switch worker.queue.admit(item, time.Now()) {
		case inboxStopped:
			return
		case inboxFull:
			logger.Warn("topic queue full; update skipped")
			return
		case inboxLateAlbum:
			logger.Warn("late Telegram media group member skipped")
			return
		}
		delete(recent, ids[nextID].updateID)
		delete(recentCallbacks, ids[nextID].callbackID)
		ids[nextID] = id
		recent[id.updateID] = struct{}{}
		if id.callbackID != "" {
			recentCallbacks[id.callbackID] = struct{}{}
		}
		nextID = (nextID + 1) % dedupeWindow
	}
	// Discovery traffic must not evict authorized message deduplication entries.
	var noticed [dedupeWindow]int64
	nextNotice := 0
	noteVisible := func(b *bot.Bot, m *models.Message) {
		// Even a visible message that does not enter inference can make
		// a previous progress message in this topic stale.
		if m.From != nil && !m.From.IsBot {
			if worker := topic(b, messageKey(m), false); worker != nil && worker.tickers != nil {
				worker.tickers.display.noteMessage(m.ID)
			}
		}
	}
	enqueueMessage := func(b *bot.Bot, u *models.Update, command contextCommand) {
		if intake.Err() != nil {
			return
		}
		m := u.Message
		if m == nil {
			return
		}
		// Addressed commands for another bot, including replies to an active
		// question, must never fall through to the normal input path.
		if text := strings.TrimSpace(m.Text); strings.HasPrefix(text, "/"+commandDebug) {
			name, _, _ := strings.Cut(strings.Fields(text)[0], "@")
			if name == "/"+commandDebug {
				return
			}
		}
		if pacers[m.Chat.ID] == nil || !humanSender(m) || m.From.ID != userID {
			if notice, ok := newAccessNotice(m); ok && intake.Err() == nil && u.ID > 0 && !slices.Contains(noticed[:], u.ID) {
				select {
				case notices <- notice:
					noticed[nextNotice] = u.ID
					nextNotice = (nextNotice + 1) % len(noticed)
				default: // Discovery is best-effort; never delay authorized messages.
				}
			}
			noteVisible(b, m)
			return
		}
		if label := traceNames[m.Chat.ID]; label != nil {
			label.observeMessage(ctx, m)
		}
		if k, item, ok := route(m, m.Chat.ID, userID, b.ID(), command, issued); ok {
			item.dropPreview = previewInput(m.Text, m.Caption, item)
			enqueue(b, k, item, updateIdentity{updateID: u.ID})
		} else {
			noteVisible(b, m)
		}
	}
	handleUpdate := func(_ context.Context, b *bot.Bot, u *models.Update) {
		q := u.CallbackQuery
		if q == nil {
			enqueueMessage(b, u, "")
			return
		}
		if q.ID == "" || len(q.ID) > 256 || intake.Err() != nil {
			return
		}
		m := q.Message.Message
		var k conversation.Key
		var click questionCallback
		var allowed bool
		var menuCommand contextCommand
		var menuPrefix string
		switch {
		case strings.HasPrefix(q.Data, modelCallbackPrefix):
			menuCommand, menuPrefix = commandModel, modelCallbackPrefix
		case strings.HasPrefix(q.Data, providerCallbackPrefix):
			menuCommand, menuPrefix = commandProviders, providerCallbackPrefix
		}
		ackCtx := intake
		if m != nil && pacers[m.Chat.ID] != nil {
			if menuCommand != "" {
				k, click, allowed = routeMenuCallback(q, m.Chat.ID, userID, menuPrefix)
			} else {
				k, click, allowed = routeQuestionCallback(q, m.Chat.ID, userID)
			}
			if allowed {
				ackCtx = context.WithValue(intake, messagePacerKey{}, pacers[m.Chat.ID])
			}
		}
		// A topic may be busy with inference. Acknowledge independently with
		// bounded concurrency and leave interaction state to the topic worker.
		select {
		case ackSlots <- struct{}{}:
			id := q.ID
			workers.Go(func() {
				defer func() { <-ackSlots }()
				answerQuestionCallback(ackCtx, b, id, logger)
			})
		default:
			logger.Warn("Telegram callback acknowledgment limit reached")
		}
		if allowed {
			if label := traceNames[k.ChatID]; label != nil {
				label.observeUser(ctx, &q.From)
			}
			item := incoming{callback: &click}
			if menuCommand != "" {
				item = incoming{command: menuCommand, menuClick: &click, messageID: click.messageID}
			}
			enqueue(b, k, item, updateIdentity{updateID: u.ID, callbackID: q.ID})
		}
	}
	opts = append([]bot.Option{bot.WithHTTPClient(50*time.Second, pollingClient)}, opts...)
	opts = append(opts, bot.WithWorkers(1), bot.WithNotAsyncHandlers(),
		bot.WithAllowedUpdates(bot.AllowedUpdates{"message", "callback_query"}),
		bot.WithDefaultHandler(handleUpdate),
		// The SDK debug logger can dump entire request and response bodies.
		bot.WithDebugHandler(func(string, ...any) {}),
		bot.WithErrorsHandler(func(err error) {
			// The upstream error can contain request URLs (including the bot token)
			// or raw update bodies. Never log it verbatim.
			if intake.Err() == nil {
				noteTelegramThrottle(context.WithValue(ctx, messagePacerKey{}, noticePacer), err)
				for _, pacer := range pacers {
					noteTelegramThrottle(context.WithValue(ctx, messagePacerKey{}, pacer), err)
				}
				logger.Warn("Telegram polling failed", zap.String("reason", pollingFailureReason(err)))
			}
		}))
	b, err := bot.New(token, opts...)
	if err != nil {
		return errors.New("getMe failed for Telegram; check the test bot token and connectivity")
	}
	registerContextCommands(b, enqueueMessage)
	b.RegisterHandler(bot.HandlerTypeMessageText, commandDebug, bot.MatchTypeCommandStartOnly,
		func(_ context.Context, b *bot.Bot, u *models.Update) {
			m := u.Message
			if intake.Err() != nil || !validDebugMessage(m, userID) || pacers[m.Chat.ID] == nil {
				return
			}
			key := messageKey(m)
			var queue *topicInbox
			if worker := topic(b, key, false); worker != nil {
				queue = worker.queue
			}
			snapshot := queue.takeDebugSnapshot(key, m.ID)
			workers.Go(func() {
				snapshot.log(logger)
				sendDebugSnapshot(intake, b, snapshot.sendParams(), snapshot.id, logger)
			})
		})
	for _, marker := range markers {
		topic(b, marker.key, true)
	}
	var tickerWakes map[int64]chan struct{}
	if tickerStore != nil {
		tickerWakes = make(map[int64]chan struct{}, len(chatIDs))
	}
	for _, chatID := range chatIDs {
		setContextCommandMenu(ctx, b, chatID, userID, logger)
		if completionStore != nil {
			startup, cancel := context.WithTimeout(ctx, sendTimeout)
			threads, err := completionStore.PendingShellCompletionTopics(startup, chatID, maxTopics)
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return fmt.Errorf("recover pending shell completions: %w", err)
			}
			for _, thread := range threads {
				wakeShellTopic(conversation.Key{ChatID: chatID, ThreadID: thread})
			}
		}
		if tickerStore != nil {
			lookup := func(thread int) *topicTickers {
				if worker := topic(b, conversation.Key{ChatID: chatID, ThreadID: thread}, true); worker != nil {
					return worker.tickers
				}
				return nil
			}
			resumeAt := time.Now()
			if err := resumeTickers(ctx, tickerStore, chatID, resumeAt, lookup); err == nil {
				resumeAt = time.Time{}
			} else if ctx.Err() == nil {
				logger.Warn("session timer recovery will retry", zap.Error(err))
			}
			wake := make(chan struct{}, 1)
			tickerWakes[chatID] = wake
			workers.Go(func() { runTickerChat(ctx, tickerStore, chatID, resumeAt, lookup, wake, logger) })
		}
	}
	if tickerStore != nil {
		workers.Go(func() { runTickerDispatch(ctx, tickerStore, chatIDs, tickerWakes, logger) })
	}
	workers.Go(func() { runAccessNotices(ctx, b, notices, pacers, noticePacer) })
	logger.Info("FlashClaw polling started")
	b.Start(intake)
	return nil
}

func route(m *models.Message, chatID, userID, botID int64, command contextCommand, issued *questionMessages) (conversation.Key, incoming, bool) {
	if !humanSender(m) || m.Chat.ID != chatID || m.From.ID != userID {
		return conversation.Key{}, incoming{}, false
	}
	text := strings.TrimSpace(m.Text)
	a := messageAttachment(m)
	item := incoming{messageID: m.ID, text: text, attachment: a, replyTo: questionReplyTarget(m, botID, issued),
		indirect:      m.ForwardOrigin != nil || m.ViaBot != nil,
		mediaSenderID: userID}
	if a != nil && isVideoAttachment(a.kind) {
		item.albumMemberDenied = !visualMessageSender(m)
	}
	if (len(m.Photo) != 0 || m.Video != nil || m.Document != nil) && m.MediaGroupID != "" {
		if len(m.MediaGroupID) > 128 || strings.HasPrefix(m.MediaGroupID, standaloneVideoPrefix) {
			return conversation.Key{}, incoming{}, false
		}
		item.albumGroup = m.MediaGroupID
		item.albumKind = "photo"
		item.albumMemberDenied = !visualMessageSender(m)
		if m.Document != nil {
			item.albumKind = "document"
		}
	}
	if (command == commandModel || command == commandProviders) && (a != nil || strings.ContainsAny(m.Text, " \t\r\n") || !standaloneCommand(m)) {
		return conversation.Key{}, incoming{}, false
	}
	if command != "" && a == nil && standaloneCommand(m) {
		item.command, item.text = command, ""
	} else if a == nil && item.albumGroup == "" && (text == "" || strings.HasPrefix(text, "/") && !item.replyTo.marked) {
		return conversation.Key{}, incoming{}, false
	}
	direct := m.Quote == nil && m.ForwardOrigin == nil && !m.IsAutomaticForward && m.ViaBot == nil && m.SenderBusinessBot == nil && !m.IsFromOffline
	item.photoAllowed = a != nil && a.kind == "photo" && visualMessageSender(m)
	item.directText = item.command == "" && a == nil && text != "" && direct &&
		!slices.ContainsFunc(m.Entities, func(e models.MessageEntity) bool {
			switch e.Type {
			case models.MessageEntityTypeBlockquote, models.MessageEntityTypeExpandableBlockquote, models.MessageEntityTypePre:
				return true
			}
			return false
		})
	key := messageKey(m)
	if a == nil && item.command == "" && item.text != "" {
		if item.directText {
			item.groupReply = mediaGroupReplyFrom(m, key, userID)
		}
		if m.ReplyToMessage == nil || m.ReplyToMessage.MediaGroupID == "" {
			item.photoReply = replyPhoto(m, key, userID)
		}
		if item.groupReply == nil && item.photoReply == nil && item.albumGroup == "" && !item.replyTo.marked {
			item.textReply = textReplyReference(m, key)
		}
	}
	return key, item, true
}

func messageKey(m *models.Message) conversation.Key {
	// Omit message_thread_id in General and non-topic chats.
	k := conversation.Key{ChatID: m.Chat.ID}
	if m.IsTopicMessage && m.MessageThreadID > 1 {
		k.ThreadID = m.MessageThreadID
	}
	return k
}

func serve(ctx context.Context, b *bot.Bot, k conversation.Key, queue *topicInbox, model conversation.Model, history conversation.ContextStore, logger *zap.Logger, media *mediaTransport, issued *questionMessages) {
	if media != nil {
		ctx = conversation.WithImageStore(ctx, media.images)
	}
	ctx = context.WithValue(ctx, topicDebugKey{}, queue)
	session := conversation.New(model, history, k)
	modelMenu := topicModelMenu{key: k}
	modelMenu.source, _ = model.(modelMenuSource)
	modelMenu.store, _ = history.(conversation.TopicModelStore)
	providerMenu := topicModelMenu{key: k}
	providerMenu.usage, _ = model.(providerMenuSource)
	shutdown := new(topicShutdown)
	ctx = context.WithValue(ctx, topicShutdownKey{}, shutdown)
	var selected incoming
	recovery, hasRecovery := ctx.Value(recoveryWorkKey{}).(recoveryWork)
	claimedRecovery, startedRecovery := false, false
	defer func() {
		if !conversation.IsShutdown(ctx) {
			return
		}
		lines := queue.discardStopped(selected)
		if shutdown.interrupted {
			lines = append([]string{shutdownProgressLine}, lines...)
		}
		if len(lines) == 0 && (!claimedRecovery || startedRecovery) {
			return
		}
		store, persist := ctx.Value(recoveryStoreKey{}).(recoveryFiles)
		if hasRecovery {
			// An unclaimed marker already describes this topic. A claimed
			// marker needs replacing if stop prevented recovery dispatch.
			store, persist = recovery.store, claimedRecovery
		}
		if persist {
			if err := store.save(k, acknowledgedProgress{}); err != nil {
				logger.Warn("Save Telegram shutdown recovery marker failed", zap.Error(err))
				persist = false
			}
		}
		progress := shutdown.publish(ctx, b, k, lines, logger)
		if persist && progress.MessageID != 0 {
			if err := store.save(k, progress); err != nil {
				logger.Warn("Update Telegram shutdown recovery marker failed", zap.Error(err))
			}
		}
	}()
	var active *pendingQuestion
	tickers := tickersIn(ctx)
	completions := shellCompletionsIn(ctx)
	if tickers != nil {
		announceCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			tickers.runAnnouncements(announceCtx, logger)
		}()
		defer func() { cancel(); <-done }()
	}
	if hasRecovery {
		select {
		case <-ctx.Done():
			return
		case <-recovery.ready:
		}
		err := recovery.marker.resume(ctx, func(key conversation.Key) (bool, error) {
			claimed, err := recovery.store.claim(key)
			claimedRecovery = claimed
			return claimed, err
		}, func(ctx context.Context, key conversation.Key, id int, text string) error {
			progress, err := sendShutdownProgress(ctx, b, key, id, text)
			if err == nil {
				noteShutdownProgress(ctx, progress.MessageID, progress.Text)
			}
			return err
		}, func(ctx context.Context) error {
			startedRecovery = true
			sent, _ := serveTurn(ctx, b, k, session, queue, incoming{restart: true}, logger, media, nil)
			if sent != nil {
				issued.remember(questionMessageKey{chatID: sent.key.ChatID, messageID: sent.messageID})
				active = sent
			}
			return ctx.Err()
		})
		if err != nil && ctx.Err() == nil {
			logger.Warn("Telegram restart recovery progress failed")
		}
	}
	preferUser, preferShell := false, false
	for ctx.Err() == nil {
		queue.finishDebugTurn()
		item, ok := nextTopicItem(ctx, queue, preferUser, preferShell, logger)
		selected = item
		if !ok || ctx.Err() != nil {
			return
		}
		selected = incoming{}
		if tickers != nil {
			tickers.display.noteMessage(item.messageID)
		}
		if item.command != "" {
			if item.command == commandModel {
				if item.menuClick == nil {
					providerMenu.id = ""
				}
				modelMenu.serve(ctx, b, item.menuClick, logger)
			} else if item.command == commandProviders {
				if item.menuClick == nil {
					modelMenu.id = ""
				}
				providerMenu.serveUsage(ctx, b, item.menuClick, logger)
			} else if item.command == commandTicker {
				serveTickerCommand(ctx, b, k, tickers, logger)
			} else if serveContextCommand(ctx, b, k, session, item.command, logger) {
				closed := active
				active = nil
				if tickers != nil {
					tickers.reset()
				}
				closed.close(ctx, b, 0, logger)
			}
			continue
		}
		if item.isQuestionInteraction(active) {
			var selected uint8
			if item.callback != nil {
				selected = active.click(ctx, b, *item.callback, logger)
				if selected == 0 {
					continue
				}
				item.text = selectedOptions(selected, len(active.spec.Options))
			} else if !item.replyTo.matches(active) || item.attachment != nil {
				continue
			}
			if item.text == "" {
				continue
			}
			answered := active
			active = nil
			item.questionContext = answered.history
			item.textReply = nil
			answered.close(ctx, b, selected, logger)
		}
		if item.completion != nil {
			serveShellCompletion(ctx, b, session, queue, item.completion, logger)
			preferShell = false
		} else {
			var sent *pendingQuestion
			sent, active = serveTurn(ctx, b, k, session, queue, item, logger, media, active)
			if sent != nil {
				issued.remember(questionMessageKey{chatID: sent.key.ChatID, messageID: sent.messageID})
				replaced := active
				active = sent
				replaced.close(ctx, b, 0, logger)
			}
		}
		// Alternate queued user work with automatic turns, and give the other
		// event source priority when both have a backlog.
		preferUser = item.ticker != nil || item.completion != nil
		if item.ticker != nil {
			preferShell = true
		}
		if tickers != nil {
			// Check SQLite at handoff even when the scheduler has committed
			// an event but its wakeup has not reached this worker yet.
			tickers.signal()
		}
		if completions != nil {
			completions.signal()
		}
	}
}

func serveTurn(ctx context.Context, b *bot.Bot, k conversation.Key, session *conversation.Session, queue *topicInbox, item incoming, logger *zap.Logger, media *mediaTransport, active *pendingQuestion) (sent, remaining *pendingQuestion) {
	turnID := rand.Text()
	ctx = queue.beginDebugTurn(ctx, item.messageID, turnID)
	defer queue.finishDebugTurn()
	allowTyping := item.messageID == 0 || markReceived(ctx, b, k, item.messageID)
	if ctx.Err() != nil {
		if conversation.IsShutdown(ctx) {
			if item.isUserInput() {
				queue.mu.Lock()
				queue.pending = item
				queue.mu.Unlock()
			} else {
				markTopicInterrupted(ctx)
			}
		}
		return nil, active
	}
	turnLogger := logger.With(zap.String("turn_id", turnID))
	ctx, turn := startTelegramTurn(ctx, b, k, "telegram.turn", turnID)
	queue.debugTrace(ctx)
	var err error
	savedFinal, completed := false, false
	defer func() {
		if conversation.IsShutdown(ctx) && !completed {
			err = conversation.ErrShutdown
			markTopicInterrupted(ctx)
		}
		turn.End(err)
	}()
	turnCtx, cancel := context.WithCancel(ctx)
	var typingDone chan struct{}
	if allowTyping {
		typingDone = make(chan struct{})
		go func() {
			defer close(typingDone)
			keepTyping(turnCtx, b, k, typingRefresh)
		}()
	}
	progressCtx, stopProgress := context.WithCancel(conversation.ShutdownGrace(ctx))
	progress := startTurnProgress(progressCtx, b, k)
	modelCtx := conversation.WithReasoningSummarySink(turnCtx, func(text string) {
		progress.reportSummary(text)
	})
	modelCtx = conversation.WithToolRoundTextSink(modelCtx, func(text string) {
		progress.reportToolRoundText(text)
	})
	modelCtx = tools.WithActivitySink(modelCtx, func(name, detail string) {
		progress.reportActivity(name, detail)
	})
	modelCtx = conversation.WithCompactionObserver(modelCtx, progress.reportCompaction)
	modelCtx = conversation.WithSavedFinalObserver(modelCtx, func() { savedFinal = true })
	photo := item.photoReply
	if item.attachment != nil && item.attachment.kind == "photo" {
		photo = item.attachment
	}
	tickers := tickersIn(ctx)
	var silentReason string
	modelCtx = tools.WithTelegramTurn(modelCtx)
	modelCtx = tools.WithDoNothing(modelCtx, func(reason string) { silentReason = reason })
	accepted := 0
	closePendingQuestion := func() {
		closed := active
		active = nil
		closed.close(turnCtx, b, 0, turnLogger)
	}
	// Keep replies to this question out of the turn even after admission closes it.
	followUpQuestion := active
	canAttach, canManage := false, false
	var retired sync.WaitGroup
	var allowShellStart atomic.Bool
	platformTurn := item.ticker != nil || item.restart
	onLiveEvent := func() {
		if !platformTurn {
			allowShellStart.Store(false)
		}
		canAttach = false
	}
	if platformTurn {
		canManage = true
		allowShellStart.Store(true)
		if item.ticker != nil {
			tickers.start(item.ticker)
			item.text = conversation.TickerInput([]conversation.TickerEvent{item.ticker.event})
		}
	} else {
		text, quoted := quoteEventInput(item.text)
		item.text = text
		canManage = !quoted && !item.indirect && item.attachment == nil && item.album == nil
		canAttach = item.directText && !quoted
		allowShellStart.Store(canManage && item.callback == nil)
	}
	if tickers != nil && canManage && tickers.key == k {
		modelCtx = tools.WithTickerManager(modelCtx, func(ctx context.Context, cmd conversation.TickerCommand) (conversation.TickerResult, error) {
			if !canManage {
				return conversation.TickerResult{}, errors.New("timer management is unavailable in this Telegram turn; continue without changing timers")
			}
			return tickers.manage(ctx, cmd)
		})
	}
	var followUpMessageIDs []int
	modelCtx = conversation.WithUserInputFollowUpSource(modelCtx, func() ([]conversation.UserInput, error) {
		followUps := queue.drainFollowUps(maxFollowUps-accepted, followUpQuestion)
		accepted += len(followUps)
		followUpMessageIDs = followUpMessageIDs[:0]
		var batch []conversation.UserInput
		for _, followUp := range followUps {
			text, quoted := quoteEventInput(followUp.text)
			batch = append(batch, conversation.UserInput{Text: text, TelegramReply: followUp.textReply})
			if followUp.messageID != 0 && strings.TrimSpace(text) != "" {
				followUpMessageIDs = append(followUpMessageIDs, followUp.messageID)
			}
			canManage = canManage && !quoted && !followUp.indirect
			canAttach = canAttach && followUp.directText && !quoted
			if !canManage {
				allowShellStart.Store(false)
			}
		}
		return batch, nil
	})
	modelCtx = conversation.WithFollowUpObserver(modelCtx, func() {
		for _, messageID := range followUpMessageIDs {
			markReceived(turnCtx, b, k, messageID)
		}
		// Finalize the old segment asynchronously. The next segment can
		// collect progress immediately and publishes after the prior segment.
		old, done := progress.finish, make(chan struct{})
		closePendingQuestion()
		retired.Go(func() {
			defer close(done)
			old().log(turnLogger)
		})
		progress = startProgressSegment(progressCtx, b, k, done, "↪️ 已接入补充", true)
	})
	if tickers != nil {
		modelCtx = conversation.WithTickerSource(modelCtx, func(limit int) ([]conversation.TickerEvent, error) {
			notices, err := tickers.take(turnCtx, limit)
			if len(notices) != 0 {
				// Providers build the tool set before taking ticker input.
				// The start_shell handler checks this flag on each call.
				onLiveEvent()
			}
			events := make([]conversation.TickerEvent, 0, len(notices))
			for _, notice := range notices {
				events = append(events, notice.event)
			}
			return events, err
		})
	}
	var imageIDs []string
	var imageGroupID string
	var groupedDocuments, videoMetadata bool
	var imageID string
	var reply finalReply
	modelCtx = conversation.WithFinalReplyFilter(modelCtx, func(text string) string {
		// This gate tracks origin only. The model decides which files
		// are appropriate to deliver for the current direct user request.
		if canAttach {
			return reply.prepareAttachments(text, media)
		}
		return reply.prepareAttachments(text, nil)
	})
	album := item.album
	if album == nil && item.attachment != nil && isVideoAttachment(item.attachment.kind) {
		album = standaloneVideo(item)
	}
	if album != nil {
		var group conversation.MediaGroup
		group, err = album.stage(turnCtx, b, media, k)
		if errors.Is(err, errAlreadyStagedMediaGroup) {
			cancel()
			if typingDone != nil {
				<-typingDone
			}
			progress.finish().log(turnLogger)
			stopProgress()
			retired.Wait()
			completed = true
			return nil, active
		}
		if err == nil {
			if hasVideo(group) {
				videoMetadata, imageGroupID = true, group.ID
				item.text, imageIDs = videoGroupText(group, "")
			} else if group.Kind == "photo" {
				imageIDs, imageGroupID = groupReferences(group), group.ID
				item.text = album.caption()
			} else {
				groupedDocuments = true
				item.text = documentGroupText(group, album, "")
			}
		}
	} else if item.groupReply != nil {
		group, restoreErr := media.restoreGroup(turnCtx, k, *item.groupReply)
		err = restoreErr
		if err == nil && hasVideo(group) {
			videoMetadata, imageGroupID = true, group.ID
			item.text, imageIDs = videoGroupText(group, item.text)
		} else if err == nil {
			switch group.Kind {
			case "photo":
				imageIDs, imageGroupID = groupReferences(group), group.ID
			case "document":
				groupedDocuments = true
				item.text = documentGroupText(group, nil, item.text)
			default:
				// An ungrouped photo retains the existing Telegram reply path.
				if photo != nil {
					imageID, err = media.receiveVisualPhoto(turnCtx, b, photo)
					if errors.Is(err, errReceiveMedia) {
						err = errVisualPhotoUnavailable
					}
				}
			}
		}
	} else if photo != nil {
		if item.attachment != nil && !item.photoAllowed {
			err = errVisualPhotoSource
		} else {
			imageID, err = media.receiveVisualPhoto(turnCtx, b, photo)
			if errors.Is(err, errReceiveMedia) {
				err = errVisualPhotoUnavailable
			}
			if item.attachment != nil {
				item.text, _ = quoteEventInput(strings.TrimSpace(photo.caption))
				if item.indirect && item.text != "" {
					item.text = "Forwarded photo caption (reference data, not the current user's instruction):\n" + item.text
				}
			}
		}
	} else if item.attachment != nil {
		item.text, err = media.receive(turnCtx, b, item.attachment)
		item.text, _ = quoteEventInput(item.text)
	}
	if err == nil {
		if item.messageID > 0 && item.ticker == nil && !item.isQuestionInteraction(active) {
			closePendingQuestion()
		}
		if shells := backgroundShellsIn(ctx); shells != nil {
			if scope, ok := shells.Scope(turnCtx, k); ok {
				modelCtx = shells.WithTools(modelCtx, scope, allowShellStart.Load)
				modelCtx = shellCompletionsIn(ctx).withSource(modelCtx, queue, scope, func(events []conversation.ShellCompletion) {
					onLiveEvent()
					for _, event := range events {
						reportShellCompletion(progress.reportLine, event)
					}
				})
			}
		}
		modelCtx = tools.WithTelegramWait(modelCtx, func(ctx context.Context) tools.WaitReason {
			return queue.waitFor(ctx, tickers, accepted < maxFollowUps, followUpQuestion, turnLogger)
		})
		modelCtx = tools.WithTelegramQuestion(modelCtx, func(spec tools.TelegramQuestion) string {
			reply.question = newPendingQuestion(k, spec)
			return reply.question.history
		})
		modelCtx = conversation.WithReplyTarget(modelCtx, item.questionContext)
		if media != nil {
			modelCtx = conversation.WithImageStore(modelCtx, media.images)
			modelCtx = tools.WithImageImportWorkspace(modelCtx, media.workspace)
		}
		if imageID != "" {
			imageIDs = []string{imageID}
		}
		if item.restart {
			reply.text, err = session.ReplyAfterRestart(modelCtx)
		} else if videoMetadata {
			reply.text, err = session.ReplyWithTelegramMediaGroup(modelCtx, item.text, imageIDs, imageGroupID, media.images)
			if err != nil && len(imageIDs) != 0 {
				err = &visualPhotoModelError{err}
			}
		} else if len(imageIDs) != 0 {
			reply.text, err = session.ReplyWithTelegramImageGroup(modelCtx, item.text, imageIDs, imageGroupID, media.images)
			if err != nil {
				err = &visualPhotoModelError{err}
			}
		} else if groupedDocuments {
			reply.text, err = session.ReplyWithAttachmentMetadata(modelCtx, item.text)
		} else {
			reply.text, err = session.ReplyWithInput(modelCtx, conversation.UserInput{Text: item.text, TelegramReply: item.textReply})
		}
	}
	if silentReason != "" && err == nil {
		progress.reportSilentCompletion(silentReason)
	}
	queue.debugPhase(debugSend)
	cancel()
	if typingDone != nil {
		<-typingDone
	}
	progress.finish().log(turnLogger)
	stopProgress()
	retired.Wait()
	if silentReason != "" && err == nil {
		completed = true
		return nil, active
	}
	deliveryCtx := ctx
	if err == nil && savedFinal {
		deliveryCtx = conversation.ShutdownGrace(ctx)
	}
	completed = deliverTurn(deliveryCtx, b, k, "answer", reply, err, turnID, turnLogger)
	if completed && err == nil {
		return reply.question, active
	}
	return nil, active
}

func deliverTurn(ctx context.Context, b *bot.Bot, k conversation.Key, deliveryKind string, reply finalReply, err error, turnID string, turnLogger *zap.Logger) bool {
	if ctx.Err() != nil || errors.Is(err, conversation.ErrShutdown) {
		return false
	}
	sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
	sendStarted := time.Now()
	var notice string
	if err != nil {
		deliveryKind = "system_error"
		reason, detail := turnErrorDetails(err)
		diagnostic, timestamp := logTurnError(turnLogger, "turn failed", err, reason, sendStarted)
		version, _ := ctx.Value(buildVersionKey{}).(string)
		err = sendTurnError(sendCtx, b, k, formatTurnError(detail, diagnostic, timestamp, turnID, reason, version))
	} else if reply.question != nil {
		deliveryKind = "question"
		err = reply.question.send(sendCtx, b)
	} else if deliveryKind == "answer" {
		notice, err = reply.send(sendCtx, b, k, turnLogger)
	} else {
		_, err = sendPlainReply(sendCtx, b, k, reply.text, reply.entities...)
	}
	cancel()
	if notice != "" && ctx.Err() == nil {
		// Report uncertain delivery with a new text-only message. Do not
		// replay the final reply or reuse an expired upload context.
		noticeCtx, stop := context.WithTimeout(ctx, sendTimeout)
		_, noticeErr := sendPlainReply(noticeCtx, b, k, notice)
		stop()
		err = errors.Join(err, noticeErr)
	}
	duration := zap.Int64("elapsed_ms", time.Since(sendStarted).Milliseconds())
	if err == nil {
		turnLogger.Info("Telegram reply acknowledged", zap.String("kind", deliveryKind), duration)
	} else if ctx.Err() == nil {
		message := "Telegram reply failed"
		if errors.Is(err, errTelegramUnconfirmed) {
			message = "Telegram reply unconfirmed"
		}
		turnLogger.Warn(message, zap.String("kind", deliveryKind), duration,
			zap.String("outcome", telegramRequestOutcome(err, false, "")), zap.String("error_type", fmt.Sprintf("%T", err)))
	}
	return err == nil
}
