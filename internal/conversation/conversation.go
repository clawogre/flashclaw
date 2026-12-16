package conversation

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"
	"unicode/utf16"

	"go.uber.org/zap"

	"flashclaw/internal/servicelog"
	"flashclaw/internal/texttokens"
	"flashclaw/internal/tracing"
	"flashclaw/internal/vision"
)

// MaxTextUnits is a UTF-16 budget for channel UI elements, not conversation text.
const MaxTextUnits = 4096

type Message struct {
	Role           string     `json:"role"`
	Content        string     `json:"content"`
	ToolRound      *ToolRound `json:"tool_round,omitempty"`
	ImageIDs       []string   `json:"-"`
	ImageGroupID   string     `json:"-"`
	ScopedImageIDs bool       `json:"-"`
	LabelImageIDs  bool       `json:"-"`
}

type Model interface {
	Complete(context.Context, []Message) (string, error)
}

type replyTargetKey struct{}

// WithReplyTarget supplies an already displayed assistant message for a user
// replying to it. This preserves the reference through intervening turns or
// compaction without writing the target into the new user input or history.
func WithReplyTarget(ctx context.Context, assistantText string) context.Context {
	if assistantText == "" {
		return ctx
	}
	return context.WithValue(ctx, replyTargetKey{}, assistantText)
}

type Key struct {
	ChatID   int64
	ThreadID int
}

type Turn struct {
	User      string `json:"user"`
	Assistant string `json:"assistant"`
}

var ErrHistory = errors.New("conversation history unavailable")

// Session coordinates one conversation. Calls for the same key are serial.
type Session struct {
	chatTokenBudget int64
	model           Model
	resolver        TopicModelResolver
	store           ContextStore
	key             Key
}

func New(model Model, store ContextStore, key Key) *Session {
	var budget int64
	if configured, ok := model.(interface{ ChatTokenBudget() int64 }); ok {
		budget = configured.ChatTokenBudget()
	}
	return &Session{model: model, store: store, key: key, chatTokenBudget: texttokens.ChatBudget(budget)}
}

func (s *Session) Reply(ctx context.Context, text string) (string, error) {
	return s.ReplyWithInput(ctx, UserInput{Text: text})
}

const RestartEvent = "FlashClaw 发生重启，请继续未完成的任务"

type restartEventKey struct{}

// IsRestartTurn reports whether ReplyAfterRestart created this turn.
func IsRestartTurn(ctx context.Context) bool {
	return ActiveRestartEvent(ctx) != ""
}

// ActiveRestartEvent is the exact trusted recovery input for this turn only.
func ActiveRestartEvent(ctx context.Context) string {
	text, _ := ctx.Value(restartEventKey{}).(string)
	return text
}

// ReplyAfterRestart generates a platform event. Its archival text is plain
// history and cannot become a system instruction on later turns.
func (s *Session) ReplyAfterRestart(ctx context.Context, version string) (string, error) {
	text := RestartEvent
	if version != "" {
		text += "。当前 FlashClaw 进程版本：" + version
	}
	ctx = context.WithValue(ctx, restartEventKey{}, text)
	return s.reply(ctx, text, "Historical FlashClaw restart (platform event).", nil, nil)
}

type initialUserInputKey struct{}

type initialUserInput struct {
	input UserInput
	begin func(context.Context, Key, UserInput, string) (int64, error)
}

func (s *Session) ReplyWithInput(ctx context.Context, input UserInput) (string, error) {
	input = input.normalized()
	text := input.ModelText()
	ctx = context.WithValue(ctx, initialUserInputKey{}, initialUserInput{input: input})
	return s.reply(ctx, text, text, nil, nil)
}

// ReplyWithAttachmentInput preserves generated file metadata alongside the
// complete user text. The channel's begin function commits the file and input together.
func (s *Session) ReplyWithAttachmentInput(ctx context.Context, input UserInput, attachment string,
	begin func(context.Context, Key, UserInput, string) (int64, error)) (string, error) {
	return s.ReplyWithMediaInput(ctx, input, attachment, nil, nil, begin)
}

