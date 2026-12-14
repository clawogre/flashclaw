package telegram

import (
	"context"
	"errors"
	"math"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"
)

const (
	outboxCapacity   = 640
	outboxRetryLimit = time.Minute
)

var (
	errTelegramOutboxFull  = errors.New("telegram outbox full")
	errTelegramRetryWindow = errors.New("telegram retry window exhausted")
	errTelegramSuperseded  = errors.New("telegram progress edit superseded")
)

type outboxKey struct{}
type outboxAttemptKey struct{}

type outboxAttempt struct {
	checked     bool
	status      int
	verified429 bool
}

type telegramOutbox struct {
	ctx         context.Context
	cancel      context.CancelFunc
	logger      *zap.Logger
	mu          sync.Mutex
	chats       map[int64]*outboxChat
	workers     sync.WaitGroup
	closed      bool
	nextVersion uint64
}

type outboxChat struct {
	waiting      []*outboxOperation
	retry        *outboxOperation // Available for progress replacement during 429 cooldown.
	blockedUntil time.Time
	running      bool
	versions     map[int]uint64
	producers    int
}

type outboxOperationKind string

const (
	outboxSendText     outboxOperationKind = "send_text"
	outboxSendRich     outboxOperationKind = "send_rich"
	outboxSendPhoto    outboxOperationKind = "send_photo"
	outboxSendDocument outboxOperationKind = "send_document"
	outboxSendProgress outboxOperationKind = "send_progress"
	outboxEditProgress outboxOperationKind = "edit_progress"
	outboxEditText     outboxOperationKind = "edit_text"
	outboxEditKeyboard outboxOperationKind = "edit_keyboard"
	outboxAccessNotice outboxOperationKind = "access_notice"
)

type outboxOperation struct {
	kind     outboxOperationKind
	ctx      context.Context
	timeout  time.Duration
	attempt  func(context.Context) (*models.Message, error)
	progress progressVersion
	done     chan outboxResult
}

type outboxResult struct {
	message *models.Message
	err     error
}

type progressVersion struct {
	messageID int
	number    uint64
}

func newTelegramOutbox(ctx context.Context, logger *zap.Logger) *telegramOutbox {
	ctx, cancel := context.WithCancel(ctx)
	return &telegramOutbox{ctx: ctx, cancel: cancel, logger: logger, chats: make(map[int64]*outboxChat)}
}

func (o *telegramOutbox) close() {
	o.mu.Lock()
	o.closed = true
	o.cancel()
	o.mu.Unlock()
	o.workers.Wait()
}

func (o *telegramOutbox) chat(id int64) *outboxChat {
	chat := o.chats[id]
	if chat == nil {
		chat = &outboxChat{}
		o.chats[id] = chat
	}
	return chat
}

// Reserve a version before building the complete edit snapshot. Keep the
// watermarks while any producer in this chat can still submit an older snapshot.
func reserveProgressVersion(ctx context.Context, chatID int64) (progressVersion, func()) {
	o, _ := ctx.Value(outboxKey{}).(*telegramOutbox)
	if o == nil {
		return progressVersion{}, func() {}
	}
	o.mu.Lock()
	chat := o.chat(chatID)
	o.nextVersion++
	chat.producers++
	v := progressVersion{number: o.nextVersion}
	o.mu.Unlock()
	return v, func() {
		o.mu.Lock()
		defer o.mu.Unlock()
		chat.producers--
		if chat.producers == 0 {
			chat.versions = nil
			if !chat.running {
				delete(o.chats, chatID)
			}
		}
	}
}

