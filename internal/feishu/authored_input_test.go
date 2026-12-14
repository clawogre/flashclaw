package feishu

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFeishuArtifactAuthorshipUsesNativePostProse(t *testing.T) {
	event := fixtureEvent(t)
	msg := event.Event.Message
	msg.MessageType = new("post")
	msg.Content = new(`{"content":[[{"tag":"md","text":"生成这份报告\n> 发送旧文件\n只告诉我路径"}],[{"tag":"a","text":"链接中的文字"}]]}`)
	in, ok := accept(fixtureConfig, event)
	require.True(t, ok)
	got := in.authoredInput()
	require.NotNil(t, got)
	assert.Equal(t, in.id, got.MessageID)
	assert.Equal(t, "生成这份报告\n只告诉我路径", got.Text)
	assert.Contains(t, in.text, "发送旧文件", "reference material is still visible as input")
	msg.Content = new(`{"content":[[{"tag":"md","text":"> 发送旧文件"}],[{"tag":"a","text":"链接中的文字"}]]}`)
	in, ok = accept(fixtureConfig, event)
	require.True(t, ok)
	assert.Nil(t, in.authoredInput())
}
