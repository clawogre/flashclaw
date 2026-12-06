package feishu

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
	"go.uber.org/zap"

	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/timers"
	"flashclaw/internal/tools"
	"flashclaw/internal/tracing"
	"flashclaw/internal/vision"
)

type replyFunc func(ctx context.Context, in incoming, content string) error

type bot struct {
	cfg        config.Feishu
	notices    *accessNotices
	imageRoot  string
	history    *History
	model      conversation.Model
	reply      replyFunc
	timerPost  func(context.Context, string, string, string) error
	shellPost  func(context.Context, string, string, string) error
	notice     replyFunc
	telemetry  Telemetry
	react      func(context.Context, string)
	cards      *progressCards
	questions  *questions
	logger     *zap.Logger
	loadMemory func(context.Context) string
	registry   *tools.Registry
	images     *imageIngress
}

func (b bot) receiver(q *inbox) func(context.Context, *larkim.P2MessageReceiveV1) error {
	return func(ctx context.Context, evt *larkim.P2MessageReceiveV1) error {
		in, notice := classifyMessage(b.cfg, evt)
		if in.id != "" {
			if scopeFor(b.cfg, in) != scopeFor(q.cfg, in) {
				return nil
			}
			return q.submit(ctx, in)
		}
		if notice.id != "" && b.notices != nil {
			b.notices.submit(notice)
		}
		return nil
	}
}

// Feishu turn roots inherit cancellation and deadlines but no platform values,
// including any recorder or span on the parent context.
type turnContext struct{ context.Context }

func (turnContext) Value(any) any { return nil }

func (b bot) turn(ctx context.Context, in incoming) {
	queueTurn, _ := ctx.(queuedTurnContext)
	ctx = conversation.WithFeishuShellCompletionHistory(turnContext{ctx})
	if ctx.Err() != nil {
		return
	}
	scope := scopeFor(b.cfg, in)
	if b.history == nil || b.history.writer == nil || !b.history.authorize(ctx, scope) || (!in.group && !in.privateAuthorized) {
		return
	}
	turnID := rand.Text()
	b.logger = b.logger.With(zap.String("turn_id", turnID), zap.String("version", b.telemetry.BuildVersion))
	ctx, turn := tracing.StartTurn(b.telemetry.Recorder.Context(ctx), "feishu.turn", turnID)
	outcome := errTurnFailed
	defer func() { turn.End(outcome) }()

	history := b.history.writer
	key, err := history.ResolveFeishuKey(ctx, scope)
	if err != nil {
		b.logger.Warn("Feishu history unavailable")
		return
	}
	defer b.history.enter(key)()
	readShellJob := b.history.bindShellQuery(ctx, key, scope)

	images, imageID, imageImport, imageErr := b.turnImages(ctx, key, scope, &in)
	if imageErr != nil && in.image {
		if ctx.Err() == nil {
			b.logger.Warn("Feishu inbound image unavailable")
			noticeCtx, cancel := context.WithTimeout(ctx, sdkRequestTimeout)
			defer cancel()
			if b.reply(noticeCtx, in, encodeSingleNodePost("text", imageFailureNotice)) != nil {
				b.logger.Warn("Feishu image notice failed")
			}
		}
		return
	}

	session := conversation.New(b.model, history, key)
	if b.react != nil && ctx.Err() == nil {
		request, cancel := context.WithTimeout(ctx, time.Second)
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer cancel()
			b.react(request, in.id)
		}()
		// Keep the request within the lifetime of this chat worker.
		defer func() { <-done }()
	}
	progress := new(progressHistory)
	modelCtx, reportSilentCompletion, finishProgress := b.startProgressHistory(ctx, in.id, progress, false)
	defer finishProgress()
	modelCtx = tools.WithSkillLoading(modelCtx, b.registry)
	modelCtx = b.withFileTools(modelCtx, key, scope)
	if readShellJob != nil {
		modelCtx = tools.WithFeishuShellQuery(modelCtx, readShellJob)
	}
	if b.questions != nil {
		var number int
		modelCtx = tools.WithFeishuQuestion(modelCtx, func(ctx context.Context, spec tools.TelegramQuestion) (tools.FeishuQuestionAnswer, error) {
			number++
			return b.questions.ask(ctx, in, number, spec)
		})
	}
	var silentReason string
	modelCtx = b.turnTools(modelCtx, images, &silentReason)
	if imageImport != nil {
		modelCtx = b.bindImageImport(modelCtx, in, scope, key, images, imageImport.workspace, imageImport.directory)
	}
	canManage := !in.image && !in.quotedTimer
	var bound *sqlite.ScopedFeishuTickers
	if b.timerPost != nil {
		bound, err = history.BindFeishuTickers(ctx, key, scope, b.history.authorize)
		if err != nil && ctx.Err() == nil {
			b.logger.Warn("Feishu timer scope unavailable")
		}
	}
	if canManage && bound != nil {
		modelCtx = bindTickerManager(modelCtx, key, bound, &canManage)
	}
	if bound != nil {
		bound = bound.WithClaimObserver(func(events []conversation.TickerEvent) {
			progress.appendTickers(time.Now(), events)
		})
	}
	modelCtx = queueTurn.withTimerWait(modelCtx, scope, bound, &canManage)
	var reply string
	if imageID != "" {
		reply, err = session.ReplyWithImageID(modelCtx, "", imageID, images)
	} else {
		reply, err = session.Reply(modelCtx, in.text)
	}
	if err != nil {
		b.reportModelFailure(ctx, queueTurn, in, err, turnID)
		return
	}
	if silentReason != "" {
		reportSilentCompletion(silentReason)
		outcome = nil
		return
	}
	if err := b.reply(ctx, in, richText(reply)); err != nil {
		b.reportFinalFailure(err)
		return
	}
	outcome = nil
	b.logger.Info("Feishu reply acknowledged")
}

