package tools

import (
	"context"
	"encoding/json"

	"flashclaw/internal/generatedid"
	"flashclaw/internal/inboundfiles"
)

var queryAttachment = Definition{Name: "query_attachment", Description: "Look up an inbound file's download state and byte progress in this conversation. A completed download returns its local path; an unsuccessful download returns its failure reason.", Parameters: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["id"],"properties":{"id":{"type":"string","pattern":"^att_[A-Za-z0-9_-]{16}$"}}}`)}

func WithAttachmentQuery(ctx context.Context, scope *inboundfiles.Scope) context.Context {
	if scope == nil {
		return ctx
	}
	return withTurnTool(ctx, turnTool{def: queryAttachment, execute: func(ctx context.Context, args string) TurnResult {
		return TurnResult{Output: invoke(ctx, args, func(in struct {
			ID string `json:"id"`
		}) (any, error) {
			if !generatedid.Valid(generatedid.Attachment, in.ID) {
				return nil, invalidArgumentsError("invalid attachment ID")
			}
			return scope.Query(in.ID)
		})}
	}})
}
