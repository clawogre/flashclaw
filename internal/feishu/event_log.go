package feishu

import (
	"context"
	"strings"

	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
	"go.uber.org/zap"
)

// The pinned SDK logs the reassembled event payload just before JSON parsing
// and dispatch. Forward only this line, not the SDK's other diagnostics.
type callbackSDKLogger struct {
	quietSDK
	logger *zap.Logger
}

func (l callbackSDKLogger) Debug(_ context.Context, args ...any) {
	if len(args) != 1 {
		return
	}
	// The SDK passes fmtLog's []any as one argument at this call site.
	fields, ok := args[0].([]any)
	if !ok || len(fields) != 1 {
		return
	}
	line, ok := fields[0].(string)
	const prefix = "receive message, message_type: " + string(larkws.MessageTypeEvent) + ", message_id: "
	if !ok || !strings.HasPrefix(line, prefix) {
		return
	}
	if _, payload, ok := strings.Cut(line, ", payload: "); ok {
		l.logger.Info("Feishu raw callback", zap.String("payload", payload))
	}
}
