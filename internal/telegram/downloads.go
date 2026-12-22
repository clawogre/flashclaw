package telegram

import (
	"context"
	"encoding/json"

	"flashclaw/internal/conversation"
	"flashclaw/internal/inboundfiles"
)

func (in incoming) asyncFile() bool {
	return in.attachment != nil && !in.albumMemberDenied && !in.replyTo.marked && (in.attachment.receiptKind() == "document" || in.attachment.kind == "voice" || isVideoAttachment(in.attachment.kind))
}

// File-only groups need no image preparation and may accompany text at a
// request checkpoint. Preserve native grouping even when all transfers fail.
func (a *photoAlbum) fileOnly() bool {
	if a == nil || a.failed || len(a.members) == 0 {
		return false
	}
	for _, member := range a.members {
		if member.download == nil {
			return false
		}
	}
	return true
}

func (in incoming) freezeFile() incoming {
	if in.album != nil {
		for i := range in.album.members {
			m := &in.album.members[i]
			if m.download != nil {
				m.fileRef = m.download.Reference()
			}
		}
		if in.album.fileOnly() {
			group := conversation.MediaGroup{ID: in.album.group, Kind: in.album.kind}
			for _, member := range in.album.members {
				group.Members = append(group.Members, downloadedMember(member))
				in.artifactText = in.artifactText || member.artifactText
			}
			if hasVideo(group) {
				in.text, _ = videoGroupText(group, in.album, "")
			} else {
				in.text = documentGroupText(group, in.album, "")
			}
		}

		return in
	}
	if in.download == nil || in.text != "" {
		return in
	}
	in.fileRef = in.download.Reference()
	if isVideoAttachment(in.attachment.kind) {
		album := standaloneVideo(in)
		group := conversation.MediaGroup{ID: album.group, Kind: "photo", Members: []conversation.MediaGroupMember{downloadedMember(in)}}
		in.text, _ = videoGroupText(group, album, "")
		return in
	}
	data, _ := json.Marshal(struct {
		inboundfiles.Reference
		Type    string `json:"type"`
		Caption string `json:"caption,omitempty"`
	}{in.fileRef, in.attachment.kind, in.attachment.caption})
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
		if album := q.items[i].album; album != nil {
			for j := range album.members {
				q.startDownload(&album.members[j])
			}
		} else {
			q.startDownload(&q.items[i])
		}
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
	if q.fetch == nil || in.album != nil || !in.asyncFile() {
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