func queueTelegramMessage(ctx context.Context, chatID int64, kind outboxOperationKind, timeout time.Duration, progress progressVersion, attempt func(context.Context) (*models.Message, error)) (*models.Message, error) {
	observation, _ := ctx.Value(telegramRequestObservationKey{}).(*telegramRequestObservation)
	if observation != nil {
		defer observation.seal()
	}
	guard, _ := ctx.Value(attachmentSendGuardKey{}).(*attachmentSendGuard)
	authorize, _ := ctx.Value(finalReplyAccessKey{}).(func(context.Context) bool)
	upload := kind == outboxSendPhoto || kind == outboxSendDocument || kind == outboxSendRich && ctx.Value(richPhotoUploadKey{}) != nil
	if observation != nil || authorize != nil || guard != nil && upload {
		send := attempt
		attempt = func(request context.Context) (*models.Message, error) {
			preflight := func() error {
				if authorize != nil && !authorize(request) {
					return errTelegramReplyAccessChanged
				}
				if upload && guard != nil {
					return guard.beforeUpload(request)
				}
				return request.Err()
			}
			var err error
			if observation != nil {
				err = observation.beginAfter(preflight)
			} else {
				err = preflight()
			}
			if err != nil {
				return nil, err
			}
			return send(request)
		}
	}
	o, _ := ctx.Value(outboxKey{}).(*telegramOutbox)
	if o == nil {
		// Standalone handlers have no shared service lifecycle.
		o = newTelegramOutbox(ctx, zap.NewNop())
		defer o.close()
		progress.number = 1
	}
	op := &outboxOperation{kind: kind, ctx: ctx, timeout: timeout, progress: progress, attempt: attempt, done: make(chan outboxResult, 1)}
	if err := o.enqueue(chatID, op); err != nil {
		return nil, err
	}
	select {
	case result := <-op.done:
		return result.message, result.err
	case <-ctx.Done():
	case <-o.ctx.Done():
	}
	o.mu.Lock()
	if chat := o.chats[chatID]; chat != nil {
		if i := slices.Index(chat.waiting, op); i >= 0 {
			chat.waiting = slices.Delete(chat.waiting, i, i+1)
		}
	}
	o.mu.Unlock()
	select {
	case result := <-op.done:
		return result.message, result.err
	default:
		return nil, errors.Join(ctx.Err(), o.ctx.Err())
	}
}

func (o *telegramOutbox) enqueue(chatID int64, op *outboxOperation) error {
	err := o.admit(chatID, op)
	if errors.Is(err, errTelegramOutboxFull) {
		o.logger.Error("Telegram outbox full", zap.String("operation", string(op.kind)), zap.Int("capacity", outboxCapacity))
	}
	return err
}

func (o *telegramOutbox) admit(chatID int64, op *outboxOperation) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed || o.ctx.Err() != nil {
		return context.Canceled
	}
	if err := op.ctx.Err(); err != nil {
		return err
	}
	chat := o.chat(chatID)
	v := op.progress
	if v.messageID != 0 {
		if v.number <= chat.versions[v.messageID] {
			return errTelegramSuperseded
		}
		if chat.retry != nil && chat.retry.progress.messageID == v.messageID {
			chat.retry.done <- outboxResult{err: errTelegramSuperseded}
			chat.retry = op
			chat.admitProgress(v)
			return nil
		}
		if i := waitingProgress(chat, v); i >= 0 {
			chat.waiting[i].done <- outboxResult{err: errTelegramSuperseded}
			chat.waiting[i] = op
			chat.admitProgress(v)
			return nil
		}
	}
	if len(chat.waiting) >= outboxCapacity {
		return errTelegramOutboxFull
	}
	if v.messageID != 0 {
		chat.admitProgress(v)
	}
	chat.waiting = append(chat.waiting, op)
	if !chat.running {
		chat.running = true
		o.workers.Go(func() { o.run(chatID, chat) })
	}
	return nil
}

func (chat *outboxChat) admitProgress(v progressVersion) {
	if chat.versions == nil {
		chat.versions = make(map[int]uint64)
	}
	chat.versions[v.messageID] = v.number
}

func waitingProgress(chat *outboxChat, v progressVersion) int {
	if v.messageID == 0 {
		return -1
	}
	return slices.IndexFunc(chat.waiting, func(op *outboxOperation) bool {
		return op.progress.messageID == v.messageID
	})
}

func (o *telegramOutbox) run(chatID int64, chat *outboxChat) {
	for {
		o.mu.Lock()
		ready := chat.blockedUntil
		coolingDown := ready.After(time.Now())
		if o.ctx.Err() != nil || (len(chat.waiting) == 0 && !coolingDown) {
			for _, pending := range chat.waiting {
				if pending.done != nil {
					pending.done <- outboxResult{err: o.ctx.Err()}
				}
			}
			chat.waiting = nil
			chat.running = false
			if chat.producers == 0 {
				delete(o.chats, chatID)
			}
			o.mu.Unlock()
			return
		}
		if coolingDown {
			o.mu.Unlock()
			waitOutbox(o.ctx, ready)
			continue
		}
		op := chat.waiting[0]
		chat.waiting[0] = nil
		chat.waiting = chat.waiting[1:]
		o.mu.Unlock()
		o.deliver(chat, op)
	}
}