// ReplyWithMediaInput preserves file metadata and typed image references in a
// single turn. The channel's begin function must commit the whole bundle.
func (s *Session) ReplyWithMediaInput(ctx context.Context, input UserInput, attachment string, imageIDs []string, images vision.Storage,
	begin func(context.Context, Key, UserInput, string) (int64, error)) (string, error) {
	if begin == nil {
		return "", errors.New("missing attachment turn persistence")
	}
	if len(imageIDs) != 0 {
		if err := ValidateImageIDs(imageIDs); err != nil {
			return "", err
		}
		if images == nil {
			return "", vision.ErrImageStoreUnavailable
		}
		ctx = WithImageStore(ctx, images)
	}
	input = input.normalized()
	if input.Text != "" {
		input.Text += "\n\n"
	}
	input.Text += attachment
	ctx = context.WithValue(ctx, initialUserInputKey{}, initialUserInput{input: input, begin: begin})
	return s.reply(ctx, input.Text, input.Text, nil, imageIDs)
}

// ReplyWithAttachmentMetadata preserves complete runtime-generated group metadata.
func (s *Session) ReplyWithAttachmentMetadata(ctx context.Context, text string) (string, error) {
	return s.reply(ctx, text, text, nil, nil)
}

func (s *Session) reply(ctx context.Context, text, storedInput string, image func(context.Context) (vision.Image, error), imageIDs []string) (string, error) {
	return s.runReply(ctx, text, storedInput, image, imageIDs, nil)
}

type tickerModelFailure struct{ error }

func (e *tickerModelFailure) Unwrap() error { return e.error }

// IsTickerModelFailure identifies model failures after a durable timer claim.
func IsTickerModelFailure(err error) bool {
	var failure *tickerModelFailure
	return errors.As(err, &failure)
}

// ReplyToTicker creates a turn only at the durable first-dispatch boundary.
func (s *Session) ReplyToTicker(ctx context.Context, prepare PrepareTickerBatch) (string, int64, error) {
	var id int64
	if prepare == nil {
		return "", 0, errors.New("missing timer batch preparation")
	}
	reply, err := s.runReply(ctx, "", "", nil, nil, func(ctx context.Context, key Key, limit int) (string, func(context.Context) (int64, error), error) {
		input, commit, err := prepare(ctx, key, limit)
		if err != nil || commit == nil {
			return input, nil, err
		}
		return input, func(ctx context.Context) (int64, error) {
			var err error
			id, err = commit(ctx)
			return id, err
		}, nil
	})
	return reply, id, err
}