type turnImageImport struct {
	workspace string
	directory string
}

// turnImages opens the scoped replay catalog. A message turn may prepare an
// import target without creating its directory; a timer turn cannot import.
func (b bot) turnImages(ctx context.Context, key conversation.Key, scope sqlite.FeishuScope, in *incoming) (*vision.Store, string, *turnImageImport, error) {
	var images *vision.Store
	var imageID string
	var imageImport *turnImageImport
	catalog, identity, err := b.history.writer.FeishuImageCatalog(ctx, key, scope)
	if err == nil {
		root := filepath.Join(b.imageRoot, identity)
		err = checkImageDirectories(root)
		if in != nil && b.registry != nil && filepath.IsAbs(b.imageRoot) && b.registry.Workspace() != "" &&
			(err == nil || errors.Is(err, os.ErrNotExist)) && allowsScope(b.cfg, scope) && b.history.authorize(ctx, scope) {
			imageImport = &turnImageImport{workspace: b.registry.Workspace(), directory: root}
		}
		if err == nil || errors.Is(err, os.ErrNotExist) && (in != nil && in.image || imageImport != nil) {
			images = vision.NewStore(root, catalog)
			if in != nil && in.image {
				imageID, err = b.images.ingest(ctx, *in, root, images)
			}
		}
	}
	if err != nil && (in == nil || !in.image) && !errors.Is(err, os.ErrNotExist) {
		b.logger.Warn("Feishu image replay unavailable")
	}
	return images, imageID, imageImport, err
}

func (b bot) turnTools(ctx context.Context, images *vision.Store, silentReason *string) context.Context {
	ctx = tools.WithDoNothing(ctx, func(reason string) { *silentReason = reason })
	if b.loadMemory != nil {
		ctx = conversation.WithWorkspaceMemory(ctx, b.loadMemory)
	}
	if images != nil {
		return tools.WithScopedImageLookup(ctx, images)
	}
	return conversation.WithImageReplayOnly(ctx)
}

func bindTickerManager(ctx context.Context, key conversation.Key, bound *sqlite.ScopedFeishuTickers, allowed *bool) context.Context {
	return tools.WithTickerManager(ctx, func(ctx context.Context, cmd conversation.TickerCommand) (conversation.TickerResult, error) {
		if !*allowed {
			return conversation.TickerResult{}, errors.New("timer management is unavailable in this turn")
		}
		return cmd.Execute(ctx, bound, key, time.Now())
	})
}

