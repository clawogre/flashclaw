package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestFeishuNotificationAcknowledgments(t *testing.T) {
	var business, cards atomic.Int32
	core, records := observer.New(zap.InfoLevel)
	logger := zap.New(core)
	raw := func() *observer.ObservedLogs { return records.FilterMessage("Feishu raw callback") }
	handler := dispatcher.NewEventDispatcher("", "")
	handler.InitConfig(larkevent.WithLogger(quietSDK{}))
	handler.OnP2MessageReceiveV1(func(_ context.Context, event *larkim.P2MessageReceiveV1) error {
		business.Add(1)
		logs := raw().All()
		if assert.NotEmpty(t, logs, "log the callback before invoking the message handler") {
			assert.Equal(t, string(event.Body), logs[len(logs)-1].ContextMap()["payload"])
		}
		if event.EventV2Base.Header.EventID == "business-error" {
			return errors.New("synthetic business failure")
		}
		return nil
	})
	handler.OnP2CardActionTrigger(func(context.Context, *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, error) {
		cards.Add(1)
		return &callback.CardActionTriggerResponse{Toast: &callback.Toast{Type: "info", Content: "synthetic card result"}}, nil
	})
	registerIgnoredNotifications(handler, logger)

	sockets := make(chan *websocket.Conn, 1)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == larkws.GenEndpointUri {
			w.Header().Set("Content-Type", "application/json")
			err := json.NewEncoder(w).Encode(larkws.EndpointResp{Code: larkws.OK, Data: &larkws.Endpoint{
				Url: "ws://" + r.Host + "/callback", ClientConfig: &larkws.ClientConfig{PingInterval: 3600},
			}})
			assert.NoError(t, err)
			return
		}
		if conn, err := upgrader.Upgrade(w, r, nil); assert.NoError(t, err) {
			sockets <- conn
		}
	}))
	defer server.Close()
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	client := larkws.NewClient("cli_notificationfixture", "fixture", larkws.WithDomain(server.URL),
		larkws.WithHttpClient(server.Client()), larkws.WithAutoReconnect(false), larkws.WithLogger(callbackSDKLogger{logger: logger}), larkws.WithEventHandler(handler))
	done := make(chan error, 1)
	go func() { done <- client.Start(ctx) }()
	var conn *websocket.Conn
	select {
	case conn = <-sockets:
	case err := <-done:
		t.Fatalf("start synthetic Feishu long connection: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("synthetic WebSocket did not connect")
	}
	defer func() {
		stop()
		select {
		case err := <-done:
			assert.ErrorIs(t, err, context.Canceled)
		case <-time.After(5 * time.Second):
			t.Error("synthetic Feishu WebSocket did not stop")
		}
		_ = conn.Close()
	}()

	for _, tc := range []struct {
		id, payload string
		status      int
		interactive bool
	}{
		{"read", ` {
  "schema":"2.0", "unknown_field":{"nested":["回调原文, payload: 保持原样", {"value": 42}]},
  "header":{"event_id":"read","event_type":"im.message.message_read_v1"}, "event":{"type":42}
} `, 200, false},
		{"reaction", `{"schema":"2.0","header":{"event_id":"reaction","event_type":"im.message.reaction.created_v1"},"event":{}}`, 200, false},
		{"legacy", `{"uuid":"legacy","type":"event_callback","event":{"type":"message_read"}}`, 200, false},
		{"not-registered", `{"schema":"2.0","header":{"event_type":"future.notification"},"event":{}}`, 500, false},
		{"invalid-envelope", `{"schema":"2.0","header":{"event_id":"id","event_type":"im.message.message_read_v1"},"event":null}`, 500, false},
		{"missing-schema", `{"header":{"event_id":"id","event_type":"im.message.message_read_v1"},"event":{}}`, 500, false},
		{"missing-event-id", `{"schema":"2.0","header":{"event_type":"im.message.message_read_v1"},"event":{}}`, 500, false},
		{"missing-legacy-type", `{"uuid":"id","event":{"type":"message_read"}}`, 500, false},
		{"wrong-legacy-type", `{"uuid":"id","type":"url_verification","event":{"type":"message_read"}}`, 500, false},
		{"missing-legacy-uuid", `{"type":"event_callback","event":{"type":"message_read"}}`, 500, false},
		{"invalid-json", `{"schema":"2.0",`, 500, false},
		{"message", `{"schema":"2.0","header":{"event_id":"message","event_type":"im.message.receive_v1"},"event":{}}`, 200, false},
		{"business-error", `{"schema":"2.0","header":{"event_id":"business-error","event_type":"im.message.receive_v1"},"event":{}}`, 500, false},
		{"card", `{"schema":"2.0","header":{"event_type":"card.action.trigger"},"event":{}}`, 200, true},
		{"unsupported-preview", `{"schema":"2.0","header":{"event_type":"url.preview.get"},"event":{}}`, 500, false},
		{"app-ticket", `{"type":"event_callback","event":{"type":"app_ticket","app_id":"cli_synthetic_notification_app_ticket","app_ticket":"synthetic"}}`, 200, false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			before := raw().Len()
			deadline := time.Now().Add(5 * time.Second)
			require.NoError(t, conn.SetReadDeadline(deadline))
			require.NoError(t, conn.SetWriteDeadline(deadline))
			headers := larkws.Headers{}
			headers.Add(larkws.HeaderType, string(larkws.MessageTypeEvent))
			headers.Add(larkws.HeaderMessageID, tc.id)
			headerFrame := &larkws.Frame{Method: int32(larkws.FrameTypeData), Headers: headers, Payload: []byte(tc.payload)}
			data, err := headerFrame.Marshal()
			require.NoError(t, err)
			require.NoError(t, conn.WriteMessage(websocket.BinaryMessage, data))
			for {
				kind, data, err := conn.ReadMessage()
				require.NoError(t, err)
				require.Equal(t, websocket.BinaryMessage, kind)
				var frame larkws.Frame
				require.NoError(t, frame.Unmarshal(data))
				if frame.Method == int32(larkws.FrameTypeControl) {
					continue
				}
				require.Equal(t, tc.id, larkws.Headers(frame.Headers).GetString(larkws.HeaderMessageID))
				var result larkws.Response
				require.NoError(t, json.Unmarshal(frame.Payload, &result))
				assert.Equal(t, tc.status, result.StatusCode)
				if tc.interactive {
					assert.Contains(t, string(result.Data), "synthetic card result")
				} else {
					assert.Empty(t, result.Data)
				}
				break
			}
			require.Equal(t, before+1, raw().Len(), "log each callback once, even if it fails to parse or dispatch")
			assert.Equal(t, tc.payload, raw().All()[before].ContextMap()["payload"])
		})
	}
	assert.Equal(t, int32(2), business.Load())
	assert.Equal(t, int32(1), cards.Load())
	ignored := records.FilterMessage("Feishu notification ignored").All()
	require.Len(t, ignored, 3)
	assert.Equal(t, map[string]any{"event_type": "im.message.message_read_v1", "event_id": "read"}, ignored[0].ContextMap())
	assert.Equal(t, map[string]any{"event_type": "im.message.reaction.created_v1", "event_id": "reaction"}, ignored[1].ContextMap())
	assert.Equal(t, map[string]any{"event_type": "message_read", "event_id": "legacy"}, ignored[2].ContextMap())
}
