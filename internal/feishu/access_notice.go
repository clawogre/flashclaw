package feishu

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sync"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	"go.uber.org/zap"
)

const (
	accessNoticeQueueSize = 8
	accessNoticeMaxSeen   = 256
	accessNoticeTTL       = time.Hour
	accessNoticeTimeout   = 5 * time.Second
)

type accessNotices struct {
	ctx     context.Context
	cancel  context.CancelFunc
	pending chan messageKey
	done    chan struct{}
	mu      sync.Mutex
	seen    map[messageKey]time.Time
}

func newAccessNotices(ctx context.Context, api *lark.Client, logger *zap.Logger) *accessNotices {
	ctx, cancel := context.WithCancel(ctx)
	q := &accessNotices{
		ctx: ctx, cancel: cancel, pending: make(chan messageKey, accessNoticeQueueSize),
		done: make(chan struct{}), seen: make(map[messageKey]time.Time),
	}
	go q.run(api, logger)
	return q
}

func (q *accessNotices) submit(key messageKey) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ctx.Err() != nil {
		return
	}
	now := time.Now()
	for source, expiry := range q.seen {
		if !expiry.IsZero() && !now.Before(expiry) {
			delete(q.seen, source)
		}
	}
	if _, duplicate := q.seen[key]; duplicate || len(q.seen) >= accessNoticeMaxSeen {
		return
	}
	select {
	case q.pending <- key:
		q.seen[key] = time.Time{} // Pin queued and in-flight sources.
	default:
	}
}

func (q *accessNotices) run(api *lark.Client, logger *zap.Logger) {
	defer close(q.done)
	for {
		select {
		case <-q.ctx.Done():
			return
		case key := <-q.pending:
			if q.ctx.Err() != nil {
				return
			}
			ctx, cancel := context.WithTimeout(q.ctx, accessNoticeTimeout)
			err := sendAccessNotice(ctx, api, key)
			cancel()
			q.mu.Lock()
			q.seen[key] = time.Now().Add(accessNoticeTTL)
			q.mu.Unlock()
			if err != nil {
				logger.Warn("Feishu access notice delivery unconfirmed")
			}
		}
	}
}

func (q *accessNotices) close() {
	q.cancel()
	<-q.done
}

func sendAccessNotice(ctx context.Context, api *lark.Client, key messageKey) error {
	digest := sha256.Sum256([]byte("flashclaw:feishu:access-notice\x00" + key.chat + "\x00" + key.id))
	// The validated chat ID contains only ASCII letters, digits, and the oc_ prefix.
	content := `{"text":"未授权。群 ID：` + key.chat + `。"}`
	body := larkim.NewCreateMessageReqBodyBuilder().ReceiveId(key.chat).MsgType("text").
		Content(content).Uuid(hex.EncodeToString(digest[:16])).Build()
	req := larkim.NewCreateMessageReqBuilder().ReceiveIdType("chat_id").Body(body).Build()
	resp, err := api.Im.Message.Create(ctx, req)
	if err != nil || resp == nil || resp.StatusCode < 200 || resp.StatusCode >= 300 || !resp.Success() ||
		resp.Data == nil || !messageID.MatchString(value(resp.Data.MessageId)) {
		return errors.New("the Feishu access notice failed")
	}
	return nil
}
