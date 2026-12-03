package codex

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

func TestRestartInputWire(t *testing.T) {
	var ids conversation.ToolCallIDs
	input, _, _, err := encodeInput([]conversation.Message{
		{Role: "user", Content: "an earlier question"},
		{Role: "system", Content: conversation.RestartEvent},
	}, &ids, nil, 1)
	require.NoError(t, err)
	wire, err := json.Marshal(input)
	require.NoError(t, err)
	require.JSONEq(t, `[
		{"type":"message","role":"user","content":[{"type":"input_text","text":"an earlier question"}]},
		{"type":"message","role":"system","content":[{"type":"input_text","text":"FlashClaw 发生重启，请继续未完成的任务"}]}
	]`, string(wire))
}
