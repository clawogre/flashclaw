package model

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

func TestRestartInputWire(t *testing.T) {
	var ids conversation.ToolCallIDs
	var request openAIRequest
	request.appendMessages([]conversation.Message{
		{Role: "user", Content: "an earlier question"},
		{Role: "system", Content: conversation.RestartEvent},
	}, &ids, nil, nil, 1)
	wire, err := json.Marshal(request.Messages)
	require.NoError(t, err)
	require.JSONEq(t, `[
		{"role":"user","content":"an earlier question"},
		{"role":"system","content":"FlashClaw 发生重启，请继续未完成的任务"}
	]`, string(wire))
}