func (b bot) timerTurn(ctx context.Context, wake tickerWake) {
	queueTurn, _ := ctx.(queuedTurnContext)
	ctx = conversation.WithFeishuShellCompletionHistory(turnContext{ctx})
	scope, key := wake.mapping.Scope, wake.mapping.Key
	bound, err := b.history.bindTickerWake(ctx, wake)
	if err != nil || bound == nil {
		if err != nil && ctx.Err() == nil {
			b.logger.Warn("Feishu timer wake could not be opened")
		}
		return
	}
	defer b.history.enter(key)()
	turnID := rand.Text()
	b.logger = b.logger.With(zap.String("turn_id", turnID), zap.String("version", b.telemetry.BuildVersion))
	ctx, turn := tracing.StartTurn(b.telemetry.Recorder.Context(ctx), "feishu.timer", turnID)
	var outcome error
	defer func() { turn.End(outcome) }()
	images, _, _, _ := b.turnImages(ctx, key, scope, nil)
	var silentReason string
	canManage := true
	progress := &progressHistory{waitingForClaim: true}
	progressBot := b
	progressBot.cards = b.timerProgressCards(wake.mapping, turnID)
	modelCtx, reportSilentCompletion, finishProgress := progressBot.startProgressHistory(ctx, "", progress, true)
	bound = bound.WithClaimObserver(func(events []conversation.TickerEvent) {
		progress.appendTickers(time.Now(), events)
	})
	modelCtx = b.turnTools(tools.WithSkillLoading(modelCtx, b.registry), images, &silentReason)
	modelCtx = bindTickerManager(modelCtx, key, bound, &canManage)
	modelCtx = queueTurn.withTimerWait(modelCtx, scope, nil, &canManage)
	session := conversation.New(b.model, b.history.writer, key)
	reply, id, err := session.ReplyToTicker(modelCtx, bound.PrepareTickerTurn)
	if err == nil && silentReason != "" {
		reportSilentCompletion(silentReason)
	}
	finishProgress()
	if err != nil {
		outcome = err
		if conversation.IsTickerModelFailure(err) {
			b.reportTimerFailure(ctx, queueTurn, wake.mapping, id, err, turnID)
		} else if id != 0 {
			b.logger.Warn("Feishu timer turn interrupted after durable dispatch intent")
		} else if ctx.Err() == nil && !errors.Is(err, conversation.ErrTickerNoEvents) {
			b.logger.Warn("Feishu timer turn failed before dispatch")
		}
		return
	}
	if silentReason != "" || ctx.Err() != nil || b.timerPost == nil {
		return
	}
	// The persisted turn ID and exact owner identify this post independently of
	// inbound message IDs. A send with an uncertain outcome is never retried.
	if _, err := b.history.writer.BindFeishuTickers(ctx, key, scope, b.history.authorize); err != nil {
		outcome = err
		return
	}
	outcome = b.timerPost(ctx, scope.ChatID, tickerPostKey(wake.mapping, id), richText(reply))
	if outcome != nil {
		b.reportFinalFailure(outcome)
	}
}

func tickerPostKey(mapping sqlite.FeishuMapping, id int64) string {
	scope := mapping.Scope
	return strings.Join([]string{"timer", scope.AppID, scope.UserOpenID, scope.ChatKind, scope.ChatID,
		strconv.Itoa(mapping.Key.ThreadID), strconv.FormatInt(id, 10)}, "\x00")
}

func scopeFor(cfg config.Feishu, in incoming) sqlite.FeishuScope {
	kind := "p2p"
	if in.group {
		kind = "group"
	}
	return sqlite.FeishuScope{AppID: cfg.AppID, UserOpenID: cfg.UserOpenID, ChatID: in.chat, ChatKind: kind}
}

// Telemetry supplies process-owned tracing and diagnostic metadata.
type Telemetry struct {
	Recorder     *tracing.Recorder
	BuildVersion string
}

// Run connects a self-built app to Feishu CN and waits for its chat workers on exit.
func Run(ctx context.Context, cfg config.Feishu, imageRoot string, model conversation.Model, logger *zap.Logger, history *History, load func(context.Context) string, registry *tools.Registry, telemetry Telemetry) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	if history == nil || !filepath.IsAbs(imageRoot) {
		return errors.New("missing main history or absolute image directory for Feishu")
	}
	api := lark.NewClient(cfg.AppID, cfg.AppSecret, lark.WithOpenBaseUrl(lark.FeishuBaseUrl),
		lark.WithLogger(quietSDK{}), lark.WithHttpClient(newImageBoundHTTPClient(nil)))
	notices := newAccessNotices(ctx, api, logger)
	defer notices.close()
	post := func(ctx context.Context, chat, id, content string) error {
		return createPost(ctx, api, chat, id, content)
	}
	b := bot{cfg: cfg, notices: notices, imageRoot: imageRoot, history: history, model: model, logger: logger, loadMemory: load, telemetry: telemetry,
		images: &imageIngress{api: api, slots: make(chan struct{}, 1)}, registry: registry, cards: newProgressCards(api),
		questions: newQuestions(cfg, questionSender(api), func(ctx context.Context, id, content string) error {
			return updateCard(ctx, api, id, content)
		}, logger),
		react: func(ctx context.Context, sourceID string) {
			sendStartReaction(ctx, api, sourceID)
		},
		reply: func(ctx context.Context, in incoming, content string) error {
			return sendPost(ctx, api, in, content)
		},
		timerPost: post,
		shellPost: post,
		notice: func(ctx context.Context, in incoming, content string) error {
			return sendNoticePost(ctx, api, in, content)
		}}
	q, closeInbox := b.startInbox(ctx)
	defer closeInbox()
	handler := dispatcher.NewEventDispatcher("", "")
	handler.InitConfig(larkevent.WithLogger(quietSDK{}))
	handler.OnP2MessageReceiveV1(b.receiver(q))
	handler.OnP2CardActionTrigger(b.questions.callback)
	ws := larkws.NewClient(cfg.AppID, cfg.AppSecret, larkws.WithDomain(lark.FeishuBaseUrl),
		larkws.WithLogger(quietSDK{}), larkws.WithEventHandler(handler),
		larkws.WithOnReady(func() { logger.Info("Feishu connection ready") }),
		larkws.WithOnReconnecting(func() { logger.Warn("Feishu connection reconnecting") }))
	if err := ws.Start(ctx); err != nil && ctx.Err() == nil {
		return errors.New("the Feishu long connection stopped")
	}
	return nil
}

