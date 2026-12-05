package feishu

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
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
	ctx = turnContext{ctx}
	if ctx.Err() != nil {
		return
	}
	scope := scopeFor(b.cfg, in)
	if !b.history.authorize(ctx, scope) || (!in.group && !in.privateAuthorized) {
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

	var images *vision.Store
	var imageID string
	var importWorkspace string
	var imageDirectory string
	catalog, identity, imageErr := history.FeishuImageCatalog(ctx, key, scope)
	if imageErr == nil {
		imageDirectory = filepath.Join(b.imageRoot, identity)
		imageErr = checkImageDirectories(imageDirectory)
		if b.registry != nil && filepath.IsAbs(b.imageRoot) && b.registry.Workspace() != "" &&
			(imageErr == nil || errors.Is(imageErr, os.ErrNotExist)) && allowsScope(b.cfg, scope) && b.history.authorize(ctx, scope) {
			importWorkspace = b.registry.Workspace()
		}
		if imageErr == nil || errors.Is(imageErr, os.ErrNotExist) && (in.image || importWorkspace != "") {
			images = vision.NewStore(imageDirectory, catalog)
			if in.image {
				imageID, imageErr = b.images.ingest(ctx, in, imageDirectory, images)
			}
		}
	}
	if imageErr != nil {
		if in.image {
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
		if !errors.Is(imageErr, os.ErrNotExist) {
			b.logger.Warn("Feishu image replay unavailable")
		}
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
	modelCtx, reportSilentCompletion, finishProgress := b.startProgress(ctx, in.id)
	defer finishProgress()
	modelCtx = tools.WithSkillLoading(modelCtx, b.registry)
	if b.questions != nil {
		var number int
		modelCtx = tools.WithFeishuQuestion(modelCtx, func(ctx context.Context, spec tools.TelegramQuestion) ([]int, error) {
			number++
			return b.questions.ask(ctx, in, number, spec)
		})
	}
	var silentReason string
	modelCtx = tools.WithDoNothing(modelCtx, func(reason string) { silentReason = reason })
	if b.loadMemory != nil {
		modelCtx = conversation.WithWorkspaceMemory(modelCtx, b.loadMemory)
	}
	if images != nil {
		modelCtx = tools.WithScopedImageLookup(modelCtx, images)
		if importWorkspace != "" {
			modelCtx = b.bindImageImport(modelCtx, in, scope, key, images, importWorkspace, imageDirectory)
		}
	} else {
		modelCtx = conversation.WithImageReplayOnly(modelCtx)
	}
	modelCtx = queueTurn.withWait(modelCtx, scope)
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
		notice: func(ctx context.Context, in incoming, content string) error {
			return sendNoticePost(ctx, api, in, content)
		}}
	q := newInbox(ctx, cfg, b.turn)
	defer q.close()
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
	digest := sha256.Sum256([]byte(uuidKey))
	body := larkim.NewCreateMessageReqBodyBuilder().ReceiveId(chat).MsgType("post").Content(content).
		Uuid(hex.EncodeToString(digest[:16])).Build()
	req := larkim.NewCreateMessageReqBuilder().ReceiveIdType("chat_id").Body(body).Build()
	resp, err := api.Im.Message.Create(ctx, req)
	// Require a positive receipt. An error response cannot establish that
	// the answer was never delivered.
	if err != nil || resp == nil || resp.ApiResp == nil || resp.StatusCode < 200 || resp.StatusCode >= 300 ||
		!resp.Success() || resp.Data == nil || value(resp.Data.MessageId) == "" {
		return errPostUnconfirmed
	}
	return nil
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
