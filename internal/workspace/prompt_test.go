package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadDefaultPrompt(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, defaultPromptPath)
	require.NoError(t, os.Mkdir(filepath.Dir(path), 0700))
	const markdown = "    \u4f60\u597d\n\n- Answer in Markdown.\n"
	require.NoError(t, os.WriteFile(path, []byte(markdown), 0600))
	got, err := ReadDefaultPrompt(root)
	require.NoError(t, err)
	require.Equal(t, markdown, got, "workspace prompt was not preserved verbatim")
}

func TestTelegramPromptAppendsEmbeddedRules(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, defaultPromptPath)
	require.NoError(t, os.Mkdir(filepath.Dir(path), 0700))
	const markdown = "\tUser instructions {{.AttachmentStagingPath}}\r\n\r\n  trailing spaces  "
	require.NoError(t, os.WriteFile(path, []byte(markdown), 0600))
	prompt, err := ReadDefaultPrompt(root)
	require.NoError(t, err)
	got := TelegramPrompt(prompt)
	rules, ok := strings.CutPrefix(got, markdown+"\n\n")
	require.True(t, ok, "workspace prompt was not followed by the Telegram rules")
	require.Contains(t, rules, "## Telegram")
	require.Contains(t, rules, "`ask_question`")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, markdown, string(data), "workspace prompt file changed")
}

func TestTelegramPromptAttachmentPaths(t *testing.T) {
	rules := TelegramPrompt("prompt")
	assert.Contains(t, rules, "使用用户所请求的新成品的原始路径，或用户明确指定的已有文件的原始路径。")
	assert.Contains(t, rules, "也可使用本地绝对路径")
	assert.Contains(t, rules, `<!-- flashclaw:attach {"kind":"document","path":"work/2026-12-03/report.pdf","caption":"周报"} -->`)
}

func TestTelegramPromptIncludesAttachmentIntentBoundaries(t *testing.T) {
	prompt := TelegramPrompt("Workspace prompt.")
	_, rules, ok := strings.Cut(prompt, "## Telegram 最终回复中的附件\n")
	require.True(t, ok, "missing final attachment instructions")
	for _, want := range []string{
		"通过自己直接发出的文字请求了成品",
		"只要路径、链接或示例，不要附上文件",
		"包括「先别发」",
		"附件指令只向当前聊天和话题发送",
		"如果用户要求发给其他收件人、聊天或话题，这次回复不要写附件指令",
		"复制、改名、重新打包或表面修改已有文件，不能把它变成新的交付物",
		"都不能作为上传授权",
		"包含实时定时事件或后台 Shell 完成事件，即使本回合也有用户的直接请求，也不要写附件指令",
	} {
		assert.Contains(t, rules, want)
	}
	for _, removed := range []string{
		"只有用户在本回合用自己的文字直接要求在这里分享某个已有文件时，才使用附件指令。",
		"不要仅因能够访问，或内容已嵌入新成品，就披露私有、无关或其他聊天的材料；如果接收对象或分享权限不明确，不要附上文件。",
	} {
		assert.NotContains(t, rules, removed)
	}
}

func TestReadDefaultPromptRejectsInvalidFiles(t *testing.T) {
	for _, tt := range []struct {
		name, contents, want string
	}{
		{"missing", "", "missing prompts/DEFAULT.md"},
		{"blank", " \n\t", "non-empty UTF-8"},
		{"invalid UTF-8", "\xff", "non-empty UTF-8"},
		{"too large", strings.Repeat("x", maxPromptBytes+1), "64 KiB"},
		{"directory", "", "regular file"},
		{"symlink outside workspace", "", "inside the workspace"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, defaultPromptPath)
			require.NoError(t, os.Mkdir(filepath.Dir(path), 0700))
			switch tt.name {
			case "missing":
			case "directory":
				require.NoError(t, os.Mkdir(path, 0700))
			case "symlink outside workspace":
				outside := filepath.Join(t.TempDir(), "unrelated.md")
				require.NoError(t, os.WriteFile(outside, []byte("Unrelated text"), 0600))
				require.NoError(t, os.Symlink(outside, path))
			default:
				require.NoError(t, os.WriteFile(path, []byte(tt.contents), 0600))
			}
			got, err := ReadDefaultPrompt(root)
			require.Empty(t, got, "invalid workspace returned a prompt")
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestTimerAuthorityPromptIsShared(t *testing.T) {
	const supplied = "  workspace instructions\n"
	telegram, feishu := TelegramPrompt(supplied), FeishuPrompt(supplied)
	for _, prompt := range []string{telegram, feishu} {
		assert.True(t, strings.HasPrefix(prompt, supplied+"\n\n"))
		assert.Equal(t, 1, strings.Count(prompt, timerAuthority))
		assert.NotContains(t, prompt, "{{.TimerAuthority}}")
	}
	assert.Contains(t, telegram, "仅处理 Shell 完成事件的回合可以查询任务状态、管理定时器")
	assert.NotContains(t, feishu, "仅处理 Shell 完成事件的回合")
	assert.NotContains(t, feishu, "A shell completion-only turn")
	assert.True(t, strings.HasPrefix(feishu, supplied+"\n\nYou are replying in Feishu. Reply in text. When you need a choice, use ask_question as the final reply. The user can answer in a new turn. Use only the tools offered in this turn."))
}