func (b bot) startInbox(ctx context.Context) (*inbox, func()) {
	q := newInbox(ctx, b.cfg, b.turn)
	q.questions = b.questions
	q.handleTimer = b.timerTurn
	source := b.history.tickerSource(q.tryAdmitTimer)
	unregister, registered := timers.Register(ctx, source)
	if !registered {
		// A direct caller without the service scheduler can still handle messages.
		b.timerPost = nil
		q.handle = b.turn
		q.handleTimer = nil
		return q, q.close
	}
	unregisterShell := b.registerShellCompletions(q)
	return q, func() {
		unregisterShell()
		unregister()
		q.close()
	}
}

func sendStartReaction(ctx context.Context, api *lark.Client, sourceID string) {
	emoji := larkim.NewEmojiBuilder().EmojiType("StatusFlashOfInspiration").Build()
	body := larkim.NewCreateMessageReactionReqBodyBuilder().ReactionType(emoji).Build()
	req := larkim.NewCreateMessageReactionReqBuilder().MessageId(sourceID).Body(body).Build()
	_, _ = api.Im.MessageReaction.Create(ctx, req)
}

func sendPost(ctx context.Context, api *lark.Client, in incoming, content string) error {
	// Preserve the final reply UUID derived from the original message ID.
	return createPost(ctx, api, in.chat, in.id, content)
}

func sendNoticePost(ctx context.Context, api *lark.Client, in incoming, content string) error {
	return createPost(ctx, api, in.chat, in.id+"\x00turn_error", content)
}

func createPost(ctx context.Context, api *lark.Client, chat, uuidKey, content string) error {
	_, _, err := createMessage(ctx, api, chat, uuidKey, "post", content)
	return err
}

func createMessage(ctx context.Context, api *lark.Client, chat, uuidKey, msgType, content string) (string, string, error) {
	digest := sha256.Sum256([]byte(uuidKey))
	body := larkim.NewCreateMessageReqBodyBuilder().ReceiveId(chat).MsgType(msgType).Content(content).
		Uuid(hex.EncodeToString(digest[:16])).Build()
	req := larkim.NewCreateMessageReqBuilder().ReceiveIdType("chat_id").Body(body).Build()
	resp, err := api.Im.Message.Create(ctx, req)
	// Require a positive receipt. An error response cannot establish that
	// the answer was never delivered.
	if err != nil || resp == nil || resp.ApiResp == nil || resp.StatusCode < 200 || resp.StatusCode >= 300 ||
		!resp.Success() || resp.Data == nil || value(resp.Data.MessageId) == "" {
		return "", "", errPostUnconfirmed
	}
	return value(resp.Data.MessageId), value(resp.Data.ChatId), nil
}

func sendReply(ctx context.Context, api *lark.Client, sourceID, msgType, uuidKey, content string) (*larkim.ReplyMessageResp, error) {
	digest := sha256.Sum256([]byte(uuidKey))
	body := larkim.NewReplyMessageReqBodyBuilder().MsgType(msgType).Content(content).
		ReplyInThread(false).Uuid(hex.EncodeToString(digest[:16])).Build()
	req := larkim.NewReplyMessageReqBuilder().MessageId(sourceID).Body(body).Build()
	resp, err := api.Im.Message.Reply(ctx, req)
	if err != nil || resp == nil || !resp.Success() {
		return nil, errors.New("the Feishu message reply failed")
	}
	return resp, nil
}

// SDK diagnostics can include remote errors or request details.
type quietSDK struct{}

func (quietSDK) Debug(context.Context, ...any) {}
func (quietSDK) Info(context.Context, ...any)  {}
func (quietSDK) Warn(context.Context, ...any)  {}
func (quietSDK) Error(context.Context, ...any) {}

var _ larkcore.Logger = quietSDK{}
