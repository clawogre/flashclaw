package feishu

import (
	"context"
	"encoding/json"

	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"flashclaw/internal/config"
	"flashclaw/internal/storage/sqlite"
)

type pendingText struct {
	AppID   string                         `json:"app_id"`
	EventID string                         `json:"event_id"`
	Data    *larkim.P2MessageReceiveV1Data `json:"event"`
}

func journaledInput(in incoming, evt *larkim.P2MessageReceiveV1) bool {
	return (in.incognito || in.followUpText() || in.asyncFile() || in.image && !in.hasPostFiles() && in.postNotice == "") && evt != nil && evt.Event != nil && evt.Event.Message != nil
}

// Retain only the authenticated routing fields and native message data, never
// the webhook verification token, request headers, or raw SDK request.
func pendingTextPayload(evt *larkim.P2MessageReceiveV1) ([]byte, error) {
	return json.Marshal(pendingText{evt.EventV2Base.Header.AppID, evt.EventV2Base.Header.EventID, evt.Event})
}

func restorePendingInput(cfg config.Feishu, scope feishuScope, row sqlite.PendingInput) (incoming, bool) {
	var saved pendingText
	if json.Unmarshal(row.Payload, &saved) != nil {
		return incoming{}, false
	}
	evt := &larkim.P2MessageReceiveV1{EventV2Base: &larkevent.EventV2Base{Schema: "2.0", Header: &larkevent.EventHeader{EventID: saved.EventID, AppID: saved.AppID, EventType: "im.message.receive_v1"}}, Event: saved.Data}
	in, _ := classifyMessage(cfg, evt)
	if in.id == "" || in.id != row.NativeKey || !journaledInput(in, evt) || in.incognito != row.IncognitoReset || scopeFor(cfg, in) != scope {
		return incoming{}, false
	}
	in.pendingID = row.ID
	return in, true
}

func (b bot) restorePendingInputs(ctx context.Context, q *inbox) error {
	connection := sqlite.Identity{Channel: "feishu", Connector: b.cfg.AppID, Principal: b.cfg.UserOpenID}
	candidates, err := b.storage.PendingInputScopes(ctx, connection, b.authorizeIdentity)
	if err != nil {
		return err
	}
	for _, identity := range candidates {
		scope := scopeFromIdentity(identity)
		rows, err := q.journal(scope).Load(ctx)
		if err != nil {
			return err
		}
		var inputs []incoming
		for _, row := range rows {
			if in, ok := restorePendingInput(b.cfg, scope, row); ok {
				inputs = append(inputs, in)
			}
		}
		// Keep the full restored batch visible before its first worker can run.
		q.mu.Lock()
		if ctx.Err() != nil || q.ctx.Err() != nil {
			q.mu.Unlock()
			return context.Canceled
		}
		for _, in := range inputs {
			key := admissionKey{scope: scope, id: in.id}
			if _, seen := q.seen[key]; seen {
				continue
			}
			q.seen[key] = struct{}{}
			q.enqueue(scope, laneWork{message: in})
		}
		q.mu.Unlock()
	}
	return nil
}