func (s *Session) runReply(ctx context.Context, text, storedInput string, image func(context.Context) (vision.Image, error), imageIDs []string, prepare PrepareTickerBatch) (reply string, err error) {
	ctx = servicelog.WithTickerDispatch(withoutModelImage(ctx))
	ctx, turn := tracing.StartTurn(ctx, "conversation.reply", "")
	defer func() {
		err = WorkInterruption(ctx, err)
		turn.End(err)
	}()
	if prepare == nil && text == "" && image == nil && len(imageIDs) == 0 {
		return "", errors.New("empty user message")
	}
	id, _ := ctx.Value(claimedShellTurnKey{}).(int64)
	lifecycle, _ := s.store.(interface {
		FinalizeUnfinishedEpochTurn(context.Context, Key, int64) error
	})
	if lifecycle != nil {
		defer func() {
			if err == nil || id == 0 {
				return
			}
			cleanup, cancel := context.WithTimeout(ShutdownGrace(context.WithoutCancel(ctx)), time.Second)
			defer cancel()
			defer observeTurnPersistence(ctx)()
			if lifecycle.FinalizeUnfinishedEpochTurn(cleanup, s.key, id) != nil {
				tracing.Persistence(ctx, "history.epoch_finalize", "failed")
			}
		}()
	}
	resolved, err := s.forTopicModel(ctx)
	if err != nil {
		return "", err
	}
	s = resolved
	groupID, _ := ctx.Value(imageGroupKey{}).(string)
	if prepare == nil && id == 0 {
		endBegin := observeTurnPersistence(ctx)
		initial, hasInitial := ctx.Value(initialUserInputKey{}).(initialUserInput)
		if initial.begin != nil {
			target, _ := ctx.Value(replyTargetKey{}).(string)
			id, err = initial.begin(ctx, s.key, initial.input, boundReplyMetadata(target))
		} else if len(imageIDs) != 0 {
			store, ok := s.store.(interface {
				BeginImageTurn(context.Context, Key, string, string, []string) (int64, error)
			})
			if !ok {
				endBegin()
				return "", &sessionError{ErrHistory, "begin image turn", vision.ErrImageStoreUnavailable}
			}
			target, _ := ctx.Value(replyTargetKey{}).(string)
			if groupStore, ok := s.store.(interface {
				BeginGroupImageTurn(context.Context, Key, string, string, []string, string) (int64, error)
			}); groupID != "" && ok {
				id, err = groupStore.BeginGroupImageTurn(ctx, s.key, storedInput, boundReplyMetadata(target), imageIDs, groupID)
			} else {
				id, err = store.BeginImageTurn(ctx, s.key, storedInput, boundReplyMetadata(target), imageIDs)
			}
		} else if store, ok := s.store.(interface {
			BeginUserTurn(context.Context, Key, UserInput, string) (int64, error)
		}); ok && hasInitial {
			target, _ := ctx.Value(replyTargetKey{}).(string)
			id, err = store.BeginUserTurn(ctx, s.key, initial.input, boundReplyMetadata(target))
		} else if store, ok := s.store.(interface {
			BeginTurnWithReplyTarget(context.Context, Key, string, string) (int64, error)
		}); ok {
			target, _ := ctx.Value(replyTargetKey{}).(string)
			id, err = store.BeginTurnWithReplyTarget(ctx, s.key, storedInput, boundReplyMetadata(target))
		} else {
			id, err = s.store.BeginTurn(ctx, s.key, storedInput)
		}
		endBegin()
		logTurnPersistence(ctx, id, "input", err)
		if err != nil {
			tracing.Persistence(ctx, "history.begin", "failed")
			return "", &sessionError{ErrHistory, "begin turn", err}
		}
		observeTurnRow(ctx, id)
		tracing.Persistence(ctx, "history.begin", "saved")
	} else if id != 0 {
		observeTurnRow(ctx, id)
	}

	priorTo := id
	if prepare != nil {
		priorTo = math.MaxInt64
	}
	request, err := s.replyMessages(ctx, priorTo, text)
	if err != nil {
		return "", err
	}
	if len(imageIDs) != 0 {
		current := &request[len(request)-1]
		current.ImageIDs, current.ImageGroupID, current.LabelImageIDs = imageIDs, groupID, !imageReplayOnly(ctx)
		current.ScopedImageIDs = scopedImageReferences(ctx)
	}
	originalSize := len(request)
	request = withMemoryReference(ctx, request)
	memory := request[:len(request)-originalSize]
	boundary := len(request) - 1
	if prepare != nil {
		request = request[:boundary] // The initial timer input comes from the prepared batch.
	}

	// Prefix compaction captures the context before the timer dispatch gate.
	ctx = s.withRequestRecovery(ctx, priorTo, text, boundary, memory)
	ctx = s.withToolHistory(s.withPersistedFollowUps(ctx, &id), &id)
	ctx = s.withPersistedTickerInputs(ctx, &id)
	ctx = context.WithValue(ctx, tickerRequestAckKey{}, &tickerRequestAck{})
	ctx = s.withPersistedShellCompletions(ctx, &id)
	if prepare != nil {
		ctx = withTickerFirstRequestGate(ctx, func(requestCtx context.Context, limit int) (string, func(context.Context) error, error) {
			endRead := observeTurnPersistence(requestCtx)
			input, commit, err := prepare(requestCtx, s.key, limit)
			endRead()
			if err != nil || commit == nil {
				return input, nil, err
			}
			return input, func(dispatchCtx context.Context) error {
				defer observeTurnPersistence(dispatchCtx)()
				var err error
				id, err = commit(dispatchCtx)
				if err != nil {
					return &sessionError{ErrHistory, "commit timer dispatch", err}
				}
				if id == 0 {
					return errors.New("missing committed timer turn")
				}
				observeTurnRow(dispatchCtx, id)
				tracing.Persistence(dispatchCtx, "history.commit_ticker_dispatch", "saved")
				return nil
			}, nil
		})
	}
	validatedFinal := false
	modelCtx := context.WithValue(ctx, validatedFinalKey{}, &validatedFinal)
	if image != nil {
		endAttachment := observeTurnPhase(ctx, TurnAttachment)
		img, err := image(ctx)
		endAttachment()
		if err != nil {
			return "", err
		}
		modelCtx = WithModelImage(modelCtx, img)
	}
	endModel := observeTurnPhase(ctx, TurnModel)
	reply, err = s.model.Complete(s.WithSessionID(modelCtx), request)
	endModel()
	if err != nil {
		if prepare != nil && id != 0 {
			err = &tickerModelFailure{err}
		}
		return "", err
	}
	if prepare != nil && id == 0 {
		return "", ErrTickerNoEvents
	}
	if err := AcknowledgeTickerRequest(ctx); err != nil {
		return "", err
	}
	writeCtx := ctx
	if validatedFinal {
		var release func()
		writeCtx, release = keepDispatchedWork(ctx)
		defer release()
	}
	if err := writeCtx.Err(); err != nil {
		return "", err
	}
	if completed, _ := ctx.Value(silentCompletionKey{}).(func() bool); completed != nil && completed() {
		if silent, ok := s.store.(interface {
			FinishSilentTurn(context.Context, Key, int64) error
		}); ok {
			endFinalize := observeTurnPersistence(ctx)
			err := silent.FinishSilentTurn(writeCtx, s.key, id)
			endFinalize()
			logTurnPersistence(ctx, id, "silent_completion", err)
			if err != nil {
				return "", &sessionError{ErrHistory, "finalize silent turn", err}
			}
		} else if lifecycle != nil {
			endFinalize := observeTurnPersistence(ctx)
			err := lifecycle.FinalizeUnfinishedEpochTurn(ctx, s.key, id)
			endFinalize()
			logTurnPersistence(ctx, id, "silent_completion", err)
			if err != nil {
				tracing.Persistence(ctx, "history.epoch_finalize", "failed")
				return "", &sessionError{ErrHistory, "finalize silent turn", err}
			}
		}
		return "", nil
	}
	reply = NormalizeReplyWhitespace(ctx, reply)
	if strings.TrimSpace(reply) == "" {
		err := errors.New("empty model reply")
		if prepare != nil && id != 0 {
			return "", &tickerModelFailure{err}
		}
		return "", err
	}
	endFinish := observeTurnPersistence(ctx)
	err = s.store.FinishTurn(writeCtx, s.key, id, reply)
	endFinish()
	logTurnPersistence(ctx, id, "final_reply", err)
	if err != nil {
		tracing.Persistence(ctx, "history.finish", "failed")
		return "", &sessionError{ErrHistory, "finish turn", err}
	}
	tracing.Persistence(ctx, "history.finish", "saved")
	if saved, _ := ctx.Value(savedFinalKey{}).(func()); validatedFinal && saved != nil {
		saved()
	}
	return reply, nil
}

func logTurnPersistence(ctx context.Context, id int64, stage string, err error) {
	outcome := "saved"
	if err != nil {
		outcome = "failed"
	}
	servicelog.Debug(ctx, "turn persistence", zap.Int64("sqlite_turn_id", id), zap.String("stage", stage),
		zap.String("outcome", outcome), zap.Error(err))
}

// boundReplyMetadata preserves the historical quote/provenance budget only.
func boundReplyMetadata(text string) string {
	return limitUTF16(text, MaxTextUnits)
}

func limitUTF16(text string, maxUnits int) string {
	units, ellipsis := 0, 0
	for i, r := range text {
		units += utf16.RuneLen(r)
		if units == maxUnits {
			ellipsis = i
		}
		if units > maxUnits {
			if ellipsis == 0 {
				ellipsis = i
			}
			return text[:ellipsis] + "…"
		}
	}
	return text
}
