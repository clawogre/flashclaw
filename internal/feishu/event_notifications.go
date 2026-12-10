package feishu

import (
	"context"
	"encoding/json"
	"errors"

	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	"go.uber.org/zap"
)

func registerIgnoredNotifications(d *dispatcher.EventDispatcher, logger *zap.Logger) {
	ignore := func(_ context.Context, req *larkevent.EventReq) error {
		// OnCustomizedEvent forwards the original request after the SDK has
		// selected the handler. Validate the envelope; a type string alone is
		// not a notification. We do not interpret the unused business fields.
		var envelope struct {
			Header *larkevent.EventHeader      `json:"header"`
			UUID   string                      `json:"uuid"`
			Event  *map[string]json.RawMessage `json:"event"`
		}
		if err := json.Unmarshal(req.Body, &envelope); err != nil || envelope.Event == nil {
			return errors.New("invalid Feishu notification envelope")
		}
		var kind string
		id := envelope.UUID
		if envelope.Header != nil {
			kind, id = envelope.Header.EventType, envelope.Header.EventID
		} else if err := json.Unmarshal((*envelope.Event)["type"], &kind); err != nil {
			return errors.New("invalid Feishu notification event type")
		}
		logger.Info("Feishu notification ignored", zap.String("event_type", kind), zap.String("event_id", id))
		return nil
	}
	for _, kind := range ignoredNotificationTypes {
		d.OnCustomizedEvent(kind, ignore)
	}
}
