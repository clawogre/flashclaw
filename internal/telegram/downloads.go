package telegram

import (
	"context"
	"encoding/json"

	"flashclaw/internal/inboundfiles"
)

func (in incoming) asyncFile() bool {
	return in.albumGroup == "" && in.attachment != nil && (in.attachment.receiptKind() == "document" || in.attachment.kind == "voice") && !in.replyTo.marked
}

func (in incoming) freezeFile() incoming {
	if in.download == nil || in.text != "" {
		return in
	}
	data, _ := json.Marshal(struct {
		inboundfiles.Reference
		Type    string `json:"type"`
		Caption string `json:"caption,omitempty"`
	}{in.download.Reference(), in.attachment.kind, in.attachment.caption})
	in.text = "Telegram user attachment metadata (file contents not provided; caption is user-provided text):\n" + string(data)
	return in
}

// Install after the authorized media session is bound and before its worker
// takes the first item. Include messages already admitted during binding.
func (q *topicInbox) bindDownloads(ctx context.Context, fetch func(context.Context, incoming) (string, error)) func() {
	q.mu.Lock()
	q.downloadLifetime = ctx
	q.fetch = fetch
	q.downloads = inboundfiles.New(ctx)
	for i := range q.items {
		q.startDownload(&q.items[i])
	}
	q.mu.Unlock()
	return func() { q.mu.Lock(); q.fetch = nil; q.resetDownloads(); q.mu.Unlock(); q.retiredDownloads.Wait() }
}

// Called under the admission lock. Stop drops references immediately. Joining
// transfers outside the lock keeps the next generation's admission responsive.
func (q *topicInbox) resetDownloads() {
	if q.downloads != nil {
		old := q.downloads
		old.Stop()
		q.retiredDownloads.Go(old.Wait)
		q.downloads = nil
	}
	if q.fetch != nil {
		q.downloads = inboundfiles.New(q.downloadLifetime)
	}
}
func (q *topicInbox) startDownload(in *incoming) {
	if q.fetch == nil || !in.asyncFile() {
		return
	}
	fetch, item := q.fetch, *in
	in.download = q.downloads.Start(func(ctx context.Context) (string, error) { return fetch(ctx, item) })
}
func (q *topicInbox) downloadScope(generation uint64) *inboundfiles.Scope {
	q.mu.Lock()
	defer q.mu.Unlock()
	if generation != q.generation {
		return nil
	}
	return q.downloads
}