func (o *telegramOutbox) deliver(chat *outboxChat, op *outboxOperation) {
	var deadline time.Time
	var result outboxResult
	var attempts int
	for {
		if err := errors.Join(op.ctx.Err(), o.ctx.Err()); err != nil {
			result = outboxResult{err: err}
			break
		}
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			result = outboxResult{err: errTelegramRetryWindow}
			break
		}
		work, cancel := context.WithCancel(op.ctx)
		stop := context.AfterFunc(o.ctx, cancel)
		requestBase := work
		endWindow := func() {}
		if !deadline.IsZero() {
			requestBase, endWindow = context.WithDeadlineCause(work, deadline, errTelegramRetryWindow)
		}
		windowBoundsAttempt := !deadline.IsZero() && !time.Now().Add(op.timeout).Before(deadline)
		result.message, result.err = telegramAttempt(requestBase, op.timeout, func(request context.Context) (*models.Message, error) {
			attempts++
			return op.attempt(request)
		})
		windowExpired := windowBoundsAttempt && errors.Is(context.Cause(requestBase), errTelegramRetryWindow)
		endWindow()
		stop()
		cancel()
		var limited *bot.TooManyRequestsError
		if !errors.As(result.err, &limited) {
			if windowExpired && (errors.Is(result.err, context.DeadlineExceeded) || hasPollingTimeout(result.err)) {
				result = outboxResult{err: errTelegramRetryWindow}
			}
			break
		}
		now := time.Now()
		if deadline.IsZero() {
			deadline = now.Add(outboxRetryLimit)
		}
		delay := 500 * time.Millisecond
		if limited.RetryAfter > 0 {
			delay = time.Duration(min(int64(limited.RetryAfter), int64(math.MaxInt64/time.Second))) * time.Second
		}
		ready := now.Add(delay)
		o.mu.Lock()
		chat.blockedUntil = ready
		// Move the latest waiting snapshot into the rejected operation's position.
		chat.retry = op
		if i := waitingProgress(chat, op.progress); i >= 0 && chat.waiting[i].ctx.Err() == nil {
			op.done <- outboxResult{err: errTelegramSuperseded}
			chat.retry = chat.waiting[i]
			chat.waiting = slices.Delete(chat.waiting, i, i+1)
		}
		o.mu.Unlock()
		o.logger.Warn("Telegram operation rate limited", zap.String("operation", string(op.kind)),
			zap.Int("attempt", attempts), zap.Duration("retry_delay", delay))
		if ready.Before(deadline) {
			waitOutbox(o.ctx, ready)
		}
		o.mu.Lock()
		op, chat.retry = chat.retry, nil
		o.mu.Unlock()
		if err := errors.Join(op.ctx.Err(), o.ctx.Err()); err != nil {
			result = outboxResult{err: err}
			break
		}
		if !ready.Before(deadline) || !time.Now().Before(deadline) {
			result = outboxResult{err: errTelegramRetryWindow}
			break
		}
	}
	if errors.Is(result.err, errTelegramRetryWindow) {
		o.logger.Error("Telegram retry window exhausted", zap.String("operation", string(op.kind)),
			zap.Int("attempts", attempts), zap.Duration("retry_window", outboxRetryLimit))
	}
	if op.done != nil {
		op.done <- result
	} else if result.err != nil && !errors.Is(result.err, context.Canceled) && !errors.Is(result.err, errTelegramRetryWindow) {
		o.logger.Warn("Telegram access notice delivery failed", zap.String("operation", string(op.kind)),
			zap.Int("attempts", attempts), zap.String("outcome", telegramRequestOutcome(result.err, false, "")))
	}
}

func waitOutbox(ctx context.Context, until time.Time) {
	timer := time.NewTimer(time.Until(until))
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func telegramAttempt(ctx context.Context, timeout time.Duration, attempt func(context.Context) (*models.Message, error)) (*models.Message, error) {
	receipt := new(outboxAttempt)
	request, cancel := context.WithTimeout(context.WithValue(ctx, outboxAttemptKey{}, receipt), timeout)
	defer cancel()
	if err := request.Err(); err != nil {
		return nil, err
	}
	message, err := attempt(request)
	if receipt.checked {
		var limited *bot.TooManyRequestsError
		switch {
		case err == nil && receipt.status != http.StatusOK,
			errors.Is(err, bot.ErrorBadRequest) && receipt.status != http.StatusBadRequest,
			errors.Is(err, bot.ErrorNotFound) && receipt.status != http.StatusNotFound,
			errors.As(err, &limited) && !receipt.verified429:
			return nil, errTelegramUnconfirmed
		}
	}
	return message, err
}

func sendTelegram[P any](ctx context.Context, chatID int64, kind outboxOperationKind, timeout time.Duration, send func(context.Context, *P) (*models.Message, error), params *P) (*models.Message, error) {
	return queueTelegramMessage(ctx, chatID, kind, timeout, progressVersion{}, func(request context.Context) (*models.Message, error) {
		return send(request, params)
	})
}

func telegramStatusAllowed(ctx context.Context, chatID int64) bool {
	o, _ := ctx.Value(outboxKey{}).(*telegramOutbox)
	if o == nil {
		return true
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	chat := o.chats[chatID]
	return chat == nil || !chat.blockedUntil.After(time.Now())
}
